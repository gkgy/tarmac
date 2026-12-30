package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

// SSDCacheCheck reports non-fatal internal SSD disk-cache wear posture for local engines
// known to enable prefix/session/KV disk caching by default (Splash, oMLX, Sushi, MTPLX).
type SSDCacheCheck struct {
	Engine         string `json:"engine"`
	ModelID        string `json:"model_id,omitempty"`
	Status         string `json:"status"` // "ok" or "warn"
	Message        string `json:"message"`
	Recommendation string `json:"recommendation,omitempty"`
}

var ssdSizePositiveRe = regexp.MustCompile(`^(?i)(\d+(?:\.\d+)?)\s*(B|K|M|G|T|KB|MB|GB|TB|KIB|MIB|GIB|TIB)?$`)

func isExternalStoragePath(rawPath, externalRoot string, userStorage bool) bool {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return false
	}
	exp := filepath.Clean(models.ExpandUser(p))
	if strings.HasPrefix(exp, "/Volumes/") {
		rest := strings.TrimPrefix(exp, "/Volumes/")
		vol, _, _ := strings.Cut(rest, "/")
		if vol != "" && !strings.EqualFold(vol, "Macintosh HD") {
			return true
		}
	}
	if !userStorage && strings.TrimSpace(externalRoot) != "" {
		extRes, err1 := memory.ResolvePathWithParents(models.ExpandUser(externalRoot))
		pathRes, err2 := memory.ResolvePathWithParents(exp)
		if err1 == nil && err2 == nil && pathIsRel(pathRes, extRes) {
			return true
		}
	}
	return false
}

func isZeroOrDisabledValue(v any) bool {
	switch val := v.(type) {
	case bool:
		return !val
	case int:
		return val == 0
	case int64:
		return val == 0
	case float64:
		return val == 0
	case string:
		s := strings.ToLower(strings.TrimSpace(val))
		switch s {
		case "0", "0b", "0k", "0m", "0g", "0kb", "0mb", "0gb", "off", "false", "none", "disabled":
			return true
		}
		if m := ssdSizePositiveRe.FindStringSubmatch(s); len(m) >= 2 {
			if f, err := strconv.ParseFloat(m[1], 64); err == nil && f == 0 {
				return true
			}
		}
	}
	return false
}

func isPositiveCapValue(v any) bool {
	switch val := v.(type) {
	case int:
		return val > 0
	case int64:
		return val > 0
	case float64:
		return val > 0
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return false
		}
		low := strings.ToLower(s)
		if low == "auto" || low == "off" || low == "unlimited" || low == "none" || low == "false" {
			return false
		}
		if m := ssdSizePositiveRe.FindStringSubmatch(s); len(m) >= 2 {
			if f, err := strconv.ParseFloat(m[1], 64); err == nil && f > 0 {
				return true
			}
		}
	}
	return false
}

func extraArgsFromConfig(cfg map[string]any) []string {
	var out []string
	for _, key := range []string{"extra_args", "args"} {
		raw, ok := cfg[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case []string:
			out = append(out, v...)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, strings.TrimSpace(s))
				}
			}
		}
	}
	return out
}

func hasFlagInArgs(args []string, names ...string) bool {
	for _, a := range args {
		low := strings.ToLower(strings.TrimSpace(a))
		for _, n := range names {
			if low == n {
				return true
			}
		}
	}
	return false
}

func findFlagValueInArgs(args []string, names ...string) (string, bool) {
	for i := 0; i < len(args); i++ {
		raw := strings.TrimSpace(args[i])
		low := strings.ToLower(raw)
		for _, n := range names {
			if low == n {
				if i+1 < len(args) {
					return strings.TrimSpace(args[i+1]), true
				}
				return "", true
			}
			if strings.HasPrefix(low, n+"=") {
				return strings.TrimSpace(raw[len(n)+1:]), true
			}
		}
	}
	return "", false
}

func matchKnownDiskCacheEngine(m models.ModelSpec) string {
	eng := strings.ToLower(strings.TrimSpace(m.Engine))
	if eng == "splash" || eng == "omlx" || eng == "sushi" || eng == "mtplx" {
		return eng
	}
	for _, cand := range []string{"sushi", "mtplx"} {
		if strings.Contains(eng, cand) {
			return cand
		}
	}
	for _, key := range []string{"executable", "server_bin", "binary", "command"} {
		if raw, ok := m.EngineConfig[key].(string); ok && strings.TrimSpace(raw) != "" {
			base := strings.ToLower(filepath.Base(strings.TrimSpace(raw)))
			for _, cand := range []string{"sushi", "mtplx"} {
				if base == cand || strings.HasPrefix(base, cand+"-") || strings.HasPrefix(base, cand+"_") {
					return cand
				}
			}
		}
	}
	return ""
}

func readJSONMap(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func checkSplashSSDCache(cfg *config.TarmacConfig, m models.ModelSpec) SSDCacheCheck {
	ec := m.EngineConfig
	managed, _ := ec["managed"].(bool)
	rawDisk, hasDisk := ec["max_cache_disk"]
	rawWrites, hasWrites := ec["max_cache_disk_writes"]
	rawCacheDir, _ := ec["cache_dir"].(string)
	persistent, _ := ec["persistent_cache"].(bool)

	cacheExternal := false
	if strings.TrimSpace(rawCacheDir) != "" {
		cacheExternal = isExternalStoragePath(rawCacheDir, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage)
	} else if managed {
		if !persistent {
			if rawTmp, ok := ec["tmp_dir"].(string); ok && strings.TrimSpace(rawTmp) != "" {
				cacheExternal = isExternalStoragePath(rawTmp, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage)
			} else if rawTmp, ok := ec["temp_dir"].(string); ok && strings.TrimSpace(rawTmp) != "" {
				cacheExternal = isExternalStoragePath(rawTmp, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage)
			} else {
				cacheExternal = isExternalStoragePath(cfg.Storage.OutputsRoot, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage)
			}
		} else {
			cacheExternal = isExternalStoragePath(cfg.Storage.OutputsRoot, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage)
		}
	}

	if hasDisk && rawDisk != nil && isZeroOrDisabledValue(rawDisk) {
		return SSDCacheCheck{
			Engine:  "splash",
			ModelID: m.ID,
			Status:  "ok",
			Message: "Splash disk cache explicitly disabled (max_cache_disk=0).",
		}
	}
	if managed && (!hasDisk || rawDisk == nil) {
		return SSDCacheCheck{
			Engine:  "splash",
			ModelID: m.ID,
			Status:  "ok",
			Message: "Managed Splash defaults to --max-cache-disk 0 with external temp/state isolation.",
		}
	}
	if managed {
		if !hasWrites || rawWrites == nil {
			return SSDCacheCheck{
				Engine:  "splash",
				ModelID: m.ID,
				Status:  "ok",
				Message: "Managed Splash enforces automatic --max-cache-disk-writes 50G wear cap.",
			}
		}
		if isPositiveCapValue(rawWrites) {
			return SSDCacheCheck{
				Engine:  "splash",
				ModelID: m.ID,
				Status:  "ok",
				Message: "Managed Splash has an explicit max_cache_disk_writes cap.",
			}
		}
		if cacheExternal {
			return SSDCacheCheck{
				Engine:  "splash",
				ModelID: m.ID,
				Status:  "ok",
				Message: "Managed Splash disk cache is isolated to external storage.",
			}
		}
		return SSDCacheCheck{
			Engine:         "splash",
			ModelID:        m.ID,
			Status:         "warn",
			Message:        "Managed Splash enables disk cache with unlimited writes (max_cache_disk_writes=0) on internal storage.",
			Recommendation: "Set max_cache_disk: \"0\", configure a daily write cap (e.g. max_cache_disk_writes: \"50G\"), or relocate outputs_root / cache_dir / tmp_dir to an external SSD.",
		}
	}

	// Attached (unmanaged) Splash service.
	if hasWrites && rawWrites != nil && isPositiveCapValue(rawWrites) {
		return SSDCacheCheck{
			Engine:  "splash",
			ModelID: m.ID,
			Status:  "ok",
			Message: "Attached Splash declares an explicit max_cache_disk_writes cap.",
		}
	}
	if cacheExternal {
		return SSDCacheCheck{
			Engine:  "splash",
			ModelID: m.ID,
			Status:  "ok",
			Message: "Attached Splash cache_dir is relocated to external storage.",
		}
	}
	if !hasDisk || rawDisk == nil {
		return SSDCacheCheck{
			Engine:         "splash",
			ModelID:        m.ID,
			Status:         "warn",
			Message:        "Attached Splash service does not record max_cache_disk; Splash may write prefix/KV disk cache to the internal SSD by default.",
			Recommendation: "Verify the external Splash server runs with --max-cache-disk 0 (or --max-cache-disk-writes 50G / external --cache-dir) and set max_cache_disk in models.yaml.",
		}
	}
	return SSDCacheCheck{
		Engine:         "splash",
		ModelID:        m.ID,
		Status:         "warn",
		Message:        "Attached Splash enables disk cache without a verified write cap or external SSD cache directory.",
		Recommendation: "Start Splash with --max-cache-disk 0, add --max-cache-disk-writes 50G, or move --cache-dir to an external SSD.",
	}
}

func checkOmlxSSDCache(cfg *config.TarmacConfig, m models.ModelSpec, home string) SSDCacheCheck {
	ec := m.EngineConfig
	args := extraArgsFromConfig(ec)
	baseURL, _ := ec["base_url"].(string)
	managed := strings.TrimSpace(baseURL) == ""

	// 1. Managed oMLX isolates --base-path under <outputs_root>/omlx-state/<port>.
	if managed && isExternalStoragePath(cfg.Storage.OutputsRoot, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage) {
		return SSDCacheCheck{
			Engine:  "omlx",
			ModelID: m.ID,
			Status:  "ok",
			Message: "Managed oMLX state and prefix/KV cache (--base-path) are isolated to external storage.",
		}
	}

	// 2. Explicit disable via engine_config or extra_args.
	for _, key := range []string{"max_cache_disk", "ssd_cache_max_size", "paged_ssd_cache_max_size", "enable_ssd_cache", "disk_cache"} {
		if raw, ok := ec[key]; ok && raw != nil && isZeroOrDisabledValue(raw) {
			return SSDCacheCheck{
				Engine:  "omlx",
				ModelID: m.ID,
				Status:  "ok",
				Message: fmt.Sprintf("oMLX disk cache explicitly disabled (%s).", key),
			}
		}
	}
	if hasFlagInArgs(args, "--no-cache", "--disable-cache", "--disable-ssd-cache", "--no-ssd-cache", "--no-disk-cache") {
		return SSDCacheCheck{
			Engine:  "omlx",
			ModelID: m.ID,
			Status:  "ok",
			Message: "oMLX disk cache explicitly disabled via CLI flag.",
		}
	}
	if v, ok := findFlagValueInArgs(args, "--max-cache-disk", "--paged-ssd-cache-max-size", "--ssd-cache-max-size"); ok && isZeroOrDisabledValue(v) {
		return SSDCacheCheck{
			Engine:  "omlx",
			ModelID: m.ID,
			Status:  "ok",
			Message: "oMLX disk cache explicitly set to 0 via CLI flag.",
		}
	}

	// 3. Explicit external cache directory or cap in engine_config / extra_args.
	for _, key := range []string{"cache_dir", "ssd_cache_dir", "paged_ssd_cache_dir", "base_path"} {
		if raw, ok := ec[key].(string); ok && isExternalStoragePath(raw, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage) {
			return SSDCacheCheck{
				Engine:  "omlx",
				ModelID: m.ID,
				Status:  "ok",
				Message: fmt.Sprintf("oMLX %s is relocated to external storage.", key),
			}
		}
	}
	if v, ok := findFlagValueInArgs(args, "--cache-dir", "--ssd-cache-dir", "--paged-ssd-cache-dir", "--base-path"); ok &&
		isExternalStoragePath(v, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage) {
		return SSDCacheCheck{
			Engine:  "omlx",
			ModelID: m.ID,
			Status:  "ok",
			Message: "oMLX cache/base directory is relocated to external storage via CLI flag.",
		}
	}
	for _, key := range []string{"max_cache_disk_writes", "paged_ssd_cache_max_size", "ssd_cache_max_size"} {
		if raw, ok := ec[key]; ok && raw != nil && isPositiveCapValue(raw) {
			return SSDCacheCheck{
				Engine:  "omlx",
				ModelID: m.ID,
				Status:  "ok",
				Message: fmt.Sprintf("oMLX disk cache has an explicit %s limit.", key),
			}
		}
	}
	if v, ok := findFlagValueInArgs(args, "--max-cache-disk-writes", "--paged-ssd-cache-max-size", "--ssd-cache-max-size"); ok && isPositiveCapValue(v) {
		return SSDCacheCheck{
			Engine:  "omlx",
			ModelID: m.ID,
			Status:  "ok",
			Message: "oMLX disk cache has an explicit CLI size/write limit.",
		}
	}

	// 4. Inspect oMLX settings.json if present (attached or custom settings_file).
	settingsPath := filepath.Join(home, ".omlx", "settings.json")
	if p, ok := ec["settings_file"].(string); ok && strings.TrimSpace(p) != "" {
		settingsPath = configuredPath(&m, "settings_file", settingsPath, home)
	} else if p, ok := ec["api_key_file"].(string); ok && strings.TrimSpace(p) != "" {
		settingsPath = configuredPath(&m, "api_key_file", settingsPath, home)
	}
	if doc := readJSONMap(settingsPath); doc != nil {
		if b, ok := doc["disable_ssd_cache"].(bool); ok && b {
			return SSDCacheCheck{
				Engine:  "omlx",
				ModelID: m.ID,
				Status:  "ok",
				Message: "oMLX settings.json disables SSD cache.",
			}
		}
		for _, key := range []string{"enable_ssd_cache", "ssd_cache_enabled", "paged_ssd_cache_max_size", "ssd_cache_max_size", "max_cache_size"} {
			if raw, ok := doc[key]; ok && raw != nil && isZeroOrDisabledValue(raw) {
				return SSDCacheCheck{
					Engine:  "omlx",
					ModelID: m.ID,
					Status:  "ok",
					Message: fmt.Sprintf("oMLX settings.json disables disk cache (%s).", key),
				}
			}
		}
		for _, key := range []string{"paged_ssd_cache_dir", "ssd_cache_dir", "cache_dir"} {
			if raw, ok := doc[key].(string); ok && isExternalStoragePath(raw, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage) {
				return SSDCacheCheck{
					Engine:  "omlx",
					ModelID: m.ID,
					Status:  "ok",
					Message: fmt.Sprintf("oMLX settings.json relocates %s to external storage.", key),
				}
			}
		}
		for _, key := range []string{"paged_ssd_cache_max_size", "ssd_cache_max_size", "max_cache_disk_writes"} {
			if raw, ok := doc[key]; ok && raw != nil && isPositiveCapValue(raw) {
				return SSDCacheCheck{
					Engine:  "omlx",
					ModelID: m.ID,
					Status:  "ok",
					Message: fmt.Sprintf("oMLX settings.json sets an explicit %s limit.", key),
				}
			}
		}
	}

	return SSDCacheCheck{
		Engine:         "omlx",
		ModelID:        m.ID,
		Status:         "warn",
		Message:        "oMLX enables SSD prefix/KV disk cache on internal storage by default without a verified cap or external cache directory.",
		Recommendation: "Configure external SSD outputs_root, move oMLX cache dir (ssd_cache_dir / --base-path) to an external SSD, set a cache size/write limit, or disable SSD caching.",
	}
}

func checkGenericDiskCacheEngine(cfg *config.TarmacConfig, engine string, m models.ModelSpec) SSDCacheCheck {
	ec := m.EngineConfig
	args := extraArgsFromConfig(ec)
	display := "Sushi"
	if engine == "mtplx" {
		display = "MTPLX"
	}

	for _, key := range []string{"max_cache_disk", "disk_cache", "kv_cache_disk", "session_cache", "prefix_cache", "enable_disk_cache", "disk_cache_size"} {
		if raw, ok := ec[key]; ok && raw != nil && isZeroOrDisabledValue(raw) {
			return SSDCacheCheck{
				Engine:  engine,
				ModelID: m.ID,
				Status:  "ok",
				Message: fmt.Sprintf("%s disk cache explicitly disabled (%s).", display, key),
			}
		}
	}
	if hasFlagInArgs(args, "--no-disk-cache", "--disable-disk-cache", "--no-kv-cache-disk", "--no-session-cache", "--no-prefix-cache", "--no-ssd-cache") {
		return SSDCacheCheck{
			Engine:  engine,
			ModelID: m.ID,
			Status:  "ok",
			Message: fmt.Sprintf("%s disk cache explicitly disabled via CLI flag.", display),
		}
	}
	if v, ok := findFlagValueInArgs(args, "--max-cache-disk", "--disk-cache-size", "--cache-size"); ok && isZeroOrDisabledValue(v) {
		return SSDCacheCheck{
			Engine:  engine,
			ModelID: m.ID,
			Status:  "ok",
			Message: fmt.Sprintf("%s disk cache set to 0 via CLI flag.", display),
		}
	}

	for _, key := range []string{"max_cache_disk_writes", "max_cache_writes", "disk_cache_limit", "cache_write_limit", "disk_cache_max_size"} {
		if raw, ok := ec[key]; ok && raw != nil && isPositiveCapValue(raw) {
			return SSDCacheCheck{
				Engine:  engine,
				ModelID: m.ID,
				Status:  "ok",
				Message: fmt.Sprintf("%s disk cache has an explicit %s limit.", display, key),
			}
		}
	}
	if v, ok := findFlagValueInArgs(args, "--max-cache-disk-writes", "--cache-write-limit", "--disk-cache-limit", "--disk-cache-max-size"); ok && isPositiveCapValue(v) {
		return SSDCacheCheck{
			Engine:  engine,
			ModelID: m.ID,
			Status:  "ok",
			Message: fmt.Sprintf("%s disk cache has an explicit CLI write/size limit.", display),
		}
	}

	for _, key := range []string{"cache_dir", "ssd_cache_dir", "kv_cache_dir", "session_cache_dir", "disk_cache_dir"} {
		if raw, ok := ec[key].(string); ok && isExternalStoragePath(raw, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage) {
			return SSDCacheCheck{
				Engine:  engine,
				ModelID: m.ID,
				Status:  "ok",
				Message: fmt.Sprintf("%s %s is relocated to external storage.", display, key),
			}
		}
	}
	if v, ok := findFlagValueInArgs(args, "--cache-dir", "--ssd-cache-dir", "--kv-cache-dir", "--session-cache-dir", "--disk-cache-dir"); ok &&
		isExternalStoragePath(v, cfg.Storage.ExternalRoot, cfg.Storage.UserStorage) {
		return SSDCacheCheck{
			Engine:  engine,
			ModelID: m.ID,
			Status:  "ok",
			Message: fmt.Sprintf("%s cache directory is relocated to external storage via CLI flag.", display),
		}
	}

	return SSDCacheCheck{
		Engine:         engine,
		ModelID:        m.ID,
		Status:         "warn",
		Message:        fmt.Sprintf("%s may enable prefix/session/KV disk caching on the internal SSD by default without an explicit cap or external cache directory.", display),
		Recommendation: fmt.Sprintf("Disable %s disk caching, configure an explicit write/size cap, or move its cache directory to an external SSD.", display),
	}
}

func checkSSDCacheWear(cfg *config.TarmacConfig, catalog *models.ModelCatalog, home string) []SSDCacheCheck {
	checks := []SSDCacheCheck{}
	seenEngine := map[string]bool{}

	if catalog != nil {
		for _, m := range catalog.Models {
			matched := matchKnownDiskCacheEngine(m)
			if matched == "" {
				continue
			}
			seenEngine[matched] = true
			switch matched {
			case "splash":
				checks = append(checks, checkSplashSSDCache(cfg, m))
			case "omlx":
				checks = append(checks, checkOmlxSSDCache(cfg, m, home))
			case "sushi", "mtplx":
				checks = append(checks, checkGenericDiskCacheEngine(cfg, matched, m))
			}
		}
	}

	// Detect local user-home installs of Sushi / MTPLX even if not yet listed as catalog models.
	for _, probe := range []struct {
		engine  string
		display string
		paths   []string
	}{
		{
			engine:  "sushi",
			display: "Sushi",
			paths: []string{
				filepath.Join(home, ".local", "bin", "sushi"),
				filepath.Join(home, ".sushi"),
			},
		},
		{
			engine:  "mtplx",
			display: "MTPLX",
			paths: []string{
				filepath.Join(home, ".local", "bin", "mtplx"),
				filepath.Join(home, ".mtplx"),
			},
		},
	} {
		if seenEngine[probe.engine] {
			continue
		}
		found := false
		for _, p := range probe.paths {
			if _, err := os.Stat(p); err == nil {
				found = true
				break
			}
		}
		if found {
			checks = append(checks, SSDCacheCheck{
				Engine:         probe.engine,
				Status:         "warn",
				Message:        fmt.Sprintf("Local %s installation detected; verify default SSD prefix/session/KV disk cache is disabled, capped, or relocated off the internal SSD.", probe.display),
				Recommendation: fmt.Sprintf("Disable %s disk cache, set a write/size cap, or move its cache directory to an external SSD.", probe.display),
			})
		}
	}

	return checks
}
