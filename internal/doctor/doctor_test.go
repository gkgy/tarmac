package doctor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

func writeFakeLlamaBin(t *testing.T, dir, versionLine string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "llama-server")
	script := "#!/bin/sh\necho \"" + versionLine + "\"\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorSymlinkUpgradeAndRollback(t *testing.T) {
	home := t.TempDir()
	lib := filepath.Join(home, ".local", "lib")
	writeFakeLlamaBin(t, filepath.Join(lib, "llama-b100"), "version: 100 (abc)")
	writeFakeLlamaBin(t, filepath.Join(lib, "llama-b200"), "version: 200 (def)")
	writeFakeLlamaBin(t, filepath.Join(lib, "llama-b50"), "version: 50 (old)")
	// Add a small file in older sibling to ensure ReclaimableGiB logic runs cleanly.
	_ = os.WriteFile(filepath.Join(lib, "llama-b50", "pad.bin"), make([]byte, 4096), 0o644)

	link := filepath.Join(lib, "llama-current")
	if err := os.Symlink("llama-b100", link); err != nil {
		t.Fatal(err)
	}

	cfg := config.FreshConfig(filepath.Join(home, ".tarmac"))
	cfg.Storage.UserStorage = true
	cfg.Storage.ExternalRoot = filepath.Join(home, "storage")
	cfg.Storage.ModelsRoot = filepath.Join(home, "storage", "Models")
	cfg.Storage.CachesRoot = filepath.Join(home, "storage", "Caches")
	cfg.Storage.OutputsRoot = filepath.Join(home, "storage", "outputs")
	cfg.Storage.MinFreeGB = 0
	_ = os.MkdirAll(cfg.Storage.OutputsRoot, 0o755)
	cat := &models.ModelCatalog{Models: []models.ModelSpec{}}

	rep := RunDoctorWithHome(cfg, cat, false, home)
	var llamaHealth *EngineHealth
	for i := range rep.Engines {
		if rep.Engines[i].Engine == "llama_cpp" {
			llamaHealth = &rep.Engines[i]
			break
		}
	}
	if llamaHealth == nil || !llamaHealth.Healthy || llamaHealth.Version == nil || *llamaHealth.Version != "b100" {
		t.Fatalf("unexpected llama_cpp health: %+v", llamaHealth)
	}
	if len(llamaHealth.Siblings) != 2 {
		t.Fatalf("expected 2 siblings (b50, b200), got %+v", llamaHealth.Siblings)
	}

	plans, err := PlanUpgradesWithHome(cfg, cat, "llama_cpp", false, home)
	if err != nil || len(plans) != 1 {
		t.Fatalf("PlanUpgrades failed: %v", err)
	}
	p := plans[0]
	if p.Strategy != "symlink_switch" || !p.SafeAutoApply || p.TargetVersion == nil || *p.TargetVersion != "b200" {
		t.Fatalf("expected safe symlink_switch to b200, got %+v", p)
	}
	if len(p.Commands) == 0 || len(p.PostChecks) == 0 || len(p.RollbackCommands) == 0 {
		t.Fatalf("expected non-empty commands/post_checks/rollback_commands: %+v", p)
	}

	res, err := ApplyUpgradeWithHome(context.Background(), "llama_cpp", cfg, cat, false, nil, false, home)
	if err != nil {
		t.Fatalf("ApplyUpgrade symlink_switch failed: %v", err)
	}
	rec := res["record"].(UpgradeRecord)
	if rec.Outcome != "applied" || rec.InstalledVersion == nil || *rec.InstalledVersion != "b200" {
		t.Fatalf("unexpected upgrade record: %+v", rec)
	}
	target, _ := os.Readlink(link)
	if target != "llama-b200" {
		t.Fatalf("expected symlink switched to llama-b200, got %s", target)
	}

	hist, err := RecentUpgradeHistory(cfg)
	if err != nil || len(hist) != 1 || hist[0].Outcome != "applied" {
		t.Fatalf("unexpected upgrade history: %v %+v", err, hist)
	}

	// Verify rollback when candidate version fails after switch.
	writeFakeLlamaBin(t, filepath.Join(lib, "llama-b300"), "version: 300 (good)")
	// Replace b300 script to print 300 on first probe, then fail on post-switch check.
	flagFile := filepath.Join(home, "probed-once")
	flakyScript := "#!/bin/sh\nif [ ! -f \"" + flagFile + "\" ]; then touch \"" + flagFile + "\"; echo \"version: 300 (probe)\"; exit 0; fi\necho \"broken\"\nexit 1\n"
	if err := os.WriteFile(filepath.Join(lib, "llama-b300", "llama-server"), []byte(flakyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = ApplyUpgradeWithHome(context.Background(), "llama_cpp", cfg, cat, false, nil, false, home)
	if err == nil {
		t.Fatalf("expected flaky upgrade to fail and roll back")
	}
	ue, ok := err.(*UpgradeError)
	if !ok || ue.Outcome != "rolled_back" {
		t.Fatalf("expected rolled_back UpgradeError, got %T %v", err, err)
	}
	targetAfter, _ := os.Readlink(link)
	if targetAfter != "llama-b200" {
		t.Fatalf("expected symlink rolled back to llama-b200, got %s", targetAfter)
	}
}

func TestDoctorPokkaTtsVenvProbeAndUpgradePlan(t *testing.T) {
	if _, ok := enginePackages["pokka_tts"]; !ok || enginePackages["pokka_tts"]["pokka-tts"] != "pokka" {
		t.Fatalf("expected enginePackages[pokka_tts] to map pokka-tts->pokka, got %#v", enginePackages["pokka_tts"])
	}
	if api, ok := remoteAPIs["pokka-tts"]; !ok || api.Source != "pypi" || api.URL != "https://pypi.org/pypi/pokka-tts/json" {
		t.Fatalf("unexpected remoteAPIs[pokka-tts]: %#v", api)
	}

	home := t.TempDir()
	venvDir := filepath.Join(home, "AI", "pokka-tts", ".venv")
	pyExe := filepath.Join(venvDir, "bin", "python")
	spDir := filepath.Join(venvDir, "lib", "python3.12", "site-packages", "pokka")
	for _, d := range []string{filepath.Dir(pyExe), spDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(venvDir, "pyvenv.cfg"), []byte("home = /usr/bin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakePy := "#!/bin/sh\necho '{\"pokka-tts\": \"0.5.1\"}'\n"
	if err := os.WriteFile(pyExe, []byte(fakePy), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.FreshConfig(filepath.Join(home, ".tarmac"))
	cfg.Storage.UserStorage = true
	cfg.Storage.ExternalRoot = filepath.Join(home, "storage")
	cfg.Storage.ModelsRoot = filepath.Join(home, "storage", "Models")
	cfg.Storage.CachesRoot = filepath.Join(home, "storage", "Caches")
	cfg.Storage.OutputsRoot = filepath.Join(home, "storage", "outputs")
	cfg.Storage.MinFreeGB = 0
	_ = os.MkdirAll(cfg.Storage.OutputsRoot, 0o755)
	cat := &models.ModelCatalog{Models: []models.ModelSpec{}}

	rep := RunDoctorWithHome(cfg, cat, false, home)
	var pokkaHealth *EngineHealth
	for i := range rep.Engines {
		if rep.Engines[i].Engine == "pokka_tts" {
			pokkaHealth = &rep.Engines[i]
			break
		}
	}
	if pokkaHealth == nil {
		t.Fatal("expected pokka_tts in DoctorReport.Engines")
	}
	if !pokkaHealth.Healthy || pokkaHealth.Versions["pokka-tts"] != "0.5.1" {
		t.Fatalf("unexpected pokka_tts health: %+v", pokkaHealth)
	}

	plans, err := PlanUpgradesWithHome(cfg, cat, "pokka_tts", false, home)
	if err != nil || len(plans) != 1 {
		t.Fatalf("PlanUpgradesWithHome(pokka_tts) failed: err=%v plans=%+v", err, plans)
	}
	if plans[0].Strategy != "pip_venv" || !plans[0].SafeAutoApply {
		t.Fatalf("expected safe pip_venv upgrade plan for pokka_tts, got %+v", plans[0])
	}
}
