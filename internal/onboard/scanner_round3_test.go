package onboard

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

// P1-7: Discover passes constructed basePorts (including custom LaunchAgent Strata ports) to ProbeExternalEnginesWithPorts.
func TestDiscoverPassesBasePortsToProbeExternalEngines(t *testing.T) {
	home := t.TempDir()
	laDir := filepath.Join(home, "Library", "LaunchAgents")
	_ = os.MkdirAll(laDir, 0o755)
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>local.tarmac.strata-custom</string>
  <key>ProgramArguments</key><array>
    <string>/usr/local/bin/strata</string>
    <string>--port</string>
    <string>19444</string>
  </array>
</dict></plist>`
	_ = os.WriteFile(filepath.Join(laDir, "local.tarmac.strata-custom.plist"), []byte(plist), 0o644)

	origProbe := probeExternalEnginesFn
	t.Cleanup(func() { probeExternalEnginesFn = origProbe })

	var captured map[int]string
	probeExternalEnginesFn = func(_ map[int]struct{}, _ *memory.ProcessSnapshot, _ []models.ModelSpec, extraTargets map[int]string) ([]models.ExternalServiceStatus, memory.ProcessSnapshot) {
		captured = extraTargets
		return nil, memory.ProcessSnapshot{}
	}

	if _, err := Discover([]string{"strata"}, nil, home, nil, true, nil); err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if captured == nil || captured[19444] != "Strata" {
		t.Fatalf("expected custom Strata port 19444 passed to probeExternalEnginesFn, got %#v", captured)
	}
}
