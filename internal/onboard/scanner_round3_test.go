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

func TestDiscoverSplashLiveAndDiskSetMaxCacheDiskZero(t *testing.T) {
	home := t.TempDir()
	spDir := filepath.Join(home, ".splash", "models", "attached-splash")
	_ = os.MkdirAll(spDir, 0o755)
	_ = os.WriteFile(filepath.Join(spDir, "model.json"), []byte(`{"model_id":"demo/attached"}`), 0o644)
	_ = os.WriteFile(filepath.Join(spDir, "weights.gguf"), make([]byte, 4096), 0o644)

	origProbe := probeExternalEnginesFn
	t.Cleanup(func() { probeExternalEnginesFn = origProbe })

	pid := 42424
	fp := 12.0
	probeExternalEnginesFn = func(_ map[int]struct{}, _ *memory.ProcessSnapshot, _ []models.ModelSpec, _ map[int]string) ([]models.ExternalServiceStatus, memory.ProcessSnapshot) {
		return []models.ExternalServiceStatus{
			{
				Name:        "Splash",
				Port:        8000,
				Listening:   true,
				PID:         &pid,
				FootprintGB: &fp,
				Models:      []string{"demo/attached", "demo/live-only"},
			},
		}, memory.ProcessSnapshot{}
	}

	res, err := Discover([]string{"splash"}, nil, home, []string{}, true, nil)
	if err != nil {
		t.Fatalf("Discover splash failed: %v", err)
	}
	cands, _ := res["candidates"].([]map[string]any)
	if len(cands) != 2 {
		t.Fatalf("expected 2 splash candidates (disk attached + live only), got %d: %#v", len(cands), cands)
	}
	for _, c := range cands {
		ec, _ := c["engine_config"].(map[string]any)
		if ec["max_cache_disk"] != "0" {
			t.Fatalf("expected splash candidate %v to set max_cache_disk=\"0\", got %#v", c["name"], ec)
		}
	}
}
