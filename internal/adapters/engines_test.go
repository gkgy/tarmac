package adapters_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/models"
)

func TestLlamaServerBinValidation(t *testing.T) {
	tmp := t.TempDir()
	goodBin := filepath.Join(tmp, "llama-server")
	if err := os.WriteFile(goodBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := adapters.ValidateServerBin(goodBin, "m1"); err != nil {
		t.Fatalf("valid server_bin rejected: %v", err)
	}
	for _, bad := range []string{
		"../llama-server",
		goodBin + ";rm -rf /",
		"-flag",
		filepath.Join(tmp, "missing"),
	} {
		if _, err := adapters.ValidateServerBin(bad, "m1"); err == nil {
			t.Fatalf("expected invalid server_bin %q to be rejected", bad)
		}
	}
}

func TestSplashOptionArgsValidation(t *testing.T) {
	tmp := t.TempDir()
	outDir := filepath.Join(tmp, "outputs")
	base := models.ModelSpec{
		ID: "sp1", Name: "Splash", Modality: models.ModalityLLM, Engine: "splash", Path: tmp, EstRamGB: 10, Tier: models.TierWarm,
	}

	// Valid Splash 1.8.0 prefix cache + kv_format + ple_file_cache
	base.EngineConfig = map[string]any{
		"max_cache_disk":        "16G",
		"persistent_cache":      true,
		"cache_history_spacing": "8K",
		"kv_format":             "nvfp4",
		"ple_file_cache":        true,
		"extra_args":            []any{"--strict-thinking"},
	}
	args, cacheDir, err := adapters.BuildSplashOptionArgs(base, tmp, outDir)
	if err != nil {
		t.Fatalf("valid splash options rejected: %v", err)
	}
	if cacheDir == "" || len(args) == 0 {
		t.Fatalf("expected cacheDir and args, got %q %v", cacheDir, args)
	}

	// Reject persistent_cache with max_cache_disk=0
	base.EngineConfig = map[string]any{"max_cache_disk": "0", "persistent_cache": true}
	if _, _, err := adapters.BuildSplashOptionArgs(base, tmp, outDir); err == nil {
		t.Fatal("expected persistent_cache with max_cache_disk=0 to fail")
	}

	// Reject prefix abbreviation bypass of --port
	base.EngineConfig = map[string]any{"extra_args": []any{"--po", "9999"}}
	if _, _, err := adapters.BuildSplashOptionArgs(base, tmp, outDir); err == nil {
		t.Fatal("expected prefix abbreviation --po to be rejected")
	}

	// Reject boolean flag with inline value
	base.EngineConfig = map[string]any{"extra_args": []any{"--strict-thinking=true"}}
	if _, _, err := adapters.BuildSplashOptionArgs(base, tmp, outDir); err == nil {
		t.Fatal("expected boolean flag with inline value to be rejected")
	}
}
