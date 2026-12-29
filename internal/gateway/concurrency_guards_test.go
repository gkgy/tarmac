package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/models"
)

type holdAdapter struct {
	*adapters.MockAdapter
	started chan struct{}
	release chan struct{}
}

func (h *holdAdapter) Invoke(ctx context.Context, spec models.ModelSpec, req models.InvokeRequest, progress adapters.ProgressCallback) (models.InvokeResult, error) {
	if h.started != nil {
		select {
		case h.started <- struct{}{}:
		default:
		}
	}
	if h.release != nil {
		select {
		case <-h.release:
		case <-ctx.Done():
			return models.InvokeResult{}, ctx.Err()
		}
	}
	return h.MockAdapter.Invoke(ctx, spec, req, progress)
}

func TestGatewayV101ConcurrencyAndDrainingHTTPStatusCodes(t *testing.T) {
	reqSSD := false
	mc2 := 2
	kv6 := 6.0
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{
			ID: "excl-a", Name: "Excl A", Modality: models.ModalityLLM, Engine: "hold_mock",
			Path: "/tmp/a", EstRamGB: 35, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD,
			MaxConcurrent: &mc2,
		},
		{
			ID: "excl-b", Name: "Excl B", Modality: models.ModalityLLM, Engine: "fast_mock",
			Path: "/tmp/b", EstRamGB: 30, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD,
		},
		{
			ID: "micro-m", Name: "Micro M", Modality: models.ModalityLLM, Engine: "fast_mock",
			Path: "/tmp/m", EstRamGB: 2, Tier: models.TierMicro, RequiresExternalSD: &reqSSD,
		},
		{
			ID: "kv-m", Name: "KV M", Modality: models.ModalityLLM, Engine: "hold_mock_kv",
			Path: "/tmp/kv", EstRamGB: 10, Tier: models.TierWarm, RequiresExternalSD: &reqSSD,
			KVHeadroomGB: &kv6,
		},
	}}
	_ = cat.Validate()

	startedCh := make(chan struct{}, 10)
	releaseCh := make(chan struct{})
	startedCh2 := make(chan struct{}, 4)
	releaseCh2 := make(chan struct{})
	reg := adapters.NewRegistry()
	_ = reg.Register(&holdAdapter{MockAdapter: adapters.NewMockAdapter("hold_mock"), started: startedCh, release: releaseCh})
	_ = reg.Register(&holdAdapter{MockAdapter: adapters.NewMockAdapter("hold_mock_kv"), started: startedCh2, release: releaseCh2})
	_ = reg.Register(adapters.NewMockAdapter("fast_mock"))

	srv, _ := newRound3Server(t, cat, reg)
	memCfg := srv.Scheduler.MemoryConfig()
	memCfg.TotalSystemGB = 64
	memCfg.SoftBudgetGB = 40
	memCfg.HardBudgetGB = 50
	memCfg.MicroBudgetGB = 6
	memCfg.SystemReserveGB = 14
	memCfg.DrainTimeoutSec = 0.35
	memCfg.ForegroundGraceSec = 0
	srv.Scheduler.UpdateMemoryConfig(memCfg)

	var avail atomic.Value
	avail.Store(24.0)
	var press atomic.Value
	press.Store("normal")
	srv.Scheduler.MemoryProbe = func() models.MemorySnapshot {
		return models.MemorySnapshot{
			TotalGB: 64, UsedGB: 40, AvailableGB: avail.Load().(float64),
			WiredGB: 10, PressureLevel: press.Load().(string),
		}
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	postChat := func(modelID string) (int, string, map[string]any) {
		body, _ := json.Marshal(map[string]any{
			"model":    modelID,
			"messages": []any{map[string]any{"role": "user", "content": "ping"}},
		})
		resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", modelID, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, resp.Header.Get("Retry-After"), out
	}

	// Preload micro-m
	if code, _, _ := postChat("micro-m"); code != 200 {
		t.Fatalf("preload micro-m got %d", code)
	}

	// 1. max_concurrent=2 on excl-a: launch 2 held requests, 3rd gets 409 + Retry-After: 5
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			code, _, _ := postChat("excl-a")
			if code != 200 {
				t.Errorf("expected held excl-a 200, got %d", code)
			}
		}()
	}
	<-startedCh
	<-startedCh

	code3, ra3, _ := postChat("excl-a")
	if code3 != 409 || ra3 != "5" {
		t.Fatalf("expected 3rd concurrent excl-a 409 Retry-After=5, got status=%d Retry-After=%q", code3, ra3)
	}

	// 2. While excl-a is active, launch B2 (excl-b) to trigger SlotDraining,
	// verify B3 gets 409 Retry-After=5 fast, micro-m gets 200 fast, and B2 gets 409 Retry-After=15.
	type b2Res struct {
		code int
		ra   string
	}
	b2Ch := make(chan b2Res, 1)
	go func() {
		c, r, _ := postChat("excl-b")
		b2Ch <- b2Res{c, r}
	}()
	time.Sleep(60 * time.Millisecond)

	tMicro := time.Now()
	cMicro, _, _ := postChat("micro-m")
	if cMicro != 200 || time.Since(tMicro) > 150*time.Millisecond {
		t.Fatalf("expected micro-m 200 fast during drain, got %d in %v", cMicro, time.Since(tMicro))
	}

	tB3 := time.Now()
	cB3, raB3, _ := postChat("excl-a")
	if cB3 != 409 || raB3 != "5" || time.Since(tB3) > 150*time.Millisecond {
		t.Fatalf("expected B3 409 Retry-After=5 fast during drain, got %d ra=%q in %v", cB3, raB3, time.Since(tB3))
	}

	b2 := <-b2Ch
	if b2.code != 409 || b2.ra != "15" {
		t.Fatalf("expected B2 409 Retry-After=15 on drain timeout, got %d ra=%q", b2.code, b2.ra)
	}

	close(releaseCh)
	wg.Wait()

	// 3. kv_headroom_gb critical pressure returns HTTP 503 on 2nd concurrent request
	wg.Add(1)
	go func() {
		defer wg.Done()
		code, _, _ := postChat("kv-m")
		if code != 200 {
			t.Errorf("expected first kv-m 200, got %d", code)
		}
	}()
	<-startedCh2

	avail.Store(4.0)
	cKV409, raKV409, _ := postChat("kv-m")
	if cKV409 != 409 || raKV409 != "5" {
		t.Fatalf("expected kv-m low available_gb 409 Retry-After=5, got %d ra=%q", cKV409, raKV409)
	}

	press.Store("critical")
	cKV503, _, _ := postChat("kv-m")
	if cKV503 != 503 {
		t.Fatalf("expected kv-m critical pressure 503, got %d", cKV503)
	}

	close(releaseCh2)
	wg.Wait()
}

func TestGatewayV101WiredSettleDelayed1sDecayHTTP(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "excl-a", Name: "Excl A", Modality: models.ModalityLLM, Engine: "fast_mock", Path: "/tmp/a", EstRamGB: 35, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
		{ID: "excl-b", Name: "Excl B", Modality: models.ModalityLLM, Engine: "fast_mock", Path: "/tmp/b", EstRamGB: 30, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
	}}
	_ = cat.Validate()

	reg := adapters.NewRegistry()
	_ = reg.Register(adapters.NewMockAdapter("fast_mock"))
	srv, _ := newRound3Server(t, cat, reg)
	memCfg := srv.Scheduler.MemoryConfig()
	memCfg.TotalSystemGB = 64
	memCfg.SoftBudgetGB = 40
	memCfg.HardBudgetGB = 50
	memCfg.MicroBudgetGB = 6
	memCfg.SystemReserveGB = 14
	memCfg.EnforceLivePressure = true
	memCfg.SwapHardLimitGB = 32
	srv.Scheduler.UpdateMemoryConfig(memCfg)

	var decayStart atomic.Int64
	var probes atomic.Int32
	srv.Scheduler.MemoryProbe = func() models.MemorySnapshot {
		startNS := decayStart.Load()
		if startNS == 0 {
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
		}
		probes.Add(1)
		// Simulate macOS Metal taking 1.0s to asynchronously reclaim wired GPU pages.
		if time.Since(time.Unix(0, startNS)) < 1*time.Second {
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 46, AvailableGB: 18, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "normal"}
		}
		return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	postChat := func(modelID string) (int, time.Duration) {
		body, _ := json.Marshal(map[string]any{
			"model":    modelID,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		})
		t0 := time.Now()
		resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", modelID, err)
		}
		defer resp.Body.Close()
		return resp.StatusCode, time.Since(t0)
	}

	if code, _ := postChat("excl-a"); code != 200 {
		t.Fatalf("preload excl-a got %d", code)
	}

	decayStart.Store(time.Now().UnixNano())
	code, dur := postChat("excl-b")
	if code != 200 {
		t.Fatalf("expected excl-b HTTP 200 after 1s wired decay settle, got %d (dur=%v probes=%d)", code, dur, probes.Load())
	}
	if dur < 950*time.Millisecond || dur > 2500*time.Millisecond {
		t.Fatalf("expected settle duration ~1.0s-1.3s, got %v (probes=%d)", dur, probes.Load())
	}
	t.Logf("wired settle HTTP E2E passed: status=%d dur=%v probes=%d", code, dur, probes.Load())
}
