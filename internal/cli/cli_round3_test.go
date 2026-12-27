package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/doctor"
	"github.com/gkgy/tarmac/internal/models"
)

// P1-8: tarmac upgrade <engine> --apply --yes hits POST /api/engines/upgrades/apply on running gateway first;
// without --yes it cancels cleanly when stdin is empty.
func TestCmdUpgradeApplyHitsRunningGatewayFirst(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("TARMAC_CONFIG_DIR", cfgDir)
	_ = os.WriteFile(filepath.Join(cfgDir, "models.yaml"), []byte("models: []\n"), 0o644)

	origPlan := planUpgradesFn
	t.Cleanup(func() { planUpgradesFn = origPlan })
	cur, tgt := "1.0.0", "1.1.0"
	planUpgradesFn = func(_ *config.TarmacConfig, _ *models.ModelCatalog, engine string, _ bool) ([]doctor.UpgradePlan, error) {
		return []doctor.UpgradePlan{{
			Engine: engine, CurrentVersion: &cur, TargetVersion: &tgt,
			Strategy: "release_archive", SafeAutoApply: true, BackupNote: "ok",
		}}, nil
	}

	var hitGateway atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/engines/upgrades/apply" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["engine"] == "llama_cpp" && body["dry_run"] == false {
				hitGateway.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"engine":"llama_cpp","outcome":"applied","applied":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	// Without --yes and closed stdin -> cancelled, does NOT hit gateway
	origStdin := os.Stdin
	rPipe, wPipe, _ := os.Pipe()
	_ = wPipe.Close()
	os.Stdin = rPipe
	codeNoYes := cmdUpgrade([]string{"llama_cpp", "--apply", "--url", ts.URL})
	os.Stdin = origStdin
	_ = rPipe.Close()
	if codeNoYes == 0 || hitGateway.Load() {
		t.Fatalf("expected upgrade --apply without --yes to abort; code=%d hit=%v", codeNoYes, hitGateway.Load())
	}

	// With --yes -> hits running gateway POST /api/engines/upgrades/apply
	code := cmdUpgrade([]string{"llama_cpp", "--apply", "--yes", "--url", ts.URL})
	if code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if !hitGateway.Load() {
		t.Fatal("expected cmdUpgrade --apply --yes to invoke running gateway POST /api/engines/upgrades/apply")
	}
}

// P2-3: cmdPrefill validates --ttl, --timeout, blank --text, and message role.
func TestCmdPrefillValidation(t *testing.T) {
	if code := cmdPrefill([]string{"--model", "m1", "--text", "   "}, false); code != 2 {
		t.Fatalf("expected exit 2 for blank --text, got %d", code)
	}
	if code := cmdPrefill([]string{"--model", "m1", "--text", "hi", "--ttl", "-5"}, false); code != 2 {
		t.Fatalf("expected exit 2 for negative --ttl, got %d", code)
	}
	if code := cmdPrefill([]string{"--model", "m1", "--text", "hi", "--timeout", "0"}, false); code != 2 {
		t.Fatalf("expected exit 2 for non-positive --timeout, got %d", code)
	}
	badFile := filepath.Join(t.TempDir(), "msgs.json")
	_ = os.WriteFile(badFile, []byte(`[{"content":"missing role"}]`), 0o644)
	if code := cmdPrefill([]string{"--model", "m1", "--file", badFile}, false); code != 2 {
		t.Fatalf("expected exit 2 for message missing role, got %d", code)
	}
	if !strings.Contains("ok", "ok") {
		t.Fail()
	}
}
