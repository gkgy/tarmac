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
	splashChecked := false
	for _, c := range cands {
		src := c["source"].(string)
		foundSources[src] = true
		if src == "splash" {
			ec, _ := c["engine_config"].(map[string]any)
			if ec["max_cache_disk"] != "0" {
				t.Fatalf("expected onboarded splash candidate to set max_cache_disk=\"0\", got %#v", ec)
			}
			splashChecked = true
		}
	}
	for _, want := range []string{"gguf", "huggingface", "splash", "strata"} {
		if !foundSources[want] {
			t.Fatalf("expected source %q in discovered candidates, got %v", want, foundSources)
		}
	}
	if !splashChecked {
		t.Fatalf("expected splash candidate engine_config check to run")
	}
}

func TestDiscoverPokkaTtsDirectory(t *testing.T) {
	home := t.TempDir()

	// Full Pokka bundle directory (no "tts" in dir name, config.json has model_type="pokka")
	pokkaDir := filepath.Join(home, "Models", "Audio", "Pokka-TTS", "pokka-q8")
	if err := os.MkdirAll(filepath.Join(pokkaDir, "voices"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pokkaDir, "config.json"), []byte(`{"model_type":"pokka","quantization_mode":"q8"}`), 0o644)
	_ = os.WriteFile(filepath.Join(pokkaDir, "tokenizer-v5.json"), []byte(`{"version":5}`), 0o644)
	_ = os.WriteFile(filepath.Join(pokkaDir, "voices", "voices.json"), []byte(`{"zh":{}}`), 0o644)
	_ = os.WriteFile(filepath.Join(pokkaDir, "model.safetensors"), make([]byte, 4096), 0o644)

	// Minimal Pokka bundle directory with only tokenizer-v5.json and voices/voices.json
	minDir := filepath.Join(home, "Models", "Audio", "pokka-slim")
	if err := os.MkdirAll(filepath.Join(minDir, "voices"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(minDir, "tokenizer-v5.json"), []byte(`{"version":5}`), 0o644)
	_ = os.WriteFile(filepath.Join(minDir, "voices", "voices.json"), []byte(`{"en":{}}`), 0o644)

	mem := config.RecommendedMemory(64)
	res, err := onboard.Discover(nil, nil, home, []string{}, false, &mem)
	if err != nil {
		t.Fatal(err)
	}
	cands, _ := res["candidates"].([]map[string]any)
	found := map[string]map[string]any{}
	for _, c := range cands {
		p, _ := c["path"].(string)
		found[p] = c
	}

	for _, dir := range []string{pokkaDir, minDir} {
		cand, ok := found[dir]
		if !ok {
			t.Fatalf("expected Pokka directory %q to be discovered, candidates=%#v", dir, cands)
		}
		if cand["modality"] != "tts" || cand["engine"] != "pokka_tts" {
			t.Fatalf("dir %q: expected modality=tts engine=pokka_tts, got modality=%v engine=%v", dir, cand["modality"], cand["engine"])
		}
	}
	if found[pokkaDir]["quantization"] != "Q8" {
		t.Fatalf("expected pokka-q8 quantization=Q8, got %#v", found[pokkaDir]["quantization"])
	}
}
