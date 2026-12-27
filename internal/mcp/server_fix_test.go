package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gkgy/tarmac/internal/memory"
)

func TestMCPEvictEmptyModelIDAndSpeakHeaderErrorsP1_10(t *testing.T) {
	var evictAllCalled atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/memory/evict-all":
			evictAllCalled.Store(true)
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"evicted":[]}`))
		case "/v1/audio/speech":
			if r.Header.Get("X-Fail") == "1" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":{"message":"bad speech input"}}`))
				return
			}
			// Return audio without X-Tarmac-Output-Path header
			w.Header().Set("Content-Type", "audio/wav")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("RIFFxxxxWAVE"))
		}
	}))
	defer ts.Close()

	srv := &Server{baseURL: ts.URL, client: memory.LoopbackClient(5e9)}

	// Explicit empty string model_id MUST error and NOT call evict-all!
	if _, err := srv.CallTool("tarmac_evict_memory", map[string]any{"model_id": ""}); err == nil {
		t.Fatalf("expected error for empty model_id string")
	}
	if evictAllCalled.Load() {
		t.Fatalf("tarmac_evict_memory with empty model_id must NOT fall back to evict-all")
	}

	// Omitted model_id SHOULD call evict-all
	if _, err := srv.CallTool("tarmac_evict_memory", map[string]any{}); err != nil {
		t.Fatalf("expected omitted model_id to call evict-all, got %v", err)
	}
	if !evictAllCalled.Load() {
		t.Fatalf("expected evict-all to be called when model_id omitted")
	}

	// tarmac_speak missing output path header must error
	if _, err := srv.CallTool("tarmac_speak", map[string]any{"model": "tts", "text": "hi"}); err == nil || !strings.Contains(err.Error(), "X-Tarmac-Output-Path") {
		t.Fatalf("expected missing X-Tarmac-Output-Path error, got %v", err)
	}
}
