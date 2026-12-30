package adapters

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

func flagPairValue(args []string, flag string) (string, bool) {
	for i := 0; i < len(args); i++ {
		if args[i] == flag && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func TestSplashSSDGuardOptionArgs(t *testing.T) {
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	out := filepath.Join(ext, "outputs")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}

	mkModel := func(ec map[string]any) models.ModelSpec {
		return models.ModelSpec{
			ID:           "splash-test",
			Name:         "Splash Test",
			Modality:     models.ModalityLLM,
			Engine:       "splash",
			Path:         ext,
			EstRamGB:     10,
			Tier:         models.TierExclusive,
			EngineConfig: ec,
		}
	}

	t.Run("1_omitted_max_cache_disk_defaults_to_zero_without_writes_flag", func(t *testing.T) {
		args, cacheDir, err := BuildSplashOptionArgs(mkModel(map[string]any{}), ext, out)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cacheDir != "" {
			t.Fatalf("expected empty cacheDir, got %q", cacheDir)
		}
		if !reflect.DeepEqual(args, []string{"--max-cache-disk", "0"}) {
			t.Fatalf("expected [--max-cache-disk 0], got %v", args)
		}
		if hasFlag(args, "--max-cache-disk-writes") {
			t.Fatalf("must not emit --max-cache-disk-writes when max_cache_disk=0: %v", args)
		}
	})

	t.Run("2_explicit_zero_max_cache_disk_omits_writes_flag", func(t *testing.T) {
		for _, zeroVal := range []any{"0", 0, int64(0)} {
			args, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
				"max_cache_disk": zeroVal,
			}), ext, out)
			if err != nil {
				t.Fatalf("max_cache_disk=%v unexpected error: %v", zeroVal, err)
			}
			if !reflect.DeepEqual(args, []string{"--max-cache-disk", "0"}) {
				t.Fatalf("max_cache_disk=%v expected [--max-cache-disk 0], got %v", zeroVal, args)
			}
			if hasFlag(args, "--max-cache-disk-writes") {
				t.Fatalf("must not emit --max-cache-disk-writes for max_cache_disk=%v: %v", zeroVal, args)
			}
		}
		// Explicit nil max_cache_disk_writes with max_cache_disk=0 should also stay valid and omitted.
		args, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"max_cache_disk":        "0",
			"max_cache_disk_writes": nil,
		}), ext, out)
		if err != nil {
			t.Fatalf("unexpected error with nil max_cache_disk_writes: %v", err)
		}
		if hasFlag(args, "--max-cache-disk-writes") {
			t.Fatalf("must not emit --max-cache-disk-writes when nil: %v", args)
		}
	})

	t.Run("3_zero_max_cache_disk_with_writes_returns_adapter_operation_error", func(t *testing.T) {
		for _, cfg := range []map[string]any{
			{"max_cache_disk": "0", "max_cache_disk_writes": "50G"},
			{"max_cache_disk_writes": "50G"},
			{"max_cache_disk": 0, "max_cache_disk_writes": "0"},
		} {
			_, _, err := BuildSplashOptionArgs(mkModel(cfg), ext, out)
			if err == nil {
				t.Fatalf("expected error for cfg=%v", cfg)
			}
			var opErr *models.AdapterOperationError
			if !errors.As(err, &opErr) {
				t.Fatalf("expected *models.AdapterOperationError, got %T: %v", err, err)
			}
			if !strings.Contains(err.Error(), "max_cache_disk_writes requires a non-zero max_cache_disk") {
				t.Fatalf("unexpected error message: %v", err)
			}
		}
	})

	t.Run("4_nonzero_max_cache_disk_auto_appends_50G_writes_cap", func(t *testing.T) {
		args, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"max_cache_disk": "16G",
		}), ext, out)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"--max-cache-disk", "16G", "--max-cache-disk-writes", defaultSplashMaxCacheDiskWrites}
		if !reflect.DeepEqual(args, want) {
			t.Fatalf("expected %v, got %v", want, args)
		}

		// Also verify max_cache_disk="auto" gets the 50G default cap.
		autoArgs, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"max_cache_disk": "auto",
		}), ext, out)
		if err != nil {
			t.Fatalf("unexpected error for auto: %v", err)
		}
		wantAuto := []string{"--max-cache-disk", "auto", "--max-cache-disk-writes", defaultSplashMaxCacheDiskWrites}
		if !reflect.DeepEqual(autoArgs, wantAuto) {
			t.Fatalf("expected %v, got %v", wantAuto, autoArgs)
		}
	})

	t.Run("5_explicit_max_cache_disk_writes_value", func(t *testing.T) {
		args, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"max_cache_disk":        "16G",
			"max_cache_disk_writes": "80G",
		}), ext, out)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		v, ok := flagPairValue(args, "--max-cache-disk-writes")
		if !ok || v != "80G" {
			t.Fatalf("expected --max-cache-disk-writes 80G, got %v", args)
		}

		// Positive integer byte count should also be accepted.
		argsInt, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"max_cache_disk":        "16G",
			"max_cache_disk_writes": 1073741824,
		}), ext, out)
		if err != nil {
			t.Fatalf("unexpected error for positive int writes: %v", err)
		}
		vInt, ok := flagPairValue(argsInt, "--max-cache-disk-writes")
		if !ok || vInt != "1073741824" {
			t.Fatalf("expected --max-cache-disk-writes 1073741824, got %v", argsInt)
		}
	})

	t.Run("6_explicit_zero_max_cache_disk_writes_allows_unlimited_override", func(t *testing.T) {
		for _, zeroVal := range []any{"0", 0, int64(0)} {
			args, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
				"max_cache_disk":        "16G",
				"max_cache_disk_writes": zeroVal,
			}), ext, out)
			if err != nil {
				t.Fatalf("unexpected error for writes=%v: %v", zeroVal, err)
			}
			v, ok := flagPairValue(args, "--max-cache-disk-writes")
			if !ok || v != "0" {
				t.Fatalf("expected --max-cache-disk-writes 0 for %v, got %v", zeroVal, args)
			}
		}
	})

	t.Run("7_invalid_max_cache_disk_writes_values_rejected", func(t *testing.T) {
		badValues := []any{
			"auto",
			"AUTO",
			"off",
			"OFF",
			"0G",
			"0.0M",
			"-5G",
			-10,
			true,
			false,
			"",
			"   ",
			"50G\n",
			"50G\x00",
			"50\rG",
			3.14,
		}
		for _, bad := range badValues {
			_, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
				"max_cache_disk":        "16G",
				"max_cache_disk_writes": bad,
			}), ext, out)
			if err == nil {
				t.Errorf("expected max_cache_disk_writes=%#v to be rejected", bad)
				continue
			}
			var opErr *models.AdapterOperationError
			if !errors.As(err, &opErr) {
				t.Errorf("expected *models.AdapterOperationError for %#v, got %T: %v", bad, err, err)
			}
		}

		// Ensure existing memory size options preserve allowAuto/allowOff compatibility.
		args, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"ple_memory":       "auto",
			"expert_memory":    "off",
			"sparse_kv_memory": "auto",
		}), ext, out)
		if err != nil {
			t.Fatalf("existing memory options regressed: %v", err)
		}
		if v, _ := flagPairValue(args, "--ple-memory"); v != "auto" {
			t.Fatalf("expected --ple-memory auto, got %v", args)
		}
		if v, _ := flagPairValue(args, "--expert-memory"); v != "off" {
			t.Fatalf("expected --expert-memory off, got %v", args)
		}
		if v, _ := flagPairValue(args, "--sparse-kv-memory"); v != "auto" {
			t.Fatalf("expected --sparse-kv-memory auto, got %v", args)
		}
		if _, _, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"sparse_kv_memory": "off",
		}), ext, out); err == nil {
			t.Fatalf("expected sparse_kv_memory=off to remain rejected")
		}
	})

	t.Run("8_extra_args_blocks_max_cache_disk_writes_and_abbreviations", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  map[string]any
		}{
			{
				name: "full_flag_when_disk_cache_zero",
				cfg: map[string]any{
					"extra_args": []any{"--max-cache-disk-writes", "10G"},
				},
			},
			{
				name: "full_flag_inline_when_disk_cache_nonzero",
				cfg: map[string]any{
					"max_cache_disk": "16G",
					"extra_args":     []any{"--max-cache-disk-writes=10G"},
				},
			},
			{
				name: "abbrev_inline_when_disk_cache_zero",
				cfg: map[string]any{
					"extra_args": []any{"--max-cache-disk-w=10G"},
				},
			},
			{
				name: "abbrev_inline_when_disk_cache_nonzero",
				cfg: map[string]any{
					"max_cache_disk": "16G",
					"extra_args":     []any{"--max-cache-disk-w=10G"},
				},
			},
			{
				name: "abbrev_two_token",
				cfg: map[string]any{
					"max_cache_disk": "16G",
					"extra_args":     []any{"--max-cache-disk-wr", "10G"},
				},
			},
		}
		for _, tc := range cases {
			_, _, err := BuildSplashOptionArgs(mkModel(tc.cfg), ext, out)
			if err == nil {
				t.Errorf("%s: expected extra_args override to be rejected", tc.name)
			}
		}
	})

	t.Run("9_non_persistent_disk_cache_and_process_tmp_env_isolation", func(t *testing.T) {
		args, cacheDir, err := BuildSplashOptionArgs(mkModel(map[string]any{
			"max_cache_disk":   "16G",
			"persistent_cache": false,
		}), ext, out)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cacheDir != "" {
			t.Fatalf("expected empty cacheDir for non-persistent cache, got %q", cacheDir)
		}
		if hasFlag(args, "--persistent-cache") || hasFlag(args, "--cache-dir") {
			t.Fatalf("must not emit persistent cache flags when persistent_cache=false: %v", args)
		}
		if v, ok := flagPairValue(args, "--max-cache-disk-writes"); !ok || v != defaultSplashMaxCacheDiskWrites {
			t.Fatalf("expected auto --max-cache-disk-writes %s, got %v", defaultSplashMaxCacheDiskWrites, args)
		}

		// Verify splashProcessEnv pins TMPDIR/TMP/TEMP/TEMPDIR to <outputs_root>/tmp and creates the dir.
		t.Setenv("TMP", "/tmp/inherited-bad-tmp")
		t.Setenv("TEMP", "/tmp/inherited-bad-temp")
		t.Setenv("TEMPDIR", "/tmp/inherited-bad-tempdir")

		cfg := config.StorageConfig{
			UserStorage:  true,
			ExternalRoot: ext,
			ModelsRoot:   filepath.Join(ext, "Models"),
			CachesRoot:   filepath.Join(ext, "Caches"),
			OutputsRoot:  out,
			MinFreeGB:    0,
		}
		sa := NewSplashAdapter(cfg)
		procEnv, err := sa.splashProcessEnv(mkModel(map[string]any{}), "test-api-key")
		if err != nil {
			t.Fatalf("splashProcessEnv failed: %v", err)
		}

		resolvedOut, err := filepath.EvalSymlinks(out)
		if err != nil {
			resolvedOut = filepath.Clean(out)
		}
		wantTmp := filepath.Join(resolvedOut, "tmp")
		wantHome := filepath.Join(resolvedOut, "splash-state")

		if procEnv["SPLASH_API_KEY"] != "test-api-key" {
			t.Fatalf("expected SPLASH_API_KEY preserved, got %q", procEnv["SPLASH_API_KEY"])
		}
		if procEnv["PYTHONDONTWRITEBYTECODE"] != "1" {
			t.Fatalf("expected PYTHONDONTWRITEBYTECODE=1, got %q", procEnv["PYTHONDONTWRITEBYTECODE"])
		}
		if procEnv["HOME"] != wantHome {
			t.Fatalf("expected HOME=%q, got %q", wantHome, procEnv["HOME"])
		}
		for _, k := range []string{"TMPDIR", "TMP", "TEMP", "TEMPDIR"} {
			if procEnv[k] != wantTmp {
				t.Fatalf("expected %s=%q, got %q", k, wantTmp, procEnv[k])
			}
		}
		if fi, err := os.Stat(wantTmp); err != nil || !fi.IsDir() {
			t.Fatalf("expected tmp directory %q to be pre-created, err=%v", wantTmp, err)
		}

		// Verify merged subprocess env ends with external tmpDir for all four temp variables
		// and has no duplicate HOME/TMPDIR keys.
		fullEnv, err := sa.Environment(procEnv)
		if err != nil {
			t.Fatalf("Environment failed: %v", err)
		}
		effective := map[string]string{}
		counts := map[string]int{}
		for _, kv := range fullEnv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				effective[k] = v
				counts[k]++
			}
		}
		for _, k := range []string{"TMPDIR", "TMP", "TEMP", "TEMPDIR", "HOME"} {
			if counts[k] != 1 {
				t.Fatalf("expected exactly 1 entry for %s in Environment, got %d", k, counts[k])
			}
		}
		for _, k := range []string{"TMPDIR", "TMP", "TEMP", "TEMPDIR"} {
			if effective[k] != wantTmp {
				t.Fatalf("effective env %s=%q, want %q", k, effective[k], wantTmp)
			}
		}
		if effective["HOME"] != wantHome {
			t.Fatalf("effective env HOME=%q, want %q", effective["HOME"], wantHome)
		}
	})

	t.Run("10_configurable_home_and_tmp_isolation_dirs", func(t *testing.T) {
		cfg := config.StorageConfig{
			UserStorage:  true,
			ExternalRoot: ext,
			ModelsRoot:   filepath.Join(ext, "Models"),
			CachesRoot:   filepath.Join(ext, "Caches"),
			OutputsRoot:  out,
			MinFreeGB:    0,
		}
		sa := NewSplashAdapter(cfg)
		customHome := filepath.Join(tmp, "custom-home")
		customTmp := filepath.Join(tmp, "custom-tmp")

		procEnv, err := sa.splashProcessEnv(mkModel(map[string]any{
			"home_dir": customHome,
			"tmp_dir":  customTmp,
		}), "key-1")
		if err != nil {
			t.Fatalf("splashProcessEnv with custom home_dir/tmp_dir failed: %v", err)
		}
		resolvedHome, _ := filepath.EvalSymlinks(customHome)
		resolvedTmp, _ := filepath.EvalSymlinks(customTmp)
		if procEnv["HOME"] != resolvedHome {
			t.Fatalf("expected HOME=%q, got %q", resolvedHome, procEnv["HOME"])
		}
		for _, k := range []string{"TMPDIR", "TMP", "TEMP", "TEMPDIR"} {
			if procEnv[k] != resolvedTmp {
				t.Fatalf("expected %s=%q, got %q", k, resolvedTmp, procEnv[k])
			}
		}

		// Also verify state_dir / temp_dir aliases.
		altHome := filepath.Join(tmp, "alt-state")
		altTmp := filepath.Join(tmp, "alt-temp")
		altEnv, err := sa.splashProcessEnv(mkModel(map[string]any{
			"state_dir": altHome,
			"temp_dir":  altTmp,
		}), "key-2")
		if err != nil {
			t.Fatalf("splashProcessEnv with state_dir/temp_dir failed: %v", err)
		}
		resolvedAltHome, _ := filepath.EvalSymlinks(altHome)
		resolvedAltTmp, _ := filepath.EvalSymlinks(altTmp)
		if altEnv["HOME"] != resolvedAltHome || altEnv["TMPDIR"] != resolvedAltTmp {
			t.Fatalf("unexpected alt isolated env: HOME=%q TMPDIR=%q", altEnv["HOME"], altEnv["TMPDIR"])
		}

		// Reject relative, traversal, empty, and non-string isolated paths.
		for _, badCfg := range []map[string]any{
			{"tmp_dir": "relative/tmp"},
			{"tmp_dir": tmp + "/../escape"},
			{"home_dir": ""},
			{"home_dir": 123},
			{"tmp_dir": filepath.Join(tmp, "bad\ndir")},
		} {
			if _, err := sa.splashProcessEnv(mkModel(badCfg), "key-3"); err == nil {
				t.Errorf("expected invalid isolated dir config %v to be rejected", badCfg)
			}
		}
	})
}
