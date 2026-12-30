package webui

import (
	"strings"
	"testing"
)

func TestDashboardTTSOmitsHardcodedVoice(t *testing.T) {
	if strings.Contains(DashboardHTML, "bright-male") {
		t.Fatalf("dashboard.html must not hardcode voice \"bright-male\" for TTS requests")
	}
	if !strings.Contains(DashboardHTML, `tts: {modalities: ["tts"], endpoint: "/v1/audio/speech", field: "speechText",`) {
		t.Fatalf("expected TTS flight definition in dashboard.html")
	}
	if !strings.Contains(DashboardHTML, `body: value => ({input: value})`) {
		t.Fatalf("expected TTS flight body to send only {input: value}")
	}
}
