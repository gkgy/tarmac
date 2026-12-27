package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/activity"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/launcher"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/naming"
	"github.com/gkgy/tarmac/internal/store"
)

func TestCLIPanicAndFlagParsingP0_9_P1_11(t *testing.T) {
	// P0-9: tarmac --json must not panic
	if code := Run([]string{"--json"}); code != 0 {
		t.Fatalf("expected exit 0 for tarmac --json, got %d", code)
	}
	if code := Run([]string{"--json", "--version"}); code != 0 {
		t.Fatalf("expected exit 0 for tarmac --json --version, got %d", code)
	}

	// P0-9: mixed positional and value-taking flags
	f1, p1 := splitFlagsAndPositional([]string{"qwen", "hi", "--direct"}, map[string]bool{"--path": true})
	if len(p1) != 2 || p1[0] != "qwen" || p1[1] != "hi" || len(f1) != 1 || f1[0] != "--direct" {
		t.Fatalf("unexpected run split: flags=%v pos=%v", f1, p1)
	}
	f2, p2 := splitFlagsAndPositional([]string{"ocr", "--path", "/a.png"}, map[string]bool{"--path": true})
	if len(p2) != 1 || p2[0] != "ocr" || len(f2) != 2 || f2[0] != "--path" || f2[1] != "/a.png" {
		t.Fatalf("unexpected ocr split: flags=%v pos=%v", f2, p2)
	}
	f3, p3 := splitFlagsAndPositional([]string{"--after", "after.json", "before.json"}, map[string]bool{"--after": true})
	if len(p3) != 1 || p3[0] != "before.json" || len(f3) != 2 || f3[1] != "after.json" {
		t.Fatalf("unexpected snapshot compare split: flags=%v pos=%v", f3, p3)
	}

	// P1-11: tarmac connect --apply without target or --all --yes must refuse (exit 2)
	if code := Run([]string{"connect", "--apply"}); code != 2 {
		t.Fatalf("expected exit 2 for bare `connect --apply`, got %d", code)
	}
}

func TestLauncherNamingConfigAndP2Fixes(t *testing.T) {
	tmp := t.TempDir()

	// P0-10: InstallLauncher outside .app must NOT falsely report Applications/Tarmac.app
	targets, err := launcher.InstallLauncher(tmp, true, false)
	if err != nil {
		t.Fatalf("InstallLauncher dryRun failed: %v", err)
	}
	for _, p := range targets {
		if strings.HasSuffix(p, "Tarmac.app") {
			t.Fatalf("InstallLauncher falsely listed %s when running outside a .app bundle", p)
		}
	}

	// P1-13: naming lossless YAML comments + 0-byte tarmac.yaml
	cfgDir := filepath.Join(tmp, "cfg")
	_ = os.MkdirAll(cfgDir, 0o755)
	zeroYAML := filepath.Join(cfgDir, "tarmac.yaml")
	_ = os.WriteFile(zeroYAML, []byte{}, 0o644)
	cfg := config.FreshConfig(cfgDir)
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "m1", Name: "Model 1", Modality: models.ModalityLLM, Engine: "omlx", Path: tmp, EstRamGB: 2, Tier: models.TierWarm, IdleTTLSec: 300},
	}}
	badge := "plane_icon"
	if _, err := naming.Configure(cat, cfg, cfgDir, tmp, naming.ConfigureRequest{BadgeStyle: &badge}); err != nil {
		t.Fatalf("naming.Configure on 0-byte tarmac.yaml failed: %v", err)
	}
	// Now add a comment and verify it is preserved on second update
	withComment := "# important owner comment\n" + func() string { b, _ := os.ReadFile(zeroYAML); return string(b) }()
	_ = os.WriteFile(zeroYAML, []byte(withComment), 0o644)
	badge2 := "classic"
	if _, err := naming.Configure(cat, cfg, cfgDir, tmp, naming.ConfigureRequest{BadgeStyle: &badge2}); err != nil {
		t.Fatalf("naming.Configure lossless update failed: %v", err)
	}
	afterYAML, _ := os.ReadFile(zeroYAML)
	if !strings.Contains(string(afterYAML), "# important owner comment") {
		t.Fatalf("YAML comment was lost:\n%s", string(afterYAML))
	}

	// P2-1: RetryAfterHeader overflow guard
	huge := 1e30
	if h, ok := models.RetryAfterHeader(&models.ModelBusyError{Msg: "busy", RetryAfter: &huge}); !ok || h != "60" {
		t.Fatalf("expected RetryAfterHeader clamped to 60, got %q (%v)", h, ok)
	}

	// P2-2: CleanLabel preserves '+'
	if got := activity.CleanLabel("C++%20Guide"); got != "C++ Guide" {
		t.Fatalf("expected 'C++ Guide', got %q", got)
	}

	// P2-3: Store WaitingActivity includes modality and no nil strings
	st, err := store.Open(filepath.Join(tmp, "jobs.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.SubmitJob(t.Context(), "m1", models.ModalityVideo, map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	waiting := st.WaitingActivity()
	if len(waiting) != 1 || waiting[0]["modality"] != "video" {
		t.Fatalf("unexpected waiting activity: %+v", waiting)
	}

	// P2-4: FreshConfig uses tarmac.db, LoadTarmacConfig rejects swap_hard_limit_gb=0 and bad branding_style
	if filepath.Base(config.FreshConfig(cfgDir).Database.Path) != "tarmac.db" {
		t.Fatalf("expected FreshConfig DB filename tarmac.db, got %s", config.FreshConfig(cfgDir).Database.Path)
	}
	badCfgPath := filepath.Join(tmp, "bad.yaml")
	_ = os.WriteFile(badCfgPath, []byte(`
branding_style: classic
server: {host: 127.0.0.1, port: 19000}
memory: {total_system_gb: 32, soft_budget_gb: 16, hard_budget_gb: 24, micro_budget_gb: 3, system_reserve_gb: 8, reaper_interval_sec: 15, drain_timeout_sec: 60, enforce_live_pressure: true, swap_hard_limit_gb: 0}
storage: {external_root: /tmp, models_root: /tmp, caches_root: /tmp, outputs_root: /tmp, min_free_gb: 0}
database: {path: ~/test.db}
night_rest: {enabled: false, start_hour: 1, end_hour: 7}
`), 0o644)
	if _, err := config.LoadTarmacConfig(badCfgPath); err == nil {
		t.Fatalf("expected swap_hard_limit_gb: 0 to be rejected")
	}
}
