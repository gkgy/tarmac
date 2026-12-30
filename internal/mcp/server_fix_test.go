package mcp

import (
	"encoding/json"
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

func TestMCPSpeakVoiceOmissionAndLanguageForwarding(t *testing.T) {
	// Verify schema removes hard-coded "bright-male" default and declares optional language.
	var speakTool *ToolDef
	for _, tool := range AllTools() {
		if tool.Name == "tarmac_speak" {
			tCopy := tool
			speakTool = &tCopy
			break
		}
	}
	if speakTool == nil {
		t.Fatal("tarmac_speak tool definition missing")
	}
	props, _ := speakTool.InputSchema["properties"].(map[string]any)
	voiceProp, _ := props["voice"].(map[string]any)
	if _, hasDefault := voiceProp["default"]; hasDefault {
		t.Fatalf("tarmac_speak voice schema must not force a default value, got %#v", voiceProp)
	}
	langProp, _ := props["language"].(map[string]any)
	if langProp["type"] != "string" {
		t.Fatalf("tarmac_speak schema must expose string language property, got %#v", langProp)
	}

	var captured []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("failed to decode request body: %v", err)
		}
		captured = append(captured, body)
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("X-Tarmac-Output-Path", "/tmp/out.wav")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("RIFFxxxxWAVE"))
	}))
	defer ts.Close()

	srv := &Server{baseURL: ts.URL, client: memory.LoopbackClient(5e9)}

	// 1. Omitted voice must NOT inject "bright-male".
	if _, err := srv.CallTool("tarmac_speak", map[string]any{
		"model": "pokka-q8",
		"text":  "你好，世界。",
	}); err != nil {
		t.Fatalf("tarmac_speak without voice failed: %v", err)
	}
	if len(captured) != 1 {
		t.Fatalf("expected 1 speech request, got %d", len(captured))
	}
	if _, hasVoice := captured[0]["voice"]; hasVoice {
		t.Fatalf("expected omitted voice not to be sent in payload, got %#v", captured[0])
	}
	if captured[0]["input"] != "你好，世界。" {
		t.Fatalf("unexpected input: %#v", captured[0]["input"])
	}

	// 2. Explicit voice and language must be forwarded accurately.
	if _, err := srv.CallTool("tarmac_speak", map[string]any{
		"model":    "pokka-q8",
		"text":     "Hello Pokka",
		"voice":    "en",
		"language": "en",
	}); err != nil {
		t.Fatalf("tarmac_speak with voice & language failed: %v", err)
	}
	if len(captured) != 2 {
		t.Fatalf("expected 2 speech requests, got %d", len(captured))
	}
	if captured[1]["voice"] != "en" || captured[1]["language"] != "en" {
		t.Fatalf("expected voice=\"en\" and language=\"en\" forwarded, got %#v", captured[1])
	}
}
