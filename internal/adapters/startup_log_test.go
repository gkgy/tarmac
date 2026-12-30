package adapters

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

func TestFormatStartupLogShortPreserved(t *testing.T) {
	raw := "llama-server: error: invalid argument: --unknown-flag\nfatal: startup aborted"
	got := FormatStartupLog(raw)
	if got != raw {
		t.Fatalf("expected short log preserved verbatim, got:\n%s", got)
	}
	if strings.Contains(got, "[truncated") {
		t.Fatalf("short log should not be truncated: %s", got)
	}
}

func TestFormatStartupLogExactBoundary2048Preserved(t *testing.T) {
	raw := strings.Repeat("a", startupLogMaxBytes)
	got := FormatStartupLog(raw)
	if got != raw {
		t.Fatalf("expected exact 2048-byte log preserved verbatim, got len=%d", len(got))
	}
}

func TestFormatStartupLogLongHeadAndTailVisible(t *testing.T) {
	firstLine := "llama-server: error: invalid argument: --unknown-flag\n"
	middle := strings.Repeat("loading tensor layer info...\n", 140) // > 4KB
	lastLine := "Traceback (most recent call last):\nRuntimeError: fatal boot failure code 42"
	raw := firstLine + middle + lastLine

	got := FormatStartupLog(raw)
	if !strings.Contains(got, "llama-server: error: invalid argument: --unknown-flag") {
		t.Fatalf("expected first-line flag error preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "RuntimeError: fatal boot failure code 42") {
		t.Fatalf("expected tail fatal error preserved, got:\n%s", got)
	}
	if !strings.Contains(got, "... [truncated ") {
		t.Fatalf("expected truncation marker in long log, got:\n%s", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("formatted log is not valid UTF-8")
	}
}

func TestFormatStartupLogUTF8MultibyteBoundarySafe(t *testing.T) {
	// Place 3-byte CJK runes and 4-byte emoji right across both the 1024-byte head cut
	// and the len-1024 tail cut so naive byte slicing would corrupt UTF-8.
	cjk := strings.Repeat("中", 900)   // 2700 bytes
	emoji := strings.Repeat("🚀", 700) // 2800 bytes
	for _, sample := range []struct {
		name string
		raw  string
	}{
		{"cjk_exact_split", "x" + cjk + "y"},
		{"emoji_exact_split", "ab" + emoji + "cd"},
		{"mixed_head_tail", "首行错误:" + strings.Repeat("测试日志内容🚀", 300) + ":尾行崩溃"},
	} {
		got := FormatStartupLog(sample.raw)
		if !utf8.ValidString(got) {
			t.Errorf("%s: result is not valid UTF-8", sample.name)
		}
		if strings.ContainsRune(got, utf8.RuneError) {
			t.Errorf("%s: result contains UTF-8 replacement rune", sample.name)
		}
		if !strings.Contains(got, "... [truncated ") {
			t.Errorf("%s: expected truncation marker", sample.name)
		}
	}
}

func TestSanitizeStartupLogRedactsSecretsAndPaths(t *testing.T) {
	raw := strings.Join([]string{
		"llama-server: error: invalid argument: --unknown-flag",
		"max_tokens=1024 prompt_tokens: 42",
		"Authorization: Bearer fake-bearer-secret-999",
		"Authorization: Basic dXNlcjpwYXNzMTIz",
		"Authorization: raw-auth-header-val",
		"header Bearer standalone-bearer-token-xyz failed",
		"keys: sk-proj-TestFakeKey1234567890 hf_TestFakeHfToken123456 ghp_TestFakeGhToken123456 gho_TestFakeOauth123456 xoxb-1234-5678-slacktok AKIAIOSFODNN7EXAMPLE",
		"env api_key=my_secret_api_key api-key: colon_secret_key token=tok_val_123 secret: sec_val_456 password=pw_val_789 SPLASH_API_KEY=splash_sess_secret",
		`json {"api_key": "json-key-val", "token": "json-tok-val", "password": "json-pw-val"}`,
		"cli1 --api-key=flagEqKey1 --hf-token=flagEqHf1 --token=flagEqTok1 --secret=flagEqSec1 --password=flagEqPw1 --auth-token=flagEqAuth1 --bearer=flagEqBear1",
		"cli2 --api-key flagSpcKey2 --hf-token flagSpcHf2 --token flagSpcTok2 --secret flagSpcSec2 --password flagSpcPw2 --auth-token flagSpcAuth2 --bearer flagSpcBear2 --api-key --keep-next-flag",
		"mac path /Users/alice/Models/demo.gguf and /Users/bob",
		"linux path /home/charlie/cache/model.bin",
		`win path C:\Users\dave\AppData\Local\model.gguf and D:/Users/erin/work/cfg.json`,
		"vol path /Volumes/ExternalSSD4T/Models/qwen and /Volumes/外置存储卷/AI/outputs",
	}, "\n")

	got := SanitizeStartupLog(raw)

	mustNotContain := []string{
		"fake-bearer-secret-999",
		"dXNlcjpwYXNzMTIz",
		"raw-auth-header-val",
		"standalone-bearer-token-xyz",
		"sk-proj-TestFakeKey1234567890",
		"hf_TestFakeHfToken123456",
		"ghp_TestFakeGhToken123456",
		"gho_TestFakeOauth123456",
		"xoxb-1234-5678-slacktok",
		"AKIAIOSFODNN7EXAMPLE",
		"my_secret_api_key",
		"colon_secret_key",
		"tok_val_123",
		"sec_val_456",
		"pw_val_789",
		"splash_sess_secret",
		"json-key-val",
		"json-tok-val",
		"json-pw-val",
		"flagEqKey1", "flagEqHf1", "flagEqTok1", "flagEqSec1", "flagEqPw1", "flagEqAuth1", "flagEqBear1",
		"flagSpcKey2", "flagSpcHf2", "flagSpcTok2", "flagSpcSec2", "flagSpcPw2", "flagSpcAuth2", "flagSpcBear2",
		"/Users/alice", "/Users/bob",
		"/home/charlie",
		`C:\Users\dave`, "D:/Users/erin",
		"/Volumes/ExternalSSD4T", "/Volumes/外置存储卷",
	}
	for _, secret := range mustNotContain {
		if strings.Contains(got, secret) {
			t.Errorf("sanitized log leaked %q:\n%s", secret, got)
		}
	}

	mustContain := []string{
		"llama-server: error: invalid argument: --unknown-flag",
		"max_tokens=1024 prompt_tokens: 42",
		"--keep-next-flag",
		"/Users/<redacted>/Models/demo.gguf",
		"/home/<redacted>/cache/model.bin",
		`C:\Users\<redacted>\AppData\Local\model.gguf`,
		"D:/Users/<redacted>/work/cfg.json",
		"/Volumes/<redacted>/Models/qwen",
		"/Volumes/<redacted>/AI/outputs",
		"[REDACTED]",
	}
	for _, want := range mustContain {
		if !strings.Contains(got, want) {
			t.Errorf("sanitized log missing expected text %q:\n%s", want, got)
		}
	}
}

func TestSplashAdapterStartupFailureDiagnosticRedactedHeadAndTail(t *testing.T) {
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	out := filepath.Join(ext, "outputs")
	installDir := filepath.Join(tmp, "fake-splash")
	preparedDir := filepath.Join(tmp, "prepared-model")
	pyDir := filepath.Join(installDir, "python", "bin")
	for _, d := range []string{out, pyDir, preparedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(preparedDir, "model.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake Splash python launcher that emits an argument error on line 1, sensitive tokens & paths,
	// >3KB filler in the middle, and a fatal traceback at the tail, then exits 2.
	fakePy := filepath.Join(pyDir, "python3")
	script := `#!/bin/sh
echo "splash: error: unrecognized arguments: --bad-demo-flag" >&2
echo "Authorization: Bearer splash-secret-token-abc123" >&2
echo "config_path=/Users/exampleuser/.splash/cfg.json volume=/Volumes/PrivateDisk99/Models/m1" >&2
echo "cli --api-key super-secret-cli-key --hf-token=hf_FakeSplashToken987654321" >&2
i=0
while [ "$i" -lt 120 ]; do
  echo "filler diagnostic line $i loading weights progress..." >&2
  i=$((i + 1))
done
echo "FATAL_TAIL_MARKER: Splash boot aborted with exit 2" >&2
exit 2
`
	if err := os.WriteFile(fakePy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.StorageConfig{
		UserStorage:  true,
		ExternalRoot: ext,
		ModelsRoot:   filepath.Join(ext, "Models"),
		CachesRoot:   filepath.Join(ext, "Caches"),
		OutputsRoot:  out,
		MinFreeGB:    0,
	}
	sa := NewSplashAdapter(cfg)
	if !sa.IncludeStartupLog {
		t.Fatalf("expected SplashAdapter.IncludeStartupLog to be enabled")
	}

	model := models.ModelSpec{
		ID:       "splash-diag-test",
		Name:     "Splash Diag Test",
		Modality: models.ModalityLLM,
		Engine:   "splash",
		Path:     preparedDir,
		EstRamGB: 8,
		Tier:     models.TierExclusive,
		EngineConfig: map[string]any{
			"managed":             true,
			"installation":        installDir,
			"prepared_model_path": preparedDir,
			"startup_timeout":     5,
		},
	}

	err := sa.Start(context.Background(), model)
	if err == nil {
		t.Fatalf("expected SplashAdapter.Start to fail when fake launcher exits 2")
	}
	msg := err.Error()

	for _, want := range []string{
		"unrecognized arguments: --bad-demo-flag",
		"FATAL_TAIL_MARKER: Splash boot aborted with exit 2",
		"... [truncated ",
		"/Users/<redacted>/.splash/cfg.json",
		"/Volumes/<redacted>/Models/m1",
		"[REDACTED]",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("Splash startup error missing %q:\n%s", want, msg)
		}
	}
	for _, leak := range []string{
		"splash-secret-token-abc123",
		"exampleuser",
		"PrivateDisk99",
		"super-secret-cli-key",
		"hf_FakeSplashToken987654321",
	} {
		if strings.Contains(msg, leak) {
			t.Errorf("Splash startup error leaked sensitive value %q:\n%s", leak, msg)
		}
	}
}
