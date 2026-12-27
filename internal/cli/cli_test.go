package cli_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gkgy/tarmac/internal/cli"
)

func TestCLISubcommandsIsolated(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TARMAC_CONFIG_DIR", tmp)
	t.Setenv("TARMAC_RUNTIME_DIR", filepath.Join(tmp, "runtime"))
	t.Setenv("TARMAC_BASE_URL", "http://127.0.0.1:19098")

	if code := cli.Run([]string{"--version"}); code != 0 {
		t.Fatalf("--version exited %d", code)
	}
	if code := cli.Run([]string{"models", "--json"}); code != 0 {
		t.Fatalf("models --json exited %d", code)
	}
	if code := cli.Run([]string{"scan", "--json", "--source", "gguf", "--extra-path", tmp}); code != 0 {
		t.Fatalf("scan --json exited %d", code)
	}
	skillDir := filepath.Join(tmp, "exported-skill")
	if code := cli.Run([]string{"skill", "--export", skillDir}); code != 0 {
		t.Fatalf("skill --export exited %d", code)
	}
	if _, err := os.Stat(filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatalf("SKILL.md not exported: %v", err)
	}
	snapPath := filepath.Join(tmp, "snap.json")
	if code := cli.Run([]string{"snapshot", "capture", "-o", snapPath, "--app-path", filepath.Join(tmp, "none.app"), "--pi-models", filepath.Join(tmp, "none.json")}); code != 0 {
		t.Fatalf("snapshot capture exited %d", code)
	}
	if code := cli.Run([]string{"snapshot", "compare", snapPath, "--after", snapPath, "--json"}); code != 0 {
		t.Fatalf("snapshot compare exited %d", code)
	}
	if code := cli.Run([]string{"verify-config", "--pi-models", filepath.Join(tmp, "none.json"), "--json"}); code != 0 {
		t.Fatalf("verify-config unregistered exited %d", code)
	}
}
