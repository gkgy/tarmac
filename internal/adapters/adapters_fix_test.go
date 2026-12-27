package adapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/google/uuid"
)

func TestSplashSecurityGuardsP0_5(t *testing.T) {
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	out := filepath.Join(ext, "outputs")
	outside := filepath.Join(tmp, "outside")
	_ = os.MkdirAll(out, 0o755)
	_ = os.MkdirAll(outside, 0o755)

	// Symlink parent inside ext pointing outside ext!
	escapeParent := filepath.Join(ext, "link-out")
	if err := os.Symlink(outside, escapeParent); err != nil {
		t.Fatal(err)
	}

	mkModel := func(id string, ec map[string]any) models.ModelSpec {
		return models.ModelSpec{ID: id, Engine: "splash", EngineConfig: ec}
	}

	// Zero-value sizes must be rejected (0G, 0.0M)
	for _, badSize := range []string{"0G", "0.0M", "0.0001K", "0.5"} {
		_, _, err := BuildSplashOptionArgs(mkModel("m1", map[string]any{"max_cache_disk": badSize}), ext, out)
		if err == nil {
			t.Errorf("expected max_cache_disk=%q to fail", badSize)
		}
	}
	// cache_history_spacing validation
	for _, badSp := range []any{"2K", "999M", "bad", true, 100} {
		_, _, err := BuildSplashOptionArgs(mkModel("m1", map[string]any{
			"max_cache_disk":        "8G",
			"cache_history_spacing": badSp,
		}), ext, out)
		if err == nil {
			t.Errorf("expected cache_history_spacing=%v to fail", badSp)
		}
	}
	if args, _, err := BuildSplashOptionArgs(mkModel("m1", map[string]any{
		"max_cache_disk":        "8G",
		"cache_history_spacing": "8K",
	}), ext, out); err != nil || !strings.Contains(strings.Join(args, " "), "--cache-history-spacing 8K") {
		t.Fatalf("expected valid cache_history_spacing 8K, got err=%v args=%v", err, args)
	}

	// Symlink parent escaping external_root even for non-existent child subdir
	_, _, err := BuildSplashOptionArgs(mkModel("m1", map[string]any{
		"max_cache_disk":   "8G",
		"persistent_cache": true,
		"cache_dir":        filepath.Join(escapeParent, "nonexistent-child"),
	}), ext, out)
	if err == nil {
		t.Fatalf("expected symlinked parent escaping external_root to be rejected")
	}

	// Default cache_dir with traversing model ID
	_, _, err = BuildSplashOptionArgs(mkModel("../escape", map[string]any{
		"max_cache_disk":   "8G",
		"persistent_cache": true,
	}), ext, out)
	if err == nil {
		t.Fatalf("expected default cache_dir with '..' in model.ID to be rejected")
	}

	// ASCII control characters in cache_dir and extra_args
	_, _, err = BuildSplashOptionArgs(mkModel("m1", map[string]any{
		"max_cache_disk":   "8G",
		"persistent_cache": true,
		"cache_dir":        filepath.Join(ext, "ok\ndir"),
	}), ext, out)
	if err == nil {
		t.Fatalf("expected control char in cache_dir to be rejected")
	}
	_, _, err = BuildSplashOptionArgs(mkModel("m1", map[string]any{
		"extra_args": []any{"--foo", "bar\x1f"},
	}), ext, out)
	if err == nil {
		t.Fatalf("expected control char in extra_args to be rejected")
	}
}

func TestComfyUISecurityAndInterruptP0_6(t *testing.T) {
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	outRoot := filepath.Join(ext, "outputs")
	comfyOut := filepath.Join(outRoot, "comfyui")
	siblingOut := filepath.Join(outRoot, "comfyui-evil")
	_ = os.MkdirAll(comfyOut, 0o755)
	_ = os.MkdirAll(siblingOut, 0o755)
	_ = os.WriteFile(filepath.Join(siblingOut, "leak.png"), []byte("png"), 0o644)

	cfg := config.StorageConfig{
		UserStorage: true, ExternalRoot: ext, ModelsRoot: filepath.Join(ext, "Models"),
		CachesRoot: filepath.Join(ext, "Caches"), OutputsRoot: outRoot, MinFreeGB: 0,
	}
	ca := NewComfyUIAdapter(cfg)

	// Invalid whitelist_custom_nodes must be rejected
	instDir := filepath.Join(tmp, "ComfyUI")
	_ = os.MkdirAll(instDir, 0o755)
	_ = os.WriteFile(filepath.Join(instDir, "extra_model_paths.yaml"), []byte("x: 1\n"), 0o644)
	for _, badNode := range []string{"..", ".", "a/b", "-flag"} {
		m := models.ModelSpec{
			ID: "comfy-bad", Engine: "comfyui", Path: instDir,
			EngineConfig: map[string]any{
				"installation":           instDir,
				"whitelist_custom_nodes": []any{badNode},
			},
		}
		if err := ca.Start(context.Background(), m); err == nil {
			t.Errorf("expected whitelist_custom_nodes=%q to fail", badNode)
		}
	}

	// Mock ComfyUI server: verify sibling prefix escape is rejected and cancel calls /interrupt
	var interrupted atomic.Bool
	var mode atomic.Int32 // 0 = sibling escape, 1 = hang for interrupt
	pid := uuid.New().String()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/prompt":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(map[string]any{"prompt_id": pid})
		case r.URL.Path == "/history/"+pid:
			if mode.Load() == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				pid: map[string]any{
					"status": map[string]any{"status_str": "success", "completed": true},
					"outputs": map[string]any{
						"1": map[string]any{
							"images": []any{map[string]any{
								"type":      "output",
								"subfolder": "../comfyui-evil",
								"filename":  "leak.png",
							}},
						},
					},
				},
			})
		case r.URL.Path == "/interrupt":
			interrupted.Store(true)
			w.WriteHeader(200)
		case r.URL.Path == "/queue":
			w.WriteHeader(200)
		}
	}))
	defer ts.Close()

	// Fake alive managed proc
	mp := &ManagedProc{Done: make(chan struct{})}
	ca.setServer("comfy1", &ChatServer{URL: ts.URL, Alias: "comfy1", Proc: mp})

	model := models.ModelSpec{ID: "comfy1", Engine: "comfyui", EngineConfig: map[string]any{"generation_timeout": 5}}
	wf := map[string]any{"1": map[string]any{"inputs": map[string]any{"seed": 1}}}
	_, err := ca.Invoke(context.Background(), model, models.InvokeRequest{
		ModelID: "comfy1",
		Payload: map[string]any{"workflow": wf, "overrides": map[string]any{"1": map[string]any{"seed": 42}}},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("expected sibling-prefix escape to fail with unsafe error, got %v", err)
	}

	// Cancel context during polling -> must send /interrupt
	mode.Store(1)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = ca.Invoke(ctx, model, models.InvokeRequest{
		ModelID: "comfy1",
		Payload: map[string]any{"workflow": wf},
	}, nil)
	if err == nil {
		t.Fatalf("expected canceled ComfyUI invoke to fail")
	}
	if !interrupted.Load() {
		t.Fatalf("expected /interrupt to be called on ComfyUI ctx cancel")
	}
}

func TestRunCommandStopsProcessGroupNoOrphansP0_7(t *testing.T) {
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	_ = os.MkdirAll(filepath.Join(ext, "outputs"), 0o755)
	cfg := config.StorageConfig{
		UserStorage: true, ExternalRoot: ext, ModelsRoot: filepath.Join(ext, "Models"),
		CachesRoot: filepath.Join(ext, "Caches"), OutputsRoot: filepath.Join(ext, "outputs"), MinFreeGB: 0,
	}
	base := NewCommandBase(cfg, "test_cmd", models.ModalityLLM)
	pidFile := filepath.Join(tmp, "child.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()

	// Spawn a shell that backgrounds a sleep grandchild and writes its PID.
	script := "sleep 60 & echo $! > \"" + pidFile + "\"; wait"
	_, _ = base.RunCommand(ctx, models.ModelSpec{ID: "cmd1"}, []string{"/bin/sh", "-c", script}, nil, nil)

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child pid file not written: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid: %q", string(raw))
	}
	time.Sleep(150 * time.Millisecond)
	if err := syscall.Kill(childPID, 0); err == nil {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("grandchild PID %d survived RunCommand cancellation (orphan leak!)", childPID)
	}
}

func TestSSEDoneRegexDoesNotTruncateSingleCRLF_P1_1(t *testing.T) {
	if sseDoneRe.MatchString("\ndata: [DONE]\r\n") {
		t.Fatalf("sseDoneRe must NOT match single CRLF frame ending")
	}
	if !sseDoneRe.MatchString("\ndata: [DONE]\r\n\r\n") {
		t.Fatalf("sseDoneRe must match CRLF+CRLF frame ending")
	}
	if !sseDoneRe.MatchString("\ndata: [DONE]\n\n") {
		t.Fatalf("sseDoneRe must match LF+LF frame ending")
	}
}
