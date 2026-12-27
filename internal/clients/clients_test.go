package clients

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/models"
)

func TestCodexConnectPreservesSubsequentTables(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := `model = "gpt-5"

[mcp_servers.tarmac]
command = "/old/tarmac"
args = ["mcp"]

[mcp_servers.github]
command = "/usr/local/bin/github-mcp"
args = ["stdio"]

[[profiles]]
name = "default"
`
	cfgPath := filepath.Join(codexDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	cat := &models.ModelCatalog{Models: []models.ModelSpec{}}
	res, err := ConnectAgent("codex", cat, true, home)
	if err != nil {
		t.Fatalf("ConnectAgent codex failed: %v", err)
	}
	if res["applied"] != true {
		t.Fatalf("expected applied=true, got %v", res["applied"])
	}
	gotBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "[mcp_servers.github]\ncommand = \"/usr/local/bin/github-mcp\"") {
		t.Fatalf("subsequent [mcp_servers.github] table was corrupted:\n%s", got)
	}
	if !strings.Contains(got, "[[profiles]]\nname = \"default\"") {
		t.Fatalf("subsequent [[profiles]] table was corrupted:\n%s", got)
	}
	if strings.Contains(got, "/old/tarmac") {
		t.Fatalf("old tarmac section was not replaced:\n%s", got)
	}
	if err := validateTomlSyntax(got); err != nil {
		t.Fatalf("resulting TOML failed validation: %v\n%s", err, got)
	}
}

func TestPiSyncUpgradesCatalogHeaderAndSnapshotDetectsRegressions(t *testing.T) {
	home := t.TempDir()
	piDir := filepath.Join(home, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := map[string]any{
		"providers": map[string]any{
			"tarmac": map[string]any{
				"api":     "openai-completions",
				"baseUrl": "http://127.0.0.1:19000/v1",
				"apiKey":  "tarmac-local",
				"headers": map[string]any{"X-Tarmac-Catalog": "1", "X-Custom": "keep"},
				"models":  []any{},
			},
		},
	}
	raw, _ := json.MarshalIndent(existing, "", "  ")
	modelsJSON := filepath.Join(piDir, "models.json")
	if err := os.WriteFile(modelsJSON, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	cat := &models.ModelCatalog{
		Models: []models.ModelSpec{{
			ID: "qwen-vl", Name: "Qwen VL", Modality: models.ModalityVLM, Engine: "omlx",
			Path: "/tmp/qwen", EstRamGB: 8, Tier: models.TierWarm, IdleTTLSec: 300,
			EngineConfig: map[string]any{"context_size": 32768},
		}},
	}
	if _, err := ApplyPiConnection(home, cat, true); err != nil {
		t.Fatalf("ApplyPiConnection sync failed: %v", err)
	}
	afterRaw, err := os.ReadFile(modelsJSON)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(afterRaw, &doc); err != nil {
		t.Fatal(err)
	}
	hdrs := doc["providers"].(map[string]any)["tarmac"].(map[string]any)["headers"].(map[string]any)
	if hdrs["X-Tarmac-Catalog"] != "2" {
		t.Fatalf("expected X-Tarmac-Catalog upgraded to 2, got %v", hdrs["X-Tarmac-Catalog"])
	}
	if hdrs["X-Custom"] != "keep" {
		t.Fatalf("expected custom header preserved, got %v", hdrs["X-Custom"])
	}

	// Snapshot regression checks (P1-12)
	teamA, teamB := "TEAMAAA", "TEAMBBB"
	before := &ReleaseSnapshot{
		Catalog: map[string]any{"exists": false},
		PiModels: map[string]any{
			"exists":          true,
			"tarmac_present":  true,
			"tarmac_base_url": "http://127.0.0.1:19000/v1",
			"tarmac_models": map[string]any{
				"qwen-vl": map[string]any{
					"contextWindow": 32768,
					"maxTokens":     4096,
					"reasoning":     true,
					"input":         []any{"text", "image"},
				},
			},
			"other_providers": map[string]any{},
		},
		AppSignature: AppSignatureInfo{Exists: true, Signed: true, TeamIdentifier: &teamA},
	}
	after := &ReleaseSnapshot{
		Catalog: map[string]any{"exists": false},
		PiModels: map[string]any{
			"exists":          true,
			"tarmac_present":  true,
			"tarmac_base_url": "http://127.0.0.1:19000/v1",
			"tarmac_models": map[string]any{
				"qwen-vl": map[string]any{
					"contextWindow": 32768,
					"maxTokens":     4096,
					"reasoning":     false,
					"input":         []any{"text"},
				},
			},
			"other_providers": map[string]any{},
		},
		AppSignature: AppSignatureInfo{Exists: true, Signed: true, TeamIdentifier: &teamB},
	}
	comp := CompareReleaseSnapshots(before, after, false)
	codes := map[string]bool{}
	for _, e := range comp.Errors {
		codes[e.Code] = true
	}
	for _, w := range comp.Warnings {
		codes[w.Code] = true
	}
	for _, want := range []string{"pi_reasoning_regressed", "pi_vision_lost", "team_identifier_changed"} {
		if !codes[want] {
			t.Errorf("expected snapshot finding %q, got %v", want, codes)
		}
	}

	afterLost := &ReleaseSnapshot{
		Catalog:      map[string]any{"exists": false},
		PiModels:     map[string]any{"exists": true, "tarmac_present": false},
		AppSignature: AppSignatureInfo{Exists: false},
	}
	compLost := CompareReleaseSnapshots(before, afterLost, false)
	foundLost := false
	for _, e := range compLost.Errors {
		if e.Code == "tarmac_provider_lost" {
			foundLost = true
		}
	}
	if !foundLost {
		t.Fatalf("expected tarmac_provider_lost error, got %+v", compLost.Errors)
	}
}
