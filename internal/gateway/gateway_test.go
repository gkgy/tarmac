package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/gateway"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/toolguard"
)

type stubAdapter struct {
	name     string
	mu       sync.Mutex
	loaded   map[string]bool
	invokeFn func(ctx context.Context, model models.ModelSpec, req models.InvokeRequest) (models.InvokeResult, error)
	streamFn func(ctx context.Context, model models.ModelSpec, req models.InvokeRequest) (*adapters.StreamBody, error)
}

func (a *stubAdapter) Name() string { return a.name }
func (a *stubAdapter) SupportedModalities() map[models.Modality]bool {
	return map[models.Modality]bool{models.ModalityLLM: true, models.ModalityVLM: true, models.ModalityImage: true}
}
func (a *stubAdapter) GetMemoryGB(m models.ModelSpec) float64 { return m.EstRamGB }
func (a *stubAdapter) ActiveHTTPPort(models.ModelSpec) *int   { return nil }
func (a *stubAdapter) Start(_ context.Context, m models.ModelSpec) error {
	a.mu.Lock()
	if a.loaded == nil {
		a.loaded = map[string]bool{}
	}
	a.loaded[m.ID] = true
	a.mu.Unlock()
	return nil
}
func (a *stubAdapter) Stop(_ context.Context, m models.ModelSpec) error {
	a.mu.Lock()
	delete(a.loaded, m.ID)
	a.mu.Unlock()
	return nil
}
func (a *stubAdapter) Health(_ context.Context, m models.ModelSpec) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loaded[m.ID]
}
func (a *stubAdapter) Invoke(ctx context.Context, m models.ModelSpec, req models.InvokeRequest, _ adapters.ProgressCallback) (models.InvokeResult, error) {
	if a.invokeFn != nil {
		return a.invokeFn(ctx, m, req)
	}
	return models.InvokeResult{Data: map[string]any{
		"id":      "chatcmpl-test",
		"object":  "chat.completion",
		"model":   m.ID,
		"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok:" + m.ID}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	}}, nil
}
func (a *stubAdapter) StreamInvoke(ctx context.Context, m models.ModelSpec, req models.InvokeRequest) (*adapters.StreamBody, error) {
	if a.streamFn != nil {
		return a.streamFn(ctx, m, req)
	}
	ch := make(chan []byte, 4)
	go func() {
		defer close(ch)
		ch <- []byte("data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel\"}}]}\n\n")
		ch <- []byte("data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"}}],\"usage\":{\"completion_tokens\":2,\"generation_tokens_per_second\":88.5}}\n\n")
		ch <- []byte("data: [DONE]\n\n")
	}()
	return &adapters.StreamBody{Chunks: ch, Err: func() error { return nil }, Close: func() error { return nil }}, nil
}

func newTestServer(t *testing.T, cat *models.ModelCatalog, reg *adapters.Registry) (*gateway.Server, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TARMAC_CONFIG_DIR", tmp)
	t.Setenv("TARMAC_RUNTIME_DIR", filepath.Join(tmp, "runtime"))
	tlg := true
	cfg := &config.TarmacConfig{
		BrandingStyle: "prefix",
		Verbosity:     "full",
		CustomAliases: map[string]string{},
		NamingHistory: map[string]string{},
		ToolLoopGuard: &tlg,
		Server:        config.ServerConfig{Host: "127.0.0.1", Port: 19099},
		Memory: config.MemoryConfig{
			TotalSystemGB: 64, SoftBudgetGB: 38, HardBudgetGB: 52, MicroBudgetGB: 4,
			SystemReserveGB: 12, ReaperIntervalSec: 15, DrainTimeoutSec: 5,
			ForegroundGraceSec: 0, EnforceLivePressure: false, SwapHardLimitGB: 32,
		},
		Storage: config.StorageConfig{
			UserStorage: true, ExternalRoot: tmp, ModelsRoot: filepath.Join(tmp, "Models"),
			CachesRoot: filepath.Join(tmp, "Caches"), OutputsRoot: filepath.Join(tmp, "outputs"), MinFreeGB: 0,
		},
		Database:  config.DatabaseConfig{Path: filepath.Join(tmp, "tarmac.sqlite3")},
		NightRest: config.NightRestConfig{Enabled: false, StartHour: 1, EndHour: 7},
	}
	memProbe := func() models.MemorySnapshot {
		return models.MemorySnapshot{TotalGB: 64, UsedGB: 16, AvailableGB: 48, WiredGB: 8, PressureLevel: "normal"}
	}
	srv, err := gateway.NewServer(cfg, cat, gateway.Options{
		Adapters:    reg,
		MemoryProbe: memProbe,
		VolumeGuard: memory.NewVolumeGuard(cfg.Storage),
		StartWorker: true,
		HomeDir:     tmp,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.StartBackground()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	return srv, tmp
}

func TestRetryAfter409Headers(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "busy-m", Name: "Busy", Modality: models.ModalityLLM, Engine: "stub", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
		{ID: "drain-m", Name: "Drain", Modality: models.ModalityLLM, Engine: "stub", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
		{ID: "clamp-m", Name: "Clamp", Modality: models.ModalityLLM, Engine: "stub", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
	}}
	_ = cat.Validate()
	tooBig := 120.0
	ad := &stubAdapter{
		name: "stub",
		invokeFn: func(_ context.Context, m models.ModelSpec, _ models.InvokeRequest) (models.InvokeResult, error) {
			switch m.ID {
			case "busy-m":
				return models.InvokeResult{}, &models.AdapterBusyError{Msg: "busy"}
			case "drain-m":
				return models.InvokeResult{}, &models.DrainTimeoutError{Msg: "draining"}
			case "clamp-m":
				return models.InvokeResult{}, &models.ModelBusyError{Msg: "busy long", RetryAfter: &tooBig}
			}
			return models.InvokeResult{}, nil
		},
		streamFn: func(_ context.Context, _ models.ModelSpec, _ models.InvokeRequest) (*adapters.StreamBody, error) {
			return nil, &models.AdapterBusyError{Msg: "stream busy"}
		},
	}
	reg := adapters.NewRegistry()
	_ = reg.Register(ad)
	srv, _ := newTestServer(t, cat, reg)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	cases := []struct {
		model  string
		stream bool
		wantRA string
	}{
		{"busy-m", false, "5"},
		{"drain-m", false, "15"},
		{"clamp-m", false, "60"},
		{"busy-m", true, "5"},
	}
	for _, tc := range cases {
		body, _ := json.Marshal(map[string]any{
			"model":    tc.model,
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
			"stream":   tc.stream,
		})
		resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 409 {
			t.Fatalf("model=%s stream=%v: want 409, got %d", tc.model, tc.stream, resp.StatusCode)
		}
		if got := resp.Header.Get("Retry-After"); got != tc.wantRA {
			t.Fatalf("model=%s stream=%v: want Retry-After=%s, got %q", tc.model, tc.stream, tc.wantRA, got)
		}
	}

	// Non-retryable 409 (unknown/non-auto upgrade refusal) must NOT include Retry-After.
	upBody := `{"engine":"strata","dry_run":false}`
	resp, err := http.Post(ts.URL+"/api/engines/upgrades/apply", "application/json", strings.NewReader(upBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("want 409 for manual upgrade apply, got %d", resp.StatusCode)
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		t.Fatalf("non-retryable 409 should not set Retry-After, got %q", ra)
	}
}

func TestAutoRouterAndToolLoopGuard(t *testing.T) {
	// Mock Laya-MLX System-One classifier
	clsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"route": map[string]any{"choice": "code", "confidence": 0.92},
			},
		})
	}))
	defer clsServer.Close()

	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "m-code", Name: "Code Model", Modality: models.ModalityLLM, Engine: "stub", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
		{ID: "m-zh", Name: "ZH Model", Modality: models.ModalityLLM, Engine: "stub", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
		{ID: "m-agent", Name: "Agent Model", Modality: models.ModalityLLM, Engine: "stub", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
		{ID: "laya-mlx-systemone", Name: "Laya", Modality: models.ModalityDecision, Engine: "laya_mlx", Path: "/tmp", EstRamGB: 1, Tier: models.TierMicro, RequiresExternalSD: &reqSSD, EngineConfig: map[string]any{"base_url": clsServer.URL}},
		{
			ID: "auto-v4", Name: "Auto V4", Modality: models.ModalityLLM, Engine: "auto_route", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD,
			EngineConfig: map[string]any{
				"targets":          map[string]any{"code": "m-code", "zh": "m-zh"},
				"tools_target":     "m-agent",
				"default_target":   "m-zh",
				"classifier_model": "laya-mlx-systemone",
			},
		},
	}}
	_ = cat.Validate()

	var lastSeenPayload map[string]any
	ad := &stubAdapter{
		name: "stub",
		invokeFn: func(_ context.Context, m models.ModelSpec, req models.InvokeRequest) (models.InvokeResult, error) {
			lastSeenPayload = req.Payload
			return models.InvokeResult{Data: map[string]any{
				"id": "1", "object": "chat.completion", "model": m.ID,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "routed:" + m.ID}, "finish_reason": "stop"}},
			}}, nil
		},
	}
	reg := adapters.NewRegistry()
	_ = reg.Register(ad)
	srv, _ := newTestServer(t, cat, reg)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. 0ms tools_target routing
	tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "ls"}}}
	body, _ := json.Marshal(map[string]any{
		"model":    "auto-v4",
		"tools":    tools,
		"messages": []map[string]any{{"role": "user", "content": "list files"}},
	})
	resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Header.Get("X-Tarmac-Routed-Model") != "m-agent" || resp.Header.Get("X-Tarmac-Route-Reason") != "tools:agent" {
		t.Fatalf("unexpected tools routing headers: model=%q reason=%q", resp.Header.Get("X-Tarmac-Routed-Model"), resp.Header.Get("X-Tarmac-Route-Reason"))
	}

	// 2. Classifier routing (no tools)
	body2, _ := json.Marshal(map[string]any{
		"model":    "auto-v4",
		"messages": []map[string]any{{"role": "user", "content": "write python quicksort"}},
	})
	resp2, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body2))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.Header.Get("X-Tarmac-Routed-Model") != "m-code" || !strings.HasPrefix(resp2.Header.Get("X-Tarmac-Route-Reason"), "jev:code:") {
		t.Fatalf("unexpected jev routing headers: model=%q reason=%q", resp2.Header.Get("X-Tarmac-Routed-Model"), resp2.Header.Get("X-Tarmac-Route-Reason"))
	}

	// 3. ToolLoopGuard streak==2 (nudge) and streak==3 (break strips tools)
	makeLoop := func(n int) []map[string]any {
		msgs := []map[string]any{{"role": "user", "content": "go"}}
		for range n {
			msgs = append(msgs,
				map[string]any{"role": "assistant", "tool_calls": []map[string]any{{"function": map[string]any{"name": "read", "arguments": `{"p":"a"}`}}}},
				map[string]any{"role": "tool", "content": "not found"},
			)
		}
		return msgs
	}
	bNudge, _ := json.Marshal(map[string]any{"model": "m-agent", "tools": tools, "messages": makeLoop(2)})
	rNudge, _ := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewReader(bNudge))
	_ = rNudge.Body.Close()
	if rNudge.Header.Get(toolguard.ToolLoopHeader) != "nudge" {
		t.Fatalf("want nudge header, got %q", rNudge.Header.Get(toolguard.ToolLoopHeader))
	}
	if _, hasTools := lastSeenPayload["tools"]; !hasTools {
		t.Fatalf("nudge should keep tools")
	}

	bBreak, _ := json.Marshal(map[string]any{"model": "m-agent", "tools": tools, "messages": makeLoop(3)})
	rBreak, _ := http.Post(ts.URL+"/v1/chat/completions", "application/json", bytes.NewReader(bBreak))
	_ = rBreak.Body.Close()
	if rBreak.Header.Get(toolguard.ToolLoopHeader) != "break" {
		t.Fatalf("want break header, got %q", rBreak.Header.Get(toolguard.ToolLoopHeader))
	}
	if _, hasTools := lastSeenPayload["tools"]; hasTools {
		t.Fatalf("break must strip tools from forwarded payload")
	}
}

func TestSpeculativePrefillFiveGuardsAndSSE(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "llm-1", Name: "LLM 1", Modality: models.ModalityLLM, Engine: "stub", Path: "/tmp", EstRamGB: 4, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
	}}
	_ = cat.Validate()

	prefillStarted := make(chan struct{}, 1)
	var slowPrefill bool
	var mu sync.Mutex
	ad := &stubAdapter{
		name: "stub",
		invokeFn: func(ctx context.Context, m models.ModelSpec, req models.InvokeRequest) (models.InvokeResult, error) {
			mu.Lock()
			slow := slowPrefill
			mu.Unlock()
			if slow && req.Payload["max_tokens"] == 1 {
				select {
				case prefillStarted <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return models.InvokeResult{}, ctx.Err()
			}
			return models.InvokeResult{Data: map[string]any{
				"id": "1", "object": "chat.completion", "model": m.ID,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 42, "completion_tokens": 1},
			}}, nil
		},
	}
	reg := adapters.NewRegistry()
	_ = reg.Register(ad)
	srv, _ := newTestServer(t, cat, reg)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Guard 1: model_not_loaded -> 202
	pfBody := `{"model":"llm-1","messages":[{"role":"user","content":"hello prefix"}],"ttl_sec":60}`
	resp, _ := http.Post(ts.URL+"/api/prefill", "application/json", strings.NewReader(pfBody))
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if resp.StatusCode != 202 || out["reason"] != "model_not_loaded" {
		t.Fatalf("guard 1 failed: status=%d body=%v", resp.StatusCode, out)
	}

	// Load model
	lr, _ := http.Post(ts.URL+"/api/models/llm-1/load", "application/json", nil)
	_ = lr.Body.Close()

	// Warmed -> 200
	resp2, _ := http.Post(ts.URL+"/api/prefill", "application/json", strings.NewReader(pfBody))
	out = map[string]any{}
	_ = json.NewDecoder(resp2.Body).Decode(&out)
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 || out["status"] != "warmed" {
		t.Fatalf("expected warmed 200, got status=%d body=%v", resp2.StatusCode, out)
	}

	// Guard 3: already_warm TTL dedup -> 202
	resp3, _ := http.Post(ts.URL+"/api/prefill", "application/json", strings.NewReader(pfBody))
	out = map[string]any{}
	_ = json.NewDecoder(resp3.Body).Decode(&out)
	_ = resp3.Body.Close()
	if resp3.StatusCode != 202 || out["reason"] != "already_warm" {
		t.Fatalf("guard 3 failed: status=%d body=%v", resp3.StatusCode, out)
	}

	// Guard 4: prefill must NOT pollute ActivityBoard.last_generation
	actResp, _ := http.Get(ts.URL + "/api/activity")
	var act map[string]any
	_ = json.NewDecoder(actResp.Body).Decode(&act)
	_ = actResp.Body.Close()
	if act["last_generation"] != nil {
		t.Fatalf("prefill polluted last_generation: %v", act["last_generation"])
	}

	// Guard 5: preemption on foreground request arrival
	mu.Lock()
	slowPrefill = true
	mu.Unlock()
	pfDone := make(chan map[string]any, 1)
	go func() {
		r, _ := http.Post(ts.URL+"/api/prefill", "application/json", strings.NewReader(`{"model":"llm-1","messages":[{"role":"user","content":"new prefix"}],"ttl_sec":60}`))
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		_ = r.Body.Close()
		pfDone <- m
	}()
	<-prefillStarted
	// Trigger foreground SSE chat request
	sseResp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"llm-1","messages":[{"role":"user","content":"real"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sseResp.Header.Get("Content-Type"), "text/event-stream") || sseResp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("bad SSE headers: %v", sseResp.Header)
	}
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(sseResp.Body)
	_ = sseResp.Body.Close()
	if !strings.Contains(buf.String(), "[DONE]") {
		t.Fatalf("missing [DONE] in SSE stream: %q", buf.String())
	}

	pfRes := <-pfDone
	if pfRes["status"] != "preempted" || pfRes["reason"] != "interactive_request" {
		t.Fatalf("guard 5 preemption failed: %v", pfRes)
	}
}

func TestNamingSyncAndRollback(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "qwen3-27b", Name: "Qwen3.8 27B 无限制 · Q8 · Splash", Modality: models.ModalityLLM, Engine: "splash", Path: "/tmp", EstRamGB: 16, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
	}}
	_ = cat.Validate()
	reg := adapters.BuildMockRegistry(cat)
	srv, tmp := newTestServer(t, cat, reg)

	// Prepare fake Pi models.json in isolated tmp home
	piDir := filepath.Join(tmp, ".pi", "agent")
	_ = os.MkdirAll(piDir, 0o755)
	origPi := `{"providers":{"tarmac":{"baseUrl":"http://127.0.0.1:19000/v1","models":[{"id":"qwen3-27b","name":"old-name"}]}}}`
	_ = os.WriteFile(filepath.Join(piDir, "models.json"), []byte(origPi), 0o644)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Apply + sync
	applyResp, err := http.Post(ts.URL+"/api/naming", "application/json", strings.NewReader(`{"badge_style":"plane_icon","verbosity":"ultra_short","sync":true,"dry_run":false}`))
	if err != nil {
		t.Fatal(err)
	}
	var res map[string]any
	_ = json.NewDecoder(applyResp.Body).Decode(&res)
	_ = applyResp.Body.Close()
	if applyResp.StatusCode != 200 {
		t.Fatalf("naming apply failed: %d %v", applyResp.StatusCode, res)
	}
	updatedPi, _ := os.ReadFile(filepath.Join(piDir, "models.json"))
	if !strings.Contains(string(updatedPi), "✈️ ") {
		t.Fatalf("pi models.json was not synced: %s", string(updatedPi))
	}

	// Rollback
	rbResp, err := http.Post(ts.URL+"/api/naming", "application/json", strings.NewReader(`{"rollback":true,"dry_run":false}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = rbResp.Body.Close()
	if rbResp.StatusCode != 200 {
		t.Fatalf("naming rollback failed: %d", rbResp.StatusCode)
	}
	restoredPi, _ := os.ReadFile(filepath.Join(piDir, "models.json"))
	if string(restoredPi) != origPi {
		t.Fatalf("pi models.json not restored on rollback: %s", string(restoredPi))
	}
}
