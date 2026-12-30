package adapters

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/parameters"
	"github.com/google/uuid"
)

// BuildDefaultRegistry registers all 13 real local engine adapters.
func BuildDefaultRegistry(cfg config.StorageConfig) *Registry {
	reg := NewRegistry()
	for _, a := range []EngineAdapter{
		NewLlamaCppAdapter(cfg),
		NewOmlxAdapter(cfg),
		NewH3MetalAdapter(cfg),
		NewFasterWhisperAdapter(cfg),
		NewQwen3TtsAdapter(cfg),
		NewPokkaTtsAdapter(cfg),
		NewH3cAppAdapter(cfg, ""),
		NewOllamaAdapter(cfg),
		NewLMStudioAdapter(cfg),
		NewStrataAdapter(cfg),
		NewSplashAdapter(cfg),
		NewComfyUIAdapter(cfg),
		NewOcrAdapter(cfg),
	} {
		_ = reg.Register(a)
	}
	return reg
}

// --- 1. llama.cpp Adapter ---

var (
	llamaReservedFlags = map[string]bool{
		"--host": true, "--port": true, "-m": true, "--model": true, "-a": true, "--alias": true,
	}
	llamaStructuredGroups = map[string]string{
		"-c": "ctx", "--ctx-size": "ctx",
		"-ngl": "ngl", "--n-gpu-layers": "ngl",
		"-np": "parallel", "--parallel": "parallel",
		"-md": "draft", "--model-draft": "draft", "--spec-draft-model": "draft",
	}
	llamaSingletonGroups = map[string]string{
		"--fit": "fit", "-fit": "fit", "--spec-type": "spec_type",
	}
)

func DefaultLlamaExecutable(home string) string {
	lib := filepath.Join(home, ".local", "lib")
	cur := filepath.Join(lib, "llama-current", "llama-server")
	if info, err := os.Stat(cur); err == nil && !info.IsDir() {
		return cur
	}
	if p, err := exec.LookPath("llama-server"); err == nil {
		return p
	}
	return filepath.Join(lib, "llama-b12631", "llama-server")
}

func ValidateServerBin(raw any, modelID string) (string, error) {
	text, ok := raw.(string)
	if !ok || text == "" || text != strings.TrimSpace(text) || strings.HasPrefix(text, "-") {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid server_bin path %q", modelID, text)}
	}
	for _, ch := range text {
		if ch < 32 || ch == 127 || ch == ' ' || ch == '\t' || strings.ContainsRune(";&|`$()<>\"'\\", ch) {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid server_bin path %q", modelID, text)}
		}
	}
	for _, part := range strings.Split(text, "/") {
		if part == ".." {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: server_bin must not contain '..': %q", modelID, text)}
		}
	}
	expanded := models.ExpandUser(text)
	if !filepath.IsAbs(expanded) {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: server_bin must be an absolute path: %q", modelID, text)}
	}
	resolved, err := filepath.EvalSymlinks(expanded)
	if err != nil {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: server_bin does not resolve to an existing file: %s", modelID, expanded)}
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: server_bin must be a regular file: %s", modelID, resolved)}
	}
	if st.Mode().Perm()&0o111 == 0 {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: server_bin is not executable: %s", modelID, resolved)}
	}
	return resolved, nil
}

func resolveGGUF(model models.ModelSpec, key string, projector, optional bool) (string, error) {
	modelPath := model.ExpandedPath()
	root := modelPath
	if st, err := os.Stat(modelPath); err == nil && !st.IsDir() {
		root = filepath.Dir(modelPath)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		resolvedRoot = filepath.Clean(root)
	}
	if raw, ok := model.EngineConfig[key]; ok && raw != nil {
		relStr, ok := raw.(string)
		if !ok || strings.TrimSpace(relStr) == "" {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s must be a relative GGUF path under %s", model.ID, key, root)}
		}
		if filepath.IsAbs(relStr) || strings.HasPrefix(relStr, "~") || strings.Contains(relStr, "..") {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s must stay within %s", model.ID, key, root)}
		}
		cand := filepath.Join(root, relStr)
		resolvedCand, err := filepath.EvalSymlinks(cand)
		if err != nil {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: set %s to one existing GGUF file under %s", model.ID, key, root)}
		}
		rel, rErr := filepath.Rel(resolvedRoot, resolvedCand)
		if rErr != nil || strings.HasPrefix(rel, "..") {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s escapes model directory %s", model.ID, key, root)}
		}
		st, sErr := os.Stat(resolvedCand)
		if sErr != nil || !st.Mode().IsRegular() || strings.ToLower(filepath.Ext(resolvedCand)) != ".gguf" {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: set %s to one existing GGUF file under %s", model.ID, key, root)}
		}
		return cand, nil
	}
	if optional {
		return "", nil
	}
	if st, err := os.Stat(modelPath); err == nil && !st.IsDir() && !projector {
		return modelPath, nil
	}
	entries, _ := os.ReadDir(root)
	var files []string
	for _, e := range entries {
		if e.IsDir() || strings.ToLower(filepath.Ext(e.Name())) != ".gguf" {
			continue
		}
		isMM := strings.HasPrefix(strings.ToLower(e.Name()), "mmproj")
		if isMM == projector {
			files = append(files, filepath.Join(root, e.Name()))
		}
	}
	sort.Strings(files)
	if projector && len(files) == 0 {
		return "", nil
	}
	if len(files) != 1 {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: set %s to one existing GGUF file under %s", model.ID, key, root)}
	}
	return files[0], nil
}

func prepareLlamaExtraArgs(modelID string, raw any, hasDraft bool) ([]string, map[string]bool, error) {
	if raw == nil {
		return nil, map[string]bool{}, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: extra_args must be a list of strings", modelID)}
	}
	args := make([]string, 0, len(items))
	seenGroups := map[string]bool{}
	seenSingletons := map[string]bool{}
	for _, item := range items {
		s, ok := item.(string)
		if !ok || s == "" || strings.ContainsRune(s, 0) {
			return nil, nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: extra_args entries must be non-empty strings", modelID)}
		}
		args = append(args, s)
		flag := ""
		if strings.HasPrefix(s, "-") {
			flag, _, _ = strings.Cut(s, "=")
		}
		if llamaReservedFlags[flag] {
			return nil, nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: extra_args cannot override managed flag %s", modelID, flag)}
		}
		if g, ok := llamaStructuredGroups[flag]; ok {
			if seenGroups[g] {
				return nil, nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: duplicate %s in extra_args", modelID, flag)}
			}
			seenGroups[g] = true
		}
		if sg, ok := llamaSingletonGroups[flag]; ok {
			if seenSingletons[sg] {
				return nil, nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: conflicting duplicate %s in extra_args", modelID, flag)}
			}
			seenSingletons[sg] = true
		}
	}
	if hasDraft && seenGroups["draft"] {
		return nil, nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: specify draft_model_file or -md/--model-draft/--spec-draft-model, not both", modelID)}
	}
	return args, seenGroups, nil
}

type LlamaCppAdapter struct {
	ManagedHTTPBase

	remoteMu        sync.Mutex
	remoteStates    map[string]*remoteLlamaState
	flights         map[string]*remoteStartFlight
	tcpProbeFn      func(ctx context.Context, addr string, timeout time.Duration) bool
	sendWoLFn       func(broadcastAddr string, packet []byte) error
	sshRunFn        func(ctx context.Context, args []string) (string, error)
	wolPollEvery    time.Duration
	wolRetryEvery   time.Duration
	healthPollEvery time.Duration
	probeTimeout    time.Duration
}

func NewLlamaCppAdapter(cfg config.StorageConfig) *LlamaCppAdapter {
	return &LlamaCppAdapter{
		ManagedHTTPBase: NewManagedHTTPBase(cfg, "llama_cpp", models.ModalityLLM, models.ModalityVLM),
		remoteStates:    map[string]*remoteLlamaState{},
		flights:         map[string]*remoteStartFlight{},
	}
}

func (a *LlamaCppAdapter) Start(ctx context.Context, model models.ModelSpec) error {
	if rawBase, exists := model.EngineConfig["base_url"]; exists && rawBase != nil {
		if s, ok := rawBase.(string); !ok || strings.TrimSpace(s) != "" {
			remoteCfg, err := ParseRemoteLlamaConfig(model)
			if err != nil {
				return err
			}
			return a.startRemote(ctx, model, remoteCfg)
		}
	}
	gguf, err := resolveGGUF(model, "model_file", false, false)
	if err != nil {
		return err
	}
	proj, err := resolveGGUF(model, "mmproj_file", true, false)
	if err != nil {
		return err
	}
	draft, err := resolveGGUF(model, "draft_model_file", false, true)
	if err != nil {
		return err
	}
	var bin string
	if sb, ok := model.EngineConfig["server_bin"]; ok && sb != nil {
		bin, err = ValidateServerBin(sb, model.ID)
		if err != nil {
			return err
		}
	} else if exe, ok := model.EngineConfig["executable"].(string); ok && exe != "" {
		bin = models.ExpandUser(exe)
	} else {
		home, _ := os.UserHomeDir()
		bin = DefaultLlamaExecutable(home)
	}
	extraArgs, seenGroups, err := prepareLlamaExtraArgs(model.ID, model.EngineConfig["extra_args"], draft != "")
	if err != nil {
		return err
	}
	portRes, err := ReserveManagedPort()
	if err != nil {
		return err
	}
	defer portRes.Release()

	args := []string{
		bin, "--host", "127.0.0.1", "--port", strconv.Itoa(portRes.Port),
		"--model", gguf, "--alias", model.ID,
	}
	if !seenGroups["ctx"] {
		ctxSize := 4096
		if v, ok := model.EngineConfig["context_size"].(int); ok && v > 0 {
			ctxSize = v
		}
		args = append(args, "--ctx-size", strconv.Itoa(ctxSize))
	}
	if !seenGroups["parallel"] {
		args = append(args, "--parallel", "1")
	}
	if !seenGroups["ngl"] {
		ngl := 99
		if v, ok := model.EngineConfig["gpu_layers"].(int); ok {
			ngl = v
		}
		args = append(args, "--n-gpu-layers", strconv.Itoa(ngl))
	}
	if proj != "" {
		args = append(args, "--mmproj", proj)
	}
	if draft != "" {
		args = append(args, "-md", draft)
	}
	args = append(args, extraArgs...)
	srv := &ChatServer{URL: fmt.Sprintf("http://127.0.0.1:%d", portRes.Port), Alias: model.ID}
	return a.StartManaged(ctx, model, srv, args, "", nil)
}

// --- 2. Splash Adapter (with 1.8.0 prefix cache & args validation) ---

var (
	splashKVFormats     = map[string]bool{"int8": true, "bf16": true, "nvfp4": true}
	splashLongFlagRe    = regexp.MustCompile(`^--[a-z0-9][a-z0-9-]*$`)
	splashUnsafeArgRe   = regexp.MustCompile(`[;|&` + "`" + `]|\$\(`)
	splashBoolFlags     = []string{"--allow-idle-sleep", "--announce-served-name", "--disable-ane", "--recalibrate-ane", "--strict-thinking"}
	splashReservedFlags = []string{
		"-h", "--help", "--api-key", "--binary", "--cache-dir", "--cache-history-spacing",
		"--host", "--max-cache-disk", "--max-cache-disk-writes", "--model", "--model-dir", "--no-webui", "--offline",
		"--persistent-cache", "--port", "--serve-record",
	}
	splashSizeRe  = regexp.MustCompile(`^(\d+(?:\.\d+)?)(K|M|G|KB|MB|GB|KIB|MIB|GIB)?$`)
	splashWholeRe = regexp.MustCompile(`^\d+$`)
	splashUnits   = map[string]int64{
		"K": 1024, "KB": 1024, "KIB": 1024,
		"M": 1024 * 1024, "MB": 1024 * 1024, "MIB": 1024 * 1024,
		"G": 1024 * 1024 * 1024, "GB": 1024 * 1024 * 1024, "GIB": 1024 * 1024 * 1024,
	}
)

const (
	defaultSplashMaxCacheDiskWrites = "50G"
	splashMinHistorySpacing         = 4096
	splashMaxContextTokens          = 1_048_576
	splashMaxNumberChars            = 64
)

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 32 || s[i] == 127 {
			return true
		}
	}
	return false
}

func matchFlagPrefix(flag string, candidates []string) string {
	for _, c := range candidates {
		if c == flag {
			return c
		}
	}
	for _, c := range candidates {
		if strings.HasPrefix(c, flag) {
			return c
		}
	}
	return ""
}

func validateSplashMemorySize(modelID, key string, val any, allowAuto, allowOff, allowZero bool) (string, error) {
	switch v := val.(type) {
	case bool:
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s cannot be a boolean", modelID, key)}
	case int:
		if allowZero && v == 0 {
			return "0", nil
		}
		if v < 1 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s must be positive", modelID, key)}
		}
		return strconv.Itoa(v), nil
	case int64:
		if allowZero && v == 0 {
			return "0", nil
		}
		if v < 1 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s must be positive", modelID, key)}
		}
		return strconv.FormatInt(v, 10), nil
	case string:
		if hasASCIIControl(v) {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s contains disallowed characters", modelID, key)}
		}
		s := strings.TrimSpace(v)
		if s == "" {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s cannot be empty", modelID, key)}
		}
		if allowZero && s == "0" {
			return "0", nil
		}
		low := strings.ToLower(s)
		if (allowAuto && low == "auto") || (allowOff && low == "off") {
			return low, nil
		}
		upper := strings.ToUpper(s)
		m := splashSizeRe.FindStringSubmatch(upper)
		if len(m) != 3 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash engine_config.%s %q", modelID, key, v)}
		}
		numPart, unit := m[1], m[2]
		mult := int64(1)
		if unit != "" {
			mult = splashUnits[unit]
		}
		if mult == 1 && strings.Contains(numPart, ".") {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash engine_config.%s %q", modelID, key, v)}
		}
		if len(numPart) > splashMaxNumberChars {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s %q is out of valid byte range", modelID, key, v)}
		}
		rat, ok := new(big.Rat).SetString(numPart)
		if !ok {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash engine_config.%s %q", modelID, key, v)}
		}
		rat.Mul(rat, new(big.Rat).SetInt64(mult))
		// Floor to integer byte count like int(Decimal(...) * multiplier)
		bytesInt := new(big.Int).Quo(rat.Num(), rat.Denom())
		if bytesInt.Sign() <= 0 || bytesInt.Cmp(big.NewInt(math.MaxInt64)) > 0 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s %q must be a positive byte size", modelID, key, v)}
		}
		return s, nil
	default:
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash engine_config.%s", modelID, key)}
	}
}

func validateSplashCacheHistorySpacing(modelID string, raw any) (string, error) {
	switch v := raw.(type) {
	case bool:
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing cannot be a boolean", modelID)}
	case int:
		if v < splashMinHistorySpacing || v > splashMaxContextTokens {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing must be between %d and %d tokens", modelID, splashMinHistorySpacing, splashMaxContextTokens)}
		}
		return strconv.Itoa(v), nil
	case int64:
		if v < splashMinHistorySpacing || v > splashMaxContextTokens {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing must be between %d and %d tokens", modelID, splashMinHistorySpacing, splashMaxContextTokens)}
		}
		return strconv.FormatInt(v, 10), nil
	case string:
		if hasASCIIControl(v) {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing contains disallowed characters", modelID)}
		}
		stripped := strings.TrimSpace(v)
		if stripped == "" {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing cannot be empty", modelID)}
		}
		upper := strings.ToUpper(stripped)
		numPart := upper
		mult := int64(1)
		if strings.HasSuffix(upper, "K") {
			numPart = upper[:len(upper)-1]
			mult = 1024
		} else if strings.HasSuffix(upper, "M") {
			numPart = upper[:len(upper)-1]
			mult = 1_000_000
		}
		if !splashWholeRe.MatchString(numPart) || len(numPart) > splashMaxNumberChars {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash engine_config.cache_history_spacing %q", modelID, v)}
		}
		n, err := strconv.ParseInt(numPart, 10, 64)
		if err != nil || n <= 0 || n > splashMaxContextTokens/mult+1 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing %q out of range", modelID, v)}
		}
		tokens := n * mult
		if tokens < splashMinHistorySpacing || tokens > splashMaxContextTokens {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing %q must be between 4K (%d) and %d tokens", modelID, v, splashMinHistorySpacing, splashMaxContextTokens)}
		}
		return upper, nil
	default:
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing must be a token count string or positive integer", modelID)}
	}
}

func validateCacheDirComponents(modelID, resolved, root, label string) error {
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash %s must stay inside %s: %s", modelID, label, root, resolved)}
	}
	cur := root
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash %s cannot be inspected: %v", modelID, label, err)}
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash %s contains an unresolvable symlink: %s", modelID, label, cur)}
		}
		if !fi.IsDir() {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash %s points to or traverses a non-directory: %s", modelID, label, cur)}
		}
	}
	return nil
}

func BuildSplashOptionArgs(model models.ModelSpec, externalRoot, outputsRoot string) ([]string, string, error) {
	cfg := model.EngineConfig
	var args []string
	emitted := map[string]bool{}
	add := func(flag, value string) {
		args = append(args, flag, value)
		emitted[flag] = true
	}

	maxCacheDisk := "0"
	if raw, ok := cfg["max_cache_disk"]; ok && raw != nil {
		v, err := validateSplashMemorySize(model.ID, "max_cache_disk", raw, true, false, true)
		if err != nil {
			return nil, "", err
		}
		maxCacheDisk = v
	}
	add("--max-cache-disk", maxCacheDisk)

	rawWrites, hasWrites := cfg["max_cache_disk_writes"]
	if maxCacheDisk == "0" {
		if hasWrites && rawWrites != nil {
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.max_cache_disk_writes requires a non-zero max_cache_disk", model.ID)}
		}
	} else {
		maxCacheDiskWrites := defaultSplashMaxCacheDiskWrites
		if hasWrites && rawWrites != nil {
			v, err := validateSplashMemorySize(model.ID, "max_cache_disk_writes", rawWrites, false, false, true)
			if err != nil {
				return nil, "", err
			}
			maxCacheDiskWrites = v
		}
		add("--max-cache-disk-writes", maxCacheDiskWrites)
	}

	persistentCache := false
	if raw, ok := cfg["persistent_cache"]; ok && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.persistent_cache must be a boolean", model.ID)}
		}
		persistentCache = b
	}
	cacheDirPath := ""
	rawCacheDir, hasCacheDir := cfg["cache_dir"]
	if persistentCache {
		if maxCacheDisk == "0" {
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.persistent_cache requires a non-zero max_cache_disk", model.ID)}
		}
		if hasCacheDir && rawCacheDir != nil {
			s, ok := rawCacheDir.(string)
			if !ok || hasASCIIControl(s) || splashUnsafeArgRe.MatchString(s) {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash engine_config.cache_dir", model.ID)}
			}
			stripped := strings.TrimSpace(s)
			if stripped == "" {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_dir cannot be empty", model.ID)}
			}
			for _, seg := range strings.Split(filepath.ToSlash(stripped), "/") {
				if seg == ".." {
					return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_dir cannot contain '..'", model.ID)}
				}
			}
			exp := models.ExpandUser(stripped)
			if !filepath.IsAbs(exp) {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_dir must be absolute", model.ID)}
			}
			extRoot, err := memory.ResolvePathWithParents(models.ExpandUser(externalRoot))
			if err != nil {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: cannot resolve external root: %v", model.ID, err)}
			}
			resolved, err := memory.ResolvePathWithParents(exp)
			if err != nil {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_dir could not be resolved: %v", model.ID, err)}
			}
			if err := validateCacheDirComponents(model.ID, resolved, extRoot, "engine_config.cache_dir"); err != nil {
				return nil, "", err
			}
			cacheDirPath = resolved
		} else {
			if model.ID == "" || model.ID == "." || model.ID == ".." || strings.ContainsAny(model.ID, `/\`) || hasASCIIControl(model.ID) {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid model ID for default splash prefix cache directory", model.ID)}
			}
			outputs, err := memory.ResolvePathWithParents(models.ExpandUser(outputsRoot))
			if err != nil {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: cannot resolve outputs root: %v", model.ID, err)}
			}
			base, err := memory.ResolvePathWithParents(filepath.Join(outputs, "splash-prefix-cache"))
			if err != nil {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: cannot resolve splash-prefix-cache base: %v", model.ID, err)}
			}
			candidate, err := memory.ResolvePathWithParents(filepath.Join(base, model.ID))
			if err != nil {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: cannot resolve default splash cache_dir: %v", model.ID, err)}
			}
			if err := validateCacheDirComponents(model.ID, candidate, base, "default prefix cache_dir"); err != nil {
				return nil, "", err
			}
			if err := validateCacheDirComponents(model.ID, candidate, outputs, "default prefix cache_dir"); err != nil {
				return nil, "", err
			}
			cacheDirPath = candidate
		}
		args = append(args, "--persistent-cache")
		emitted["--persistent-cache"] = true
		add("--cache-dir", cacheDirPath)
	} else if hasCacheDir && rawCacheDir != nil {
		return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_dir requires persistent_cache=true", model.ID)}
	}

	if raw, ok := cfg["cache_history_spacing"]; ok && raw != nil {
		spacing, err := validateSplashCacheHistorySpacing(model.ID, raw)
		if err != nil {
			return nil, "", err
		}
		if maxCacheDisk == "0" {
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.cache_history_spacing requires a non-zero max_cache_disk", model.ID)}
		}
		add("--cache-history-spacing", spacing)
	}
	if model.Source != nil && *model.Source == "splash" && model.IdleTTLSec > 0 {
		add("--idle-release", strconv.Itoa(int(model.IdleTTLSec)))
	}
	if v, ok := cfg["context_size"].(int); ok && v > 0 {
		add("--max-context", strconv.Itoa(v))
	}
	if v, ok := cfg["max_memory_gb"].(int); ok && v > 0 {
		add("--max-memory", strconv.FormatInt(int64(v)*1024*1024*1024, 10))
	} else if vf, ok := cfg["max_memory_gb"].(float64); ok && vf > 0 {
		add("--max-memory", strconv.FormatInt(int64(vf*1024*1024*1024), 10))
	}
	if raw, ok := cfg["kv_format"]; ok && raw != nil {
		s, ok := raw.(string)
		norm := strings.ToLower(strings.TrimSpace(s))
		if !ok || !splashKVFormats[norm] {
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash kv_format %v", model.ID, raw)}
		}
		add("--kv-format", norm)
	}
	for _, pair := range []struct {
		key      string
		flag     string
		allowOff bool
	}{
		{"ple_memory", "--ple-memory", true},
		{"expert_memory", "--expert-memory", true},
		{"sparse_kv_memory", "--sparse-kv-memory", false},
	} {
		if raw, ok := cfg[pair.key]; ok && raw != nil {
			v, err := validateSplashMemorySize(model.ID, pair.key, raw, true, pair.allowOff, false)
			if err != nil {
				return nil, "", err
			}
			add(pair.flag, v)
		}
	}
	if raw, ok := cfg["ple_file_cache"]; ok && raw != nil {
		switch v := raw.(type) {
		case bool:
			if v {
				add("--ple-file-cache", "on")
			} else {
				add("--ple-file-cache", "off")
			}
		case string:
			norm := strings.ToLower(strings.TrimSpace(v))
			if norm != "on" && norm != "off" {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid ple_file_cache %q", model.ID, v)}
			}
			add("--ple-file-cache", norm)
		default:
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid ple_file_cache", model.ID)}
		}
	}
	if raw, ok := cfg["extra_args"]; ok && raw != nil {
		items, ok := raw.([]any)
		if !ok {
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash extra_args must be a list of strings", model.ID)}
		}
		emittedList := make([]string, 0, len(emitted))
		for f := range emitted {
			emittedList = append(emittedList, f)
		}
		sort.Strings(emittedList)
		pendingFlag := ""
		for i, item := range items {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" || hasASCIIControl(s) || splashUnsafeArgRe.MatchString(s) || s == "-" || s == "--" {
				return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash extra_args[%d]", model.ID, i)}
			}
			if strings.HasPrefix(s, "-") {
				if pendingFlag != "" {
					return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash extra_args option %s requires a value", model.ID, pendingFlag)}
				}
				flag, inlineVal, hasEq := strings.Cut(s, "=")
				if !splashLongFlagRe.MatchString(flag) {
					return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash flag %q", model.ID, s)}
				}
				if res := matchFlagPrefix(flag, splashReservedFlags); res != "" {
					return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash extra_args cannot override managed option %s", model.ID, res)}
				}
				if conf := matchFlagPrefix(flag, emittedList); conf != "" {
					return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash extra_args conflicts with %s", model.ID, conf)}
				}
				if bf := matchFlagPrefix(flag, splashBoolFlags); bf != "" {
					if hasEq {
						return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: boolean flag %s does not accept a value", model.ID, bf)}
					}
				} else if hasEq {
					if strings.TrimSpace(inlineVal) == "" {
						return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: empty value for %s", model.ID, flag)}
					}
				} else {
					pendingFlag = flag
				}
				args = append(args, s)
			} else {
				if pendingFlag == "" {
					return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: unexpected positional arg %q", model.ID, s)}
				}
				pendingFlag = ""
				args = append(args, s)
			}
		}
		if pendingFlag != "" {
			return nil, "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash extra_args option %s requires a value", model.ID, pendingFlag)}
		}
	}
	return args, cacheDirPath, nil
}

type SplashAdapter struct {
	ManagedHTTPBase
	sessionKey string
}

func NewSplashAdapter(cfg config.StorageConfig) *SplashAdapter {
	buf := make([]byte, 24)
	_, _ = rand.Read(buf)
	sa := &SplashAdapter{
		ManagedHTTPBase: NewManagedHTTPBase(cfg, "splash", models.ModalityLLM, models.ModalityVLM),
		sessionKey:      base64.RawURLEncoding.EncodeToString(buf),
	}
	sa.ReadyEndpoint = "/v1/models"
	// Startup logs are redacted and bounded (head 1KB + tail 1KB) via FormatStartupLog before surfacing.
	sa.IncludeStartupLog = true
	sa.HeadersFn = sa.splashHeaders
	sa.ReadyFn = sa.splashReady
	return sa
}

func (a *SplashAdapter) splashHeaders(model models.ModelSpec, _ *ChatServer) (map[string]string, error) {
	keyFile := "~/.omlx/settings.json"
	if k, ok := model.EngineConfig["api_key_file"].(string); ok && k != "" {
		keyFile = k
	}
	hdrs := memory.AuthHeaders(keyFile)
	if len(hdrs) > 0 {
		return hdrs, nil
	}
	_, hasKeyFile := model.EngineConfig["api_key_file"]
	if managed, _ := model.EngineConfig["managed"].(bool); managed && !hasKeyFile {
		return map[string]string{"Authorization": "Bearer " + a.sessionKey}, nil
	}
	if model.Allocation == "coop_active" && !hasKeyFile {
		return map[string]string{}, nil
	}
	return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: could not read a valid Splash API key from %s", model.ID, keyFile)}
}

func (a *SplashAdapter) splashReady(ctx context.Context, model models.ModelSpec, srv *ChatServer) (bool, error) {
	if srv.Proc != nil {
		if exited, _ := srv.Proc.Exited(); exited {
			return false, nil
		}
	}
	hdrs, err := a.splashHeaders(model, srv)
	if err != nil {
		return false, err
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/models", nil)
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := memory.LoopbackClient(5 * time.Second).Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return false, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: Splash rejected authentication (HTTP %d)", model.ID, resp.StatusCode), UpstreamStatus: resp.StatusCode}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, nil
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return false, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid Splash model discovery response", model.ID)}
	}
	for _, item := range payload.Data {
		if item.ID == srv.Alias {
			return true, nil
		}
	}
	return false, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: configured Splash model is absent at %s", model.ID, srv.URL)}
}

func resolveIsolatedDir(modelID, key string, raw any) (string, error) {
	s, ok := raw.(string)
	if !ok || hasASCIIControl(s) || splashUnsafeArgRe.MatchString(s) {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid splash engine_config.%s", modelID, key)}
	}
	stripped := strings.TrimSpace(s)
	if stripped == "" {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s cannot be empty", modelID, key)}
	}
	for _, seg := range strings.Split(filepath.ToSlash(stripped), "/") {
		if seg == ".." {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s cannot contain '..'", modelID, key)}
		}
	}
	exp := models.ExpandUser(stripped)
	if !filepath.IsAbs(exp) {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s must be absolute", modelID, key)}
	}
	resolved, err := memory.ResolvePathWithParents(exp)
	if err != nil {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s could not be resolved: %v", modelID, key, err)}
	}
	if fi, err := os.Stat(resolved); err == nil && !fi.IsDir() {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: splash engine_config.%s must be a directory", modelID, key)}
	}
	if err := os.MkdirAll(resolved, 0o755); err != nil {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: cannot create splash engine_config.%s: %v", modelID, key, err)}
	}
	return resolved, nil
}

func (a *SplashAdapter) splashProcessEnv(model models.ModelSpec, apiKey string) (map[string]string, error) {
	cfg := model.EngineConfig
	var homeDir string
	if raw, ok := cfg["home_dir"]; ok && raw != nil {
		var err error
		homeDir, err = resolveIsolatedDir(model.ID, "home_dir", raw)
		if err != nil {
			return nil, err
		}
	} else if raw, ok := cfg["state_dir"]; ok && raw != nil {
		var err error
		homeDir, err = resolveIsolatedDir(model.ID, "state_dir", raw)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		homeDir, err = a.OutputDirectory("splash-state")
		if err != nil {
			return nil, err
		}
	}

	var tmpDir string
	if raw, ok := cfg["tmp_dir"]; ok && raw != nil {
		var err error
		tmpDir, err = resolveIsolatedDir(model.ID, "tmp_dir", raw)
		if err != nil {
			return nil, err
		}
	} else if raw, ok := cfg["temp_dir"]; ok && raw != nil {
		var err error
		tmpDir, err = resolveIsolatedDir(model.ID, "temp_dir", raw)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		tmpDir, err = a.OutputDirectory("tmp")
		if err != nil {
			return nil, err
		}
	}

	return map[string]string{
		"SPLASH_API_KEY":          apiKey,
		"PYTHONDONTWRITEBYTECODE": "1",
		"HOME":                    homeDir,
		"TMPDIR":                  tmpDir,
		"TMP":                     tmpDir,
		"TEMP":                    tmpDir,
		"TEMPDIR":                 tmpDir,
	}, nil
}

func (a *SplashAdapter) Start(ctx context.Context, model models.ModelSpec) error {
	cfg := model.EngineConfig
	alias := model.ID
	if rm, ok := cfg["remote_model"].(string); ok && rm != "" {
		alias = rm
	}
	if managed, _ := cfg["managed"].(bool); !managed {
		baseURL := "http://127.0.0.1:8000"
		if u, ok := cfg["base_url"].(string); ok && u != "" {
			baseURL = u
		}
		origin, err := LoopbackOrigin(baseURL, model)
		if err != nil {
			return err
		}
		srv := &ChatServer{URL: origin, Alias: alias}
		ok, err := a.splashReady(ctx, model, srv)
		if err != nil {
			return err
		}
		if !ok {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: attached Splash is unavailable at %s", model.ID, srv.URL)}
		}
		a.setServer(model.ID, srv)
		return nil
	}

	installDir := models.ExpandUser("~/.local/lib/splash-current")
	if raw, ok := cfg["installation"].(string); ok && raw != "" {
		installDir = models.ExpandUser(raw)
	}
	prepared := model.ExpandedPath()
	if raw, ok := cfg["prepared_model_path"].(string); ok && raw != "" {
		prepared = models.ExpandUser(raw)
	}
	if _, err := os.Stat(filepath.Join(prepared, "model.json")); err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: set prepared_model_path to a model assembly created by installed Splash: %s", model.ID, prepared)}
	}
	optArgs, cacheDir, err := BuildSplashOptionArgs(model, a.StorageCfg.ExternalRoot, a.StorageCfg.OutputsRoot)
	if err != nil {
		return err
	}
	portRes, err := ReserveManagedPort()
	if err != nil {
		return err
	}
	defer portRes.Release()

	srv := &ChatServer{URL: fmt.Sprintf("http://127.0.0.1:%d", portRes.Port), Alias: alias}
	hdrs, err := a.splashHeaders(model, srv)
	if err != nil {
		return err
	}
	key := strings.TrimPrefix(hdrs["Authorization"], "Bearer ")
	procEnv, err := a.splashProcessEnv(model, key)
	if err != nil {
		return err
	}
	if cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0o755)
	}
	pyBin := filepath.Join(installDir, "python", "bin", "python3")
	var args []string
	cwd := installDir
	if _, err := os.Stat(pyBin); err == nil {
		args = []string{
			pyBin, "-m", "server.server", prepared, "--model", alias,
			"--host", "127.0.0.1", "--port", strconv.Itoa(portRes.Port),
			"--binary", filepath.Join(installDir, "engine", "splash"), "--no-webui",
		}
	} else {
		bin, lErr := exec.LookPath("splash")
		if lErr != nil {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: install Splash to serve this model", model.ID)}
		}
		args = []string{
			bin, "serve", "--model", alias, "--model-dir", prepared, "--offline",
			"--host", "127.0.0.1", "--port", strconv.Itoa(portRes.Port), "--no-webui",
		}
		cwd = prepared
	}
	args = append(args, optArgs...)
	return a.StartManaged(ctx, model, srv, args, cwd, procEnv)
}

// --- 3. oMLX Adapter ---

type OmlxAdapter struct {
	ManagedHTTPBase
}

func NewOmlxAdapter(cfg config.StorageConfig) *OmlxAdapter {
	oa := &OmlxAdapter{
		ManagedHTTPBase: NewManagedHTTPBase(cfg, "omlx", models.ModalityLLM, models.ModalityVLM),
	}
	oa.HeadersFn = func(model models.ModelSpec, srv *ChatServer) (map[string]string, error) {
		if srv.Proc != nil {
			return map[string]string{}, nil
		}
		if readKey, ok := model.EngineConfig["read_api_key"].(bool); ok && !readKey {
			return map[string]string{}, nil
		}
		keyPath := "~/.omlx/settings.json"
		if k, ok := model.EngineConfig["api_key_file"].(string); ok && k != "" {
			keyPath = k
		} else if k, ok := model.EngineConfig["settings_file"].(string); ok && k != "" {
			keyPath = k
		}
		return memory.AuthHeaders(keyPath), nil
	}
	return oa
}

func (a *OmlxAdapter) Start(ctx context.Context, model models.ModelSpec) error {
	alias := filepath.Base(model.Path)
	if al, ok := model.EngineConfig["alias"].(string); ok && al != "" {
		alias = al
	}
	if rawURL, ok := model.EngineConfig["base_url"].(string); ok && rawURL != "" {
		origin, err := LoopbackOrigin(rawURL, model)
		if err != nil {
			return err
		}
		srv := &ChatServer{URL: origin, Alias: alias}
		if err := a.WaitReady(ctx, model, srv); err != nil {
			return err
		}
		a.setServer(model.ID, srv)
		return nil
	}
	modelPath := model.ExpandedPath()
	if st, err := os.Stat(modelPath); err != nil || !st.IsDir() {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: oMLX model directory not found: %s", model.ID, model.Path)}
	}
	root := filepath.Dir(modelPath)
	if md, ok := model.EngineConfig["model_dir"].(string); ok && md != "" {
		root = models.ExpandUser(md)
	}
	portRes, err := ReserveManagedPort()
	if err != nil {
		return err
	}
	defer portRes.Release()
	stateDir, err := a.OutputDirectory(fmt.Sprintf("omlx-state/%d", portRes.Port))
	if err != nil {
		return err
	}
	if ctxSize, ok := model.EngineConfig["context_size"].(int); ok && ctxSize > 0 {
		settingsPath := filepath.Join(stateDir, "model_settings.json")
		doc := map[string]any{"version": 1, "models": map[string]any{}}
		if raw, err := os.ReadFile(settingsPath); err == nil {
			_ = json.Unmarshal(raw, &doc)
		}
		mods, _ := doc["models"].(map[string]any)
		if mods == nil {
			mods = map[string]any{}
			doc["models"] = mods
		}
		entry, _ := mods[alias].(map[string]any)
		if entry == nil {
			entry = map[string]any{}
			mods[alias] = entry
		}
		entry["max_context_window"] = ctxSize
		b, _ := json.Marshal(doc)
		_ = os.WriteFile(settingsPath, b, 0o644)
	}
	exe := models.ExpandUser("~/.omlx/bin/omlx")
	if e, ok := model.EngineConfig["executable"].(string); ok && e != "" {
		exe = models.ExpandUser(e)
	}
	args := []string{
		exe, "serve", "--host", "127.0.0.1", "--port", strconv.Itoa(portRes.Port),
		"--model-dir", root, "--base-path", stateDir, "--no-hf-cache", "--max-concurrent-requests", "1",
	}
	tmpEnv, err := a.externalTempEnv()
	if err != nil {
		return err
	}
	return a.StartManaged(ctx, model, &ChatServer{URL: fmt.Sprintf("http://127.0.0.1:%d", portRes.Port), Alias: alias}, args, "", tmpEnv)
}

func (a *OmlxAdapter) Stop(ctx context.Context, model models.ModelSpec) error {
	srv := a.getServer(model.ID)
	if srv == nil {
		return nil
	}
	if srv.Proc == nil {
		hdrs, _ := a.headers(model, srv)
		req, _ := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("%s/v1/models/%s/unload", srv.URL, url.PathEscape(srv.Alias)), nil)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := memory.LoopbackClient(30 * time.Second).Do(req)
		if err != nil {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: oMLX unload failed at %s: %v", model.ID, srv.URL, err)}
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode != 404 {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: oMLX unload returned HTTP %d", model.ID, resp.StatusCode), UpstreamStatus: resp.StatusCode}
		}
	}
	return a.ManagedHTTPBase.Stop(ctx, model)
}

// --- 4. Strata Adapter ---

type StrataAdapter struct {
	ManagedHTTPBase
	mu      sync.Mutex
	tmpDirs map[string]string
}

func NewStrataAdapter(cfg config.StorageConfig) *StrataAdapter {
	return &StrataAdapter{
		ManagedHTTPBase: NewManagedHTTPBase(cfg, "strata", models.ModalityLLM, models.ModalityVLM),
		tmpDirs:         map[string]string{},
	}
}

func (a *StrataAdapter) Start(ctx context.Context, model models.ModelSpec) error {
	cfg := model.EngineConfig
	if rawURL, ok := cfg["base_url"].(string); ok && rawURL != "" {
		origin, err := LoopbackOrigin(rawURL, model)
		if err != nil {
			return err
		}
		alias := model.ID
		if mn, ok := cfg["model_name"].(string); ok && mn != "" {
			alias = mn
		}
		srv := &ChatServer{URL: origin, Alias: alias}
		if err := a.WaitReady(ctx, model, srv); err != nil {
			return err
		}
		a.setServer(model.ID, srv)
		return nil
	}
	controlDir := "/Applications/Strata.app/Contents/Resources/control"
	var settings map[string]any
	if cf, ok := cfg["config_file"].(string); ok && cf != "" {
		raw, err := os.ReadFile(models.ExpandUser(cf))
		if err != nil {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: could not read Strata config at %s", model.ID, cf)}
		}
		raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
		if err := json.Unmarshal(raw, &settings); err != nil {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid Strata config at %s", model.ID, cf)}
		}
	} else {
		var binaries []string
		if strings.ToLower(filepath.Ext(model.ExpandedPath())) == ".strata" {
			homeDir, _ := os.UserHomeDir()
			binaries, _ = filepath.Glob(filepath.Join(homeDir, ".local", "share", "strata", "components", "shapes", "*", "engine", "*", "strata-inkling"))
		} else {
			binaries, _ = filepath.Glob(filepath.Join(filepath.Dir(controlDir), "engine-bundle", "*", "strata"))
		}
		sort.Strings(binaries)
		if len(binaries) == 0 {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: install the Strata engine for %s", model.ID, filepath.Ext(model.ExpandedPath()))}
		}
		settings = map[string]any{
			"exe":       binaries[len(binaries)-1],
			"args":      []string{"--native", model.ExpandedPath()},
			"tokenizer": filepath.Dir(model.ExpandedPath()),
			"cwd":       controlDir,
			"backend":   "metal",
		}
	}
	portRes, err := ReserveManagedPort()
	if err != nil {
		return err
	}
	defer portRes.Release()
	logsDir, err := a.OutputDirectory("logs")
	if err != nil {
		return err
	}
	tmpBase, err := a.OutputDirectory("tmp")
	if err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(tmpBase, "strata-*")
	if err != nil {
		return err
	}
	for _, k := range []string{"before_load", "mcp_config", "api_key", "slot_save_path", "shared_path"} {
		delete(settings, k)
	}
	alias := model.ID
	if mn, ok := cfg["model_name"].(string); ok && mn != "" {
		alias = mn
	} else if mn, ok := settings["model_name"].(string); ok && mn != "" {
		alias = mn
	}
	settings["model_name"] = alias
	settings["host"] = "127.0.0.1"
	settings["port"] = portRes.Port
	settings["log"] = filepath.Join(logsDir, "strata-engine-"+filepath.Base(tmpDir)+".log")
	settings["open_browser"] = false
	cfgPath := filepath.Join(tmpDir, "config.json")
	b, _ := json.Marshal(settings)
	_ = os.WriteFile(cfgPath, b, 0o644)

	polyRoot, _ := cfg["polystrata_root"].(string)
	control := controlDir
	pyBin := filepath.Join(control, "python", "bin", "python3.12")
	if polyRoot != "" {
		control = models.ExpandUser(polyRoot)
		pyBin = filepath.Join(control, ".venv", "bin", "python")
	}
	args := []string{
		pyBin, filepath.Join(control, "serve", "server.py"),
		"--engine", "strata", "--config", cfgPath, "--host", "127.0.0.1",
		"--port", strconv.Itoa(portRes.Port), "--idle-unload", "600",
	}
	if polyRoot == "" {
		args = append(args, "--no-api-key", "--offline")
	}
	if err := a.StartManaged(ctx, model, &ChatServer{URL: fmt.Sprintf("http://127.0.0.1:%d", portRes.Port), Alias: alias}, args, control, map[string]string{
		"PYTHONPATH":              control,
		"PYTHONDONTWRITEBYTECODE": "1",
	}); err != nil {
		_ = os.RemoveAll(tmpDir)
		return err
	}
	a.mu.Lock()
	a.tmpDirs[model.ID] = tmpDir
	a.mu.Unlock()
	return nil
}

func (a *StrataAdapter) Stop(ctx context.Context, model models.ModelSpec) error {
	err := a.ManagedHTTPBase.Stop(ctx, model)
	a.mu.Lock()
	if d, ok := a.tmpDirs[model.ID]; ok {
		delete(a.tmpDirs, model.ID)
		_ = os.RemoveAll(d)
	}
	a.mu.Unlock()
	return err
}

// --- 5 & 6. Ollama & LM Studio Adapters ---

type LocalServiceAdapter struct {
	ManagedHTTPBase
	port int
}

func NewOllamaAdapter(cfg config.StorageConfig) *LocalServiceAdapter {
	a := &LocalServiceAdapter{
		ManagedHTTPBase: NewManagedHTTPBase(cfg, "ollama", models.ModalityLLM, models.ModalityVLM),
		port:            11434,
	}
	a.ReadyEndpoint = "/v1/models"
	return a
}

func NewLMStudioAdapter(cfg config.StorageConfig) *LocalServiceAdapter {
	a := &LocalServiceAdapter{
		ManagedHTTPBase: NewManagedHTTPBase(cfg, "lmstudio", models.ModalityLLM, models.ModalityVLM),
		port:            1234,
	}
	a.ReadyEndpoint = "/v1/models"
	return a
}

func (a *LocalServiceAdapter) Start(ctx context.Context, model models.ModelSpec) error {
	alias, _ := model.EngineConfig["alias"].(string)
	if alias == "" {
		alias = model.ID
	}
	srv := &ChatServer{URL: fmt.Sprintf("http://127.0.0.1:%d", a.port), Alias: alias}
	ok, err := a.ready(ctx, model, srv)
	if err != nil || !ok {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: start the local %s server on port %d", model.ID, a.AdapterName, a.port)}
	}
	if a.AdapterName == "ollama" {
		b, _ := json.Marshal(map[string]any{"model": alias, "keep_alive": "5m", "stream": false})
		req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/generate", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		resp, err := memory.LoopbackClient(180 * time.Second).Do(req)
		if err != nil || resp.StatusCode >= 300 {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return &models.AdapterOperationError{Msg: fmt.Sprintf("Ollama %s load failed", alias)}
		}
		_ = resp.Body.Close()
	} else {
		if err := runLMSCommand(ctx, "load", alias); err != nil {
			return err
		}
	}
	a.setServer(model.ID, srv)
	return nil
}

func (a *LocalServiceAdapter) Stop(ctx context.Context, model models.ModelSpec) error {
	if srv := a.getServer(model.ID); srv != nil {
		if a.AdapterName == "ollama" {
			b, _ := json.Marshal(map[string]any{"model": srv.Alias, "keep_alive": 0, "stream": false})
			req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/generate", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			if resp, err := memory.LoopbackClient(30 * time.Second).Do(req); err == nil {
				_ = resp.Body.Close()
			}
		} else {
			_ = runLMSCommand(ctx, "unload", srv.Alias)
		}
	}
	return a.ManagedHTTPBase.Stop(ctx, model)
}

func runLMSCommand(ctx context.Context, action, alias string) error {
	if strings.HasPrefix(alias, "-") {
		return &models.AdapterOperationError{Msg: "Invalid LM Studio model identifier"}
	}
	bin, err := exec.LookPath("lms")
	if err != nil {
		bin = models.ExpandUser("~/.lmstudio/bin/lms")
	}
	args := []string{action, alias}
	if action == "load" {
		args = append(args, "--identifier", alias)
	}
	tctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	if err := exec.CommandContext(tctx, bin, args...).Run(); err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("lms %s failed for %s", action, alias)}
	}
	return nil
}

// --- 7. H3Metal Image Adapter ---

var denoisingRe = regexp.MustCompile(`denoising\s+(\d+)/(\d+)`)

type H3MetalAdapter struct {
	CommandBase
}

func NewH3MetalAdapter(cfg config.StorageConfig) *H3MetalAdapter {
	return &H3MetalAdapter{CommandBase: NewCommandBase(cfg, "h3metal", models.ModalityImage)}
}

func (a *H3MetalAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	dir, err := a.OutputDirectory("images")
	if err != nil {
		return models.InvokeResult{}, err
	}
	stem := uuid.New().String()
	dest := filepath.Join(dir, stem+".png")
	exe := models.ExpandUser("~/.local/bin/h3metal")
	if e, ok := model.EngineConfig["executable"].(string); ok && e != "" {
		exe = models.ExpandUser(e)
	}
	size := "2048x2048"
	if s, ok := req.Payload["size"].(string); ok && s != "" {
		size = s
	}
	count := 1
	switch v := req.Payload["n"].(type) {
	case float64:
		count = int(v)
	case int:
		count = v
	}
	if count < 1 {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: n must be positive", model.ID)}
	}
	modelArg := model.ExpandedPath()
	if m, ok := model.EngineConfig["model"].(string); ok && m != "" {
		modelArg = models.ExpandUser(m)
	}
	args := []string{exe, "generate", "-p", fmt.Sprintf("%v", req.Payload["prompt"]), "-s", size, "-o", dest, "--model", modelArg}
	for _, pair := range [][2]string{{"seed", "--seed"}, {"steps", "--steps"}, {"min_area", "--min-area"}} {
		if v, ok := req.Payload[pair[0]]; ok && v != nil {
			args = append(args, pair[1], fmt.Sprintf("%v", v))
		}
	}
	rawRefs := req.Payload["image"]
	if rawRefs == nil {
		rawRefs = req.Payload["reference_paths"]
	}
	switch refs := rawRefs.(type) {
	case string:
		if strings.TrimSpace(refs) != "" {
			args = append(args, "-i", refs)
		}
	case []string:
		for _, r := range refs {
			if strings.TrimSpace(r) != "" {
				args = append(args, "-i", r)
			}
		}
	case []any:
		for _, r := range refs {
			if s, ok := r.(string); ok && strings.TrimSpace(s) != "" {
				args = append(args, "-i", s)
			}
		}
	}
	paths := []string{dest}
	if count > 1 {
		args = append(args, "-n", strconv.Itoa(count))
		var seed int64
		if rawSeed, ok := req.Payload["seed"]; ok && rawSeed != nil {
			seed, _ = strconv.ParseInt(fmt.Sprintf("%v", rawSeed), 10, 64)
		} else {
			nBig, _ := rand.Int(rand.Reader, big.NewInt(1<<31))
			seed = nBig.Int64()
			args = append(args, "--seed", strconv.FormatInt(seed, 10))
		}
		paths = make([]string, count)
		for i := range count {
			paths[i] = filepath.Join(dir, fmt.Sprintf("%s_%d.png", stem, seed+int64(i)))
		}
	}
	started := time.Now()
	if progress != nil {
		z := 0.0
		ph := "loading image model"
		progress(&z, &ph)
	}
	lastStep, imgIdx := 0, 0
	var onOut func([]byte)
	if progress != nil {
		onOut = func(chunk []byte) {
			for _, m := range denoisingRe.FindAllSubmatch(chunk, -1) {
				cur, _ := strconv.Atoi(string(m[1]))
				tot, _ := strconv.Atoi(string(m[2]))
				if cur < lastStep || (cur == tot && tot == 1 && lastStep == 1) {
					imgIdx++
				}
				lastStep = cur
				frac := (float64(imgIdx) + float64(cur)/float64(max(1, tot))) / float64(count)
				if frac > 0.99 {
					frac = 0.99
				}
				ph := fmt.Sprintf("denoising %d/%d", cur, tot)
				progress(&frac, &ph)
			}
		}
	}
	if _, err := a.RunCommand(ctx, model, args, nil, onOut); err != nil {
		for _, p := range paths {
			_ = os.Remove(p)
		}
		return models.InvokeResult{}, err
	}
	var width, height uint32
	data := make([]map[string]any, 0, len(paths))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) < 24 || !bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) || string(raw[12:16]) != "IHDR" {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid PNG output at %s", model.ID, p)}
		}
		width = binary.BigEndian.Uint32(raw[16:20])
		height = binary.BigEndian.Uint32(raw[20:24])
		item := map[string]any{"path": p}
		if req.Payload["response_format"] == "b64_json" {
			item["b64_json"] = base64.StdEncoding.EncodeToString(raw)
		}
		data = append(data, item)
	}
	return models.InvokeResult{Data: map[string]any{
		"data":        data,
		"size":        fmt.Sprintf("%dx%d", width, height),
		"elapsed_sec": time.Since(started).Seconds(),
	}}, nil
}

// --- 8. ComfyUI Adapter (with isolated sqlite:///:memory: DB) ---

type ComfyUIAdapter struct {
	ManagedHTTPBase
}

func NewComfyUIAdapter(cfg config.StorageConfig) *ComfyUIAdapter {
	ca := &ComfyUIAdapter{
		ManagedHTTPBase: NewManagedHTTPBase(cfg, "comfyui", models.ModalityImage, models.ModalityVideo),
	}
	ca.ReadyEndpoint = "/system_stats"
	ca.ReadyFn = func(ctx context.Context, _ models.ModelSpec, srv *ChatServer) (bool, error) {
		if srv.Proc == nil {
			return false, nil
		}
		if exited, _ := srv.Proc.Exited(); exited {
			return false, nil
		}
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/system_stats", nil)
		resp, err := memory.LoopbackClient(2 * time.Second).Do(req)
		if err != nil {
			return false, nil
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return false, nil
		}
		var doc struct {
			System struct {
				Argv []string `json:"argv"`
			} `json:"system"`
		}
		if json.NewDecoder(resp.Body).Decode(&doc) != nil {
			return false, nil
		}
		for _, arg := range doc.System.Argv {
			if arg == srv.UserDir {
				return true, nil
			}
		}
		return false, nil
	}
	return ca
}

func (a *ComfyUIAdapter) Start(ctx context.Context, model models.ModelSpec) error {
	home := models.ExpandUser("~/AI/ComfyUI")
	if raw, ok := model.EngineConfig["installation"].(string); ok && raw != "" {
		home = models.ExpandUser(raw)
	}
	extraPaths := filepath.Join(home, "extra_model_paths.yaml")
	if raw, ok := model.EngineConfig["extra_model_paths"].(string); ok && raw != "" {
		extraPaths = models.ExpandUser(raw)
	}
	if _, err := os.Stat(extraPaths); err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI needs %s", model.ID, extraPaths)}
	}
	portRes, err := ReserveManagedPort()
	if err != nil {
		return err
	}
	defer portRes.Release()
	userDir, err := a.OutputDirectory("tmp/comfyui-user/" + uuid.New().String())
	if err != nil {
		return err
	}
	outDir, _ := a.OutputDirectory("comfyui")
	tmpDir, _ := a.OutputDirectory("tmp/comfyui")
	inDir, _ := a.OutputDirectory("tmp/comfyui-in")
	args := []string{
		filepath.Join(home, ".venv", "bin", "python"), filepath.Join(home, "main.py"),
		"--listen", "127.0.0.1", "--port", strconv.Itoa(portRes.Port),
		"--extra-model-paths-config", extraPaths,
		"--models-directory", model.ExpandedPath(),
		"--output-directory", outDir,
		"--temp-directory", tmpDir,
		"--input-directory", inDir,
		"--user-directory", userDir,
		"--database-url", "sqlite:///:memory:",
		"--disable-api-nodes", "--disable-all-custom-nodes",
	}
	if rawNodes, ok := model.EngineConfig["whitelist_custom_nodes"]; ok && rawNodes != nil {
		nodes, ok := rawNodes.([]any)
		if !ok {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: whitelist_custom_nodes must be a list of node folder names", model.ID)}
		}
		var validNodes []string
		for _, n := range nodes {
			s, ok := n.(string)
			if !ok || s == "" || s == "." || s == ".." || strings.HasPrefix(s, "-") ||
				strings.ContainsAny(s, `/\`) || hasASCIIControl(s) || filepath.Base(s) != s {
				return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: whitelist_custom_nodes must contain valid node folder names (got %v)", model.ID, n)}
			}
			validNodes = append(validNodes, s)
		}
		if len(validNodes) > 0 {
			args = append(args, "--whitelist-custom-nodes")
			args = append(args, validNodes...)
		}
	}
	srv := &ChatServer{URL: fmt.Sprintf("http://127.0.0.1:%d", portRes.Port), Alias: model.ID, UserDir: userDir}
	return a.StartManaged(ctx, model, srv, args, home, map[string]string{
		"PYTHONDONTWRITEBYTECODE":     "1",
		"PYTORCH_ENABLE_MPS_FALLBACK": "1",
	})
}

func prepareComfyWorkflow(model models.ModelSpec, payload map[string]any) (map[string]any, error) {
	rawWF, hasWF := payload["workflow"]
	rawPath, hasPath := payload["workflow_path"]
	if (hasWF && rawWF != nil) == (hasPath && rawPath != nil) {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: provide exactly one of workflow or workflow_path", model.ID)}
	}
	var src map[string]any
	if hasPath && rawPath != nil {
		wp, ok := rawPath.(string)
		if !ok || strings.TrimSpace(wp) == "" {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid ComfyUI workflow_path", model.ID)}
		}
		raw, err := os.ReadFile(models.ExpandUser(wp))
		if err != nil || json.Unmarshal(raw, &src) != nil {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid ComfyUI workflow_path", model.ID)}
		}
	} else {
		m, ok := rawWF.(map[string]any)
		if !ok {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: workflow must be a JSON object", model.ID)}
		}
		// Deep copy via JSON round-trip so overrides never mutate caller's map.
		b, err := json.Marshal(m)
		if err != nil || json.Unmarshal(b, &src) != nil {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid ComfyUI workflow object", model.ID)}
		}
	}
	if len(src) == 0 {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: expected a nonempty workflow object", model.ID)}
	}
	if rawOverrides, ok := payload["overrides"]; ok && rawOverrides != nil {
		ovMap, ok := rawOverrides.(map[string]any)
		if !ok {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: overrides must be an object", model.ID)}
		}
		for nodeID, changesRaw := range ovMap {
			changes, ok := changesRaw.(map[string]any)
			if !ok {
				return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: overrides for node %s must be an object", model.ID, nodeID)}
			}
			nodeObj, ok := src[nodeID].(map[string]any)
			if !ok {
				return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: override node %s not found in workflow", model.ID, nodeID)}
			}
			inputs, ok := nodeObj["inputs"].(map[string]any)
			if !ok {
				return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: override node %s has no inputs object", model.ID, nodeID)}
			}
			for k, v := range changes {
				inputs[k] = v
			}
		}
	}
	return src, nil
}

func comfyBestEffort(urlStr string, payload map[string]any) {
	b, _ := json.Marshal(payload)
	bCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(bCtx, "POST", urlStr, bytes.NewReader(b))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if resp, err := memory.LoopbackClient(2 * time.Second).Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

func (a *ComfyUIAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	srv := a.getServer(model.ID)
	if srv == nil || srv.Proc == nil {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: managed ComfyUI is unavailable", model.ID)}
	}
	if exited, _ := srv.Proc.Exited(); exited {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: managed ComfyUI process exited", model.ID)}
	}
	wf, err := prepareComfyWorkflow(model, req.Payload)
	if err != nil {
		return models.InvokeResult{}, err
	}
	outDir, err := a.OutputDirectory("comfyui")
	if err != nil {
		return models.InvokeResult{}, err
	}
	resolvedOutDir, err := filepath.EvalSymlinks(outDir)
	if err != nil {
		resolvedOutDir = filepath.Clean(outDir)
	}
	timeoutSec := 3600.0
	if raw, ok := model.EngineConfig["generation_timeout"].(float64); ok && raw > 0 {
		timeoutSec = raw
	} else if raw, ok := model.EngineConfig["generation_timeout"].(int); ok && raw > 0 {
		timeoutSec = float64(raw)
	}
	genCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
	defer cancel()

	started := time.Now()
	client := memory.LoopbackClient(15 * time.Second)
	promptID := ""
	finished := false
	defer func() {
		if promptID != "" && !finished {
			comfyBestEffort(srv.URL+"/queue", map[string]any{"delete": []string{promptID}})
			comfyBestEffort(srv.URL+"/interrupt", map[string]any{"prompt_id": promptID})
		}
	}()

	candidateID := uuid.New().String()
	body, _ := json.Marshal(map[string]any{"prompt": wf, "prompt_id": candidateID})
	if progress != nil {
		ph := "submitting ComfyUI workflow"
		progress(nil, &ph)
	}
	httpReq, _ := http.NewRequestWithContext(genCtx, "POST", srv.URL+"/prompt", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	if err != nil {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI submission failed: %v", model.ID, err)}
	}
	if resp.StatusCode >= 300 {
		code := resp.StatusCode
		_ = resp.Body.Close()
		if code >= 500 {
			promptID = candidateID
		}
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI rejected workflow (HTTP %d)", model.ID, code), UpstreamStatus: code}
	}
	var subResp struct {
		PromptID string `json:"prompt_id"`
	}
	decErr := json.NewDecoder(resp.Body).Decode(&subResp)
	_ = resp.Body.Close()
	if decErr != nil || subResp.PromptID == "" {
		promptID = candidateID
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI returned invalid prompt_id", model.ID)}
	}
	if _, err := uuid.Parse(subResp.PromptID); err != nil {
		promptID = candidateID
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI returned non-UUID prompt_id %q", model.ID, subResp.PromptID)}
	}
	promptID = subResp.PromptID

	if progress != nil {
		ph := "waiting for ComfyUI workflow"
		progress(nil, &ph)
	}
	for {
		if exited, code := srv.Proc.Exited(); exited {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI process exited (%d) during workflow %s", model.ID, code, promptID)}
		}
		hReq, _ := http.NewRequestWithContext(genCtx, "GET", srv.URL+"/history/"+promptID, nil)
		hResp, err := client.Do(hReq)
		if err != nil {
			if genCtx.Err() != nil {
				return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI workflow %s timed out or canceled: %v", model.ID, promptID, genCtx.Err())}
			}
			select {
			case <-genCtx.Done():
				return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI workflow %s timed out or canceled: %v", model.ID, promptID, genCtx.Err())}
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if hResp.StatusCode >= 300 {
			code := hResp.StatusCode
			_ = hResp.Body.Close()
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI history returned HTTP %d", model.ID, code), UpstreamStatus: code}
		}
		var hist map[string]any
		_ = json.NewDecoder(hResp.Body).Decode(&hist)
		_ = hResp.Body.Close()
		entry, ok := hist[promptID].(map[string]any)
		if !ok {
			select {
			case <-genCtx.Done():
				return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI workflow %s timed out or canceled: %v", model.ID, promptID, genCtx.Err())}
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		finished = true
		st, _ := entry["status"].(map[string]any)
		if st["status_str"] != "success" || st["completed"] != true {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI workflow %s failed", model.ID, promptID)}
		}
		var files []map[string]any
		seen := map[string]bool{}
		if outputs, ok := entry["outputs"].(map[string]any); ok {
			for _, node := range outputs {
				if nm, ok := node.(map[string]any); ok {
					for _, grp := range nm {
						if list, ok := grp.([]any); ok {
							for _, item := range list {
								art, ok := item.(map[string]any)
								if !ok || art["type"] != "output" {
									continue
								}
								sub, _ := art["subfolder"].(string)
								fn, _ := art["filename"].(string)
								if fn == "" {
									return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI output missing filename", model.ID)}
								}
								cand := filepath.Join(resolvedOutDir, sub, fn)
								resolvedCand, rErr := filepath.EvalSymlinks(cand)
								if rErr != nil {
									return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: missing or unsafe ComfyUI output: %s", model.ID, cand)}
								}
								rel, relErr := filepath.Rel(resolvedOutDir, resolvedCand)
								if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
									return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: unsafe ComfyUI output outside %s: %s", model.ID, resolvedOutDir, resolvedCand)}
								}
								fi, stErr := os.Stat(resolvedCand)
								if stErr != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
									return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: missing, empty or unsafe ComfyUI output: %s", model.ID, resolvedCand)}
								}
								if !seen[resolvedCand] {
									seen[resolvedCand] = true
									files = append(files, map[string]any{"path": resolvedCand})
								}
							}
						}
					}
				}
			}
		}
		if len(files) == 0 {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ComfyUI workflow saved no files in %s", model.ID, resolvedOutDir)}
		}
		if progress != nil {
			one := 1.0
			ph := "ComfyUI outputs verified"
			progress(&one, &ph)
		}
		return models.InvokeResult{Data: map[string]any{
			"prompt_id": promptID, "data": files, "elapsed_sec": time.Since(started).Seconds(),
		}}, nil
	}
}

func (a *ComfyUIAdapter) Stop(ctx context.Context, model models.ModelSpec) error {
	if srv := a.getServer(model.ID); srv != nil {
		b, _ := json.Marshal(map[string]any{"unload_models": true, "free_memory": true})
		req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/free", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := memory.LoopbackClient(2 * time.Second).Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
	return a.ManagedHTTPBase.Stop(ctx, model)
}

// --- 9. H3cApp Video Adapter ---

type H3cAppAdapter struct {
	LocalBase
	tokenFile        string
	baseURL          string
	mu               sync.Mutex
	loaded           map[string]bool
	active           string
	launchedByTarmac bool
	launchedPID      int
}

func NewH3cAppAdapter(cfg config.StorageConfig, tokenFile string) *H3cAppAdapter {
	if tokenFile == "" {
		tokenFile = models.ExpandUser("~/Library/Application Support/H3cApp/api-token")
	}
	return &H3cAppAdapter{
		LocalBase: LocalBase{StorageCfg: cfg},
		tokenFile: tokenFile,
		baseURL:   "http://127.0.0.1:8420",
		loaded:    map[string]bool{},
	}
}

func (a *H3cAppAdapter) Name() string { return "h3capp" }
func (a *H3cAppAdapter) SupportedModalities() map[models.Modality]bool {
	return map[models.Modality]bool{models.ModalityVideo: true}
}
func (a *H3cAppAdapter) ActiveHTTPPort(model models.ModelSpec) *int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loaded[model.ID] {
		p := 8420
		return &p
	}
	return nil
}
func (a *H3cAppAdapter) StreamInvoke(context.Context, models.ModelSpec, models.InvokeRequest) (*StreamBody, error) {
	return nil, &models.AdapterOperationError{Msg: "h3capp does not support streaming"}
}

func (a *H3cAppAdapter) authHeader() (string, error) {
	raw, err := os.ReadFile(a.tokenFile)
	if err != nil {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("H3cApp: cannot read API token file %s", a.tokenFile)}
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("H3cApp: invalid API token file %s", a.tokenFile)}
	}
	return "Bearer " + tok, nil
}

func (a *H3cAppAdapter) apiJSON(ctx context.Context, method, route string, payload any) (map[string]any, error) {
	auth, err := a.authHeader()
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(ctx, method, a.baseURL+route, body)
	req.Header.Set("Authorization", auth)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := memory.LoopbackClient(10 * time.Second).Do(req)
	if err != nil {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("H3cApp %s at %s failed", route, a.baseURL)}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 409 {
		return nil, &models.AdapterBusyError{Msg: fmt.Sprintf("H3cApp %s: HTTP 409 (busy or unavailable)", route), UpstreamStatus: 409}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("H3cApp %s: HTTP %d", route, resp.StatusCode), UpstreamStatus: resp.StatusCode}
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("H3cApp %s: invalid JSON", route)}
	}
	return out, nil
}

func (a *H3cAppAdapter) appPIDs() ([]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/pgrep", "-x", "H3cApp").Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return nil, nil
		}
		return nil, &models.AdapterOperationError{Msg: "H3cApp: could not determine whether the app is running"}
	}
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		if p, pErr := strconv.Atoi(f); pErr == nil && p > 0 {
			pids = append(pids, p)
		}
	}
	return pids, nil
}

func (a *H3cAppAdapter) quitApp(explicitlyConfigured bool) error {
	running, err := a.appPIDs()
	if err != nil {
		return err
	}
	a.mu.Lock()
	launchedPID := a.launchedPID
	a.launchedByTarmac = false
	a.launchedPID = 0
	a.mu.Unlock()
	if len(running) > 0 && (explicitlyConfigured || (len(running) == 1 && launchedPID > 0 && running[0] == launchedPID)) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `tell application "H3cApp" to quit`).Run(); err != nil {
			return &models.AdapterOperationError{Msg: "H3cApp: quit command failed"}
		}
	}
	return nil
}

func (a *H3cAppAdapter) cancelGeneration() {
	bCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := a.apiJSON(bCtx, "GET", "/api/status", nil)
	if err != nil {
		return
	}
	gen, _ := st["is_generating"].(bool)
	canc, _ := st["is_cancelling"].(bool)
	if gen && !canc {
		_, _ = a.apiJSON(bCtx, "POST", "/api/cancel", nil)
	}
	for {
		gen, _ = st["is_generating"].(bool)
		canc, _ = st["is_cancelling"].(bool)
		if !gen && !canc {
			return
		}
		select {
		case <-bCtx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		st, err = a.apiJSON(bCtx, "GET", "/api/status", nil)
		if err != nil {
			return
		}
	}
}

func (a *H3cAppAdapter) Start(ctx context.Context, model models.ModelSpec) error {
	env, err := a.Environment(nil)
	if err != nil {
		return err
	}
	st, stErr := a.apiJSON(ctx, "GET", "/api/status", nil)
	launched := false
	cleanupLaunch := func() {
		if launched {
			_ = a.quitApp(false)
		}
	}
	if stErr != nil {
		pids, pErr := a.appPIDs()
		if pErr != nil {
			return pErr
		}
		if len(pids) == 0 {
			envMap := map[string]string{}
			for _, kv := range env {
				if k, v, ok := strings.Cut(kv, "="); ok {
					envMap[k] = v
				}
			}
			if tmpDir := envMap["TMPDIR"]; tmpDir != "" {
				if err := os.MkdirAll(tmpDir, 0o755); err != nil {
					return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: could not prepare H3cApp TMPDIR: %v", model.ID, err)}
				}
			}
			args := []string{"/usr/bin/open", "-g", "-a", "/Applications/H3cApp.app"}
			for _, k := range []string{"TMPDIR", "XDG_CACHE_HOME", "HF_HOME", "HF_HUB_CACHE", "HF_HUB_OFFLINE"} {
				if v := envMap[k]; v != "" {
					args = append(args, "--env", k+"="+v)
				}
			}
			oCtx, oCancel := context.WithTimeout(ctx, 15*time.Second)
			oErr := exec.CommandContext(oCtx, args[0], args[1:]...).Run()
			oCancel()
			if oErr != nil {
				return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: could not launch H3cApp", model.ID)}
			}
			launched = true
			var launchedPID int
			if np, err := a.appPIDs(); err == nil && len(np) == 1 {
				launchedPID = np[0]
			}
			a.mu.Lock()
			a.launchedByTarmac = true
			if launchedPID > 0 {
				a.launchedPID = launchedPID
			}
			a.mu.Unlock()
		}
	}
	timeoutSec := 90.0
	if v, ok := model.EngineConfig["startup_timeout"].(float64); ok && v > 0 {
		timeoutSec = v
	} else if v, ok := model.EngineConfig["startup_timeout"].(int); ok && v > 0 {
		timeoutSec = float64(v)
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
	defer cancel()
	for st == nil || st["engine_state"] == "loading" {
		select {
		case <-waitCtx.Done():
			cleanupLaunch()
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: H3cApp API readiness timed out at %s", model.ID, a.baseURL)}
		case <-time.After(500 * time.Millisecond):
		}
		if next, err := a.apiJSON(waitCtx, "GET", "/api/status", nil); err == nil {
			st = next
		}
	}
	if strings.HasPrefix(fmt.Sprintf("%v", st["engine_state"]), "failed") {
		cleanupLaunch()
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: H3cApp engine initialization failed", model.ID)}
	}
	a.mu.Lock()
	needPID := launched && a.launchedPID == 0
	a.mu.Unlock()
	var latePID int
	if needPID {
		if np, err := a.appPIDs(); err == nil && len(np) == 1 {
			latePID = np[0]
		}
	}
	a.mu.Lock()
	if latePID > 0 && a.launchedPID == 0 {
		a.launchedPID = latePID
	}
	a.loaded[model.ID] = true
	a.mu.Unlock()
	return nil
}

func (a *H3cAppAdapter) Stop(_ context.Context, model models.ModelSpec) error {
	a.mu.Lock()
	isActive := a.active == model.ID
	launched := a.launchedByTarmac
	a.mu.Unlock()
	if isActive {
		a.cancelGeneration()
	}
	explicitQuit, _ := model.EngineConfig["quit_on_unload"].(bool)
	if launched || explicitQuit {
		_ = a.quitApp(explicitQuit)
	}
	a.mu.Lock()
	delete(a.loaded, model.ID)
	a.mu.Unlock()
	return nil
}

func (a *H3cAppAdapter) Health(ctx context.Context, model models.ModelSpec) bool {
	a.mu.Lock()
	ok := a.loaded[model.ID]
	a.mu.Unlock()
	if !ok {
		return false
	}
	st, err := a.apiJSON(ctx, "GET", "/api/status", nil)
	return err == nil && st["engine_state"] == "ready"
}

func (a *H3cAppAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	a.mu.Lock()
	if !a.loaded[model.ID] {
		a.mu.Unlock()
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: H3cApp model is not loaded", model.ID)}
	}
	if a.active != "" {
		a.mu.Unlock()
		return models.InvokeResult{}, &models.AdapterBusyError{Msg: fmt.Sprintf("%s: a Tarmac H3cApp generation is already active", model.ID)}
	}
	a.active = model.ID
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.active = ""
		a.mu.Unlock()
	}()

	st, err := a.apiJSON(ctx, "GET", "/api/status", nil)
	if err != nil {
		return models.InvokeResult{}, err
	}
	for _, k := range []string{"is_generating", "is_cancelling", "upscaling_video", "refmod_extracting"} {
		if b, _ := st[k].(bool); b {
			return models.InvokeResult{}, &models.AdapterBusyError{Msg: fmt.Sprintf("%s: H3cApp is busy (HTTP 409)", model.ID), UpstreamStatus: 409}
		}
	}
	payload := map[string]any{"steps": 6, "seconds": 5, "speed_mode": "quality", "reuse": 1}
	for _, k := range []string{"prompt", "seconds", "steps", "seed", "first_frame_path", "last_frame_path", "reference_paths", "forced_audio_path", "speed_mode", "reuse", "size_profile"} {
		if v, ok := req.Payload[k]; ok && v != nil {
			payload[k] = v
		}
	}
	if size, ok := req.Payload["size"].(string); ok && size != "" {
		if regexp.MustCompile(`^\d+x\d+$`).MatchString(size) {
			payload["size_profile"] = "custom-" + size
		} else {
			payload["size_profile"] = size
		}
	}
	vidDir, err := a.OutputDirectory("videos")
	if err != nil {
		return models.InvokeResult{}, err
	}
	dest := filepath.Join(vidDir, uuid.New().String()+".mp4")
	started := time.Now()
	if progress != nil {
		z := 0.0
		ph := "submitting video"
		progress(&z, &ph)
	}
	timeoutSec := 1800.0
	if v, ok := model.EngineConfig["generation_timeout"].(float64); ok && v > 0 {
		timeoutSec = v
	} else if v, ok := model.EngineConfig["generation_timeout"].(int); ok && v > 0 {
		timeoutSec = float64(v)
	}
	genCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
	defer cancel()

	acc, err := a.apiJSON(genCtx, "POST", "/api/generate", payload)
	if err != nil || acc["ok"] != true {
		if err != nil {
			return models.InvokeResult{}, err
		}
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: H3cApp did not acknowledge generation", model.ID)}
	}
	for {
		select {
		case <-genCtx.Done():
			a.cancelGeneration()
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: H3cApp generation timed out or canceled: %v", model.ID, genCtx.Err())}
		case <-time.After(2 * time.Second):
		}
		st, err = a.apiJSON(genCtx, "GET", "/api/status", nil)
		if err != nil {
			if genCtx.Err() != nil {
				a.cancelGeneration()
			}
			return models.InvokeResult{}, err
		}
		gen, _ := st["is_generating"].(bool)
		canc, _ := st["is_cancelling"].(bool)
		if !gen && !canc {
			break
		}
		if progress != nil {
			var frac *float64
			if f, ok := st["progress_fraction"].(float64); ok && f >= 0 && f <= 1 {
				frac = &f
			}
			phStr, _ := st["phase"].(string)
			if phStr == "" {
				phStr, _ = st["stage_title"].(string)
			}
			var ph *string
			if phStr != "" {
				ph = &phStr
			}
			progress(frac, ph)
		}
	}
	if st["result_available"] != true {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: H3cApp generation ended without a video", model.ID)}
	}
	auth, err := a.authHeader()
	if err != nil {
		return models.InvokeResult{}, err
	}
	dlReq, _ := http.NewRequestWithContext(genCtx, "GET", a.baseURL+"/api/result/video", nil)
	dlReq.Header.Set("Authorization", auth)
	dlResp, err := memory.LoopbackClient(120 * time.Second).Do(dlReq)
	if err != nil || dlResp.StatusCode >= 300 {
		if dlResp != nil {
			_ = dlResp.Body.Close()
		}
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: "H3cApp video download failed"}
	}
	outFile, fErr := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if fErr != nil {
		_ = dlResp.Body.Close()
		return models.InvokeResult{}, fErr
	}
	_, copyErr := io.Copy(outFile, dlResp.Body)
	closeErr := outFile.Close()
	_ = dlResp.Body.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dest)
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: "H3cApp video download failed"}
	}
	hdr := make([]byte, 12)
	checkFile, err := os.Open(dest)
	if err != nil {
		_ = os.Remove(dest)
		return models.InvokeResult{}, err
	}
	n, _ := io.ReadFull(checkFile, hdr)
	_ = checkFile.Close()
	if n < 12 || string(hdr[4:8]) != "ftyp" {
		_ = os.Remove(dest)
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: "H3cApp returned an invalid MP4 result"}
	}
	return models.InvokeResult{Data: map[string]any{
		"data": []map[string]any{{"path": dest}}, "path": dest, "elapsed_sec": time.Since(started).Seconds(),
	}}, nil
}

// --- 10, 11, 12. External-venv Audio ASR, Audio TTS & OCR Adapters (Zero Bundled Python!) ---

const audioWorkerScript = `import json, sys, wave
from itertools import chain
from pathlib import Path
def decode_audio_legacy_pyav(path, sr):
    import av, numpy as np
    resampler = av.AudioResampler(format="s16", layout="mono", rate=sr)
    with av.open(path, mode="r") as container:
        chunks = [pcm.to_ndarray().reshape(-1) for frame in chain(container.decode(audio=0), [None]) for pcm in resampler.resample(frame)]
    if not chunks: raise ValueError("No audio samples found")
    return np.concatenate(chunks).astype(np.float32) / 32768
def transcribe(mp, out, p):
    from faster_whisper import WhisperModel
    m = WhisperModel(mp, device="cpu", compute_type="int8", local_files_only=True)
    path = p.pop("path")
    try:
        segs, info = m.transcribe(path, **p)
    except TypeError as exc:
        if "unexpected keyword argument 'metadata_errors'" not in str(exc): raise
        audio = decode_audio_legacy_pyav(path, m.feature_extractor.sampling_rate)
        segs, info = m.transcribe(audio, **p)
    rows = [{"start": s.start, "end": s.end, "text": s.text} for s in segs]
    Path(out).write_text(json.dumps({"text": "".join(r["text"] for r in rows).strip(), "language": info.language, "segments": rows}, ensure_ascii=False), encoding="utf-8")
def synthesize(mp, out, p):
    import mlx.core as mx, numpy as np
    from mlx_audio.tts.utils import load_model
    m = load_model(mp)
    seed = p.pop("seed", None)
    if seed is not None: mx.random.seed(seed)
    chunks = list(m.generate_voice_design(**p, verbose=False))
    if not chunks: raise RuntimeError("VoiceDesign returned no audio")
    audio = np.concatenate([np.asarray(c.audio).reshape(-1) for c in chunks])
    if not audio.size or not np.isfinite(audio).all(): raise RuntimeError("VoiceDesign returned invalid samples")
    peak = float(np.max(np.abs(audio)))
    if peak < 0.01: raise RuntimeError("VoiceDesign returned silent audio")
    pcm = (np.clip(audio * (0.8 / peak), -1, 1) * 32767).astype("<i2")
    with wave.open(str(out), "wb") as w:
        w.setnchannels(1); w.setsampwidth(2); w.setframerate(chunks[0].sample_rate); w.writeframes(pcm.tobytes())
op, mp, out = sys.argv[1:4]
{"asr": transcribe, "tts": synthesize}[op](mp, out, json.load(sys.stdin))`

const pokkaWorkerScript = `import json, os, sys, wave
os.environ["HF_HUB_OFFLINE"] = "1"
os.environ["HF_HUB_DISABLE_XET"] = "1"
import numpy as np
from pokka import PokkaTTS
mp, out = sys.argv[1:3]
p = json.load(sys.stdin)
backend = str(p.get("backend") or "cpu").strip().lower()
if backend not in ("cpu", "metal", "auto", "cuda", "wgpu"):
    raise ValueError(f"Unsupported Pokka backend: {backend}")
tts = PokkaTTS.from_pretrained(mp, backend=backend)
kwargs = {
    "lang": p.get("lang", "zh"),
    "voice": p.get("voice", "zh"),
    "temp": float(p.get("temp", 0.25)),
}
if p.get("seed") is not None:
    kwargs["seed"] = int(p["seed"])
res = tts.generate(p["text"], **kwargs)
wav = res[0] if isinstance(res, tuple) else res
audio = np.asarray(wav, dtype=np.float32).reshape(-1)
if not audio.size or not np.isfinite(audio).all():
    raise RuntimeError("PokkaTTS returned invalid audio samples")
peak = float(np.max(np.abs(audio)))
if peak > 0.0:
    audio = audio * (0.8 / peak)
pcm = (np.clip(audio, -1.0, 1.0) * 32767.0).astype("<i2")
sr = int(getattr(tts, "SAMPLE_RATE", 24000) or 24000)
with wave.open(str(out), "wb") as w:
    w.setnchannels(1)
    w.setsampwidth(2)
    w.setframerate(sr)
    w.writeframes(pcm.tobytes())`

const ocrWorkerScript = `import json, os, sys, time, warnings
from pathlib import Path
os.environ.setdefault("PYTORCH_ENABLE_MPS_FALLBACK", "1")
import torch
from PIL import Image
from transformers import AutoProcessor, GlmOcrForConditionalGeneration
mp, out = sys.argv[1:3]
args = json.load(sys.stdin)
t0 = time.monotonic()
dev = args["device"]
if dev == "auto": dev = "mps" if torch.backends.mps.is_available() else "cpu"
with warnings.catch_warnings():
    warnings.simplefilter("error", Image.DecompressionBombWarning)
    with Image.open(args["path"]) as src: img = src.convert("RGB")
proc = AutoProcessor.from_pretrained(mp, local_files_only=True)
msgs = [{"role": "user", "content": [{"type": "image", "image": img}, {"type": "text", "text": args["prompt"]}]}]
inp = proc.apply_chat_template(msgs, tokenize=True, add_generation_prompt=True, return_dict=True, return_tensors="pt").to(dev)
mod = GlmOcrForConditionalGeneration.from_pretrained(mp, local_files_only=True, dtype=torch.float16 if dev == "mps" else torch.float32).to(dev).eval()
with torch.inference_mode(): tok = mod.generate(**inp, max_new_tokens=args["max_tokens"], do_sample=False)
txt = proc.batch_decode(tok[:, inp.input_ids.shape[1]:], skip_special_tokens=True)[0]
Path(out).write_text(json.dumps({"text": txt.strip(), "device": dev, "elapsed_sec": time.monotonic() - t0}, ensure_ascii=False), encoding="utf-8")`

func DiscoverExternalPythonVenv(home, engine string) string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	requiredMod := map[string]string{
		"faster_whisper": "faster_whisper",
		"qwen3_tts":      "mlx_audio",
		"pokka_tts":      "pokka",
		"ocr":            "transformers",
	}[engine]
	matches, _ := filepath.Glob(filepath.Join(home, "AI", "*", ".venv", "bin", "python"))
	sort.Strings(matches)
	for _, py := range matches {
		fi, err := os.Stat(py)
		if err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
			continue
		}
		if requiredMod == "" {
			return py
		}
		// Fast filesystem check in site-packages before spawning interpreter.
		spMatches, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(py)), "lib", "python*", "site-packages", requiredMod))
		if len(spMatches) > 0 {
			return py
		}
	}
	return ""
}

func externalPythonExe(model models.ModelSpec) (string, error) {
	if exe, ok := model.EngineConfig["python_executable"].(string); ok && strings.TrimSpace(exe) != "" {
		return models.ExpandUser(strings.TrimSpace(exe)), nil
	}
	home, _ := os.UserHomeDir()
	if py := DiscoverExternalPythonVenv(home, model.Engine); py != "" {
		return py, nil
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p, nil
	}
	return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: configure engine_config.python_executable pointing to the engine venv", model.ID)}
}

type FasterWhisperAdapter struct{ CommandBase }

func NewFasterWhisperAdapter(cfg config.StorageConfig) *FasterWhisperAdapter {
	return &FasterWhisperAdapter{CommandBase: NewCommandBase(cfg, "faster_whisper", models.ModalityASR)}
}

func (a *FasterWhisperAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	tmpBase, err := a.OutputDirectory("tmp")
	if err != nil {
		return models.InvokeResult{}, err
	}
	tmpDir, err := os.MkdirTemp(tmpBase, "whisper-*")
	if err != nil {
		return models.InvokeResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	var inputPath string
	if rawAudio, ok := req.Payload["audio"].([]byte); ok {
		ext := ".wav"
		if fn, ok := req.Payload["filename"].(string); ok && filepath.Ext(fn) != "" {
			ext = filepath.Ext(fn)
		}
		inputPath = filepath.Join(tmpDir, "input"+ext)
		if err := os.WriteFile(inputPath, rawAudio, 0o600); err != nil {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: failed to write audio input: %v", model.ID, err)}
		}
	} else if src, ok := req.Payload["path"].(string); ok && src != "" {
		inputPath = models.ExpandUser(src)
		if _, err := os.Stat(inputPath); err != nil {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: audio file not found: %s", model.ID, inputPath)}
		}
	} else {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: provide a local path or raw audio bytes", model.ID)}
	}
	pyExe, err := externalPythonExe(model)
	if err != nil {
		return models.InvokeResult{}, err
	}
	outPath := filepath.Join(tmpDir, "transcript.json")
	workerArgs := map[string]any{"path": inputPath}
	for _, k := range []string{"language", "task", "beam_size"} {
		if v, ok := req.Payload[k]; ok && v != nil {
			workerArgs[k] = v
		}
	}
	if progress != nil {
		ph := "transcribing"
		progress(nil, &ph)
	}
	inBytes, _ := json.Marshal(workerArgs)
	if _, err := a.RunCommand(ctx, model, []string{pyExe, "-c", audioWorkerScript, "asr", model.ExpandedPath(), outPath}, inBytes, nil); err != nil {
		return models.InvokeResult{}, err
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: missing ASR output", model.ID)}
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		return models.InvokeResult{}, err
	}
	return models.InvokeResult{Data: res}, nil
}

const (
	defaultQwen3TtsInstructEN = "A natural, clear voice with precise articulation and a relaxed pace."
	defaultQwen3TtsInstructZH = "自然清晰、发音标准、语速从容的中文普通话声音。"
)

var pokkaAllowedBackends = map[string]bool{
	"cpu":   true,
	"metal": true,
	"auto":  true,
	"cuda":  true,
	"wgpu":  true,
}

func containsHan(text string) bool {
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func containsKanaOrHangul(text string) bool {
	for _, r := range text {
		if unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			return true
		}
	}
	return false
}

func buildQwen3TtsWorkerArgs(text string, payload map[string]any) map[string]any {
	rawLang, _ := payload["language"].(string)
	trimmedLang := strings.TrimSpace(rawLang)
	explicitNonAutoLang := trimmedLang != "" && !strings.EqualFold(trimmedLang, "auto")

	inferredChinese := !explicitNonAutoLang && containsHan(text) && !containsKanaOrHangul(text)
	language := "Auto"
	if explicitNonAutoLang {
		language = trimmedLang
	} else if inferredChinese {
		language = "Chinese"
	}

	instruct := defaultQwen3TtsInstructEN
	if inferredChinese {
		instruct = defaultQwen3TtsInstructZH
	}
	if v, ok := payload["instruct"].(string); ok && strings.TrimSpace(v) != "" {
		instruct = v
	} else if v, ok := payload["instructions"].(string); ok && strings.TrimSpace(v) != "" {
		instruct = v
	}

	workerArgs := map[string]any{
		"text":        text,
		"instruct":    instruct,
		"language":    language,
		"max_tokens":  2048,
		"temperature": 0.75,
	}
	for _, k := range []string{"max_tokens", "temperature", "seed"} {
		if v, ok := payload[k]; ok && v != nil {
			workerArgs[k] = v
		}
	}
	return workerArgs
}

type Qwen3TtsAdapter struct{ CommandBase }

func NewQwen3TtsAdapter(cfg config.StorageConfig) *Qwen3TtsAdapter {
	return &Qwen3TtsAdapter{CommandBase: NewCommandBase(cfg, "qwen3_tts", models.ModalityTTS)}
}

func (a *Qwen3TtsAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	text, _ := req.Payload["text"].(string)
	if text == "" {
		text, _ = req.Payload["input"].(string)
	}
	if strings.TrimSpace(text) == "" {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: speech text is required", model.ID)}
	}
	pyExe, err := externalPythonExe(model)
	if err != nil {
		return models.InvokeResult{}, err
	}
	audioDir, err := a.OutputDirectory("audio")
	if err != nil {
		return models.InvokeResult{}, err
	}
	outPath := filepath.Join(audioDir, uuid.New().String()+".wav")
	workerArgs := buildQwen3TtsWorkerArgs(text, req.Payload)
	if progress != nil {
		ph := "synthesizing"
		progress(nil, &ph)
	}
	inBytes, _ := json.Marshal(workerArgs)
	if _, err := a.RunCommand(ctx, model, []string{pyExe, "-c", audioWorkerScript, "tts", model.ExpandedPath(), outPath}, inBytes, nil); err != nil {
		_ = os.Remove(outPath)
		return models.InvokeResult{}, err
	}
	wav, err := os.ReadFile(outPath)
	if err != nil || len(wav) <= 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		_ = os.Remove(outPath)
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid WAV output at %s", model.ID, outPath)}
	}
	return models.InvokeResult{Data: map[string]any{"audio": wav, "media_type": "audio/wav", "path": outPath}}, nil
}

func parsePokkaStringOption(modelID, field string, raw any) (string, bool, error) {
	if raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", false, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: pokka_tts %s must be a string", modelID, field)}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false, nil
	}
	return s, true, nil
}

func validatePokkaBackend(modelID string, raw any) (string, error) {
	s, ok := raw.(string)
	if !ok {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid pokka_tts backend %v", modelID, raw)}
	}
	norm := strings.ToLower(strings.TrimSpace(s))
	if !pokkaAllowedBackends[norm] {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: unsupported pokka_tts backend %q", modelID, s)}
	}
	return norm, nil
}

func parsePokkaTemp(modelID string, raw any) (float64, error) {
	var val float64
	switch v := raw.(type) {
	case float64:
		val = v
	case float32:
		val = float64(v)
	case int:
		val = float64(v)
	case int64:
		val = float64(v)
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid pokka_tts temp %q", modelID, v)}
		}
		val = f
	default:
		return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid pokka_tts temp %v", modelID, raw)}
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val > 2.0 {
		return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: pokka_tts temp %v must be between 0 and 2", modelID, val)}
	}
	return val, nil
}

func parsePokkaSeed(modelID string, raw any) (int64, error) {
	var val int64
	switch v := raw.(type) {
	case int:
		val = int64(v)
	case int64:
		val = v
	case uint64:
		if v > math.MaxInt64 {
			return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: pokka_tts seed out of range", modelID)}
		}
		val = int64(v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 0 || v > float64(math.MaxInt64) {
			return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid pokka_tts seed %v", modelID, raw)}
		}
		val = int64(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid pokka_tts seed %q", modelID, v)}
		}
		val = n
	default:
		return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid pokka_tts seed %v", modelID, raw)}
	}
	if val < 0 {
		return 0, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: pokka_tts seed must be non-negative", modelID)}
	}
	return val, nil
}

func buildPokkaWorkerArgs(model models.ModelSpec, payload map[string]any) (map[string]any, error) {
	text, _ := payload["text"].(string)
	if text == "" {
		text, _ = payload["input"].(string)
	}
	if strings.TrimSpace(text) == "" {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: speech text is required", model.ID)}
	}

	defaults := parameters.RequestDefaults(model.EngineConfig)

	backend := "cpu"
	for _, raw := range []any{model.EngineConfig["backend"], defaults["backend"], payload["backend"]} {
		if raw == nil {
			continue
		}
		b, err := validatePokkaBackend(model.ID, raw)
		if err != nil {
			return nil, err
		}
		backend = b
	}

	lang := "zh"
	for _, src := range []map[string]any{defaults, payload} {
		if v, ok, err := parsePokkaStringOption(model.ID, "language", src["language"]); err != nil {
			return nil, err
		} else if ok {
			lang = v
			continue
		}
		if v, ok, err := parsePokkaStringOption(model.ID, "lang", src["lang"]); err != nil {
			return nil, err
		} else if ok {
			lang = v
		}
	}

	voice := "zh"
	for _, src := range []map[string]any{defaults, payload} {
		if v, ok, err := parsePokkaStringOption(model.ID, "voice", src["voice"]); err != nil {
			return nil, err
		} else if ok {
			voice = v
		}
	}

	temp := 0.25
	for _, src := range []map[string]any{defaults, payload} {
		if raw := src["temp"]; raw != nil {
			t, err := parsePokkaTemp(model.ID, raw)
			if err != nil {
				return nil, err
			}
			temp = t
		}
	}

	workerArgs := map[string]any{
		"text":    text,
		"backend": backend,
		"lang":    lang,
		"voice":   voice,
		"temp":    temp,
	}

	var seedVal *int64
	for _, src := range []map[string]any{defaults, payload} {
		if raw := src["seed"]; raw != nil {
			s, err := parsePokkaSeed(model.ID, raw)
			if err != nil {
				return nil, err
			}
			seedVal = &s
		}
	}
	if seedVal != nil {
		workerArgs["seed"] = *seedVal
	}
	return workerArgs, nil
}

type PokkaTtsAdapter struct{ CommandBase }

func NewPokkaTtsAdapter(cfg config.StorageConfig) *PokkaTtsAdapter {
	return &PokkaTtsAdapter{CommandBase: NewCommandBase(cfg, "pokka_tts", models.ModalityTTS)}
}

func (a *PokkaTtsAdapter) pokkaProcessEnv() (map[string]string, error) {
	env, err := a.externalTempEnv()
	if err != nil {
		return nil, err
	}
	env["PYTHONDONTWRITEBYTECODE"] = "1"
	env["HF_HUB_OFFLINE"] = "1"
	env["HF_HUB_DISABLE_XET"] = "1"
	return env, nil
}

func (a *PokkaTtsAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	workerArgs, err := buildPokkaWorkerArgs(model, req.Payload)
	if err != nil {
		return models.InvokeResult{}, err
	}
	pyExe, err := externalPythonExe(model)
	if err != nil {
		return models.InvokeResult{}, err
	}
	audioDir, err := a.OutputDirectory("audio")
	if err != nil {
		return models.InvokeResult{}, err
	}
	procEnv, err := a.pokkaProcessEnv()
	if err != nil {
		return models.InvokeResult{}, err
	}
	outPath := filepath.Join(audioDir, uuid.New().String()+".wav")
	if progress != nil {
		ph := "synthesizing"
		progress(nil, &ph)
	}
	inBytes, _ := json.Marshal(workerArgs)
	if _, err := a.RunCommandWithEnv(ctx, model, []string{pyExe, "-c", pokkaWorkerScript, model.ExpandedPath(), outPath}, inBytes, procEnv, nil); err != nil {
		_ = os.Remove(outPath)
		return models.InvokeResult{}, err
	}
	wav, err := os.ReadFile(outPath)
	if err != nil || len(wav) <= 44 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		_ = os.Remove(outPath)
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid WAV output at %s", model.ID, outPath)}
	}
	return models.InvokeResult{Data: map[string]any{"audio": wav, "media_type": "audio/wav", "path": outPath}}, nil
}

type OcrAdapter struct{ CommandBase }

func NewOcrAdapter(cfg config.StorageConfig) *OcrAdapter {
	return &OcrAdapter{CommandBase: NewCommandBase(cfg, "ocr", models.ModalityOCR)}
}

func (a *OcrAdapter) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	prompt := "Text Recognition:"
	if p, ok := req.Payload["prompt"].(string); ok && strings.TrimSpace(p) != "" {
		prompt = p
	}
	tmpBase, err := a.OutputDirectory("tmp")
	if err != nil {
		return models.InvokeResult{}, err
	}
	tmpDir, err := os.MkdirTemp(tmpBase, "ocr-*")
	if err != nil {
		return models.InvokeResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	var inputPath string
	if img, ok := req.Payload["image"].([]byte); ok {
		inputPath = filepath.Join(tmpDir, "input")
		if err := os.WriteFile(inputPath, img, 0o600); err != nil {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: failed to write OCR image input: %v", model.ID, err)}
		}
	} else if src, ok := req.Payload["path"].(string); ok && src != "" {
		inputPath = models.ExpandUser(src)
		if _, err := os.Stat(inputPath); err != nil {
			return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: OCR image file not found: %s", model.ID, inputPath)}
		}
	} else {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: provide a local image path or uploaded image", model.ID)}
	}
	pyExe, err := externalPythonExe(model)
	if err != nil {
		return models.InvokeResult{}, err
	}
	outPath := filepath.Join(tmpDir, "result.json")
	dev := "auto"
	if d, ok := model.EngineConfig["device"].(string); ok && d != "" {
		dev = d
	}
	maxTok := 1024
	if mt, ok := model.EngineConfig["max_tokens"].(int); ok && mt > 0 {
		maxTok = mt
	}
	if progress != nil {
		ph := "recognizing text"
		progress(nil, &ph)
	}
	inBytes, _ := json.Marshal(map[string]any{"path": inputPath, "prompt": prompt, "device": dev, "max_tokens": maxTok})
	if _, err := a.RunCommand(ctx, model, []string{pyExe, "-c", ocrWorkerScript, model.ExpandedPath(), outPath}, inBytes, nil); err != nil {
		return models.InvokeResult{}, err
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: missing OCR worker output", model.ID)}
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		return models.InvokeResult{}, err
	}
	return models.InvokeResult{Data: res}, nil
}

// --- Mock Adapter (for `tarmac up --mock` & testing) ---

type MockAdapter struct {
	name   string
	mu     sync.RWMutex
	loaded map[string]bool
}

func NewMockAdapter(name string) *MockAdapter {
	return &MockAdapter{name: name, loaded: map[string]bool{}}
}

func BuildMockRegistry(catalog *models.ModelCatalog) *Registry {
	reg := NewRegistry()
	seen := map[string]bool{}
	for _, m := range catalog.Models {
		if m.Engine == "auto_route" || seen[m.Engine] {
			continue
		}
		seen[m.Engine] = true
		_ = reg.Register(NewMockAdapter(m.Engine))
	}
	for _, eng := range []string{"llama_cpp", "omlx", "splash", "strata", "h3metal", "comfyui", "h3capp", "faster_whisper", "qwen3_tts", "pokka_tts", "ocr", "ollama", "lmstudio"} {
		if !seen[eng] {
			_ = reg.Register(NewMockAdapter(eng))
		}
	}
	return reg
}

func (m *MockAdapter) Name() string { return m.name }
func (m *MockAdapter) SupportedModalities() map[models.Modality]bool {
	return map[models.Modality]bool{
		models.ModalityLLM: true, models.ModalityVLM: true, models.ModalityImage: true,
		models.ModalityVideo: true, models.ModalityASR: true, models.ModalityTTS: true,
		models.ModalityOCR: true, models.ModalityEmbedding: true,
	}
}
func (m *MockAdapter) GetMemoryGB(spec models.ModelSpec) float64 { return spec.EstRamGB }
func (m *MockAdapter) ActiveHTTPPort(models.ModelSpec) *int      { return nil }
func (m *MockAdapter) Start(_ context.Context, spec models.ModelSpec) error {
	m.mu.Lock()
	m.loaded[spec.ID] = true
	m.mu.Unlock()
	return nil
}
func (m *MockAdapter) Stop(_ context.Context, spec models.ModelSpec) error {
	m.mu.Lock()
	delete(m.loaded, spec.ID)
	m.mu.Unlock()
	return nil
}
func (m *MockAdapter) Health(_ context.Context, spec models.ModelSpec) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loaded[spec.ID]
}
func (m *MockAdapter) Invoke(_ context.Context, spec models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	if progress != nil {
		half := 0.5
		ph := "mock inference"
		progress(&half, &ph)
	}
	switch spec.Modality {
	case models.ModalityLLM, models.ModalityVLM:
		return models.InvokeResult{Data: map[string]any{
			"id":      "chatcmpl-" + uuid.New().String()[:8],
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   spec.ID,
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "mock response from " + spec.ID}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 6, "total_tokens": 18},
		}}, nil
	case models.ModalityImage:
		return models.InvokeResult{Data: map[string]any{"data": []map[string]any{{"path": "/tmp/mock.png"}}}}, nil
	case models.ModalityVideo:
		return models.InvokeResult{Data: map[string]any{"data": []map[string]any{{"path": "/tmp/mock.mp4"}}, "path": "/tmp/mock.mp4"}}, nil
	case models.ModalityASR:
		return models.InvokeResult{Data: map[string]any{"text": "mock transcript", "language": "en", "segments": []any{}}}, nil
	case models.ModalityTTS:
		hdr := make([]byte, 48)
		copy(hdr[0:4], "RIFF")
		copy(hdr[8:12], "WAVE")
		return models.InvokeResult{Data: map[string]any{"audio": hdr, "media_type": "audio/wav", "path": "/tmp/mock.wav"}}, nil
	case models.ModalityOCR:
		return models.InvokeResult{Data: map[string]any{"text": "mock ocr text", "device": "mock"}}, nil
	default:
		return models.InvokeResult{Data: map[string]any{"ok": true, "model": spec.ID}}, nil
	}
}
func (m *MockAdapter) StreamInvoke(ctx context.Context, spec models.ModelSpec, _ models.InvokeRequest) (*StreamBody, error) {
	ch := make(chan []byte, 4)
	go func() {
		defer close(ch)
		id := "chatcmpl-" + uuid.New().String()[:8]
		c1, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "model": spec.ID,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": "mock "}}},
		})
		c2, _ := json.Marshal(map[string]any{
			"id": id, "object": "chat.completion.chunk", "model": spec.ID,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": "stream"}, "finish_reason": "stop"}},
		})
		for _, frame := range [][]byte{
			append(append([]byte("data: "), c1...), []byte("\n\n")...),
			append(append([]byte("data: "), c2...), []byte("\n\n")...),
			[]byte("data: [DONE]\n\n"),
		} {
			select {
			case ch <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	return &StreamBody{Chunks: ch, Err: func() error { return nil }, Close: func() error { return nil }}, nil
}
