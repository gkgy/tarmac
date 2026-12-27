package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/webui"
)

func newFixTestServer(t *testing.T) (*Server, *models.ModelCatalog) {
	t.Helper()
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	_ = os.MkdirAll(filepath.Join(ext, "outputs"), 0o755)
	t.Setenv("TARMAC_CONFIG_DIR", filepath.Join(tmp, "cfg"))
	_ = os.MkdirAll(filepath.Join(tmp, "cfg"), 0o755)
	reqSSD := false
	cat := &models.ModelCatalog{
		Models: []models.ModelSpec{
			{
				ID: "chat-a", Name: "Chat A", Modality: models.ModalityLLM, Engine: "mock",
				Path: tmp, EstRamGB: 2, Tier: models.TierWarm, IdleTTLSec: 300, Policy: "interactive",
				RequiresExternalSD: &reqSSD,
				EngineConfig: map[string]any{
					"context_size":      32768,
					"working_context":   16384,
					"legacy_pi_context": 8,
				},
			},
			{
				ID: "chat-agent", Name: "Chat Agent", Modality: models.ModalityLLM, Engine: "mock",
				Path: tmp, EstRamGB: 2, Tier: models.TierWarm, IdleTTLSec: 300, Policy: "interactive",
				RequiresExternalSD: &reqSSD,
			},
			{
				ID: "auto-chat", Name: "Auto Chat", Modality: models.ModalityLLM, Engine: "auto_route",
				Path: tmp, EstRamGB: 0.1, Tier: models.TierMicro, IdleTTLSec: 0, Policy: "pinned_coop",
				RequiresExternalSD: &reqSSD,
				EngineConfig: map[string]any{
					"targets":        map[string]any{"zh": "chat-a", "code": "chat-agent"},
					"default_target": "chat-a",
					"tools_target":   "chat-agent",
				},
			},
			{
				ID: "img-a", Name: "Image A", Modality: models.ModalityImage, Engine: "mock",
				Path: tmp, EstRamGB: 4, Tier: models.TierWarm, IdleTTLSec: 300, Policy: "interactive",
				RequiresExternalSD: &reqSSD,
			},
		},
	}
	cfg := config.FreshConfig(filepath.Join(tmp, "cfg"))
	cfg.Storage.UserStorage = true
	cfg.Storage.ExternalRoot = ext
	cfg.Storage.ModelsRoot = filepath.Join(ext, "Models")
	cfg.Storage.CachesRoot = filepath.Join(ext, "Caches")
	cfg.Storage.OutputsRoot = filepath.Join(ext, "outputs")
	cfg.Storage.MinFreeGB = 0
	cfg.Memory.EnforceLivePressure = false
	cfg.Database.Path = filepath.Join(tmp, "test.db")

	reg := adapters.NewRegistry()
	_ = reg.Register(adapters.NewMockAdapter("mock"))
	srv, err := NewServer(cfg, cat, Options{
		Adapters:    reg,
		VolumeGuard: memory.NewVolumeGuard(cfg.Storage),
		MemoryProbe: func() models.MemorySnapshot {
			return models.MemorySnapshot{TotalGB: 32, AvailableGB: 24, UsedGB: 8, PressureLevel: "normal"}
		},
		HomeDir: tmp,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	t.Cleanup(func() { _ = srv.Store.Close() })
	return srv, cat
}

func TestLoopbackHostAndMultiHeaderGuardsP0_3(t *testing.T) {
	for _, good := range []string{"localhost", "LOCALHOST:19000", "127.0.0.1", "127.0.0.1:19000", "[::1]:19000", "::1"} {
		if !isLoopbackHost(good) {
			t.Errorf("expected isLoopbackHost(%q) == true", good)
		}
	}
	for _, bad := range []string{"", "evil.com:19000", "user@localhost:19000", "127.0.0.1@evil.com:80"} {
		if isLoopbackHost(bad) {
			t.Errorf("expected isLoopbackHost(%q) == false", bad)
		}
	}

	srv, _ := newFixTestServer(t)
	// Multi-header Origin bypass must be blocked
	req := httptest.NewRequest("GET", "http://127.0.0.1:19000/api/naming", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:19000"
	req.Header.Add("Origin", "http://127.0.0.1:19000")
	req.Header.Add("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 on multi-Origin bypass, got %d", rec.Code)
	}

	// Multi-header Sec-Fetch-Site bypass must be blocked
	req2 := httptest.NewRequest("GET", "http://127.0.0.1:19000/api/naming", nil)
	req2.RemoteAddr = "127.0.0.1:54321"
	req2.Host = "127.0.0.1:19000"
	req2.Header.Add("Sec-Fetch-Site", "same-origin")
	req2.Header.Add("Sec-Fetch-Site", "cross-site")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 403 {
		t.Fatalf("expected 403 on multi-Sec-Fetch-Site bypass, got %d", rec2.Code)
	}
}

func TestV1ResponsesStreamingAutoRouteModalityAndUsageP0_10(t *testing.T) {
	srv, _ := newFixTestServer(t)

	// 1. Non-chat modality must be rejected with 400
	bodyBad := `{"model":"img-a","input":"hello"}`
	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/responses", strings.NewReader(bodyBad))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for image model on /v1/responses, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Non-streaming with auto_route + tools + function_call_output + usage mapping
	bodySync := `{
		"model":"auto-chat",
		"input":[
			{"role":"user","content":"use tool"},
			{"type":"function_call","call_id":"c1","name":"ls","arguments":"{}"},
			{"type":"function_call_output","call_id":"c1","output":"ok"}
		],
		"tools":[{"type":"function","name":"ls","parameters":{"type":"object"}}]
	}`
	req2 := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/responses", strings.NewReader(bodySync))
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("expected 200 on /v1/responses, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("X-Tarmac-Routed-Model") != "chat-agent" {
		t.Fatalf("expected X-Tarmac-Routed-Model=chat-agent, got %q", rec2.Header().Get("X-Tarmac-Routed-Model"))
	}
	var parsed map[string]any
	_ = json.Unmarshal(rec2.Body.Bytes(), &parsed)
	usage, _ := parsed["usage"].(map[string]any)
	if usage["input_tokens"] != float64(12) || usage["output_tokens"] != float64(6) || usage["total_tokens"] != float64(18) {
		t.Fatalf("unexpected Responses usage mapping: %+v", usage)
	}

	// 3. Streaming Responses SSE events
	bodyStream := `{"model":"chat-a","input":"stream me","stream":true}`
	req3 := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/responses", strings.NewReader(bodyStream))
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != 200 {
		t.Fatalf("expected 200 on streaming /v1/responses, got %d", rec3.Code)
	}
	sse := rec3.Body.String()
	for _, ev := range []string{"event: response.created", "event: response.output_text.delta", "event: response.completed"} {
		if !strings.Contains(sse, ev) {
			t.Fatalf("missing SSE event %q in:\n%s", ev, sse)
		}
	}
}

func TestStaleOrcaBudgetRecoveryMediaValidationPolicyAndCSP(t *testing.T) {
	srv, _ := newFixTestServer(t)

	// P1-5: Zero inline styles in DashboardHTML
	if strings.Contains(webui.DashboardHTML, `style="`) {
		t.Fatalf("DashboardHTML still contains inline style attributes")
	}

	// P1-3: Stale Orca 1-token budget recovery
	chatBody := `{
		"model":"chat-a",
		"max_tokens":1,
		"tools":[{"type":"function","function":{"name":"read","parameters":{}}}],
		"messages":[
			{"role":"system","content":"You are a bot that runs in Orca."},
			{"role":"user","content":"hi"}
		]
	}`
	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/chat/completions", strings.NewReader(chatBody))
	req.Header.Set("User-Agent", "pi/1.0")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 on recovered chat, got %d: %s", rec.Code, rec.Body.String())
	}
	hist, _ := srv.Store.IncidentHistory(10)
	actions, _ := hist["actions"].([]map[string]any)
	foundRecover := false
	for _, a := range actions {
		if a["action"] == "recover_stale_orca_context_budget" {
			foundRecover = true
		}
	}
	if !foundRecover {
		t.Fatalf("expected recover_stale_orca_context_budget action recorded, got %+v", actions)
	}

	// P1-4: extractJobOutputPaths
	outRoot := filepath.Join(t.TempDir(), "out")
	_ = os.MkdirAll(outRoot, 0o755)
	aPath := filepath.Join(outRoot, "a.mp4")
	bPath := filepath.Join(outRoot, "b.png")
	paths := extractJobOutputPaths(map[string]any{
		"path": aPath,
		"data": []any{map[string]any{"path": aPath}, map[string]any{"path": bPath}},
	}, outRoot)
	if len(paths) != 2 {
		t.Fatalf("unexpected output_paths: %v", paths)
	}

	// P1-9: Malformed multipart -> 400; text field named audio -> 422
	badMP := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/audio/transcriptions", strings.NewReader("not-multipart"))
	badMP.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	recMP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMP, badMP)
	if recMP.Code != 400 {
		t.Fatalf("expected 400 on malformed multipart, got %d", recMP.Code)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "chat-a")
	_ = mw.WriteField("audio", "injected-text")
	_ = mw.Close()
	injReq := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/audio/transcriptions", io.NopCloser(&buf))
	injReq.Header.Set("Content-Type", mw.FormDataContentType())
	recInj := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recInj, injReq)
	if recInj.Code != 422 {
		t.Fatalf("expected 422 on text field named audio, got %d: %s", recInj.Code, recInj.Body.String())
	}

	// P1-9: handleBackground validates modality and non-empty messages
	bgBad := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/background-text", strings.NewReader(`{"model":"img-a","messages":[{"role":"user","content":"hi"}]}`))
	recBG := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBG, bgBad)
	if recBG.Code != 400 {
		t.Fatalf("expected 400 for image model on background-text, got %d", recBG.Code)
	}

	// P1-6: handleOnboardPolicy validates enum and restores idle_ttl_sec=300 when leaving pinned_coop
	polBad := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/onboard/policy", strings.NewReader(`{"model_id":"chat-a","policy":"bogus"}`))
	polBad.RemoteAddr = "127.0.0.1:12345"
	polBad.Host = "127.0.0.1:19000"
	recPolBad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPolBad, polBad)
	if recPolBad.Code != 422 {
		t.Fatalf("expected 422 for invalid policy, got %d", recPolBad.Code)
	}

	// While chat-a is still loaded from the recovery check above, policy change must return 409
	polBusy := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/onboard/policy", strings.NewReader(`{"model_id":"chat-a","policy":"pinned_coop"}`))
	polBusy.RemoteAddr = "127.0.0.1:12345"
	polBusy.Host = "127.0.0.1:19000"
	recPolBusy := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPolBusy, polBusy)
	if recPolBusy.Code != 409 {
		t.Fatalf("expected 409 while chat-a loaded, got %d", recPolBusy.Code)
	}
	if _, err := srv.Scheduler.EvictModel(t.Context(), "chat-a"); err != nil {
		t.Fatalf("EvictModel failed: %v", err)
	}

	// Switch chat-a -> pinned_coop -> interactive and confirm IdleTTLSec restored to 300
	for _, pol := range []string{"pinned_coop", "interactive"} {
		r := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/onboard/policy", strings.NewReader(`{"model_id":"chat-a","policy":"`+pol+`"}`))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Host = "127.0.0.1:19000"
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("policy switch to %s failed: %d %s", pol, w.Code, w.Body.String())
		}
	}
	m, _ := srv.Scheduler.GetModel("chat-a")
	if m.IdleTTLSec != 300 {
		t.Fatalf("expected IdleTTLSec restored to 300 after leaving pinned_coop, got %v", m.IdleTTLSec)
	}
}
