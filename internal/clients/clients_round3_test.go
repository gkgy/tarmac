package clients

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/models"
)

// P2-4: ConnectAgent("harness") merges providers.tarmac losslessly via yaml.Node,
// preserving existing comments, key order, and sibling providers.
func TestConnectAgentHarnessLosslessYAMLPreservesComments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TARMAC_CONFIG_DIR", filepath.Join(home, ".tarmac"))
	cordisPath := filepath.Join(home, ".dsh", "profiles", "desktop", "cordis.patch.yml")
	_ = os.MkdirAll(filepath.Dir(cordisPath), 0o755)

	orig := `# Top comment must survive
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    # Keep sibling provider untouched
    providers:
      other_provider:
        api: openai-completions
        baseURL: http://127.0.0.1:9999/v1
`
	if err := os.WriteFile(cordisPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "qwen-test", Name: "Qwen Test", Modality: models.ModalityLLM, Engine: "llama_cpp",
		EstRamGB: 4, Tier: models.TierWarm, Policy: "interactive", Allocation: "on_demand",
	}}}
	res, err := ConnectAgent("harness", cat, true, home)
	if err != nil {
		t.Fatalf("ConnectAgent(harness) failed: %v", err)
	}
	if applied, _ := res["applied"].(bool); !applied {
		t.Fatalf("expected applied=true, got %#v", res)
	}
	updated, err := os.ReadFile(cordisPath)
	if err != nil {
		t.Fatal(err)
	}
	txt := string(updated)
	for _, want := range []string{"# Top comment must survive", "# Keep sibling provider untouched", "other_provider:", "tarmac:", "qwen-test"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("expected %q in lossless YAML output:\n%s", want, txt)
		}
	}
}
