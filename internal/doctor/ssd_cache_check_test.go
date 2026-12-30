package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

func makeDoctorTestConfig(t *testing.T, home string, userStorage bool) *config.TarmacConfig {
	t.Helper()
	ext := filepath.Join(home, "storage")
	cfg := config.FreshConfig(filepath.Join(home, ".tarmac"))
	cfg.Storage.UserStorage = userStorage
	cfg.Storage.ExternalRoot = ext
	cfg.Storage.ModelsRoot = filepath.Join(ext, "Models")
	cfg.Storage.CachesRoot = filepath.Join(ext, "Caches")
	cfg.Storage.OutputsRoot = filepath.Join(ext, "outputs")
	cfg.Storage.MinFreeGB = 0
	_ = os.MkdirAll(cfg.Storage.OutputsRoot, 0o755)
	return cfg
}

func findSSDCheck(checks []SSDCacheCheck, engine, modelID string) *SSDCacheCheck {
	for i := range checks {
		if checks[i].Engine == engine && checks[i].ModelID == modelID {
			return &checks[i]
		}
	}
	return nil
}

func TestDoctorSSDCacheWearChecksAllEngines(t *testing.T) {
	t.Run("splash_safe_and_warn_cases", func(t *testing.T) {
		home := t.TempDir()
		cfg := makeDoctorTestConfig(t, home, true) // internal storage

		cat := &models.ModelCatalog{Models: []models.ModelSpec{
			{
				ID: "splash-managed-default", Name: "Splash Managed Default", Modality: models.ModalityLLM,
				Engine: "splash", Path: home, EstRamGB: 10, Tier: models.TierExclusive,
				EngineConfig: map[string]any{"managed": true},
			},
			{
				ID: "splash-managed-autocap", Name: "Splash Managed AutoCap", Modality: models.ModalityLLM,
				Engine: "splash", Path: home, EstRamGB: 10, Tier: models.TierExclusive,
				EngineConfig: map[string]any{"managed": true, "max_cache_disk": "16G"},
			},
			{
				ID: "splash-managed-unlimited-internal", Name: "Splash Unlimited Internal", Modality: models.ModalityLLM,
				Engine: "splash", Path: home, EstRamGB: 10, Tier: models.TierExclusive,
				EngineConfig: map[string]any{"managed": true, "max_cache_disk": "16G", "max_cache_disk_writes": "0"},
			},
			{
				ID: "splash-attached-zero", Name: "Splash Attached Zero", Modality: models.ModalityLLM,
				Engine: "splash", Path: home, EstRamGB: 10, Tier: models.TierExclusive,
				EngineConfig: map[string]any{"managed": false, "max_cache_disk": "0"},
			},
			{
				ID: "splash-attached-unset", Name: "Splash Attached Unset", Modality: models.ModalityLLM,
				Engine: "splash", Path: home, EstRamGB: 10, Tier: models.TierExclusive,
				EngineConfig: map[string]any{"managed": false, "base_url": "http://127.0.0.1:8000"},
			},
		}}

		rep := RunDoctorWithHome(cfg, cat, false, home)

		for _, tc := range []struct {
			id     string
			status string
		}{
			{"splash-managed-default", "ok"},
			{"splash-managed-autocap", "ok"},
			{"splash-managed-unlimited-internal", "warn"},
			{"splash-attached-zero", "ok"},
			{"splash-attached-unset", "warn"},
		} {
			got := findSSDCheck(rep.SSDCacheChecks, "splash", tc.id)
			if got == nil {
				t.Fatalf("missing SSDCacheCheck for %s", tc.id)
			}
			if got.Status != tc.status {
				t.Errorf("%s: got status %q, want %q (msg=%q)", tc.id, got.Status, tc.status, got.Message)
			}
			if tc.status == "warn" && strings.TrimSpace(got.Recommendation) == "" {
				t.Errorf("%s: warn check must include a non-empty recommendation", tc.id)
			}
		}
	})

	t.Run("omlx_internal_warn_vs_external_and_settings_ok", func(t *testing.T) {
		home := t.TempDir()

		// 1. Internal user storage -> managed & attached oMLX without cap/disable/external dir warn.
		cfgInternal := makeDoctorTestConfig(t, home, true)
		cat := &models.ModelCatalog{Models: []models.ModelSpec{
			{
				ID: "omlx-managed", Name: "oMLX Managed", Modality: models.ModalityLLM,
				Engine: "omlx", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{},
			},
			{
				ID: "omlx-attached-default", Name: "oMLX Attached", Modality: models.ModalityLLM,
				Engine: "omlx", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{"base_url": "http://127.0.0.1:18765"},
			},
			{
				ID: "omlx-external-flag", Name: "oMLX External Flag", Modality: models.ModalityLLM,
				Engine: "omlx", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{
					"base_url":   "http://127.0.0.1:18765",
					"extra_args": []any{"--paged-ssd-cache-dir", "/Volumes/ExternalSSD/omlx-cache"},
				},
			},
		}}
		rep := RunDoctorWithHome(cfgInternal, cat, false, home)
		if c := findSSDCheck(rep.SSDCacheChecks, "omlx", "omlx-managed"); c == nil || c.Status != "warn" {
			t.Fatalf("expected internal managed oMLX to warn, got %+v", c)
		}
		if c := findSSDCheck(rep.SSDCacheChecks, "omlx", "omlx-attached-default"); c == nil || c.Status != "warn" {
			t.Fatalf("expected attached default oMLX to warn, got %+v", c)
		}
		if c := findSSDCheck(rep.SSDCacheChecks, "omlx", "omlx-external-flag"); c == nil || c.Status != "ok" {
			t.Fatalf("expected externalized oMLX to be ok, got %+v", c)
		}

		// 2. External storage -> managed oMLX passes because --base-path is on external SSD.
		cfgExternal := makeDoctorTestConfig(t, home, false)
		repExt := RunDoctorWithHome(cfgExternal, cat, false, home)
		if c := findSSDCheck(repExt.SSDCacheChecks, "omlx", "omlx-managed"); c == nil || c.Status != "ok" {
			t.Fatalf("expected external managed oMLX to be ok, got %+v", c)
		}

		// 3. oMLX settings.json disabling SSD cache makes attached oMLX pass.
		omlxDir := filepath.Join(home, ".omlx")
		_ = os.MkdirAll(omlxDir, 0o755)
		_ = os.WriteFile(filepath.Join(omlxDir, "settings.json"), []byte(`{"enable_ssd_cache": false}`), 0o644)
		repDisabled := RunDoctorWithHome(cfgInternal, cat, false, home)
		if c := findSSDCheck(repDisabled.SSDCacheChecks, "omlx", "omlx-attached-default"); c == nil || c.Status != "ok" {
			t.Fatalf("expected attached oMLX with disabled settings.json to be ok, got %+v", c)
		}
	})

	t.Run("sushi_and_mtplx_model_and_local_install_detection", func(t *testing.T) {
		home := t.TempDir()
		cfg := makeDoctorTestConfig(t, home, true)

		cat := &models.ModelCatalog{Models: []models.ModelSpec{
			{
				ID: "sushi-default-risk", Name: "Sushi Risk", Modality: models.ModalityLLM,
				Engine: "sushi", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{},
			},
			{
				ID: "sushi-disabled", Name: "Sushi Safe", Modality: models.ModalityLLM,
				Engine: "sushi", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{"extra_args": []any{"--no-disk-cache"}},
			},
			{
				ID: "mtplx-via-bin-risk", Name: "MTPLX Risk", Modality: models.ModalityLLM,
				Engine: "llama_cpp", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{"executable": "/usr/local/bin/mtplx-server"},
			},
			{
				ID: "mtplx-capped", Name: "MTPLX Capped", Modality: models.ModalityLLM,
				Engine: "mtplx", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{"max_cache_disk_writes": "30G"},
			},
		}}

		rep := RunDoctorWithHome(cfg, cat, false, home)
		if c := findSSDCheck(rep.SSDCacheChecks, "sushi", "sushi-default-risk"); c == nil || c.Status != "warn" {
			t.Fatalf("expected sushi-default-risk to warn, got %+v", c)
		}
		if c := findSSDCheck(rep.SSDCacheChecks, "sushi", "sushi-disabled"); c == nil || c.Status != "ok" {
			t.Fatalf("expected sushi-disabled to be ok, got %+v", c)
		}
		if c := findSSDCheck(rep.SSDCacheChecks, "mtplx", "mtplx-via-bin-risk"); c == nil || c.Status != "warn" {
			t.Fatalf("expected mtplx-via-bin-risk to warn, got %+v", c)
		}
		if c := findSSDCheck(rep.SSDCacheChecks, "mtplx", "mtplx-capped"); c == nil || c.Status != "ok" {
			t.Fatalf("expected mtplx-capped to be ok, got %+v", c)
		}

		// Local user-home install detection when catalog has no sushi/mtplx entries.
		home2 := t.TempDir()
		_ = os.MkdirAll(filepath.Join(home2, ".sushi"), 0o755)
		_ = os.MkdirAll(filepath.Join(home2, ".local", "bin"), 0o755)
		_ = os.WriteFile(filepath.Join(home2, ".local", "bin", "mtplx"), []byte("#!/bin/sh\n"), 0o755)
		cfg2 := makeDoctorTestConfig(t, home2, true)
		rep2 := RunDoctorWithHome(cfg2, &models.ModelCatalog{Models: []models.ModelSpec{}}, false, home2)
		if c := findSSDCheck(rep2.SSDCacheChecks, "sushi", ""); c == nil || c.Status != "warn" {
			t.Fatalf("expected local ~/.sushi install warning, got %+v", rep2.SSDCacheChecks)
		}
		if c := findSSDCheck(rep2.SSDCacheChecks, "mtplx", ""); c == nil || c.Status != "warn" {
			t.Fatalf("expected local ~/.local/bin/mtplx install warning, got %+v", rep2.SSDCacheChecks)
		}
	})

	t.Run("warnings_never_flip_engine_health_to_fatal_fail", func(t *testing.T) {
		home := t.TempDir()
		// Create a healthy fake omlx binary so EngineHealth.Healthy is true.
		omlxBin := filepath.Join(home, ".omlx", "bin", "omlx")
		_ = os.MkdirAll(filepath.Dir(omlxBin), 0o755)
		_ = os.WriteFile(omlxBin, []byte("#!/bin/sh\necho 'omlx 0.9.0'\n"), 0o755)

		cfg := makeDoctorTestConfig(t, home, true)
		cat := &models.ModelCatalog{Models: []models.ModelSpec{
			{
				ID: "omlx-live", Name: "oMLX Live", Modality: models.ModalityLLM,
				Engine: "omlx", Path: home, EstRamGB: 10, Tier: models.TierWarm,
				EngineConfig: map[string]any{"base_url": "http://127.0.0.1:18765"},
			},
		}}
		rep := RunDoctorWithHome(cfg, cat, false, home)
		var omlxEng *EngineHealth
		for i := range rep.Engines {
			if rep.Engines[i].Engine == "omlx" {
				omlxEng = &rep.Engines[i]
				break
			}
		}
		if omlxEng == nil || !omlxEng.Healthy {
			t.Fatalf("SSD cache warn must never mark valid omlx installation unhealthy: %+v", omlxEng)
		}
		if c := findSSDCheck(rep.SSDCacheChecks, "omlx", "omlx-live"); c == nil || c.Status != "warn" {
			t.Fatalf("expected warn check alongside healthy engine, got %+v", c)
		}
	})
}
