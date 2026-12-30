package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/onboard"
	"github.com/gkgy/tarmac/internal/scheduler"
)

type round3MockAdapter struct {
	name      string
	lastReq   models.InvokeRequest
	streamRaw string
	invokeFn  func(ctx context.Context, model models.ModelSpec, req models.InvokeRequest) (models.InvokeResult, error)
}

func (a *round3MockAdapter) Name() string { return a.name }
func (a *round3MockAdapter) SupportedModalities() map[models.Modality]bool {
	return map[models.Modality]bool{
		models.ModalityLLM: true, models.ModalityVLM: true, models.ModalityOCR: true,
		models.ModalityASR: true, models.ModalityTTS: true,
	}
}
func (a *round3MockAdapter) GetMemoryGB(model models.ModelSpec) float64    { return model.EstRamGB }
func (a *round3MockAdapter) Start(context.Context, models.ModelSpec) error { return nil }
func (a *round3MockAdapter) Stop(context.Context, models.ModelSpec) error  { return nil }
func (a *round3MockAdapter) Health(context.Context, models.ModelSpec) bool { return true }
func (a *round3MockAdapter) ActiveHTTPPort(models.ModelSpec) *int          { return nil }
func (a *round3MockAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, _ adapters.ProgressCallback) (models.InvokeResult, error) {
	a.lastReq = req
	if a.invokeFn != nil {
		return a.invokeFn(ctx, model, req)
	}
	return models.InvokeResult{Data: map[string]any{"text": "ok"}}, nil
}
func (a *round3MockAdapter) StreamInvoke(_ context.Context, _ models.ModelSpec, req models.InvokeRequest) (*adapters.StreamBody, error) {
	a.lastReq = req
	ch := make(chan []byte, 4)
	if a.streamRaw != "" {
		ch <- []byte(a.streamRaw)
	}
	close(ch)
	return &adapters.StreamBody{
		Chunks: ch,
		Err:    func() error { return nil },
		Close:  func() error { return nil },
	}, nil
}

func newRound3Server(t *testing.T, cat *models.ModelCatalog, reg *adapters.Registry) (*Server, string) {
	t.Helper()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	extRoot := filepath.Join(tmp, "ext")
	outRoot := filepath.Join(extRoot, "outputs")
	_ = os.MkdirAll(cfgDir, 0o755)
	_ = os.MkdirAll(outRoot, 0o755)
	t.Setenv("TARMAC_CONFIG_DIR", cfgDir)
	t.Setenv("HOME", tmp)

	cfg := config.FreshConfig(cfgDir)
	cfg.Storage.UserStorage = true
	cfg.Storage.ExternalRoot = extRoot
	cfg.Storage.ModelsRoot = filepath.Join(extRoot, "Models")
	cfg.Storage.CachesRoot = filepath.Join(extRoot, "Caches")
	cfg.Storage.OutputsRoot = outRoot
	cfg.Storage.MinFreeGB = 0
	cfg.Database.Path = filepath.Join(tmp, "tarmac.db")
	cfg.Memory.EnforceLivePressure = false

	srv, err := NewServer(cfg, cat, Options{
		Adapters:    reg,
		VolumeGuard: memory.NewVolumeGuard(cfg.Storage),
		MemoryProbe: func() models.MemorySnapshot {
			return models.MemorySnapshot{TotalGB: 96, AvailableGB: 64, UsedGB: 32, PressureLevel: "normal"}
		},
		HomeDir: tmp,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Store.Close() })
	return srv, cfgDir
}

// P1-2: SystemOne port :0 rejected, kickstart error returns immediately, ctx cancel exits without spinning 6s.
func TestSystemOnePortZeroAndCancelAndKickstartFail(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "laya-mlx-systemone", Name: "Laya", Modality: models.ModalityDecision,
		Engine: "laya_mlx", Path: "/tmp", EstRamGB: 1, Tier: models.TierMicro,
		Policy: "pinned_coop", Allocation: "pinned_coop", RequiresExternalSD: &reqSSD,
		EngineConfig: map[string]any{"base_url": "http://127.0.0.1:0"},
	}}}
	srv, _ := newRound3Server(t, cat, adapters.NewRegistry())

	_, baseURL, _ := srv.resolveSystemOneTarget()
	if baseURL != DefaultSystemOne {
		t.Fatalf("expected :0 base_url to fall back to %s, got %s", DefaultSystemOne, baseURL)
	}

	// Point to closed port so doPost fails and triggers kickstart path
	cat.Models[0].EngineConfig["base_url"] = "http://127.0.0.1:1"
	origKick := systemOneKickstartFn
	t.Cleanup(func() { systemOneKickstartFn = origKick })

	// Case A: kickstart error returns immediately (< 1s), not waiting 6s
	systemOneKickstartFn = func(context.Context, string) error {
		return errors.New("launchctl failed")
	}
	start := time.Now()
	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/systemone", strings.NewReader(`{"questions":{"q1":"yes?"}}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("expected 503 on kickstart failure, got %d", rec.Code)
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("kickstart error took %v (expected < 1s)", time.Since(start))
	}

	// Case B: kickstart succeeds on dead port, ctx canceled at 120ms -> exits fast without 6s spin
	systemOneKickstartFn = func(context.Context, string) error { return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start = time.Now()
	req2 := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/systemone", strings.NewReader(`{"questions":{"q1":"yes?"}}`)).WithContext(ctx)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if time.Since(start) > 1200*time.Millisecond {
		t.Fatalf("canceled SystemOne request spun for %v (expected < 1.2s)", time.Since(start))
	}
}

// P1-3: extractJobOutputPaths containment + artifacts/url support.
func TestExtractJobOutputPathsContainment(t *testing.T) {
	tmp := t.TempDir()
	outRoot := filepath.Join(tmp, "outputs")
	outside := filepath.Join(tmp, "outside")
	_ = os.MkdirAll(outRoot, 0o755)
	_ = os.MkdirAll(outside, 0o755)

	safe1 := filepath.Join(outRoot, "a.png")
	safe2 := filepath.Join(outRoot, "b.mp4")
	safe3 := filepath.Join(outRoot, "c.wav")
	safe4 := filepath.Join(outRoot, "d.png")
	safe5 := filepath.Join(outRoot, "e.png")
	escapeFile := filepath.Join(outside, "secret.txt")
	_ = os.WriteFile(escapeFile, []byte("secret"), 0o644)
	symEscape := filepath.Join(outRoot, "link-out.txt")
	_ = os.Symlink(escapeFile, symEscape)

	res := map[string]any{
		"path":        safe1,
		"output_path": safe2,
		"url":         "/api/outputs/file?path=" + safe3,
		"paths":       []any{safe4, "/etc/passwd", filepath.Join(outRoot, "..", "outside", "secret.txt"), symEscape, "relative.png"},
		"artifacts": []any{
			map[string]any{"url": "file://" + safe5},
			map[string]any{"path": "/etc/hosts"},
		},
	}
	got := extractJobOutputPaths(res, outRoot)
	if len(got) != 5 {
		t.Fatalf("expected 5 safe paths, got %d: %v", len(got), got)
	}
	for _, p := range got {
		if strings.Contains(p, "passwd") || strings.Contains(p, "secret") || strings.Contains(p, "hosts") {
			t.Fatalf("leaked outside path: %s", p)
		}
	}
}

// P1-4: /api/background-ocr decodes image_base64 (incl. data URL), rejects invalid (400) & oversized (413).
func TestBackgroundOCRBase64Decoding(t *testing.T) {
	reqSSD := false
	ocrAd := &round3MockAdapter{name: "ocr_mock"}
	reg := adapters.NewRegistry()
	_ = reg.Register(ocrAd)
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "ocr-bg", Name: "OCR", Modality: models.ModalityOCR, Engine: "ocr_mock",
		EstRamGB: 1, Tier: models.TierWarm, Policy: "background", Allocation: "on_demand",
		RequiresExternalSD: &reqSSD,
	}}}
	srv, _ := newRound3Server(t, cat, reg)

	rawImg := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	b64 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(rawImg)
	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/background-ocr",
		strings.NewReader(`{"model":"ocr-bg","image_base64":"`+b64+`"}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 for valid image_base64, got %d: %s", rec.Code, rec.Body.String())
	}
	gotBytes, ok := ocrAd.lastReq.Payload["image"].([]byte)
	if !ok || !bytes.Equal(gotBytes, rawImg) {
		t.Fatalf("expected decoded image bytes %q, got %#v", rawImg, ocrAd.lastReq.Payload["image"])
	}
	if _, stillHas := ocrAd.lastReq.Payload["image_base64"]; stillHas {
		t.Fatalf("expected image_base64 stripped after decode")
	}

	// Invalid base64 -> 400
	reqBad := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/background-ocr",
		strings.NewReader(`{"model":"ocr-bg","image_base64":"!!!not-base64!!!"}`))
	recBad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBad, reqBad)
	if recBad.Code != 400 {
		t.Fatalf("expected 400 for invalid base64, got %d", recBad.Code)
	}

	// Oversized base64 -> 413
	huge := strings.Repeat("A", (MaxImageBytes*4/3)+100)
	reqBig := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/background-ocr",
		strings.NewReader(`{"model":"ocr-bg","image_base64":"`+huge+`"}`))
	recBig := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBig, reqBig)
	if recBig.Code != 413 {
		t.Fatalf("expected 413 for oversized image_base64, got %d", recBig.Code)
	}
}

// P1-5: /v1/responses tool_choice translation, consecutive function_call coalescing, dynamic stream output_index, empty stream output: [].
func TestResponsesToolChoiceCoalesceAndStreamOrdering(t *testing.T) {
	// 1. tool_choice translation
	tc := convertResponsesToolChoiceToChat(map[string]any{"type": "function", "name": "get_weather"})
	tcMap, _ := tc.(map[string]any)
	fnMap, _ := tcMap["function"].(map[string]any)
	if tcMap["type"] != "function" || fnMap["name"] != "get_weather" {
		t.Fatalf("unexpected translated tool_choice: %#v", tc)
	}

	// 2. consecutive function_call coalescing
	msgs := convertResponsesInputToMessages(map[string]any{
		"input": []any{
			map[string]any{"type": "function_call", "call_id": "c1", "name": "fn1", "arguments": `{"a":1}`},
			map[string]any{"type": "function_call", "call_id": "c2", "name": "fn2", "arguments": `{"b":2}`},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "ok1"},
		},
	})
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (1 coalesced assistant + 1 tool), got %d: %#v", len(msgs), msgs)
	}
	asst := msgs[0].(map[string]any)
	tcs := asst["tool_calls"].([]any)
	if len(tcs) != 2 {
		t.Fatalf("expected 2 coalesced tool_calls in assistant message, got %d", len(tcs))
	}

	// 3. streaming: function_call BEFORE message -> output_index 0 for fc, 1 for message
	reqSSD := false
	streamAd := &round3MockAdapter{
		name: "llm_mock",
		streamRaw: strings.Join([]string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"lookup","arguments":"{\"q\":\"hi\"}"}}]}}]}`,
			`data: {"choices":[{"delta":{"content":"Done!"}}]}`,
			`data: [DONE]`,
			"",
		}, "\n\n"),
	}
	reg := adapters.NewRegistry()
	_ = reg.Register(streamAd)
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "llm-1", Name: "LLM", Modality: models.ModalityLLM, Engine: "llm_mock",
		EstRamGB: 1, Tier: models.TierWarm, Policy: "interactive", Allocation: "on_demand",
		RequiresExternalSD: &reqSSD,
	}}}
	srv, _ := newRound3Server(t, cat, reg)

	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/responses",
		strings.NewReader(`{"model":"llm-1","input":"hi","stream":true,"tool_choice":{"type":"function","name":"lookup"}}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	gotTC, _ := streamAd.lastReq.Payload["tool_choice"].(map[string]any)
	if fn, _ := gotTC["function"].(map[string]any); fn["name"] != "lookup" {
		t.Fatalf("expected translated tool_choice at adapter, got %#v", gotTC)
	}
	seenAdded := map[string]int{}
	var completedResp map[string]any
	for _, block := range strings.Split(rec.Body.String(), "\n\n") {
		if !strings.Contains(block, "data:") {
			continue
		}
		var evt, dataStr string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event:") {
				evt = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataStr = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		var obj map[string]any
		_ = json.Unmarshal([]byte(dataStr), &obj)
		if evt == "response.output_item.added" {
			item, _ := obj["item"].(map[string]any)
			tp, _ := item["type"].(string)
			seenAdded[tp] = int(obj["output_index"].(float64))
		}
		if evt == "response.completed" {
			completedResp, _ = obj["response"].(map[string]any)
		}
	}
	if seenAdded["function_call"] != 0 || seenAdded["message"] != 1 {
		t.Fatalf("expected function_call=0 and message=1, got %#v", seenAdded)
	}
	outList, _ := completedResp["output"].([]any)
	if len(outList) != 2 || outList[0].(map[string]any)["type"] != "function_call" || outList[1].(map[string]any)["type"] != "message" {
		t.Fatalf("unexpected final output order: %#v", outList)
	}

	// 4. Empty stream -> "output": [] (not null)
	streamAd.streamRaw = "data: [DONE]\n\n"
	reqEmpty := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/responses",
		strings.NewReader(`{"model":"llm-1","input":"hi","stream":true}`))
	recEmpty := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recEmpty, reqEmpty)
	if !strings.Contains(recEmpty.Body.String(), `"output":[]`) {
		t.Fatalf("expected empty stream output to be [], got: %s", recEmpty.Body.String())
	}
}

// P1-6: Disk write failure in handleOnboardPolicy must NOT pollute s.Config / s.Catalog / s.Scheduler.
func TestOnboardPolicyDiskFailDoesNotPolluteMemory(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "m1", Name: "M1", Modality: models.ModalityLLM, Engine: "llama_cpp",
		EstRamGB: 2, Tier: models.TierWarm, Policy: "interactive", Allocation: "on_demand",
		RequiresExternalSD: &reqSSD,
	}}}
	srv, cfgDir := newRound3Server(t, cat, adapters.NewRegistry())

	// Make tarmac.yaml and models.yaml directories so AtomicWrite rename fails reliably
	_ = os.MkdirAll(filepath.Join(cfgDir, "tarmac.yaml"), 0o755)
	_ = os.MkdirAll(filepath.Join(cfgDir, "models.yaml"), 0o755)

	origSoft := srv.Config.Memory.SoftBudgetGB
	req1 := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/onboard/policy",
		strings.NewReader(`{"soft_budget_gb":40}`))
	req1.Host = "127.0.0.1:19000"
	req1.RemoteAddr = "127.0.0.1:54321"
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != 500 {
		t.Fatalf("expected 500 on budget write failure, got %d: %s", rec1.Code, rec1.Body.String())
	}
	if srv.Config.Memory.SoftBudgetGB != origSoft || srv.Scheduler.MemoryConfig().SoftBudgetGB != origSoft {
		t.Fatalf("memory polluted after failed tarmac.yaml write: cfg=%v sched=%v orig=%v",
			srv.Config.Memory.SoftBudgetGB, srv.Scheduler.MemoryConfig().SoftBudgetGB, origSoft)
	}

	req2 := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/onboard/policy",
		strings.NewReader(`{"model_id":"m1","policy":"background"}`))
	req2.Host = "127.0.0.1:19000"
	req2.RemoteAddr = "127.0.0.1:54321"
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 500 {
		t.Fatalf("expected 500 on models.yaml write failure, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if srv.Catalog.Models[0].Policy != "interactive" {
		t.Fatalf("catalog memory polluted after failed models.yaml write: %s", srv.Catalog.Models[0].Policy)
	}
	if m, _ := srv.Scheduler.GetModel("m1"); m.Policy != "interactive" {
		t.Fatalf("scheduler catalog polluted after failed write: %s", m.Policy)
	}
}

// P1-7: handleOnboardApply auto-creates tarmac.yaml when absent.
func TestOnboardApplyAutoCreatesTarmacYAML(t *testing.T) {
	srv, cfgDir := newRound3Server(t, &models.ModelCatalog{Models: []models.ModelSpec{}}, adapters.NewRegistry())
	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/onboard/apply",
		strings.NewReader(`{"sources":["gguf"],"mode":"merge","dry_run":false}`))
	req.Host = "127.0.0.1:19000"
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "tarmac.yaml")); err != nil {
		t.Fatalf("expected tarmac.yaml to be auto-created: %v", err)
	}
}

func TestOnboardApplySplashDefaultsZeroWithoutOverwritingExisting(t *testing.T) {
	reqSSD := false
	existingSpec := models.ModelSpec{
		ID:                 "existing-splash",
		Name:               "Existing Splash",
		Modality:           models.ModalityLLM,
		Engine:             "splash",
		Path:               "/tmp/existing-splash",
		EstRamGB:           10,
		Tier:               models.TierExclusive,
		Policy:             "interactive",
		Allocation:         "on_demand",
		RequiresExternalSD: &reqSSD,
		EngineConfig: map[string]any{
			"managed":               true,
			"max_cache_disk":        "16G",
			"max_cache_disk_writes": "80G",
		},
	}
	srv, cfgDir := newRound3Server(t, &models.ModelCatalog{Models: []models.ModelSpec{existingSpec}}, adapters.NewRegistry())

	// Create a synthetic prepared Splash model inside srv.HomeDir.
	spDir := filepath.Join(srv.HomeDir, ".splash", "models", "fresh-splash")
	if err := os.MkdirAll(spDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spDir, "model.json"), []byte(`{"model_id":"demo/fresh-splash"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spDir, "weights.gguf"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	// Scan using isolated volumes=empty, live=false to obtain exact candidate ID for fresh-splash.
	disc, err := onboard.Discover([]string{"splash"}, nil, srv.HomeDir, []string{}, false, &srv.Config.Memory)
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	cands, _ := disc["candidates"].([]map[string]any)
	if len(cands) != 1 {
		t.Fatalf("expected 1 synthetic splash candidate, got %d", len(cands))
	}
	freshID := cands[0]["id"].(string)

	bodyBytes, _ := json.Marshal(map[string]any{
		"sources": []string{"splash"},
		"ids":     []string{freshID},
		"mode":    "merge",
		"dry_run": false,
	})
	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/onboard/apply", bytes.NewReader(bodyBytes))
	req.Host = "127.0.0.1:19000"
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Reload persisted models.yaml and verify both existing and new entries.
	reloaded, err := config.LoadModelCatalog(filepath.Join(cfgDir, "models.yaml"))
	if err != nil {
		t.Fatalf("LoadModelCatalog failed: %v", err)
	}
	byID := map[string]models.ModelSpec{}
	for _, m := range reloaded.Models {
		byID[m.ID] = m
	}
	gotExisting, ok := byID["existing-splash"]
	if !ok {
		t.Fatalf("existing-splash missing after onboard merge")
	}
	if gotExisting.EngineConfig["max_cache_disk"] != "16G" || gotExisting.EngineConfig["max_cache_disk_writes"] != "80G" {
		t.Fatalf("existing splash config was unexpectedly overwritten: %#v", gotExisting.EngineConfig)
	}
	gotFresh, ok := byID[freshID]
	if !ok {
		t.Fatalf("newly onboarded splash model %s missing", freshID)
	}
	if gotFresh.EngineConfig["max_cache_disk"] != "0" {
		t.Fatalf("expected newly onboarded splash model to persist max_cache_disk=\"0\", got %#v", gotFresh.EngineConfig)
	}
}

// P1-8: handleEngineUpgradeApply returns 404 for unknown engine.
func TestEngineUpgradeApplyUnknownEngine404(t *testing.T) {
	srv, _ := newRound3Server(t, &models.ModelCatalog{}, adapters.NewRegistry())
	req := httptest.NewRequest("POST", "http://127.0.0.1:19000/api/engines/upgrades/apply",
		strings.NewReader(`{"engine":"nonexistent_engine","dry_run":true}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected 404 for unknown engine, got %d: %s", rec.Code, rec.Body.String())
	}
}

// P1-10: Media upload remaining validation gaps.
func TestMediaUploadValidationGaps(t *testing.T) {
	reqSSD := false
	ocrAd := &round3MockAdapter{name: "ocr_mock"}
	reg := adapters.NewRegistry()
	_ = reg.Register(ocrAd)
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "ocr-1", Name: "OCR", Modality: models.ModalityOCR, Engine: "ocr_mock",
		EstRamGB: 1, Tier: models.TierWarm, Policy: "interactive", Allocation: "on_demand",
		RequiresExternalSD: &reqSSD,
	}}}
	srv, _ := newRound3Server(t, cat, reg)

	makeMP := func(fields map[string]string, fileField, fileName string, fileData []byte) (*http.Request, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range fields {
			_ = w.WriteField(k, v)
		}
		if fileField != "" {
			fw, _ := w.CreateFormFile(fileField, fileName)
			_, _ = io.Copy(fw, bytes.NewReader(fileData))
		}
		_ = w.Close()
		r := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/ocr", &buf)
		r.Header.Set("Content-Type", w.FormDataContentType())
		return r, nil
	}

	// 1. Multipart rejecting image_base64 text field
	r1, _ := makeMP(map[string]string{"model": "ocr-1", "image_base64": "aGVsbG8="}, "", "", nil)
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, r1)
	if rec1.Code != 400 {
		t.Fatalf("expected 400 for image_base64 in multipart, got %d", rec1.Code)
	}

	// 2. Multipart rejecting non-"file" upload field
	r2, _ := makeMP(map[string]string{"model": "ocr-1"}, "image", "doc.png", []byte("png"))
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, r2)
	if rec2.Code != 422 {
		t.Fatalf("expected 422 for non-file upload field, got %d", rec2.Code)
	}

	// 3. JSON with both image_base64 and whitespace path -> 400
	r3 := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/ocr",
		strings.NewReader(`{"model":"ocr-1","image_base64":"aGVsbG8=","path":"   "}`))
	r3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, r3)
	if rec3.Code != 400 {
		t.Fatalf("expected 400 when both image_base64 and blank path supplied, got %d", rec3.Code)
	}

	// 4. Multipart OCR records filename
	r4, _ := makeMP(map[string]string{"model": "ocr-1"}, "file", "invoice.png", []byte("pngdata"))
	rec4 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec4, r4)
	if rec4.Code != 200 {
		t.Fatalf("expected 200 for valid multipart OCR, got %d: %s", rec4.Code, rec4.Body.String())
	}
	if ocrAd.lastReq.Payload["filename"] != "invoice.png" {
		t.Fatalf("expected filename=invoice.png, got %#v", ocrAd.lastReq.Payload["filename"])
	}

	// 5. handleOCR rejects non-string or blank prompt -> 400
	for _, body := range []string{
		`{"model":"ocr-1","image_base64":"aGVsbG8=","prompt":"   "}`,
		`{"model":"ocr-1","image_base64":"aGVsbG8=","prompt":123}`,
	} {
		r5 := httptest.NewRequest("POST", "http://127.0.0.1:19000/v1/ocr", strings.NewReader(body))
		r5.Header.Set("Content-Type", "application/json")
		rec5 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec5, r5)
		if rec5.Code != 400 {
			t.Fatalf("expected 400 for invalid prompt %s, got %d", body, rec5.Code)
		}
	}
}

// P2-2: resolveOutputPath allows "video..v2.mp4" while blocking "..", reveal/scan reject bad JSON with 422.
func TestOutputPathDoubleDotFilenameAndInvalidJSON422(t *testing.T) {
	srv, _ := newRound3Server(t, &models.ModelCatalog{}, adapters.NewRegistry())
	goodFile := filepath.Join(srv.Config.Storage.OutputsRoot, "video..v2.mp4")
	_ = os.WriteFile(goodFile, []byte("mp4"), 0o644)

	resolved, _, code, msg := srv.resolveOutputPath(goodFile)
	if code != 0 || resolved == "" {
		t.Fatalf("expected video..v2.mp4 allowed, got code=%d msg=%s", code, msg)
	}
	_, _, badCode, _ := srv.resolveOutputPath(srv.Config.Storage.OutputsRoot + "/../x")
	if badCode != 403 {
		t.Fatalf("expected 403 for .. segment, got %d", badCode)
	}

	for _, ep := range []string{"/api/outputs/reveal", "/api/onboard/scan"} {
		r := httptest.NewRequest("POST", "http://127.0.0.1:19000"+ep, strings.NewReader("{bad-json"))
		r.Host = "127.0.0.1:19000"
		r.RemoteAddr = "127.0.0.1:54321"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		if rec.Code != 422 {
			t.Fatalf("expected 422 for malformed JSON on %s, got %d", ep, rec.Code)
		}
	}
	_ = scheduler.AllowedLocalOrLANHost("127.0.0.1")
}
