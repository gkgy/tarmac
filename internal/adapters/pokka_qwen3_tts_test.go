package adapters

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/parameters"
)

func testStorageConfig(t *testing.T) (config.StorageConfig, string) {
	t.Helper()
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	out := filepath.Join(ext, "outputs")
	for _, d := range []string{
		filepath.Join(ext, "Models"),
		filepath.Join(ext, "Caches"),
		out,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return config.StorageConfig{
		UserStorage:  true,
		ExternalRoot: ext,
		ModelsRoot:   filepath.Join(ext, "Models"),
		CachesRoot:   filepath.Join(ext, "Caches"),
		OutputsRoot:  out,
		MinFreeGB:    0,
	}, ext
}

func writeFakeWavPython(t *testing.T, dir, stdinDumpPath, envDumpPath string) string {
	t.Helper()
	script := `#!/bin/sh
cat > "` + stdinDumpPath + `"
`
	if envDumpPath != "" {
		script += `env > "` + envDumpPath + `"
`
	}
	script += `out=""
for arg in "$@"; do
  out="$arg"
done
printf 'RIFF\044\000\000\000WAVEfmt \020\000\000\000\001\000\001\000\300\135\000\000\200\273\000\000\002\000\020\000data\004\000\000\000\000\000\000\000' > "$out"
`
	py := filepath.Join(dir, "fake-python")
	if err := os.WriteFile(py, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return py
}

func TestQwen3TtsChineseLeadingDigitInference(t *testing.T) {
	cfg, ext := testStorageConfig(t)
	work := t.TempDir()
	stdinDump := filepath.Join(work, "stdin.json")
	fakePy := writeFakeWavPython(t, work, stdinDump, "")

	model := models.ModelSpec{
		ID:       "qwen3-tts-test",
		Name:     "Qwen3 TTS Test",
		Modality: models.ModalityTTS,
		Engine:   "qwen3_tts",
		Path:     ext,
		EstRamGB: 3.5,
		Tier:     models.TierWarm,
		EngineConfig: map[string]any{
			"python_executable": fakePy,
		},
	}

	adapter := NewQwen3TtsAdapter(cfg)
	res, err := adapter.Invoke(context.Background(), model, models.InvokeRequest{
		ModelID: model.ID,
		Payload: map[string]any{
			"input": "2026年12月29日，我们在Mac Studio上对比了本地语音合成。",
		},
	}, nil)
	if err != nil {
		t.Fatalf("Qwen3TtsAdapter.Invoke failed: %v", err)
	}
	if res.Data["media_type"] != "audio/wav" {
		t.Fatalf("expected audio/wav media_type, got %#v", res.Data["media_type"])
	}

	raw, err := os.ReadFile(stdinDump)
	if err != nil {
		t.Fatalf("failed to read worker stdin: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("invalid worker stdin json: %v", err)
	}
	if got["language"] != "Chinese" {
		t.Fatalf("expected inferred language=\"Chinese\" for Chinese leading-digit text, got %#v", got["language"])
	}
	if got["instruct"] != defaultQwen3TtsInstructZH {
		t.Fatalf("expected Chinese default instruct %q, got %#v", defaultQwen3TtsInstructZH, got["instruct"])
	}
}

func TestBuildQwen3TtsWorkerArgsCases(t *testing.T) {
	t.Run("chinese_leading_digit_no_language", func(t *testing.T) {
		got := buildQwen3TtsWorkerArgs("2026年12月29日，我们在本地实测了语音模型。", map[string]any{})
		if got["language"] != "Chinese" {
			t.Fatalf("expected Chinese, got %#v", got["language"])
		}
		if got["instruct"] != defaultQwen3TtsInstructZH {
			t.Fatalf("expected Chinese default instruct, got %#v", got["instruct"])
		}
	})

	t.Run("chinese_leading_digit_auto_language", func(t *testing.T) {
		for _, lang := range []string{"Auto", "auto", " AUTO ", ""} {
			got := buildQwen3TtsWorkerArgs("2026年发布说明：支持多语种。", map[string]any{"language": lang})
			if got["language"] != "Chinese" {
				t.Fatalf("lang=%q: expected Chinese, got %#v", lang, got["language"])
			}
			if got["instruct"] != defaultQwen3TtsInstructZH {
				t.Fatalf("lang=%q: expected Chinese default instruct, got %#v", lang, got["instruct"])
			}
		}
	})

	t.Run("pure_english_with_leading_digits_keeps_auto_and_en_instruct", func(t *testing.T) {
		got := buildQwen3TtsWorkerArgs("2026 release notes for local audio synthesis.", map[string]any{})
		if got["language"] != "Auto" {
			t.Fatalf("expected Auto for English text, got %#v", got["language"])
		}
		if got["instruct"] != defaultQwen3TtsInstructEN {
			t.Fatalf("expected English default instruct, got %#v", got["instruct"])
		}
	})

	t.Run("japanese_with_kanji_keeps_auto_and_en_instruct", func(t *testing.T) {
		for _, tc := range []struct {
			text    string
			payload map[string]any
		}{
			{"2026年のテストです", map[string]any{}},
			{"東京の天気は晴れです", map[string]any{"language": "Auto"}},
		} {
			got := buildQwen3TtsWorkerArgs(tc.text, tc.payload)
			if got["language"] != "Auto" {
				t.Fatalf("text=%q: expected Auto for Japanese with Kanji, got %#v", tc.text, got["language"])
			}
			if got["instruct"] != defaultQwen3TtsInstructEN {
				t.Fatalf("text=%q: expected English default instruct for Japanese with Kanji, got %#v", tc.text, got["instruct"])
			}
		}
	})

	t.Run("korean_mixed_with_hanja_keeps_auto_and_en_instruct", func(t *testing.T) {
		for _, text := range []string{"2026년 韓國 テスト", "2026년 서울 天氣"} {
			got := buildQwen3TtsWorkerArgs(text, map[string]any{})
			if got["language"] != "Auto" {
				t.Fatalf("text=%q: expected Auto for Korean mixed with Hanja, got %#v", text, got["language"])
			}
			if got["instruct"] != defaultQwen3TtsInstructEN {
				t.Fatalf("text=%q: expected English default instruct for Korean mixed with Hanja, got %#v", text, got["instruct"])
			}
		}
	})

	t.Run("explicit_language_and_explicit_instruct_respected", func(t *testing.T) {
		gotExplicitLang := buildQwen3TtsWorkerArgs("2026年中文内容", map[string]any{
			"language": "English",
		})
		if gotExplicitLang["language"] != "English" {
			t.Fatalf("expected explicit language English preserved, got %#v", gotExplicitLang["language"])
		}
		if gotExplicitLang["instruct"] != defaultQwen3TtsInstructEN {
			t.Fatalf("expected English default instruct when language explicitly English, got %#v", gotExplicitLang["instruct"])
		}

		customInstruct := "A calm studio broadcaster with crisp diction."
		gotExplicitInstruct := buildQwen3TtsWorkerArgs("2026年中文内容", map[string]any{
			"instruct": customInstruct,
		})
		if gotExplicitInstruct["language"] != "Chinese" {
			t.Fatalf("expected inferred Chinese when language omitted, got %#v", gotExplicitInstruct["language"])
		}
		if gotExplicitInstruct["instruct"] != customInstruct {
			t.Fatalf("expected explicit instruct %q preserved, got %#v", customInstruct, gotExplicitInstruct["instruct"])
		}

		gotBoth := buildQwen3TtsWorkerArgs("2026年中文内容", map[string]any{
			"language": "Japanese",
			"instruct": "優しい声でゆっくり話す。",
		})
		if gotBoth["language"] != "Japanese" || gotBoth["instruct"] != "優しい声でゆっくり話す。" {
			t.Fatalf("expected both explicit language and instruct preserved, got %#v", gotBoth)
		}
	})
}

func TestPokkaTtsRegistrationAndVenvDiscovery(t *testing.T) {
	cfg, _ := testStorageConfig(t)
	reg := BuildDefaultRegistry(cfg)
	a, err := reg.Get("pokka_tts")
	if err != nil {
		t.Fatalf("pokka_tts not registered in BuildDefaultRegistry: %v", err)
	}
	if a.Name() != "pokka_tts" || !a.SupportedModalities()[models.ModalityTTS] {
		t.Fatalf("unexpected PokkaTtsAdapter metadata: name=%q mods=%v", a.Name(), a.SupportedModalities())
	}

	mockReg := BuildMockRegistry(&models.ModelCatalog{})
	if _, err := mockReg.Get("pokka_tts"); err != nil {
		t.Fatalf("pokka_tts not registered in BuildMockRegistry: %v", err)
	}

	home := t.TempDir()
	py := filepath.Join(home, "AI", "pokka-runtime", ".venv", "bin", "python")
	sp := filepath.Join(home, "AI", "pokka-runtime", ".venv", "lib", "python3.12", "site-packages", "pokka")
	if err := os.MkdirAll(filepath.Dir(py), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(py, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	discovered := DiscoverExternalPythonVenv(home, "pokka_tts")
	if discovered != py {
		t.Fatalf("expected DiscoverExternalPythonVenv to find %q, got %q", py, discovered)
	}
}

func TestPokkaTtsWorkerArgsMergingAndValidation(t *testing.T) {
	baseModel := models.ModelSpec{
		ID:       "pokka-tts-test",
		Name:     "Pokka TTS Test",
		Modality: models.ModalityTTS,
		Engine:   "pokka_tts",
		Path:     t.TempDir(),
		EstRamGB: 0.7,
		Tier:     models.TierMicro,
	}

	t.Run("defaults_applied_when_omitted", func(t *testing.T) {
		got, err := buildPokkaWorkerArgs(baseModel, map[string]any{"input": "你好世界"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["text"] != "你好世界" || got["backend"] != "cpu" || got["lang"] != "zh" || got["voice"] != "zh" || got["temp"] != 0.25 {
			t.Fatalf("unexpected default worker args: %#v", got)
		}
		if _, hasSeed := got["seed"]; hasSeed {
			t.Fatalf("expected seed omitted by default, got %#v", got["seed"])
		}
	})

	t.Run("request_defaults_and_payload_override_precedence", func(t *testing.T) {
		m := baseModel
		m.EngineConfig = map[string]any{
			"backend": "cpu",
			"request_defaults": map[string]any{
				"backend": "metal",
				"lang":    "ja",
				"voice":   "ja",
				"temp":    0.4,
				"seed":    470,
			},
		}

		// Request defaults take effect when payload omits fields.
		gotDefaults, err := buildPokkaWorkerArgs(m, map[string]any{"text": "テスト"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotDefaults["backend"] != "metal" || gotDefaults["lang"] != "ja" || gotDefaults["voice"] != "ja" || gotDefaults["temp"] != 0.4 || gotDefaults["seed"] != int64(470) {
			t.Fatalf("unexpected merged defaults: %#v", gotDefaults)
		}

		// Payload overrides request_defaults; language takes precedence over lang.
		gotOverride, err := buildPokkaWorkerArgs(m, map[string]any{
			"text":     "Hello world",
			"backend":  "cpu",
			"lang":     "fr",
			"language": "en",
			"voice":    "en",
			"temp":     0.15,
			"seed":     float64(99),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotOverride["backend"] != "cpu" || gotOverride["lang"] != "en" || gotOverride["voice"] != "en" || gotOverride["temp"] != 0.15 || gotOverride["seed"] != int64(99) {
			t.Fatalf("unexpected payload overrides: %#v", gotOverride)
		}

		// Payload lang alone also overrides request_defaults.
		gotLangCompat, err := buildPokkaWorkerArgs(m, map[string]any{
			"text": "Bonjour",
			"lang": "fr",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotLangCompat["lang"] != "fr" {
			t.Fatalf("expected payload lang=\"fr\" to override defaults, got %#v", gotLangCompat["lang"])
		}
	})

	t.Run("apply_defaults_bidirectional_language_lang_mutual_exclusion", func(t *testing.T) {
		// Case 1: request_defaults sets language="zh", caller sends lang="en".
		mLangDefault := baseModel
		mLangDefault.EngineConfig = map[string]any{
			"request_defaults": map[string]any{
				"language": "zh",
				"voice":    "zh",
			},
		}
		applied1 := parameters.ApplyDefaults(models.InvokeRequest{
			ModelID: mLangDefault.ID,
			Payload: map[string]any{"text": "Hello", "lang": "en"},
		}, parameters.RequestDefaults(mLangDefault.EngineConfig))
		if _, hasLangKey := applied1.Payload["language"]; hasLangKey {
			t.Fatalf("ApplyDefaults must not inject default language when payload specifies lang, got %#v", applied1.Payload)
		}
		got1, err := buildPokkaWorkerArgs(mLangDefault, applied1.Payload)
		if err != nil {
			t.Fatalf("buildPokkaWorkerArgs failed: %v", err)
		}
		if got1["lang"] != "en" {
			t.Fatalf("expected final lang=\"en\" after ApplyDefaults + buildPokkaWorkerArgs, got %#v", got1["lang"])
		}

		// Case 2: request_defaults sets lang="zh", caller sends language="en".
		mShortDefault := baseModel
		mShortDefault.EngineConfig = map[string]any{
			"request_defaults": map[string]any{
				"lang":  "zh",
				"voice": "zh",
			},
		}
		applied2 := parameters.ApplyDefaults(models.InvokeRequest{
			ModelID: mShortDefault.ID,
			Payload: map[string]any{"text": "Hello", "language": "en"},
		}, parameters.RequestDefaults(mShortDefault.EngineConfig))
		if _, hasShortKey := applied2.Payload["lang"]; hasShortKey {
			t.Fatalf("ApplyDefaults must not inject default lang when payload specifies language, got %#v", applied2.Payload)
		}
		got2, err := buildPokkaWorkerArgs(mShortDefault, applied2.Payload)
		if err != nil {
			t.Fatalf("buildPokkaWorkerArgs failed: %v", err)
		}
		if got2["lang"] != "en" {
			t.Fatalf("expected final lang=\"en\" after reverse ApplyDefaults + buildPokkaWorkerArgs, got %#v", got2["lang"])
		}
	})

	t.Run("invalid_backend_temp_seed_rejected", func(t *testing.T) {
		for _, badBackend := range []any{"vulkan", "", "   ", 123, true} {
			_, err := buildPokkaWorkerArgs(baseModel, map[string]any{"text": "hi", "backend": badBackend})
			var opErr *models.AdapterOperationError
			if err == nil || !errors.As(err, &opErr) {
				t.Fatalf("backend=%#v: expected *models.AdapterOperationError, got %T %v", badBackend, err, err)
			}
		}
		for _, badTemp := range []any{-0.1, 2.5, "0.25", true} {
			_, err := buildPokkaWorkerArgs(baseModel, map[string]any{"text": "hi", "temp": badTemp})
			var opErr *models.AdapterOperationError
			if err == nil || !errors.As(err, &opErr) {
				t.Fatalf("temp=%#v: expected *models.AdapterOperationError, got %T %v", badTemp, err, err)
			}
		}
		for _, badSeed := range []any{-1, 1.5, "42", false} {
			_, err := buildPokkaWorkerArgs(baseModel, map[string]any{"text": "hi", "seed": badSeed})
			var opErr *models.AdapterOperationError
			if err == nil || !errors.As(err, &opErr) {
				t.Fatalf("seed=%#v: expected *models.AdapterOperationError, got %T %v", badSeed, err, err)
			}
		}
	})
}

func TestPokkaTtsExternalTempEnvAndInvoke(t *testing.T) {
	cfg, ext := testStorageConfig(t)
	t.Setenv("TMP", "/tmp/inherited-bad-tmp")
	t.Setenv("TEMP", "/tmp/inherited-bad-temp")
	t.Setenv("TEMPDIR", "/tmp/inherited-bad-tempdir")

	work := t.TempDir()
	stdinDump := filepath.Join(work, "stdin.json")
	envDump := filepath.Join(work, "env.txt")
	fakePy := writeFakeWavPython(t, work, stdinDump, envDump)

	model := models.ModelSpec{
		ID:       "pokka-q8-test",
		Name:     "Pokka Q8 Test",
		Modality: models.ModalityTTS,
		Engine:   "pokka_tts",
		Path:     ext,
		EstRamGB: 0.7,
		Tier:     models.TierMicro,
		EngineConfig: map[string]any{
			"python_executable": fakePy,
			"request_defaults": map[string]any{
				"backend": "cpu",
				"lang":    "zh",
				"voice":   "zh",
				"temp":    0.25,
			},
		},
	}

	adapter := NewPokkaTtsAdapter(cfg)
	res, err := adapter.Invoke(context.Background(), model, models.InvokeRequest{
		ModelID: model.ID,
		Payload: map[string]any{
			"input":    "测试外置盘临时目录隔离。",
			"language": "zh",
			"seed":     470,
		},
	}, nil)
	if err != nil {
		t.Fatalf("PokkaTtsAdapter.Invoke failed: %v", err)
	}
	if res.Data["media_type"] != "audio/wav" {
		t.Fatalf("expected audio/wav, got %#v", res.Data["media_type"])
	}

	resolvedOut, err := filepath.EvalSymlinks(cfg.OutputsRoot)
	if err != nil {
		resolvedOut = filepath.Clean(cfg.OutputsRoot)
	}
	wantTmp := filepath.Join(resolvedOut, "tmp")

	rawEnv, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatalf("failed to read dumped env: %v", err)
	}
	gotEnv := map[string]string{}
	for _, line := range strings.Split(string(rawEnv), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			gotEnv[k] = v
		}
	}
	for _, k := range []string{"TMPDIR", "TMP", "TEMP", "TEMPDIR"} {
		if gotEnv[k] != wantTmp {
			t.Fatalf("expected subprocess %s=%q, got %q", k, wantTmp, gotEnv[k])
		}
	}
	if gotEnv["HF_HUB_OFFLINE"] != "1" || gotEnv["HF_HUB_DISABLE_XET"] != "1" {
		t.Fatalf("expected offline HF env flags, got HF_HUB_OFFLINE=%q HF_HUB_DISABLE_XET=%q", gotEnv["HF_HUB_OFFLINE"], gotEnv["HF_HUB_DISABLE_XET"])
	}

	// Unmounted external SSD must return VolumeUnavailableError via VolumeGuard.
	badCfg := cfg
	badCfg.ExternalRoot = filepath.Join(t.TempDir(), "not-mounted")
	badAdapter := NewPokkaTtsAdapter(badCfg)
	_, err = badAdapter.pokkaProcessEnv()
	var volErr *models.VolumeUnavailableError
	if err == nil || !errors.As(err, &volErr) {
		t.Fatalf("expected *models.VolumeUnavailableError when external SSD unmounted, got %T %v", err, err)
	}
}

func TestPokkaWorkerScriptSyntaxAndNormalization(t *testing.T) {
	for _, needle := range []string{
		`HF_HUB_OFFLINE`,
		`HF_HUB_DISABLE_XET`,
		`PokkaTTS.from_pretrained`,
		`if peak > 0.0:`,
		`0.8 / peak`,
		`24000`,
		`wave.open`,
	} {
		if !strings.Contains(pokkaWorkerScript, needle) {
			t.Fatalf("pokkaWorkerScript missing expected logic %q", needle)
		}
	}

	py3, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found on PATH")
	}

	work := t.TempDir()
	scriptPath := filepath.Join(work, "pokka_worker.py")
	if err := os.WriteFile(scriptPath, []byte(pokkaWorkerScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(py3, "-m", "py_compile", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("pokkaWorkerScript py_compile failed: %v\n%s", err, string(out))
	}

	// Run pokkaWorkerScript against pure-Python numpy + pokka stubs to verify
	// both normal peak normalization (~0.8) and all-zero silence (no div-by-zero)
	// plus valid 24000 Hz mono 16-bit PCM WAV output.
	stubDir := filepath.Join(work, "stubs")
	if err := os.MkdirAll(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	numpyStub := `import math, struct
float32 = float
class FakeArray:
    def __init__(self, data):
        self._data = [float(x) for x in data]
        self.size = len(self._data)
    def reshape(self, *args):
        return self
    def __mul__(self, s):
        return FakeArray([x * s for x in self._data])
    def astype(self, dt):
        return self
    def tobytes(self):
        return struct.pack("<" + "h" * len(self._data), *[int(x) for x in self._data])
class FakeBoolArray:
    def __init__(self, vals):
        self._vals = vals
    def all(self):
        return all(self._vals)
def asarray(x, dtype=None):
    return FakeArray(x)
def isfinite(arr):
    return FakeBoolArray([math.isfinite(v) for v in arr._data])
def abs(arr):
    return FakeArray([math.fabs(v) for v in arr._data])
def max(arr):
    return __builtins__["max"](arr._data)
def clip(arr, lo, hi):
    return FakeArray([__builtins__["min"](hi, __builtins__["max"](lo, v)) for v in arr._data])
`
	pokkaStub := `import os
class PokkaTTS:
    SAMPLE_RATE = 24000
    def __init__(self, mp, backend):
        assert os.environ.get("HF_HUB_OFFLINE") == "1"
        assert os.environ.get("HF_HUB_DISABLE_XET") == "1"
        self.mp = mp
        self.backend = backend
    @classmethod
    def from_pretrained(cls, mp, backend="cpu"):
        return cls(mp, backend)
    def generate(self, text, lang="zh", voice="zh", temp=0.25, seed=None):
        if text == "SILENCE":
            return ([0.0, 0.0, 0.0, 0.0], {"sr": 24000})
        return ([0.2, -0.4, 0.1, 0.0], {"sr": 24000})
`
	if err := os.WriteFile(filepath.Join(stubDir, "numpy.py"), []byte(numpyStub), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stubDir, "pokka.py"), []byte(pokkaStub), 0o644); err != nil {
		t.Fatal(err)
	}

	runCase := func(text string, wantPeak int16) {
		t.Helper()
		outWav := filepath.Join(work, text+".wav")
		cmd := exec.Command(py3, "-c", pokkaWorkerScript, "/fake/model", outWav)
		cmd.Env = append(os.Environ(), "PYTHONPATH="+stubDir)
		payload, _ := json.Marshal(map[string]any{
			"text":    text,
			"backend": "cpu",
			"lang":    "zh",
			"voice":   "zh",
			"temp":    0.25,
			"seed":    470,
		})
		cmd.Stdin = strings.NewReader(string(payload))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("pokkaWorkerScript execution failed for %q: %v\n%s", text, err, string(out))
		}
		wav, err := os.ReadFile(outWav)
		if err != nil {
			t.Fatalf("missing wav for %q: %v", text, err)
		}
		if len(wav) != 44+8 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
			t.Fatalf("unexpected wav framing for %q: len=%d", text, len(wav))
		}
		channels := binary.LittleEndian.Uint16(wav[22:24])
		sampleRate := binary.LittleEndian.Uint32(wav[24:28])
		bitsPerSample := binary.LittleEndian.Uint16(wav[34:36])
		if channels != 1 || sampleRate != 24000 || bitsPerSample != 16 {
			t.Fatalf("unexpected WAV format: channels=%d sr=%d bits=%d", channels, sampleRate, bitsPerSample)
		}
		var maxAbs int16
		for i := 44; i+1 < len(wav); i += 2 {
			s := int16(binary.LittleEndian.Uint16(wav[i : i+2]))
			if s < 0 {
				s = -s
			}
			if s > maxAbs {
				maxAbs = s
			}
		}
		if maxAbs != wantPeak {
			t.Fatalf("case %q: expected peak PCM %d, got %d", text, wantPeak, maxAbs)
		}
	}

	// Normal waveform peak 0.4 normalized to 0.8 => int(0.8 * 32767) = 26213
	runCase("NORMAL", 26213)
	// All-zero silence skips normalization without div-by-zero => peak 0
	runCase("SILENCE", 0)
}
