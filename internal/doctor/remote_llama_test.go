package doctor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/clients"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

func TestRemoteLlamaDoctorAndClientSyncConsistency(t *testing.T) {
	home := t.TempDir()
	extRoot := filepath.Join(home, "storage")

	cfg := &config.TarmacConfig{
		BrandingStyle: "classic",
		Verbosity:     "full",
		Server:        config.ServerConfig{Host: "127.0.0.1", Port: 19000},
		Memory: config.MemoryConfig{
			TotalSystemGB: 64, SoftBudgetGB: 40, HardBudgetGB: 50, MicroBudgetGB: 6,
			SystemReserveGB: 14, ReaperIntervalSec: 15, DrainTimeoutSec: 30, SwapHardLimitGB: 32,
		},
		Storage: config.StorageConfig{
			UserStorage:  true,
			ExternalRoot: extRoot,
			ModelsRoot:   filepath.Join(extRoot, "Models"),
			CachesRoot:   filepath.Join(extRoot, "Caches"),
			OutputsRoot:  filepath.Join(extRoot, "outputs"),
			MinFreeGB:    0,
		},
	}

	validRemote := models.ModelSpec{
		ID:         "remote-lan-qwen",
		Name:       "Remote LAN Qwen · 32K",
		Modality:   models.ModalityLLM,
		Engine:     "llama_cpp",
		Path:       "/nonexistent/remote/gguf",
		EstRamGB:   0,
		Tier:       models.TierCooperative,
		IdleTTLSec: 900,
		EngineConfig: map[string]any{
			"base_url":        "http://192.168.10.20:18095",
			"alias":           "qwen-remote",
			"context_size":    65536,
			"working_context": 49152,
			"reasoning":       true,
			"wol_mac":         "02:11:22:33:44:55",
			"wol_broadcast":   "192.168.10.255:9",
			"ssh_host":        "lan-gpu-host",
			"remote_start": map[string]any{
				"executable": `C:\llama\llama-server.exe`,
				"args":       []any{"--port", "18095"},
			},
			"request_defaults": map[string]any{
				"temperature": 0.6,
				"max_tokens":  8192,
			},
		},
	}
	cat := &models.ModelCatalog{Models: []models.ModelSpec{validRemote}}
	if err := cat.Validate(); err != nil {
		t.Fatalf("valid remote catalog failed Validate: %v", err)
	}
	if cat.Models[0].RequiresExternalSSD() {
		t.Fatalf("remote llama_cpp should default requires_external_ssd to false")
	}

	// 1. Doctor must pass without local GGUF file or local llama-server binary.
	rep := RunDoctorWithHome(cfg, cat, false, home)
	var mh *ModelHealth
	for i := range rep.Models {
		if rep.Models[i].ModelID == validRemote.ID {
			mh = &rep.Models[i]
		}
	}
	if mh == nil || !mh.PathExists || len(mh.Notes) != 0 {
		t.Fatalf("expected healthy remote llama_cpp ModelHealth without local path, got %+v", mh)
	}
	var llamaEng *EngineHealth
	for i := range rep.Engines {
		if rep.Engines[i].Engine == "llama_cpp" {
			llamaEng = &rep.Engines[i]
		}
	}
	if llamaEng == nil || !llamaEng.Healthy {
		t.Fatalf("expected remote-only llama_cpp engine health to be healthy, got %+v", llamaEng)
	}

	// 2. Doctor must reject invalid remote base_url (SSRF public IP).
	badRemote := validRemote
	badRemote.ID = "bad-public-remote"
	badRemote.EngineConfig = map[string]any{"base_url": "http://8.8.8.8:18095"}
	badCat := &models.ModelCatalog{Models: []models.ModelSpec{badRemote}}
	_ = badCat.Validate()
	badRep := RunDoctorWithHome(cfg, badCat, false, home)
	if len(badRep.Models) != 1 || badRep.Models[0].PathExists || len(badRep.Models[0].Notes) == 0 ||
		!strings.Contains(badRep.Models[0].Notes[0], "RFC1918") {
		t.Fatalf("expected doctor to flag public IP base_url, got %+v", badRep.Models)
	}

	// 3. Pi & DeepSeek Harness client sync + verify-config consistency with zero drift.
	if _, err := clients.ApplyPiConnection(home, cat, false); err != nil {
		t.Fatalf("ApplyPiConnection failed: %v", err)
	}
	syncRep := clients.CheckPiModelsConsistency(home, cat, "http://127.0.0.1:19000/v1", true, true, true, "")
	if !syncRep.Registered || !syncRep.Consistent || len(syncRep.Drifts) != 0 {
		t.Fatalf("expected zero-drift Pi consistency for remote llama_cpp, got %+v", syncRep)
	}
	if _, err := clients.ConnectAgent("harness", cat, true, home); err != nil {
		t.Fatalf("ConnectAgent(harness) failed: %v", err)
	}

	// 4. Non-remote warm model with est_ram_gb == 0 must still be rejected.
	badLocal := &models.ModelCatalog{
		Models: []models.ModelSpec{{
			ID: "local-zero", Name: "Local Zero", Modality: models.ModalityLLM, Engine: "llama_cpp",
			Path: "/tmp/m", EstRamGB: 0, Tier: models.TierWarm,
		}},
	}
	if err := badLocal.Validate(); err == nil {
		t.Fatalf("expected local warm model with est_ram_gb=0 to be rejected")
	}
}
