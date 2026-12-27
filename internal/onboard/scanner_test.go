package onboard_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/onboard"
)

func TestSixSourceDiscovery(t *testing.T) {
	home := t.TempDir()
	// 1. GGUF single + sharded
	ggufDir := filepath.Join(home, "Models", "demo-gguf")
	_ = os.MkdirAll(ggufDir, 0o755)
	_ = os.WriteFile(filepath.Join(ggufDir, "demo-Q4_K_M.gguf"), make([]byte, 1024), 0o644)

	// 2. HuggingFace safetensors
	hfDir := filepath.Join(home, ".cache", "huggingface", "hub", "models--org--demo-mlx", "snapshots", "rev1")
	_ = os.MkdirAll(hfDir, 0o755)
	_ = os.WriteFile(filepath.Join(hfDir, "config.json"), []byte(`{"model_type":"qwen2"}`), 0o644)
	_ = os.WriteFile(filepath.Join(hfDir, "model.safetensors"), make([]byte, 2048), 0o644)

	// 3. Splash prepared
	spDir := filepath.Join(home, ".splash", "models", "demo-splash")
	_ = os.MkdirAll(spDir, 0o755)
	_ = os.WriteFile(filepath.Join(spDir, "model.json"), []byte(`{"model_id":"org/demo-splash"}`), 0o644)
	_ = os.WriteFile(filepath.Join(spDir, "weights.gguf"), make([]byte, 4096), 0o644)

	// 4. Strata
	stDir := filepath.Join(home, ".cache", "strata", "demo")
	_ = os.MkdirAll(stDir, 0o755)
	_ = os.WriteFile(filepath.Join(stDir, "demo-sq20.strata"), make([]byte, 4096), 0o644)

	mem := config.RecommendedMemory(64)
	res, err := onboard.Discover(nil, nil, home, []string{}, false, &mem)
	if err != nil {
		t.Fatal(err)
	}
	cands, _ := res["candidates"].([]map[string]any)
	foundSources := map[string]bool{}
	for _, c := range cands {
		foundSources[c["source"].(string)] = true
	}
	for _, want := range []string{"gguf", "huggingface", "splash", "strata"} {
		if !foundSources[want] {
			t.Fatalf("expected source %q in discovered candidates, got %v", want, foundSources)
		}
	}
}
