package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gkgy/tarmac/internal/clients"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/parameters"
)

func TestLoadRepoConfigsAndRealHomeConfigReadOnly(t *testing.T) {
	// 1. Validate repo config templates
	cfg, err := config.LoadTarmacConfig(filepath.Join("..", "..", "config", "tarmac.yaml"))
	if err != nil {
		t.Fatalf("LoadTarmacConfig repo: %v", err)
	}
	if cfg.Server.Port != 19000 || cfg.Memory.HardBudgetGB <= 0 {
		t.Fatalf("unexpected repo config: %+v", cfg)
	}
	cat, err := config.LoadModelCatalog(filepath.Join("..", "..", "config", "models.yaml"))
	if err != nil {
		t.Fatalf("LoadModelCatalog repo: %v", err)
	}
	if len(cat.Models) < 13 {
		t.Fatalf("expected >=13 models in repo catalog, got %d", len(cat.Models))
	}

	// 2. Read-only copy of real user ~/.tarmac configs (never touches original!)
	home, err := os.UserHomeDir()
	if err == nil {
		realCfg := filepath.Join(home, ".tarmac", "tarmac.yaml")
		realCat := filepath.Join(home, ".tarmac", "models.yaml")
		if b1, e1 := os.ReadFile(realCfg); e1 == nil {
			tmp := t.TempDir()
			cpCfg := filepath.Join(tmp, "tarmac.yaml")
			_ = os.WriteFile(cpCfg, b1, 0o600)
			loadedCfg, err := config.LoadTarmacConfig(cpCfg)
			if err != nil {
				t.Fatalf("failed to parse read-only copy of ~/.tarmac/tarmac.yaml: %v", err)
			}
			if loadedCfg.Server.Port <= 0 {
				t.Fatalf("invalid parsed port: %d", loadedCfg.Server.Port)
			}
		}
		if b2, e2 := os.ReadFile(realCat); e2 == nil {
			tmp := t.TempDir()
			cpCat := filepath.Join(tmp, "models.yaml")
			_ = os.WriteFile(cpCat, b2, 0o600)
			loadedCat, err := config.LoadModelCatalog(cpCat)
			if err != nil {
				t.Fatalf("failed to parse read-only copy of ~/.tarmac/models.yaml: %v", err)
			}
			if len(loadedCat.Models) == 0 {
				t.Fatalf("expected non-empty models from ~/.tarmac/models.yaml copy")
			}
			for _, m := range parameters.ChatModels(loadedCat) {
				caps := parameters.ClientModelCapabilities(m)
				if caps.ContextWindow <= 0 || caps.MaxTokens <= 0 {
					t.Fatalf("invalid capabilities for %s: %+v", m.ID, caps)
				}
			}
			snap, err := clients.CaptureReleaseSnapshot(cpCat, filepath.Join(tmp, "none.json"), filepath.Join(tmp, "none.app"), tmp)
			if err != nil {
				t.Fatalf("CaptureReleaseSnapshot: %v", err)
			}
			comp := clients.CompareReleaseSnapshots(snap, snap, false)
			if !comp.Passed {
				t.Fatalf("self snapshot comparison failed: %+v", comp)
			}
		}
	}
}

func TestRecommendedMemoryQuickReferenceTable(t *testing.T) {
	cases := []struct {
		totalGB   float64
		softGB    float64
		hardGB    float64
		microGB   float64
		reserveGB float64
	}{
		{totalGB: 16, softGB: 9.92, hardGB: 12.32, microGB: 3.00, reserveGB: 3.68},
		{totalGB: 24, softGB: 14.88, hardGB: 18.48, microGB: 3.00, reserveGB: 5.52},
		{totalGB: 32, softGB: 19.84, hardGB: 24.64, microGB: 3.00, reserveGB: 7.36},
		{totalGB: 64, softGB: 39.68, hardGB: 49.28, microGB: 4.00, reserveGB: 14.72},
	}
	for _, tc := range cases {
		got := config.RecommendedMemory(tc.totalGB)
		if err := got.Validate(); err != nil {
			t.Fatalf("RecommendedMemory(%g) failed Validate: %v", tc.totalGB, err)
		}
		if got.SoftBudgetGB != tc.softGB || got.HardBudgetGB != tc.hardGB ||
			got.MicroBudgetGB != tc.microGB || got.SystemReserveGB != tc.reserveGB {
			t.Errorf("RecommendedMemory(%g) = (soft=%.2f hard=%.2f micro=%.2f reserve=%.2f), want (%.2f %.2f %.2f %.2f)",
				tc.totalGB, got.SoftBudgetGB, got.HardBudgetGB, got.MicroBudgetGB, got.SystemReserveGB,
				tc.softGB, tc.hardGB, tc.microGB, tc.reserveGB)
		}
	}
}
