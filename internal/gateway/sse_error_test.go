package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
)

type sseTestAdapter struct {
	mu       sync.Mutex
	chunks   [][]byte
	finalErr error
	block    bool
	started  chan struct{}
}

func (a *sseTestAdapter) Name() string { return "sse_stub" }
func (a *sseTestAdapter) SupportedModalities() map[models.Modality]bool {
	return map[models.Modality]bool{models.ModalityLLM: true}
}
func (a *sseTestAdapter) GetMemoryGB(m models.ModelSpec) float64        { return m.EstRamGB }
func (a *sseTestAdapter) Start(context.Context, models.ModelSpec) error { return nil }
func (a *sseTestAdapter) Stop(context.Context, models.ModelSpec) error  { return nil }
func (a *sseTestAdapter) Health(context.Context, models.ModelSpec) bool { return true }
func (a *sseTestAdapter) ActiveHTTPPort(models.ModelSpec) *int          { return nil }
func (a *sseTestAdapter) Invoke(context.Context, models.ModelSpec, models.InvokeRequest, adapters.ProgressCallback) (models.InvokeResult, error) {
	return models.InvokeResult{}, &models.AdapterOperationError{Msg: "non-stream upstream failure"}
}

func (a *sseTestAdapter) StreamInvoke(ctx context.Context, _ models.ModelSpec, _ models.InvokeRequest) (*adapters.StreamBody, error) {
	a.mu.Lock()
	chunks := append([][]byte(nil), a.chunks...)
	finalErr := a.finalErr
	block := a.block
	started := a.started
	a.mu.Unlock()

	ch := make(chan []byte, len(chunks)+1)
	var errMu sync.Mutex
	var streamErr error

	go func() {
		defer close(ch)
		for _, c := range chunks {
			select {
			case ch <- c:
			case <-ctx.Done():
				return
			}
		}
		if started != nil {
			close(started)
		}
		if block {
			<-ctx.Done()
			errMu.Lock()
			streamErr = ctx.Err()
			errMu.Unlock()
			return
		}
		if finalErr != nil {
			errMu.Lock()
			streamErr = finalErr
			errMu.Unlock()
		}
	}()

	return &adapters.StreamBody{
		Chunks: ch,
		Err: func() error {
			errMu.Lock()
			defer errMu.Unlock()
			return streamErr
		},
		Close: func() error { return nil },
	}, nil
}

func newSSETestServer(t *testing.T, ad *sseTestAdapter) *httptest.Server {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TARMAC_CONFIG_DIR", tmp)
	t.Setenv("TARMAC_RUNTIME_DIR", filepath.Join(tmp, "runtime"))
	cfg := config.FreshConfig(tmp)
	cfg.Storage.UserStorage = true
	cfg.Storage.ExternalRoot = tmp
	cfg.Storage.ModelsRoot = filepath.Join(tmp, "Models")
	cfg.Storage.CachesRoot = filepath.Join(tmp, "Caches")
	cfg.Storage.OutputsRoot = filepath.Join(tmp, "outputs")
	cfg.Storage.MinFreeGB = 0
	cfg.Memory.EnforceLivePressure = false
	cfg.Database.Path = filepath.Join(tmp, "tarmac.sqlite3")

	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "sse-llm", Name: "SSE LLM", Modality: models.ModalityLLM,
		Engine: "sse_stub", Path: tmp, EstRamGB: 4, Tier: models.TierWarm, IdleTTLSec: 60,
		RequiresExternalSD: &reqSSD,
	}}}
	if err := cat.Validate(); err != nil {
		t.Fatal(err)
	}
	reg := adapters.NewRegistry()
	if err := reg.Register(ad); err != nil {
		t.Fatal(err)
	}
	srv, err := gateway.NewServer(cfg, cat, gateway.Options{
		Adapters: reg,
		MemoryProbe: func() models.MemorySnapshot {
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 16, AvailableGB: 48, WiredGB: 8, PressureLevel: "normal"}
		},
		VolumeGuard: memory.NewVolumeGuard(cfg.Storage),
		HomeDir:     tmp,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestChatCompletionsSSEDisconnectEmitsErrorFrame(t *testing.T) {
	t.Run("normal_stream_unchanged_zero_error_frame", func(t *testing.T) {
		ad := &sseTestAdapter{
			chunks: [][]byte{
				[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"),
				[]byte("data: [DONE]\n\n"),
			},
		}
		ts := newSSETestServer(t, ad)
		resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"sse-llm","messages":[{"role":"user","content":"hi"}],"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		body := string(raw)
		if resp.StatusCode != 200 {
			t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
		}
		if !strings.Contains(body, "data: [DONE]\n\n") || strings.Contains(body, "upstream_stream_error") {
			t.Fatalf("unexpected normal stream body: %q", body)
		}
	})

	t.Run("midstream_disconnect_emits_sanitized_openai_error_frame", func(t *testing.T) {
		ad := &sseTestAdapter{
			chunks: [][]byte{
				[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"),
			},
			finalErr: &models.IncompleteStreamError{Msg: "Upstream SSE stream ended before [DONE] at /Users/alice/tmp Bearer tok_secret123"},
		}
		ts := newSSETestServer(t, ad)
		resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"sse-llm","messages":[{"role":"user","content":"hi"}],"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		body := string(raw)

		if strings.Contains(body, "data: [DONE]") {
			t.Fatalf("broken stream must not emit [DONE]: %q", body)
		}
		if strings.Contains(body, "alice") || strings.Contains(body, "tok_secret123") {
			t.Fatalf("SSE error frame leaked sensitive info: %q", body)
		}
		events := strings.Split(strings.TrimSpace(body), "\n\n")
		if len(events) != 2 {
			t.Fatalf("expected 2 SSE events (delta + error), got %d: %q", len(events), body)
		}
		errLine := strings.TrimPrefix(events[1], "data: ")
		var parsed map[string]any
		if err := json.Unmarshal([]byte(errLine), &parsed); err != nil {
			t.Fatalf("error frame is not valid JSON (%v): %q", err, events[1])
		}
		errObj, _ := parsed["error"].(map[string]any)
		if errObj["code"] != "upstream_stream_error" || errObj["type"] != "server_error" {
			t.Fatalf("unexpected SSE error payload: %+v", errObj)
		}
	})

	t.Run("mid_line_truncated_chunk_closes_boundary_before_error_frame", func(t *testing.T) {
		ad := &sseTestAdapter{
			chunks: [][]byte{
				[]byte(`data: {"choices":[{"delta":{"content":"partial`),
			},
			finalErr: errors.New("connection reset by peer"),
		}
		ts := newSSETestServer(t, ad)
		resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"sse-llm","messages":[{"role":"user","content":"hi"}],"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		body := string(raw)

		if !strings.Contains(body, "partial\n\ndata: {\"error\":") {
			t.Fatalf("expected blank-line boundary before error frame, got %q", body)
		}
	})

	t.Run("client_cancel_does_not_emit_error_frame", func(t *testing.T) {
		started := make(chan struct{})
		ad := &sseTestAdapter{
			chunks:  [][]byte{[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"part\"}}]}\n\n")},
			block:   true,
			started: started,
		}
		ts := newSSETestServer(t, ad)
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"sse-llm","messages":[{"role":"user","content":"hi"}],"stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stream start")
		}
		buf := make([]byte, 256)
		n, _ := resp.Body.Read(buf)
		cancel()
		rest, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		got := string(buf[:n]) + string(rest)
		if strings.Contains(got, "upstream_stream_error") {
			t.Fatalf("client cancel must not emit error frame: %q", got)
		}
	})

	t.Run("non_streaming_unaffected", func(t *testing.T) {
		ad := &sseTestAdapter{}
		ts := newSSETestServer(t, ad)
		resp, err := http.Post(ts.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"sse-llm","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 502 {
			t.Fatalf("expected HTTP 502 for non-streaming error, got %d", resp.StatusCode)
		}
		if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("non-streaming error must not be text/event-stream")
		}
	})

	t.Run("responses_midstream_disconnect_emits_sanitized_response_failed", func(t *testing.T) {
		ad := &sseTestAdapter{
			chunks:   [][]byte{[]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")},
			finalErr: &models.IncompleteStreamError{Msg: "stream lost at /Volumes/SecretVol/x"},
		}
		ts := newSSETestServer(t, ad)
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json",
			strings.NewReader(`{"model":"sse-llm","input":"hi","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		body := string(raw)
		if !strings.Contains(body, "event: response.failed") {
			t.Fatalf("expected response.failed event, got %q", body)
		}
		if strings.Contains(body, "SecretVol") {
			t.Fatalf("response.failed leaked volume name: %q", body)
		}
	})
}
