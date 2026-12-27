package launcher

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// P1-9: waitForHealthyPID must strictly require hpid == pid (rejecting mismatched hpid > 0).
func TestWaitForHealthyPIDStrictMatch(t *testing.T) {
	orig := healthCheckFn
	t.Cleanup(func() { healthCheckFn = orig })

	healthCheckFn = func(*http.Client, string) (bool, int) {
		return true, 9999
	}
	if waitForHealthyPID(nil, "http://127.0.0.1:19000", 1234, 0.15) {
		t.Fatal("expected mismatched PID 9999 != 1234 to be rejected")
	}

	healthCheckFn = func(*http.Client, string) (bool, int) {
		return true, 1234
	}
	if !waitForHealthyPID(nil, "http://127.0.0.1:19000", 1234, 0.15) {
		t.Fatal("expected exact PID match 1234 to succeed")
	}
}

// P1-9: InstallLauncher wrappers must export TARMAC_CONFIG_DIR="${TARMAC_CONFIG_DIR:-$HOME/.tarmac}".
func TestInstallLauncherWrapperExportsConfigDir(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	_ = os.MkdirAll(home, 0o755)
	fakeApp := filepath.Join(tmp, "src", "Tarmac.app")
	binDir := filepath.Join(fakeApp, "Contents", "Resources", "bin")
	_ = os.MkdirAll(binDir, 0o755)
	_ = os.WriteFile(filepath.Join(binDir, "tarmac"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	t.Setenv("TARMAC_APP_SOURCE", fakeApp)

	if _, err := InstallLauncher(home, false, true); err != nil {
		t.Fatalf("InstallLauncher failed: %v", err)
	}
	for _, cmd := range Commands {
		raw, err := os.ReadFile(filepath.Join(home, ".local", "bin", cmd))
		if err != nil {
			t.Fatalf("missing wrapper %s: %v", cmd, err)
		}
		if !strings.Contains(string(raw), `export TARMAC_CONFIG_DIR="${TARMAC_CONFIG_DIR:-$HOME/.tarmac}"`) {
			t.Fatalf("wrapper %s missing TARMAC_CONFIG_DIR export:\n%s", cmd, string(raw))
		}
	}
}
