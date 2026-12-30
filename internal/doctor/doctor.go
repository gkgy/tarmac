package doctor

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/clients"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/naming"
	"github.com/gkgy/tarmac/internal/onboard"
	"github.com/gkgy/tarmac/internal/scheduler"
)

var Engines = []string{
	"llama_cpp", "splash", "omlx", "h3metal", "h3capp", "strata",
	"comfyui", "faster_whisper", "qwen3_tts", "pokka_tts", "ocr",
}

var enginePackages = map[string]map[string]string{
	"faster_whisper": {"faster-whisper": "faster_whisper"},
	"qwen3_tts":      {"mlx-audio": "mlx_audio", "mlx": "mlx.core"},
	"pokka_tts":      {"pokka-tts": "pokka"},
	"ocr":            {"transformers": "transformers", "torch": "torch"},
	"h3metal":        {"h3metal": "h3metal"},
}

type remoteAPI struct {
	URL    string
	Source string
}

var remoteAPIs = map[string]remoteAPI{
	"llama_cpp":      {URL: "https://api.github.com/repos/ggml-org/llama.cpp/releases/latest", Source: "tag_name"},
	"splash":         {URL: "https://api.github.com/repos/incoai/splash/releases/latest", Source: "tag_name"},
	"comfyui":        {URL: "https://api.github.com/repos/comfyanonymous/ComfyUI/tags?per_page=1", Source: "tags"},
	"faster-whisper": {URL: "https://pypi.org/pypi/faster-whisper/json", Source: "pypi"},
	"mlx-audio":      {URL: "https://pypi.org/pypi/mlx-audio/json", Source: "pypi"},
	"mlx":            {URL: "https://pypi.org/pypi/mlx/json", Source: "pypi"},
	"pokka-tts":      {URL: "https://pypi.org/pypi/pokka-tts/json", Source: "pypi"},
	"h3metal":        {URL: "https://pypi.org/pypi/h3metal/json", Source: "pypi"},
}

const (
	llamaReleasesURL = "https://api.github.com/repos/ggml-org/llama.cpp/releases?per_page=3"
	splashUpdaterRel = ".local/share/splash-qwen/splash-update.py"
	pythonVersionsPy = `import importlib.metadata as metadata, json, sys
versions = {}
for name in sys.argv[1:]:
    try:
        versions[name] = metadata.version(name)
    except metadata.PackageNotFoundError:
        continue
print(json.dumps(versions))`
	publicIndexProbePy = `from importlib.metadata import distribution
import sys
package = distribution(sys.argv[1])
print("index" if not package.read_text("direct_url.json") and (package.read_text("INSTALLER") or "").strip() in {"pip", "uv"} else "direct")`
)

var (
	versionFrag     = `\d+(?:\.\d+)+(?:[a-zA-Z0-9.+!-]*)?`
	versionValRe    = regexp.MustCompile(`^(?:` + versionFrag + `|b?\d+)$`)
	shaRe           = regexp.MustCompile(`^[a-f0-9]{7,64}$`)
	llamaDirRe      = regexp.MustCompile(`^llama-(b\d+)$`)
	splashDirRe     = regexp.MustCompile(`^splash-(` + versionFrag + `)$`)
	llamaBuildRe    = regexp.MustCompile(`(?i)\bbuild[ \t]*[:=]?[ \t]*b?(\d+)\b`)
	llamaVerLineRe  = regexp.MustCompile(`(?im)^version[ \t]*[:=]?[ \t]*b?(\d+)(?:[ \t]|$)`)
	sha256DigestRe  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	splashVerRe     = regexp.MustCompile(`^1\.\d+\.\d+$`)
	plainVerRe      = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)
	remoteTransport = &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:    32,
		IdleConnTimeout: 60 * time.Second,
	}
)

type Residue struct {
	Name    string  `json:"name"`
	SizeGiB float64 `json:"size_gib"`
	Older   bool    `json:"older"`
}

type EngineHealth struct {
	Engine         string            `json:"engine"`
	Version        *string           `json:"version"`
	Healthy        bool              `json:"healthy"`
	Versions       map[string]string `json:"versions"`
	Notes          []string          `json:"notes"`
	Tips           []string          `json:"tips"`
	Siblings       []Residue         `json:"siblings"`
	ReclaimableGiB float64           `json:"reclaimable_gib"`
	CommitDate     *string           `json:"commit_date"`
	Clean          *bool             `json:"clean"`
	RemoteVersions map[string]string `json:"remote_versions"`
}

type ModelHealth struct {
	ModelID    string   `json:"model_id"`
	Engine     string   `json:"engine"`
	PathExists bool     `json:"path_exists"`
	Notes      []string `json:"notes"`
}

type DoctorReport struct {
	Engines        []EngineHealth             `json:"engines"`
	Models         []ModelHealth              `json:"models"`
	Volume         models.VolumeStatus        `json:"volume"`
	CachesIsolated bool                       `json:"caches_isolated"`
	Tips           []string                   `json:"tips"`
	LegacyWarnings []string                   `json:"legacy_warnings"`
	ClientSync     []clients.ClientSyncReport `json:"client_sync"`
	SSDCacheChecks []SSDCacheCheck            `json:"ssd_cache_checks"`
}

type UpgradePlan struct {
	Engine           string   `json:"engine"`
	CurrentVersion   *string  `json:"current_version"`
	TargetVersion    *string  `json:"target_version"`
	Strategy         string   `json:"strategy"`
	SafeAutoApply    bool     `json:"safe_auto_apply"`
	RequiresEviction bool     `json:"requires_eviction"`
	BackupNote       string   `json:"backup_note"`
	Availability     *string  `json:"availability"`
	Commands         []string `json:"commands"`
	PostChecks       []string `json:"post_checks"`
	RollbackCommands []string `json:"rollback_commands"`
}

type UpgradeRecord struct {
	Engine           string   `json:"engine"`
	Strategy         string   `json:"strategy"`
	StartedAt        string   `json:"started_at"`
	FinishedAt       string   `json:"finished_at"`
	PreviousVersion  *string  `json:"previous_version"`
	InstalledVersion *string  `json:"installed_version"`
	Outcome          string   `json:"outcome"`
	RollbackCommands []string `json:"rollback_commands"`
}

type UpgradeError struct {
	Msg     string
	Outcome string
}

func (e *UpgradeError) Error() string { return e.Msg }

type releaseAsset struct {
	Version string
	Name    string
	URL     string
	Size    int64
	SHA256  string
	APIURL  string
}

type installation struct {
	Health        EngineHealth
	Path          string
	Binary        string
	Candidate     string
	ActionBlocked bool
	Dependencies  map[string]string
	RunningFrom   map[string]bool
	CurrentLink   string
	Release       *releaseAsset
	Updater       string
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func runCmd(timeout time.Duration, env []string, includeStderr bool, name string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	var out []byte
	var err error
	if includeStderr {
		out, err = cmd.CombinedOutput()
	} else {
		out, err = cmd.Output()
	}
	if err != nil {
		return "", false
	}
	s := string(out)
	if slices.Contains(args, "-z") {
		return s, true
	}
	return strings.TrimSpace(s), true
}

func runGit(repo string, timeout time.Duration, args ...string) (string, bool) {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	env = append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	fullArgs := append([]string{"-C", repo, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
	return runCmd(timeout, env, false, "/usr/bin/git", fullArgs...)
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

func isSymlink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func lexists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func parseCLIVersion(engine, output string) string {
	if engine == "llama_cpp" {
		if m := llamaBuildRe.FindStringSubmatch(output); len(m) == 2 {
			return "b" + m[1]
		}
		if m := llamaVerLineRe.FindStringSubmatch(output); len(m) == 2 {
			return "b" + m[1]
		}
		return ""
	}
	pat := regexp.MustCompile(`(?i)^(?:` + regexp.QuoteMeta(engine) + `\s+)?(?:version\s*:?\s*)?v?(` + versionFrag + `)(?:\s+.*)?$`)
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if m := pat.FindStringSubmatch(strings.TrimSpace(lines[i])); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func binaryVersion(engine, path string, timeout time.Duration) string {
	if !isExecutableFile(path) {
		return ""
	}
	out, ok := runCmd(timeout, nil, true, path, "--version")
	if !ok {
		return ""
	}
	return parseCLIVersion(engine, out)
}

func splashLaunchable(root string) bool {
	fi, err := os.Stat(filepath.Join(root, "server", "server.py"))
	return isExecutableFile(filepath.Join(root, "engine", "splash")) &&
		isExecutableFile(filepath.Join(root, "python", "bin", "python3")) &&
		err == nil && fi.Mode().IsRegular()
}

func splashVersionFromManifest(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "release.json"))
	if err != nil {
		return ""
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	val, _ := doc["version"].(string)
	if val != "" && splashDirRe.MatchString("splash-"+val) {
		return val
	}
	return ""
}

func configuredPath(model *models.ModelSpec, key, defaultPath, home string) string {
	if model == nil {
		return defaultPath
	}
	val, ok := model.EngineConfig[key].(string)
	if !ok || val == "" {
		return defaultPath
	}
	if strings.HasPrefix(val, "~/") {
		return filepath.Join(home, val[2:])
	}
	return models.ExpandUser(val)
}

func subDirectories(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		p := filepath.Join(root, e.Name())
		fi, err := os.Lstat(p)
		if err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

type devIno struct {
	dev int32
	ino uint64
}

func dirSizeGiB(root string, seen map[devIno]bool) float64 {
	if seen == nil {
		seen = map[devIno]bool{}
	}
	var blocks int64
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fi, lErr := os.Lstat(p)
		if lErr != nil || fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			key := devIno{dev: st.Dev, ino: st.Ino}
			if !seen[key] {
				seen[key] = true
				if st.Nlink == 1 {
					blocks += st.Blocks
				}
			}
		}
		return nil
	})
	return math.Round(float64(blocks)*512.0/memory.GiB*1000) / 1000
}

func versionKey(v string) ([]int, bool) {
	plain := strings.TrimPrefix(strings.TrimPrefix(v, "b"), "v")
	if !plainVerRe.MatchString(plain) {
		return nil, false
	}
	parts := strings.Split(plain, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

func compareVerKeys(a, b []int) int {
	n := max(len(a), len(b))
	for i := range n {
		va, vb := 0, 0
		if i < len(a) {
			va = a[i]
		}
		if i < len(b) {
			vb = b[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

func newHealth(engine string) EngineHealth {
	return EngineHealth{
		Engine:         engine,
		Versions:       map[string]string{},
		Notes:          []string{},
		Tips:           []string{},
		Siblings:       []Residue{},
		RemoteVersions: map[string]string{},
	}
}

func probeBinaryInstall(engine string, engModels []models.ModelSpec, home string) installation {
	lib := filepath.Join(home, ".local", "lib")
	splash := engine == "splash"
	binary := "llama-server"
	pattern := llamaDirRe
	key := "executable"
	defaultPath := adapters.DefaultLlamaExecutable(home)
	if splash {
		binary = filepath.Join("engine", "splash")
		pattern = splashDirRe
		key = "installation"
		defaultPath = filepath.Join(lib, "splash-current")
	}

	var localModels []models.ModelSpec
	remoteLlamaCount := 0
	for _, m := range engModels {
		if !splash && m.IsRemoteLlamaCpp() {
			remoteLlamaCount++
			continue
		}
		localModels = append(localModels, m)
	}

	configuredSet := map[string]bool{}
	if len(localModels) == 0 {
		if !splash && remoteLlamaCount > 0 && !isExecutableFile(defaultPath) {
			report := newHealth(engine)
			report.Healthy = true
			report.Notes = append(report.Notes, "Remote llama_cpp endpoint(s) configured; local llama-server not required.")
			return installation{
				Health:       report,
				Binary:       binary,
				RunningFrom:  map[string]bool{},
				Dependencies: map[string]string{},
			}
		}
		configuredSet[defaultPath] = true
	} else {
		for i := range localModels {
			m := &localModels[i]
			if splash {
				configuredSet[configuredPath(m, key, defaultPath, home)] = true
			} else if sb, ok := m.EngineConfig["server_bin"].(string); ok && sb != "" {
				configuredSet[configuredPath(m, "server_bin", defaultPath, home)] = true
			} else {
				configuredSet[configuredPath(m, key, defaultPath, home)] = true
			}
		}
	}
	managedSplash := false
	attachedSplash := false
	for _, m := range engModels {
		if splash {
			if mg, _ := m.EngineConfig["managed"].(bool); mg {
				managedSplash = true
			} else {
				attachedSplash = true
			}
		}
	}

	roots := map[string]bool{}
	var paths []string
	for p := range configuredSet {
		if splash {
			roots[p] = true
			paths = append(paths, filepath.Join(p, binary))
		} else {
			roots[filepath.Dir(p)] = true
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)

	report := newHealth(engine)
	versionsSet := map[string]bool{}
	active := map[string]bool{}
	for _, p := range paths {
		root := filepath.Dir(p)
		if splash {
			root = filepath.Dir(filepath.Dir(p))
		}
		if res, err := filepath.EvalSymlinks(root); err == nil {
			root = res
		}
		active[root] = true
		match := pattern.FindStringSubmatch(filepath.Base(root))
		if !isExecutableFile(p) {
			report.Notes = append(report.Notes, "Configured engine executable is missing or not executable.")
		} else if managedSplash && !splashLaunchable(root) {
			report.Notes = append(report.Notes, "Managed Splash is missing its launcher or server module.")
		} else if splash && len(match) == 2 {
			versionsSet[match[1]] = true
		} else if ver := binaryVersion(engine, p, 4*time.Second); ver != "" {
			versionsSet[ver] = true
		} else {
			report.Notes = append(report.Notes, "Could not determine the installed version.")
		}
	}
	var sortedVers []string
	for v := range versionsSet {
		sortedVers = append(sortedVers, v)
	}
	sort.Strings(sortedVers)
	if len(sortedVers) > 0 {
		report.Version = strPtr(strings.Join(sortedVers, ", "))
	}
	report.Healthy = len(sortedVers) > 0 && len(report.Notes) == 0

	inst := installation{
		Health:        report,
		Binary:        binary,
		ActionBlocked: attachedSplash,
		RunningFrom:   active,
		Dependencies:  map[string]string{},
	}
	if attachedSplash {
		inst.Health.Notes = append(inst.Health.Notes, "Catalog attaches to a separately managed Splash service.")
	}
	if len(roots) == 1 {
		for r := range roots {
			inst.Path = r
		}
	}
	linkName := "llama-current"
	if splash {
		linkName = "splash-current"
	}
	link := filepath.Join(lib, linkName)
	libResolved, err := filepath.EvalSymlinks(lib)
	if err != nil {
		libResolved = lib
	}
	if inst.Health.Healthy && inst.Path == link && isSymlink(link) {
		if res, err := filepath.EvalSymlinks(link); err == nil && filepath.Dir(res) == libResolved {
			inst.CurrentLink = link
			updater := filepath.Join(home, splashUpdaterRel)
			if splash {
				if fi, err := os.Stat(updater); err == nil && fi.Mode().IsRegular() && splashLaunchable(link) &&
					inst.Health.Version != nil && splashVersionFromManifest(link) == *inst.Health.Version {
					inst.Updater = updater
				}
			}
		}
	}
	if !splash && inst.Health.Healthy && len(configuredSet) == 1 && configuredSet[defaultPath] &&
		filepath.Base(filepath.Dir(defaultPath)) == "llama-b12631" && !lexists(link) {
		allDefault := true
		for i := range localModels {
			m := &localModels[i]
			if sb, ok := m.EngineConfig["server_bin"].(string); ok && sb != "" {
				allDefault = false
				break
			}
			if ex, ok := m.EngineConfig[key].(string); ok && ex != "" && configuredPath(m, key, defaultPath, home) != filepath.Join(link, binary) {
				allDefault = false
				break
			}
		}
		if allDefault {
			inst.CurrentLink = link
		}
	}

	var curKey []int
	var hasCurKey bool
	if len(sortedVers) == 1 {
		curKey, hasCurKey = versionKey(sortedVers[0])
	}
	type cand struct {
		key  []int
		root string
	}
	var candidates []cand
	seenInodes := map[devIno]bool{}
	siblings := subDirectories(lib)
	for _, root := range siblings {
		match := pattern.FindStringSubmatch(filepath.Base(root))
		if len(match) != 2 {
			continue
		}
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			resolvedRoot = root
		}
		if active[resolvedRoot] {
			continue
		}
		vKey, okKey := versionKey(match[1])
		older := okKey && hasCurKey && compareVerKeys(vKey, curKey) < 0
		sz := dirSizeGiB(root, seenInodes)
		inst.Health.Siblings = append(inst.Health.Siblings, Residue{
			Name:    filepath.Base(root),
			SizeGiB: sz,
			Older:   older,
		})
		if older {
			inst.Health.ReclaimableGiB += sz
		}
		if okKey && hasCurKey && compareVerKeys(vKey, curKey) > 0 && !attachedSplash {
			verified := false
			if splash {
				verified = splashLaunchable(root)
			} else {
				verified = binaryVersion(engine, filepath.Join(root, binary), 4*time.Second) == match[1]
			}
			if verified {
				candidates = append(candidates, cand{key: vKey, root: root})
			}
		}
	}
	inst.Health.ReclaimableGiB = math.Round(inst.Health.ReclaimableGiB*1000) / 1000
	if inst.Health.ReclaimableGiB > 0 {
		inst.Health.Tips = append(inst.Health.Tips, "Older sibling builds may be reclaimable after checking legacy service references.")
	}
	if inst.Health.Healthy && len(candidates) > 0 && inst.Path != "" && isSymlink(inst.Path) &&
		filepath.Dir(inst.Path) == lib && filepath.Base(inst.Path) == linkName {
		if resolved, err := filepath.EvalSymlinks(inst.Path); err == nil {
			inSiblings := false
			for _, s := range siblings {
				sr, _ := filepath.EvalSymlinks(s)
				if s == resolved || sr == resolved {
					inSiblings = true
					break
				}
			}
			if inSiblings {
				best := candidates[0]
				for _, c := range candidates[1:] {
					if compareVerKeys(c.key, best.key) > 0 {
						best = c
					}
				}
				inst.Candidate = best.root
			}
		}
	}
	return inst
}

func packageVersions(pyExe string, pkgs map[string]string) map[string]string {
	if !isExecutableFile(pyExe) {
		return map[string]string{}
	}
	args := []string{"-I", "-B", "-c", pythonVersionsPy}
	for name := range pkgs {
		args = append(args, name)
	}
	out, ok := runCmd(5*time.Second, nil, false, pyExe, args...)
	if !ok || out == "" {
		return map[string]string{}
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(out), &parsed) != nil {
		return map[string]string{}
	}
	res := map[string]string{}
	for name := range pkgs {
		if val, ok := parsed[name].(string); ok && versionValRe.MatchString(val) {
			res[name] = val
		}
	}
	return res
}

func probeVenvInstall(engine string, engModels []models.ModelSpec, home string) installation {
	defaultPy := adapters.DiscoverExternalPythonVenv(home, engine)
	if defaultPy == "" && engine == "ocr" {
		cand := filepath.Join(home, "AI", "ComfyUI", ".venv", "bin", "python")
		if isExecutableFile(cand) {
			defaultPy = cand
		}
	}
	if defaultPy == "" {
		if p, err := exec.LookPath("python3"); err == nil {
			defaultPy = p
		}
	}
	pathsSet := map[string]bool{}
	if len(engModels) == 0 {
		if defaultPy != "" {
			pathsSet[defaultPy] = true
		}
	} else {
		for i := range engModels {
			p := configuredPath(&engModels[i], "python_executable", defaultPy, home)
			if p != "" {
				pathsSet[p] = true
			}
		}
	}
	var paths []string
	for p := range pathsSet {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	pkgs := enginePackages[engine]
	report := newHealth(engine)
	if len(paths) == 0 {
		report.Notes = append(report.Notes, "Configured Python runtime is missing or not executable.")
	}
	for _, py := range paths {
		if !isExecutableFile(py) {
			report.Notes = append(report.Notes, "Configured Python runtime is missing or not executable.")
			continue
		}
		vers := packageVersions(py, pkgs)
		for name, val := range vers {
			if prev, ok := report.Versions[name]; ok && prev != val {
				report.Versions[name] = prev + ", " + val
			} else {
				report.Versions[name] = val
			}
		}
		var missing []string
		for name := range pkgs {
			if _, ok := vers[name]; !ok {
				missing = append(missing, name)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			report.Notes = append(report.Notes, "Missing package metadata: "+strings.Join(missing, ", ")+".")
		}
	}
	var verParts []string
	var pkgNames []string
	for name := range report.Versions {
		pkgNames = append(pkgNames, name)
	}
	sort.Strings(pkgNames)
	for _, name := range pkgNames {
		verParts = append(verParts, name+" "+report.Versions[name])
	}
	if len(verParts) > 0 {
		report.Version = strPtr(strings.Join(verParts, ", "))
	}
	report.Healthy = len(report.Notes) == 0 && len(verParts) > 0
	var singlePath string
	if len(paths) == 1 {
		singlePath = paths[0]
	}
	return installation{
		Health:       report,
		Path:         singlePath,
		Dependencies: pkgs,
		RunningFrom:  pathsSet,
	}
}

func officialComfyOrigin(origin string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil {
		return false
	}
	p := strings.ToLower(strings.TrimSuffix(u.Path, ".git"))
	return u.Scheme == "https" && u.Host == "github.com" && u.RawQuery == "" && u.Fragment == "" &&
		(p == "/comfy-org/comfyui" || p == "/comfyanonymous/comfyui")
}

func probeComfyInstall(engModels []models.ModelSpec, home string) installation {
	report := newHealth("comfyui")
	repoSet := map[string]bool{}
	defRepo := filepath.Join(home, "AI", "ComfyUI")
	list := engModels
	if len(list) == 0 {
		list = []models.ModelSpec{{}}
	}
	for i := range list {
		var m *models.ModelSpec
		if list[i].ID != "" {
			m = &list[i]
		}
		repo := configuredPath(m, "installation", defRepo, home)
		repoSet[repo] = true
		extra := configuredPath(m, "extra_model_paths", filepath.Join(repo, "extra_model_paths.yaml"), home)
		if fi, err := os.Stat(extra); err != nil || !fi.Mode().IsRegular() {
			report.Notes = append(report.Notes, "Missing extra_model_paths.yaml.")
		}
		if !isExecutableFile(filepath.Join(repo, ".venv", "bin", "python")) {
			report.Notes = append(report.Notes, "Configured ComfyUI environment is missing or not executable.")
		}
	}
	var repos []string
	for r := range repoSet {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	shaSet := map[string]bool{}
	var dates []time.Time
	allSHA := true
	allCleanKnown := true
	allClean := true
	runningFrom := map[string]bool{}
	for _, repo := range repos {
		runningFrom[filepath.Join(repo, ".venv", "bin", "python")] = true
		sha, ok := runGit(repo, 4*time.Second, "rev-parse", "--short", "HEAD")
		if ok && shaRe.MatchString(sha) {
			shaSet[sha] = true
		} else {
			allSHA = false
		}
		if dtStr, ok := runGit(repo, 4*time.Second, "show", "-s", "--format=%cs", "HEAD"); ok {
			if dt, err := time.Parse("2006-01-02", dtStr); err == nil {
				dates = append(dates, dt)
			}
		}
		if st, ok := runGit(repo, 4*time.Second, "status", "--porcelain"); ok {
			if st != "" {
				allClean = false
			}
		} else {
			allCleanKnown = false
		}
	}
	var shas []string
	for s := range shaSet {
		shas = append(shas, s)
	}
	sort.Strings(shas)
	if len(shas) > 0 {
		report.Version = strPtr(strings.Join(shas, ", "))
	}
	if len(dates) > 0 {
		earliest := dates[0]
		for _, d := range dates[1:] {
			if d.Before(earliest) {
				earliest = d
			}
		}
		report.CommitDate = strPtr(earliest.Format("2006-01-02"))
		if time.Since(earliest) > 30*24*time.Hour {
			report.Tips = append(report.Tips, "Installed ComfyUI commit is over 30 days old. Check upstream before upgrading.")
		}
	}
	if allCleanKnown {
		report.Clean = &allClean
		if !allClean {
			report.Notes = append(report.Notes, "Git worktree has uncommitted changes.")
		}
	}
	if !allSHA {
		report.Notes = append(report.Notes, "Could not read the installed Git revision.")
	}
	report.Healthy = allSHA && len(report.Notes) == 0
	var single string
	if len(repos) == 1 {
		single = repos[0]
	}
	return installation{
		Health:       report,
		Path:         single,
		Dependencies: map[string]string{},
		RunningFrom:  runningFrom,
	}
}

func probeEngine(engine string, engModels []models.ModelSpec, cfg *config.TarmacConfig, home string, ssdMounted bool) installation {
	extRoot := models.ExpandUser(cfg.Storage.ExternalRoot)
	modelsRoot := models.ExpandUser(cfg.Storage.ModelsRoot)
	switch engine {
	case "llama_cpp", "splash":
		return probeBinaryInstall(engine, engModels, home)
	case "faster_whisper", "qwen3_tts", "pokka_tts", "ocr":
		inst := probeVenvInstall(engine, engModels, home)
		if engine == "ocr" {
			ocrDir := filepath.Join(modelsRoot, "OCR", "GLM-OCR")
			if fi, err := os.Stat(ocrDir); !ssdMounted || err != nil || !fi.IsDir() {
				inst.Health.Notes = append(inst.Health.Notes, "Default GLM-OCR model directory unavailable.")
				if len(engModels) == 0 {
					inst.Health.Healthy = false
				}
			}
		}
		return inst
	case "comfyui":
		return probeComfyInstall(engModels, home)
	case "h3capp", "strata":
		report := newHealth(engine)
		app := "H3cApp"
		if engine == "strata" {
			app = "Strata"
		}
		plist := fmt.Sprintf("/Applications/%s.app/Contents/Info.plist", app)
		if ver, ok := runCmd(2*time.Second, nil, false, "/usr/bin/defaults", "read", plist, "CFBundleShortVersionString"); ok && versionValRe.MatchString(ver) {
			report.Version = strPtr(ver)
		} else {
			report.Notes = append(report.Notes, app+".app Info.plist unavailable.")
		}
		if engine == "h3capp" {
			imported := filepath.Join(extRoot, "AI", "H3cApp", "Imported")
			if fi, err := os.Stat(imported); !ssdMounted || err != nil || !fi.IsDir() {
				report.Notes = append(report.Notes, "H3cApp Imported directory unavailable on the external SSD.")
			} else {
				report.Notes = append(report.Notes, fmt.Sprintf("H3cApp Imported contains %d model directories.", len(subDirectories(imported))))
			}
			fi, err := os.Stat(imported)
			report.Healthy = report.Version != nil && ssdMounted && err == nil && fi.IsDir()
		} else {
			builds := subDirectories(filepath.Join(home, ".local", "share", "strata", "local-builds"))
			if len(builds) > 0 {
				names := make([]string, len(builds))
				for i, b := range builds {
					names[i] = filepath.Base(b)
				}
				report.Notes = append(report.Notes, "Local builds: "+strings.Join(names, ", "))
			}
			report.Healthy = report.Version != nil
		}
		return installation{Health: report, Dependencies: map[string]string{}, RunningFrom: map[string]bool{}}
	default:
		// omlx, h3metal
		report := newHealth(engine)
		defBin := filepath.Join(home, ".omlx", "bin", "omlx")
		if engine == "h3metal" {
			defBin = filepath.Join(home, ".local", "bin", "h3metal")
		}
		pathsSet := map[string]bool{}
		if len(engModels) == 0 {
			pathsSet[defBin] = true
		} else {
			for i := range engModels {
				pathsSet[configuredPath(&engModels[i], "executable", defBin, home)] = true
			}
		}
		var paths []string
		for p := range pathsSet {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		verSet := map[string]bool{}
		for _, p := range paths {
			v := binaryVersion(engine, p, 4*time.Second)
			if v == "" {
				report.Notes = append(report.Notes, "Configured executable unavailable or version probe did not return a version.")
			} else {
				verSet[v] = true
			}
		}
		var vers []string
		for v := range verSet {
			vers = append(vers, v)
		}
		sort.Strings(vers)
		if len(vers) > 0 {
			report.Version = strPtr(strings.Join(vers, ", "))
		}
		report.Healthy = len(vers) > 0 && len(report.Notes) == 0

		if engine == "h3metal" && ssdMounted {
			state := filepath.Join(extRoot, "AI", "h3metal", "state")
			py := filepath.Join(filepath.Dir(state), "venv", "bin", "python")
			inst := installation{Health: report, Dependencies: map[string]string{}, RunningFrom: map[string]bool{}}
			if isExecutableFile(py) {
				if pvers := packageVersions(py, enginePackages[engine]); len(pvers) > 0 {
					inst.Health.Versions = pvers
					idxOut, ok := runCmd(4*time.Second, nil, false, py, "-I", "-B", "-c", publicIndexProbePy, engine)
					indexed := ok && idxOut == "index"
					knownExes := map[string]bool{
						filepath.Join(home, ".local", "bin", "h3metal"): true,
						filepath.Join(filepath.Dir(py), "h3metal"):      true,
					}
					allKnown := true
					for p := range pathsSet {
						if !knownExes[p] {
							allKnown = false
							break
						}
					}
					inst.RunningFrom = map[string]bool{py: true}
					if indexed && allKnown && inst.Health.Version != nil && *inst.Health.Version == pvers[engine] {
						inst.Path = py
						inst.Dependencies = enginePackages[engine]
					} else if !indexed {
						inst.Health.Notes = append(inst.Health.Notes, "H3Metal is installed from a local or direct-source distribution.")
					}
				}
			}
			converted := filepath.Join(state, "model")
			chkDir := filepath.Join(state, "checkpoint")
			if fi, err := os.Stat(chkDir); err == nil && fi.IsDir() {
				allConv := true
				for _, f := range []string{"dit.h3m", "te.h3m", "vae.h3m"} {
					if s, err := os.Stat(filepath.Join(converted, f)); err != nil || !s.Mode().IsRegular() {
						allConv = false
						break
					}
				}
				if allConv {
					inst.Health.ReclaimableGiB = dirSizeGiB(chkDir, nil)
					inst.Health.Tips = append(inst.Health.Tips, fmt.Sprintf(
						"Converted H3 model present; raw checkpoint occupies %g GiB. Keep it if reconversion or another workflow needs it.",
						inst.Health.ReclaimableGiB,
					))
				}
			}
			searchDirs := []string{converted}
			for _, m := range engModels {
				searchDirs = append(searchDirs, m.ExpandedPath())
			}
			pdmdFound := false
			for _, d := range searchDirs {
				matches, _ := filepath.Glob(filepath.Join(d, "dit-pdmd*"))
				for _, m := range matches {
					if fi, err := os.Stat(m); err == nil && fi.Mode().IsRegular() {
						pdmdFound = true
						break
					}
				}
				if pdmdFound {
					break
				}
			}
			if pdmdFound {
				inst.Health.Notes = append(inst.Health.Notes, "Converted PDMD found; supports 2–4 step generation.")
			} else {
				inst.Health.Tips = append(inst.Health.Tips, "PDMD is not converted in the model directory. A compatible PDMD conversion enables 2–4 steps.")
			}
			return inst
		}
		if report.Version == nil && len(report.Notes) == 0 {
			report.Notes = append(report.Notes, "Could not determine the installed version.")
		}
		return installation{Health: report, Dependencies: map[string]string{}, RunningFrom: map[string]bool{}}
	}
}

func parseRemoteVersion(data any, source string) string {
	var raw string
	switch source {
	case "tags":
		if arr, ok := data.([]any); ok && len(arr) > 0 {
			if first, ok := arr[0].(map[string]any); ok {
				raw, _ = first["name"].(string)
			}
		}
	case "pypi":
		if m, ok := data.(map[string]any); ok {
			if info, ok := m["info"].(map[string]any); ok {
				raw, _ = info["version"].(string)
			}
		}
	default:
		if m, ok := data.(map[string]any); ok {
			raw, _ = m[source].(string)
		}
	}
	if raw != "" && versionValRe.MatchString(strings.TrimPrefix(raw, "v")) {
		return raw
	}
	return ""
}

func parseReleaseAsset(data any, engine string) *releaseAsset {
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	if draft, _ := m["draft"].(bool); draft {
		return nil
	}
	tag := parseRemoteVersion(m, "tag_name")
	if tag == "" {
		return nil
	}
	ver := strings.TrimPrefix(tag, "v")
	var repo string
	var names []string
	if engine == "llama_cpp" && llamaDirRe.MatchString("llama-"+tag) {
		repo = "ggml-org/llama.cpp"
		names = []string{"llama-" + tag + "-bin-macos-arm64.tar.gz", "llama-" + tag + "-bin-macos-arm64.zip"}
	} else if engine == "splash" {
		if pre, _ := m["prerelease"].(bool); pre || !splashVerRe.MatchString(ver) {
			return nil
		}
		vk, ok := versionKey(ver)
		if !ok || compareVerKeys(vk, []int{1, 4, 0}) < 0 {
			return nil
		}
		repo = "incoai/splash"
		names = []string{"splash-" + ver + "-arm64-macos26.tar.gz"}
	} else {
		return nil
	}
	assets, _ := m["assets"].([]any)
	for _, name := range names {
		expectedURL := fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, tag, name)
		for _, item := range assets {
			am, ok := item.(map[string]any)
			if !ok || am["name"] != name || am["browser_download_url"] != expectedURL {
				continue
			}
			szFloat, okSz := am["size"].(float64)
			digest, _ := am["digest"].(string)
			if okSz && szFloat > 0 && sha256DigestRe.MatchString(digest) {
				apiURL := ""
				if idFloat, okID := am["id"].(float64); okID && idFloat > 0 {
					apiURL = fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/%d", repo, int64(idFloat))
				}
				return &releaseAsset{
					Version: ver,
					Name:    name,
					URL:     expectedURL,
					Size:    int64(szFloat),
					SHA256:  strings.TrimPrefix(digest, "sha256:"),
					APIURL:  apiURL,
				}
			}
		}
	}
	return nil
}

func fetchRemoteVersions(installs []*installation) {
	checks := map[string][]string{}
	unique := map[string]bool{}
	for _, inst := range installs {
		eng := inst.Health.Engine
		var names []string
		seen := map[string]bool{}
		addName := func(n string) {
			if seen[n] {
				return
			}
			if _, ok := remoteAPIs[n]; !ok {
				return
			}
			if n == "h3metal" {
				if _, ok := inst.Dependencies[n]; !ok {
					return
				}
			}
			seen[n] = true
			names = append(names, n)
			unique[n] = true
		}
		addName(eng)
		for dep := range inst.Dependencies {
			addName(dep)
		}
		checks[eng] = names
	}
	if len(unique) == 0 {
		return
	}

	type fetchRes struct {
		ver   string
		asset *releaseAsset
	}
	results := map[string]fetchRes{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 8 * time.Second, Transport: remoteTransport}

	fetchJSON := func(u string) (any, error) {
		resp, err := client.Get(u)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		var out any
		if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&out); err != nil {
			return nil, err
		}
		return out, nil
	}

	for name := range unique {
		wg.Add(1)
		go func(n string) {
			defer wg.Done()
			api := remoteAPIs[n]
			data, err := fetchJSON(api.URL)
			if err != nil {
				return
			}
			ver := parseRemoteVersion(data, api.Source)
			asset := parseReleaseAsset(data, n)
			if n == "llama_cpp" && asset == nil {
				if relData, rErr := fetchJSON(llamaReleasesURL); rErr == nil {
					if arr, ok := relData.([]any); ok {
						for _, row := range arr {
							if cand := parseReleaseAsset(row, n); cand != nil {
								if asset == nil {
									asset = cand
								} else {
									k1, _ := versionKey(cand.Version)
									k2, _ := versionKey(asset.Version)
									if compareVerKeys(k1, k2) > 0 {
										asset = cand
									}
								}
							}
						}
					}
				}
			}
			if asset != nil {
				ver = asset.Version
			}
			mu.Lock()
			results[n] = fetchRes{ver: ver, asset: asset}
			mu.Unlock()
		}(name)
	}
	wg.Wait()

	for _, inst := range installs {
		for _, n := range checks[inst.Health.Engine] {
			res := results[n]
			if res.ver != "" {
				inst.Health.RemoteVersions[n] = res.ver
				if res.asset != nil {
					inst.Release = res.asset
				}
			} else {
				inst.Health.Notes = append(inst.Health.Notes, "remote_check_error: "+n)
			}
		}
	}
}

func checkModelHealth(cfg *config.TarmacConfig, m models.ModelSpec, vol models.VolumeStatus, modelsByID map[string]models.ModelSpec, home string) ModelHealth {
	if m.Engine == "auto_route" {
		notes := scheduler.ValidateAutoRouteConfig(m, modelsByID)
		return ModelHealth{ModelID: m.ID, Engine: m.Engine, PathExists: len(notes) == 0, Notes: notes}
	}
	if m.IsRemoteLlamaCpp() {
		mh := ModelHealth{ModelID: m.ID, Engine: m.Engine, PathExists: true, Notes: []string{}}
		if err := adapters.ValidateRemoteLlamaConfig(m); err != nil {
			mh.PathExists = false
			mh.Notes = append(mh.Notes, err.Error())
		}
		if m.EstRamGB > cfg.Memory.HardBudgetGB {
			mh.Notes = append(mh.Notes, fmt.Sprintf("Estimate exceeds the global %g GiB hard budget.", cfg.Memory.HardBudgetGB))
		}
		return mh
	}
	_, sErr := os.Stat(m.ExpandedPath())
	pathExists := (!m.RequiresExternalSSD() || vol.Mounted) && sErr == nil
	mh := ModelHealth{ModelID: m.ID, Engine: m.Engine, PathExists: pathExists, Notes: []string{}}
	if !pathExists {
		mh.Notes = append(mh.Notes, "Model path unavailable.")
	}
	if !slices.Contains(Engines, m.Engine) && m.Engine != "laya_mlx" {
		mh.Notes = append(mh.Notes, "No built-in doctor probe for this engine.")
	}
	for _, key := range []string{"model_file", "mmproj_file", "draft_model_file", "prepared_model_path"} {
		if raw, ok := m.EngineConfig[key]; ok && raw != nil {
			p := configuredPath(&m, key, m.ExpandedPath(), home)
			if !filepath.IsAbs(p) {
				p = filepath.Join(m.ExpandedPath(), p)
			}
			if pathExists {
				if _, err := os.Stat(p); err != nil {
					mh.Notes = append(mh.Notes, fmt.Sprintf("Configured %s unavailable.", key))
				}
			}
		}
	}
	if rawBin, ok := m.EngineConfig["server_bin"]; ok && rawBin != nil {
		if s, ok := rawBin.(string); !ok || !isExecutableFile(configuredPath(&m, "server_bin", "", home)) || s == "" {
			mh.Notes = append(mh.Notes, "Configured server_bin unavailable or not executable.")
		}
	}
	limit := cfg.Memory.HardBudgetGB
	switch m.Tier {
	case models.TierMicro:
		limit = cfg.Memory.MicroBudgetGB
	case models.TierWarm:
		limit = cfg.Memory.SoftBudgetGB
	}
	if m.EstRamGB > limit {
		mh.Notes = append(mh.Notes, fmt.Sprintf("%s estimate %g GiB exceeds %g GiB tier budget.", m.Tier, m.EstRamGB, limit))
	}
	if limit != cfg.Memory.HardBudgetGB && m.EstRamGB > cfg.Memory.HardBudgetGB {
		mh.Notes = append(mh.Notes, fmt.Sprintf("Estimate exceeds the global %g GiB hard budget.", cfg.Memory.HardBudgetGB))
	}
	return mh
}

func RunDoctor(cfg *config.TarmacConfig, catalog *models.ModelCatalog, checkRemote bool) DoctorReport {
	home, _ := os.UserHomeDir()
	return RunDoctorWithHome(cfg, catalog, checkRemote, home)
}

func RunDoctorWithHome(cfg *config.TarmacConfig, catalog *models.ModelCatalog, checkRemote bool, home string) DoctorReport {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	vol := memory.NewVolumeGuard(cfg.Storage).Status()
	_, envErr := memory.BuildSubprocessEnv(cfg.Storage)
	cachesIsolated := envErr == nil

	byEngine := map[string][]models.ModelSpec{}
	modelsByID := map[string]models.ModelSpec{}
	for _, m := range catalog.Models {
		byEngine[m.Engine] = append(byEngine[m.Engine], m)
		modelsByID[m.ID] = m
	}

	installs := make([]*installation, len(Engines))
	var wg sync.WaitGroup
	for i, eng := range Engines {
		wg.Add(1)
		go func(idx int, e string) {
			defer wg.Done()
			inst := probeEngine(e, byEngine[e], cfg, home, vol.Mounted)
			installs[idx] = &inst
		}(i, eng)
	}
	wg.Wait()
	if checkRemote {
		fetchRemoteVersions(installs)
	}

	engines := make([]EngineHealth, len(installs))
	for i, inst := range installs {
		engines[i] = inst.Health
	}
	modelHealths := make([]ModelHealth, 0, len(catalog.Models))
	for _, m := range catalog.Models {
		modelHealths = append(modelHealths, checkModelHealth(cfg, m, vol, modelsByID, home))
	}

	migrations := onboard.PlanMigration(home, catalog, cfg.Server.Port)
	legacyWarnings := []string{}
	groupedNotes := map[string][]string{}
	var targetOrder []string
	for _, entry := range migrations {
		if _, seen := groupedNotes[entry.Target]; !seen {
			targetOrder = append(targetOrder, entry.Target)
		}
		for _, n := range entry.Notes {
			if !slices.Contains(groupedNotes[entry.Target], n) {
				groupedNotes[entry.Target] = append(groupedNotes[entry.Target], n)
			}
		}
	}
	for _, tgt := range targetOrder {
		if len(groupedNotes[tgt]) > 0 {
			legacyWarnings = append(legacyWarnings, fmt.Sprintf("%s: %s", tgt, strings.Join(groupedNotes[tgt], " ")))
		}
	}

	expectedURL := fmt.Sprintf("http://%s:%d/v1", cfg.Server.Host, cfg.Server.Port)
	syncRep := clients.CheckPiModelsConsistency(home, catalog, expectedURL, false, false, true, "")

	ssdChecks := checkSSDCacheWear(cfg, catalog, home)
	tips := []string{}
	if !cachesIsolated {
		tips = append(tips, "External SSD cache and output isolation could not be verified.")
	}
	return DoctorReport{
		Engines:        engines,
		Models:         modelHealths,
		Volume:         vol,
		CachesIsolated: cachesIsolated,
		Tips:           tips,
		LegacyWarnings: legacyWarnings,
		ClientSync:     []clients.ClientSyncReport{syncRep},
		SSDCacheChecks: ssdChecks,
	}
}

// --- Upgrade Planning & Safe Reversible Execution ---

func protectedRoots(cfg *config.TarmacConfig, catalog *models.ModelCatalog, home string) []string {
	roots := []string{
		filepath.Join(home, "Library", "LaunchAgents"),
		models.ExpandUser(cfg.Storage.ModelsRoot),
	}
	for _, m := range catalog.Models {
		roots = append(roots, m.ExpandedPath())
	}
	return roots
}

func pathIsRel(p, base string) bool {
	rel, err := filepath.Rel(base, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func trustedPath(p string, protected []string, includeDescendants bool) bool {
	absP, err := filepath.Abs(p)
	if err != nil {
		absP = filepath.Clean(p)
	}
	resP, err := memory.ResolvePathWithParents(absP)
	if err != nil {
		resP = absP
	}
	for _, candidate := range []string{absP, resP} {
		for _, part := range strings.Split(filepath.ToSlash(candidate), "/") {
			if strings.HasSuffix(strings.ToLower(part), ".app") {
				return false
			}
		}
	}
	for _, root := range protected {
		absR, err := filepath.Abs(root)
		if err != nil {
			absR = filepath.Clean(root)
		}
		resR, err := memory.ResolvePathWithParents(absR)
		if err != nil {
			resR = absR
		}
		if pathIsRel(absP, absR) || pathIsRel(resP, resR) || (includeDescendants && pathIsRel(resR, resP)) {
			return false
		}
	}
	return true
}

func venvRoot(pyExe string) string {
	root := filepath.Dir(filepath.Dir(pyExe))
	if res, err := filepath.EvalSymlinks(root); err == nil {
		return res
	}
	return filepath.Clean(root)
}

func pipReady(pyExe string) bool {
	base := filepath.Base(pyExe)
	if (base != "python" && base != "python3") || filepath.Base(filepath.Dir(pyExe)) != "bin" {
		return false
	}
	root := venvRoot(pyExe)
	fi, err := os.Stat(filepath.Join(root, "pyvenv.cfg"))
	return err == nil && fi.Mode().IsRegular()
}

func gitReady(repo string) bool {
	if fi, err := os.Stat(filepath.Join(repo, ".git")); err != nil || !fi.IsDir() {
		return false
	}
	resRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		resRepo = filepath.Clean(repo)
	}
	top, ok1 := runGit(repo, 4*time.Second, "rev-parse", "--show-toplevel")
	st, ok2 := runGit(repo, 4*time.Second, "status", "--porcelain", "--untracked-files=all")
	origin, ok3 := runGit(repo, 4*time.Second, "remote", "get-url", "origin")
	up, ok4 := runGit(repo, 4*time.Second, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	return ok1 && top == resRepo && ok2 && st == "" && ok3 && officialComfyOrigin(origin) && ok4 && strings.HasPrefix(up, "origin/")
}

func buildReleasePlan(inst *installation, protected []string) *UpgradePlan {
	engine := inst.Health.Engine
	link := inst.CurrentLink
	if link == "" || !trustedPath(link, protected, false) {
		return nil
	}
	parentRes, err := filepath.EvalSymlinks(filepath.Dir(link))
	if err != nil || parentRes != filepath.Dir(link) {
		return nil
	}
	splash := engine == "splash"
	prefix := "llama"
	if splash {
		prefix = "splash"
		if inst.Updater == "" || !trustedPath(inst.Updater, protected, false) || isSymlink(inst.Updater) {
			return nil
		}
	} else if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return nil
	}
	cur := ""
	if inst.Health.Version != nil {
		cur = *inst.Health.Version
	}
	var target *string
	var nextVer string
	if inst.Release != nil {
		nextVer = inst.Release.Version
		target = strPtr(nextVer)
	}
	oldKey, okOld := versionKey(cur)
	nextKey, okNext := versionKey(nextVer)
	var availability *string
	if inst.Release == nil || !okOld || !okNext {
		availability = strPtr("check_remote")
	} else if compareVerKeys(nextKey, oldKey) <= 0 {
		availability = strPtr("current")
	} else {
		dest := filepath.Join(filepath.Dir(link), prefix+"-"+nextVer)
		if isSymlink(dest) || !trustedPath(dest, protected, true) {
			availability = strPtr("unavailable")
		}
	}
	resolved, _ := filepath.EvalSymlinks(link)
	pat := llamaDirRe
	if splash {
		pat = splashDirRe
	}
	if isSymlink(link) && (filepath.Dir(resolved) != filepath.Dir(link) || !pat.MatchString(filepath.Base(resolved))) {
		return nil
	}
	linkText := fmt.Sprintf(`"$HOME/.local/lib/%s"`, filepath.Base(link))
	rollback := "rm " + linkText
	if isSymlink(link) {
		rollback = fmt.Sprintf("ln -sfn %s %s", filepath.Base(resolved), linkText)
	}
	strategy := "github_release"
	backupNote := "Keep the previous llama.cpp build. The official arm64 archive is verified before switching the current link."
	cmds := []string{fmt.Sprintf("Verify %s archive SHA-256 and atomically switch %s.", prefix, filepath.Base(link))}
	post := []string{fmt.Sprintf("%s/llama-server --version", linkText)}
	if splash {
		strategy = "script_updater"
		backupNote = "Keep the previous Splash runtime. The installed updater verifies the archive and can restart the registered service."
		cmds = []string{`python3 "$HOME/.local/share/splash-qwen/splash-update.py" apply --expected "$RELEASE_VERSION" --archive "$VERIFIED_ARCHIVE"`}
		post = []string{"readlink " + linkText}
	}
	return &UpgradePlan{
		Engine:           engine,
		CurrentVersion:   inst.Health.Version,
		TargetVersion:    target,
		Strategy:         strategy,
		SafeAutoApply:    availability == nil,
		RequiresEviction: true,
		BackupNote:       backupNote,
		Availability:     availability,
		Commands:         cmds,
		PostChecks:       post,
		RollbackCommands: []string{rollback},
	}
}

func planForInstallation(inst *installation, home string, protected []string) UpgradePlan {
	health := inst.Health
	engine := health.Engine
	if engine == "h3capp" || engine == "strata" {
		return UpgradePlan{
			Engine: engine, CurrentVersion: health.Version, RequiresEviction: true,
			Strategy: "app_manual", SafeAutoApply: false,
			BackupNote:       "Update the application manually using its UI or an official DMG. Retain the existing application for rollback.",
			Commands:         []string{},
			PostChecks:       []string{},
			RollbackCommands: []string{},
		}
	}
	relPlan := buildReleasePlan(inst, protected)
	if relPlan != nil && (relPlan.SafeAutoApply || inst.Candidate == "" || inst.ActionBlocked) {
		return *relPlan
	}
	trusted := inst.Path != "" && trustedPath(inst.Path, protected, false)
	if trusted && !inst.ActionBlocked && inst.Candidate != "" && trustedPath(inst.Candidate, protected, false) {
		candBase := filepath.Base(inst.Candidate)
		_, tgt, _ := strings.Cut(candBase, "-")
		rel, _ := filepath.Rel(home, inst.Path)
		linkExpr := fmt.Sprintf(`"$HOME/%s"`, filepath.ToSlash(rel))
		prevRes, _ := filepath.EvalSymlinks(inst.Path)
		prevName := filepath.Base(prevRes)
		post := fmt.Sprintf(`test -x %s/%s`, linkExpr, inst.Binary)
		if engine == "llama_cpp" {
			post = fmt.Sprintf(`%s/%s --version`, linkExpr, inst.Binary)
		} else {
			post += fmt.Sprintf(` && test -x %s/python/bin/python3 && test -f %s/server/server.py`, linkExpr, linkExpr)
		}
		return UpgradePlan{
			Engine: engine, CurrentVersion: health.Version, TargetVersion: strPtr(tgt),
			Strategy: "symlink_switch", SafeAutoApply: true, RequiresEviction: true,
			BackupNote:       fmt.Sprintf("Keep both sibling builds. The current link resolves to %s.", prevName),
			Commands:         []string{fmt.Sprintf("ln -sfn %s %s", candBase, linkExpr)},
			PostChecks:       []string{post},
			RollbackCommands: []string{fmt.Sprintf("ln -sfn %s %s", prevName, linkExpr)},
		}
	}
	if trusted && engine == "comfyui" && health.Healthy && health.Clean != nil && *health.Clean &&
		trustedPath(inst.Path, protected, true) && gitReady(inst.Path) {
		if oldSHA, ok := runGit(inst.Path, 4*time.Second, "rev-parse", "HEAD"); ok && shaRe.MatchString(oldSHA) {
			return UpgradePlan{
				Engine: engine, CurrentVersion: health.Version, TargetVersion: strPtr(health.RemoteVersions[engine]),
				Strategy: "git_pull", SafeAutoApply: true, RequiresEviction: true,
				BackupNote: "Set COMFYUI_DIR to the configured checkout. Keep its current revision for rollback. The update verifies the tracked branch tip and checks for ignored-file collisions before fast-forwarding. The remote tag is informational.",
				Commands: []string{
					`git -C "$COMFYUI_DIR" fetch --no-recurse-submodules origin`,
					`git -C "$COMFYUI_DIR" pull --ff-only --no-recurse-submodules . "$VERIFIED_UPSTREAM_SHA"`,
				},
				PostChecks: []string{
					`git -C "$COMFYUI_DIR" rev-parse --short HEAD`,
					`git -C "$COMFYUI_DIR" status --porcelain`,
				},
				RollbackCommands: []string{fmt.Sprintf(`git -C "$COMFYUI_DIR" reset --hard %s`, oldSHA)},
			}
		}
	}
	if trusted && (engine == "faster_whisper" || engine == "qwen3_tts" || engine == "pokka_tts" || engine == "h3metal") &&
		health.Healthy && pipReady(inst.Path) && trustedPath(venvRoot(inst.Path), protected, true) {
		var pkgKeys []string
		for k := range health.Versions {
			pkgKeys = append(pkgKeys, k)
		}
		sort.Strings(pkgKeys)
		var pkgSpecs, pinSpecs, targetParts []string
		targets := map[string]string{}
		for _, pkg := range pkgKeys {
			pinSpecs = append(pinSpecs, fmt.Sprintf("%s==%s", pkg, health.Versions[pkg]))
			if rv, ok := health.RemoteVersions[pkg]; ok && rv != "" {
				targets[pkg] = rv
				pkgSpecs = append(pkgSpecs, fmt.Sprintf("%s==%s", pkg, strings.TrimPrefix(rv, "v")))
				targetParts = append(targetParts, fmt.Sprintf("%s %s", pkg, rv))
			} else {
				pkgSpecs = append(pkgSpecs, pkg)
			}
		}
		var imports []string
		for _, pkg := range pkgKeys {
			if mod, ok := inst.Dependencies[pkg]; ok {
				imports = append(imports, mod)
			}
		}
		prefix := `uv pip install --python "$VENV_PYTHON" --no-deps`
		var availability *string
		if engine == "h3metal" {
			prefix += " --default-index https://pypi.org/simple"
			if tgt, ok := targets[engine]; !ok {
				availability = strPtr("check_remote")
			} else {
				ik, okI := versionKey(health.Versions[engine])
				rk, okR := versionKey(tgt)
				if tgt == health.Versions[engine] || (okI && okR && compareVerKeys(rk, ik) <= 0) {
					availability = strPtr("current")
				}
			}
		}
		return UpgradePlan{
			Engine: engine, CurrentVersion: health.Version, TargetVersion: strPtr(strings.Join(targetParts, ", ")),
			Strategy: "pip_venv", SafeAutoApply: availability == nil, RequiresEviction: true,
			Availability: availability,
			BackupNote:   "Set VENV_PYTHON to the configured interpreter. Use the validated SSD cache. Current versions are recorded below; keep their distributions available for rollback.",
			Commands:     []string{fmt.Sprintf("%s --upgrade %s", prefix, strings.Join(pkgSpecs, " "))},
			PostChecks: []string{
				fmt.Sprintf(`"$VENV_PYTHON" -I -B -c "import %s"`, strings.Join(imports, ", ")),
				`uv pip check --python "$VENV_PYTHON"`,
			},
			RollbackCommands: []string{fmt.Sprintf("%s %s", prefix, strings.Join(pinSpecs, " "))},
		}
	}

	reason := "Installation requires a manual update."
	switch engine {
	case "llama_cpp", "splash":
		reason = "An owned current symlink and a verified newer sibling build are required for automatic switching."
		if inst.ActionBlocked {
			reason = "Splash is attached to a separately managed service. Update it through that service's own workflow."
		}
	case "comfyui":
		reason = "A clean, configured ComfyUI clone tracking the official origin is required for automatic updates."
	default:
		if _, ok := enginePackages[engine]; ok {
			reason = "Use the owner of this runtime to update its packages. Automatic updates require a supported engine and an eligible venv."
		}
	}
	return UpgradePlan{
		Engine: engine, CurrentVersion: health.Version, TargetVersion: strPtr(health.RemoteVersions[engine]),
		Strategy: "manual", SafeAutoApply: false, RequiresEviction: true, BackupNote: reason,
		Commands: []string{}, PostChecks: []string{}, RollbackCommands: []string{},
	}
}

func PlanUpgrades(cfg *config.TarmacConfig, catalog *models.ModelCatalog, engineName string, checkRemote bool) ([]UpgradePlan, error) {
	home, _ := os.UserHomeDir()
	return PlanUpgradesWithHome(cfg, catalog, engineName, checkRemote, home)
}

func PlanUpgradesWithHome(cfg *config.TarmacConfig, catalog *models.ModelCatalog, engineName string, checkRemote bool, home string) ([]UpgradePlan, error) {
	if engineName != "" && !slices.Contains(Engines, engineName) {
		return nil, &UpgradeError{Msg: "Unknown engine. Use an engine shown by tarmac upgrade."}
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	list := Engines
	if engineName != "" {
		list = []string{engineName}
	}
	vol := memory.NewVolumeGuard(cfg.Storage).Status()
	byEngine := map[string][]models.ModelSpec{}
	for _, m := range catalog.Models {
		byEngine[m.Engine] = append(byEngine[m.Engine], m)
	}
	installs := make([]*installation, len(list))
	var wg sync.WaitGroup
	for i, eng := range list {
		wg.Add(1)
		go func(idx int, e string) {
			defer wg.Done()
			inst := probeEngine(e, byEngine[e], cfg, home, vol.Mounted)
			installs[idx] = &inst
		}(i, eng)
	}
	wg.Wait()
	if checkRemote {
		fetchRemoteVersions(installs)
	}
	protected := protectedRoots(cfg, catalog, home)
	plans := make([]UpgradePlan, len(installs))
	for i, inst := range installs {
		plans[i] = planForInstallation(inst, home, protected)
	}
	return plans, nil
}

func historyPath(cfg *config.TarmacConfig) string {
	return filepath.Join(filepath.Dir(cfg.Database.Path), "upgrade-history.json")
}

func readHistoryFile(p string) ([]UpgradeRecord, error) {
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return []UpgradeRecord{}, nil
	}
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, &UpgradeError{Msg: "Could not read upgrade history."}
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, &UpgradeError{Msg: "Could not read upgrade history."}
	}
	var records []UpgradeRecord
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, &UpgradeError{Msg: "Could not read upgrade history."}
	}
	return records, nil
}

func RecentUpgradeHistory(cfg *config.TarmacConfig) ([]UpgradeRecord, error) {
	records, err := readHistoryFile(historyPath(cfg))
	if err != nil {
		return nil, err
	}
	// Return newest-first, capped at 30 entries.
	if len(records) > 30 {
		records = records[len(records)-30:]
	}
	rev := make([]UpgradeRecord, len(records))
	for i := range records {
		rev[len(records)-1-i] = records[i]
	}
	return rev, nil
}

func atomicSwitchSymlink(link, target string) error {
	stage, err := os.MkdirTemp(filepath.Dir(link), ".tarmac-link-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	tmpLink := filepath.Join(stage, "current")
	if err := os.Symlink(target, tmpLink); err != nil {
		return err
	}
	return os.Rename(tmpLink, link)
}

func versionAfterSwitch(engine, linkPath, binary string) string {
	if engine == "splash" {
		res, err := filepath.EvalSymlinks(linkPath)
		if err != nil {
			return ""
		}
		m := splashDirRe.FindStringSubmatch(filepath.Base(res))
		if len(m) == 2 && splashLaunchable(linkPath) {
			return m[1]
		}
		return ""
	}
	return binaryVersion(engine, filepath.Join(linkPath, binary), 20*time.Second)
}

func downloadVerifiedRelease(asset *releaseAsset, destPath string) error {
	u := asset.URL
	if asset.APIURL != "" {
		u = asset.APIURL
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return &UpgradeError{Msg: "Invalid release download URL."}
	}
	if asset.APIURL != "" {
		req.Header.Set("Accept", "application/octet-stream")
	}
	client := &http.Client{Timeout: 120 * time.Second, Transport: remoteTransport}
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return &UpgradeError{Msg: "Direct download of the official release failed."}
	}
	defer resp.Body.Close()

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	h := sha256.New()
	limited := io.LimitReader(resp.Body, asset.Size+1)
	written, copyErr := io.Copy(io.MultiWriter(f, h), limited)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(destPath)
		return &UpgradeError{Msg: "Direct download of the official release failed."}
	}
	if written > asset.Size {
		_ = os.Remove(destPath)
		return &UpgradeError{Msg: "Release archive exceeds the official size."}
	}
	if written != asset.Size || hex.EncodeToString(h.Sum(nil)) != asset.SHA256 {
		_ = os.Remove(destPath)
		return &UpgradeError{Msg: "Release archive size or SHA-256 did not match GitHub."}
	}
	return nil
}

func extractLlamaArchive(archivePath, destDir string) (string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	absDest, _ := filepath.Abs(destDir)
	if strings.HasSuffix(archivePath, ".zip") {
		zr, err := zip.OpenReader(archivePath)
		if err != nil {
			return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
		}
		defer zr.Close()
		for _, zf := range zr.File {
			if zf.Mode()&os.ModeSymlink != 0 {
				return "", &UpgradeError{Msg: "Release archive contains an unsafe path or link."}
			}
			target := filepath.Join(absDest, zf.Name)
			if !pathIsRel(filepath.Clean(target), absDest) {
				return "", &UpgradeError{Msg: "Release archive contains an unsafe path or link."}
			}
			if zf.FileInfo().IsDir() {
				_ = os.MkdirAll(target, 0o755)
				continue
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			rc, err := zf.Open()
			if err != nil {
				return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
			}
			mode := os.FileMode(0o644)
			if zf.Mode().Perm()&0o111 != 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				_ = rc.Close()
				return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
			}
			_, copyErr := io.Copy(out, rc)
			_ = rc.Close()
			_ = out.Close()
			if copyErr != nil {
				return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
			}
		}
	} else {
		f, err := os.Open(archivePath)
		if err != nil {
			return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
			}
			if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
				return "", &UpgradeError{Msg: "Release archive contains an unsafe path or link."}
			}
			target := filepath.Join(absDest, hdr.Name)
			if !pathIsRel(filepath.Clean(target), absDest) {
				return "", &UpgradeError{Msg: "Release archive contains an unsafe path or link."}
			}
			if hdr.Typeflag == tar.TypeDir {
				_ = os.MkdirAll(target, 0o755)
				continue
			}
			if hdr.Typeflag != tar.TypeReg {
				continue
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
			}
			_, copyErr := io.Copy(out, tr)
			_ = out.Close()
			if copyErr != nil {
				return "", &UpgradeError{Msg: "Release archive could not be safely extracted."}
			}
		}
	}
	if isExecutableFile(filepath.Join(absDest, "llama-server")) {
		return absDest, nil
	}
	var cands []string
	for _, d := range subDirectories(absDest) {
		if isExecutableFile(filepath.Join(d, "llama-server")) {
			cands = append(cands, d)
		}
	}
	if len(cands) != 1 {
		return "", &UpgradeError{Msg: "Release archive does not contain a unique llama-server executable."}
	}
	return cands[0], nil
}

func gitCollision(repo, relative string) bool {
	dest := filepath.Join(repo, relative)
	if lexists(dest) {
		return true
	}
	cur := filepath.Dir(dest)
	for cur != repo && pathIsRel(cur, repo) {
		if isSymlink(cur) {
			return true
		}
		if fi, err := os.Stat(cur); err == nil && !fi.IsDir() {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func saveHistory(p string, records []UpgradeRecord) error {
	b, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	return naming.AtomicWrite(p, append(b, '\n'), 0o644)
}

func mutateUpgrade(plan UpgradePlan, inst *installation, env []string, histPath string, records []UpgradeRecord) (UpgradeRecord, error) {
	engine := plan.Engine
	strategy := plan.Strategy
	previous := plan.CurrentVersion
	mutationAttempted := false

	var updateFn func() (string, error)
	var rollbackFn func() bool

	switch strategy {
	case "symlink_switch":
		if !isSymlink(inst.Path) {
			return UpgradeRecord{}, &UpgradeError{Msg: "Current engine link changed since probing."}
		}
		resolved, _ := filepath.EvalSymlinks(inst.Path)
		if !inst.RunningFrom[resolved] {
			return UpgradeRecord{}, &UpgradeError{Msg: "Current engine link changed since probing."}
		}
		oldTarget, err := os.Readlink(inst.Path)
		if err != nil {
			return UpgradeRecord{}, &UpgradeError{Msg: "Current engine link changed since probing."}
		}
		updateFn = func() (string, error) {
			mutationAttempted = true
			if err := atomicSwitchSymlink(inst.Path, filepath.Base(inst.Candidate)); err != nil {
				return "", err
			}
			ver := versionAfterSwitch(engine, inst.Path, inst.Binary)
			if ver == "" || plan.TargetVersion == nil || ver != *plan.TargetVersion {
				return "", &UpgradeError{Msg: "New sibling build failed its version or executable check."}
			}
			return ver, nil
		}
		rollbackFn = func() bool {
			if err := atomicSwitchSymlink(inst.Path, oldTarget); err != nil {
				return false
			}
			ver := versionAfterSwitch(engine, inst.Path, inst.Binary)
			return previous != nil && ver == *previous
		}

	case "github_release", "script_updater":
		link := inst.CurrentLink
		asset := inst.Release
		isSplash := strategy == "script_updater"
		prefix := "llama"
		if isSplash {
			prefix = "splash"
		}
		targetDir := filepath.Join(filepath.Dir(link), prefix+"-"+asset.Version)
		oldRoot, _ := filepath.EvalSymlinks(inst.Path)
		var oldTarget string
		hadOldLink := isSymlink(link)
		if hadOldLink {
			oldTarget, _ = os.Readlink(link)
		}
		unchanged := func() bool {
			if !hadOldLink {
				return !lexists(link) && previous != nil && binaryVersion(engine, filepath.Join(inst.Path, "llama-server"), 4*time.Second) == *previous
			}
			if !isSymlink(link) {
				return false
			}
			t, _ := os.Readlink(link)
			r, _ := filepath.EvalSymlinks(link)
			return t == oldTarget && r == oldRoot
		}
		verified := func() bool {
			if !isSymlink(link) {
				return false
			}
			r, _ := filepath.EvalSymlinks(link)
			if r != targetDir {
				return false
			}
			if isSplash {
				return splashVersionFromManifest(link) == asset.Version && splashLaunchable(link)
			}
			return versionAfterSwitch(engine, link, inst.Binary) == asset.Version
		}
		var publishedInfo os.FileInfo
		tmpBase := ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok {
				tmpBase = v
				break
			}
		}
		updateFn = func() (string, error) {
			if !inst.RunningFrom[oldRoot] || !unchanged() {
				return "", &UpgradeError{Msg: "Current engine installation changed since probing."}
			}
			scratch, err := os.MkdirTemp(tmpBase, "tarmac-release-*")
			if err != nil {
				return "", err
			}
			defer os.RemoveAll(scratch)
			archivePath := filepath.Join(scratch, asset.Name)
			if err := downloadVerifiedRelease(asset, archivePath); err != nil {
				return "", err
			}
			if !unchanged() {
				return "", &UpgradeError{Msg: "Current engine installation changed during the download."}
			}
			if isSplash {
				if isSymlink(targetDir) {
					return "", &UpgradeError{Msg: "The release directory became a symbolic link during the download."}
				}
				mutationAttempted = true
				if _, ok := runCmd(1350*time.Second, env, true, "python3", inst.Updater, "apply", "--expected", asset.Version, "--archive", archivePath); !ok {
					return "", &UpgradeError{Msg: "Splash updater failed or its service did not become ready."}
				}
			} else {
				if lexists(targetDir) {
					return "", &UpgradeError{Msg: "The release directory already exists. Check the existing build before retrying."}
				}
				stage, err := os.MkdirTemp(filepath.Dir(link), ".tarmac-release-*")
				if err != nil {
					return "", err
				}
				defer os.RemoveAll(stage)
				unpacked, err := extractLlamaArchive(archivePath, filepath.Join(stage, "unpacked"))
				if err != nil {
					return "", err
				}
				if binaryVersion(engine, filepath.Join(unpacked, "llama-server"), 20*time.Second) != asset.Version {
					return "", &UpgradeError{Msg: "Downloaded llama-server did not report the expected build."}
				}
				if !unchanged() || lexists(targetDir) {
					return "", &UpgradeError{Msg: "The installation changed while validating the new build."}
				}
				publishedInfo, _ = os.Stat(unpacked)
				if err := os.Rename(unpacked, targetDir); err != nil {
					return "", err
				}
				mutationAttempted = true
				if err := atomicSwitchSymlink(link, filepath.Base(targetDir)); err != nil {
					return "", err
				}
			}
			if !verified() {
				return "", &UpgradeError{Msg: "The updated current link failed its version or executable check."}
			}
			return asset.Version, nil
		}
		rollbackFn = func() bool {
			if isSplash {
				if isSymlink(link) {
					r, _ := filepath.EvalSymlinks(link)
					if r == oldRoot && previous != nil && splashVersionFromManifest(link) == *previous {
						return true
					}
				}
				if err := atomicSwitchSymlink(link, filepath.Base(oldRoot)); err != nil {
					return false
				}
				return previous != nil && splashVersionFromManifest(link) == *previous
			}
			if !unchanged() {
				if !isSymlink(link) {
					return false
				}
				r, _ := filepath.EvalSymlinks(link)
				if r != targetDir {
					return false
				}
				if !hadOldLink {
					_ = os.Remove(link)
				} else if err := atomicSwitchSymlink(link, oldTarget); err != nil {
					return false
				}
			}
			restored := unchanged() && previous != nil && binaryVersion(engine, filepath.Join(oldRoot, "llama-server"), 4*time.Second) == *previous
			if restored && publishedInfo != nil {
				if curInfo, err := os.Lstat(targetDir); err == nil && os.SameFile(publishedInfo, curInfo) {
					_ = os.RemoveAll(targetDir)
				}
			}
			return restored
		}

	case "git_pull":
		if !gitReady(inst.Path) {
			return UpgradeRecord{}, &UpgradeError{Msg: "ComfyUI checkout must remain clean and track the official origin."}
		}
		oldSHA, ok := runGit(inst.Path, 4*time.Second, "rev-parse", "HEAD")
		if !ok || !shaRe.MatchString(oldSHA) || previous == nil || !strings.HasPrefix(oldSHA, *previous) {
			return UpgradeRecord{}, &UpgradeError{Msg: "Could not verify the pre-upgrade Git revision."}
		}
		if len(plan.RollbackCommands) == 0 || !strings.HasSuffix(plan.RollbackCommands[0], oldSHA) {
			return UpgradeRecord{}, &UpgradeError{Msg: "Git revision changed since planning."}
		}
		previous = strPtr(oldSHA)
		var targetSHA string
		updateFn = func() (string, error) {
			if _, ok := runGit(inst.Path, 90*time.Second, "fetch", "--no-recurse-submodules", "origin"); !ok {
				return "", &UpgradeError{Msg: "Could not fetch the tracked Git branch."}
			}
			upSHA, ok := runGit(inst.Path, 4*time.Second, "rev-parse", "@{upstream}")
			if !ok || !shaRe.MatchString(upSHA) {
				return "", &UpgradeError{Msg: "Tracked Git branch cannot fast-forward."}
			}
			if _, ok := runGit(inst.Path, 4*time.Second, "merge-base", "--is-ancestor", oldSHA, upSHA); !ok {
				return "", &UpgradeError{Msg: "Tracked Git branch cannot fast-forward."}
			}
			targetSHA = upSHA
			changes, ok := runGit(inst.Path, 10*time.Second, "diff", "--name-status", "--no-renames", "-z", oldSHA, targetSHA)
			if !ok {
				return "", &UpgradeError{Msg: "Could not inspect incoming Git files."}
			}
			fields := strings.Split(changes, "\x00")
			for i := 0; i+1 < len(fields); i += 2 {
				st, name := fields[i], fields[i+1]
				for _, part := range strings.Split(filepath.ToSlash(name), "/") {
					if strings.HasSuffix(strings.ToLower(part), ".app") {
						return "", &UpgradeError{Msg: "Incoming Git changes include an application bundle."}
					}
				}
				if st == "A" && gitCollision(inst.Path, name) {
					return "", &UpgradeError{Msg: "Incoming Git files may overwrite existing local files."}
				}
			}
			curHead, _ := runGit(inst.Path, 4*time.Second, "rev-parse", "HEAD")
			curSt, _ := runGit(inst.Path, 4*time.Second, "status", "--porcelain")
			if curHead != oldSHA || curSt != "" {
				return "", &UpgradeError{Msg: "Git revision or worktree changed while fetching."}
			}
			mutationAttempted = true
			if _, ok := runGit(inst.Path, 90*time.Second, "pull", "--ff-only", "--no-recurse-submodules", ".", targetSHA); !ok {
				return "", &UpgradeError{Msg: "Git fast-forward pull failed."}
			}
			afterHead, _ := runGit(inst.Path, 4*time.Second, "rev-parse", "HEAD")
			afterSt, _ := runGit(inst.Path, 4*time.Second, "status", "--porcelain", "--untracked-files=all")
			if afterHead != targetSHA || afterSt != "" {
				return "", &UpgradeError{Msg: "Git revision or clean worktree verification failed."}
			}
			return targetSHA, nil
		}
		rollbackFn = func() bool {
			if st, ok := runGit(inst.Path, 4*time.Second, "status", "--porcelain", "--untracked-files=all"); !ok || st != "" {
				return false
			}
			cur, _ := runGit(inst.Path, 4*time.Second, "rev-parse", "HEAD")
			if cur == oldSHA {
				return true
			}
			if cur != targetSHA {
				return false
			}
			if _, ok := runGit(inst.Path, 15*time.Second, "reset", "--hard", oldSHA); !ok {
				return false
			}
			after, _ := runGit(inst.Path, 4*time.Second, "rev-parse", "HEAD")
			return after == oldSHA
		}

	case "pip_venv":
		py := inst.Path
		oldVers := inst.Health.Versions
		curVers := packageVersions(py, inst.Dependencies)
		if !pipReady(py) || len(curVers) != len(oldVers) {
			return UpgradeRecord{}, &UpgradeError{Msg: "Configured Python environment changed since probing."}
		}
		for k, v := range oldVers {
			if curVers[k] != v {
				return UpgradeRecord{}, &UpgradeError{Msg: "Configured Python environment changed since probing."}
			}
		}
		prefix := []string{"pip", "install", "--python", py, "--no-deps"}
		if engine == "h3metal" {
			prefix = append(prefix, "--default-index", "https://pypi.org/simple")
		}
		targets := inst.Health.RemoteVersions
		updateFn = func() (string, error) {
			var specs []string
			for pkg := range oldVers {
				if tv, ok := targets[pkg]; ok && tv != "" {
					specs = append(specs, fmt.Sprintf("%s==%s", pkg, strings.TrimPrefix(tv, "v")))
				} else {
					specs = append(specs, pkg)
				}
			}
			sort.Strings(specs)
			mutationAttempted = true
			args := append(append([]string(nil), prefix...), "--upgrade")
			args = append(args, specs...)
			if _, ok := runCmd(120*time.Second, env, true, "uv", args...); !ok {
				return "", &UpgradeError{Msg: "Package installation failed."}
			}
			var imports []string
			for _, mod := range inst.Dependencies {
				imports = append(imports, mod)
			}
			sort.Strings(imports)
			script := "import " + strings.Join(imports, ", ") + "\n" + pythonVersionsPy
			vArgs := []string{"-I", "-B", "-c", script}
			for pkg := range inst.Dependencies {
				vArgs = append(vArgs, pkg)
			}
			out, ok := runCmd(30*time.Second, env, false, py, vArgs...)
			if !ok {
				return "", &UpgradeError{Msg: "Version, import, or dependency verification failed."}
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			last := lines[len(lines)-1]
			var parsed map[string]string
			if json.Unmarshal([]byte(last), &parsed) != nil || len(parsed) != len(inst.Dependencies) {
				return "", &UpgradeError{Msg: "Version, import, or dependency verification failed."}
			}
			if _, ok := runCmd(60*time.Second, env, true, "uv", "pip", "check", "--python", py); !ok {
				return "", &UpgradeError{Msg: "Version, import, or dependency verification failed."}
			}
			for pkg, tv := range targets {
				if parsed[pkg] != strings.TrimPrefix(tv, "v") {
					return "", &UpgradeError{Msg: "Installed package did not match the requested version."}
				}
			}
			var parts []string
			var keys []string
			for k := range parsed {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				parts = append(parts, k+" "+parsed[k])
			}
			return strings.Join(parts, ", "), nil
		}
		rollbackFn = func() bool {
			changed := packageVersions(py, inst.Dependencies)
			var pins []string
			for pkg, v := range oldVers {
				if changed[pkg] != v {
					pins = append(pins, fmt.Sprintf("%s==%s", pkg, v))
				}
			}
			if len(pins) > 0 {
				args := append(append([]string(nil), prefix...), pins...)
				if _, ok := runCmd(120*time.Second, env, true, "uv", args...); !ok {
					return false
				}
			}
			after := packageVersions(py, inst.Dependencies)
			if len(after) != len(oldVers) {
				return false
			}
			for k, v := range oldVers {
				if after[k] != v {
					return false
				}
			}
			return true
		}

	default:
		return UpgradeRecord{}, &UpgradeError{Msg: plan.BackupNote}
	}

	started := time.Now().UTC().Format(time.RFC3339Nano)
	mkRec := func(outcome string, ver *string) UpgradeRecord {
		return UpgradeRecord{
			Engine:           engine,
			Strategy:         strategy,
			StartedAt:        started,
			FinishedAt:       time.Now().UTC().Format(time.RFC3339Nano),
			PreviousVersion:  previous,
			InstalledVersion: ver,
			Outcome:          outcome,
			RollbackCommands: plan.RollbackCommands,
		}
	}

	installedVer, err := updateFn()
	if err == nil {
		rec := mkRec("applied", strPtr(installedVer))
		if sErr := saveHistory(histPath, append(append([]UpgradeRecord(nil), records...), rec)); sErr != nil {
			err = sErr
		} else {
			return rec, nil
		}
	}

	restored := false
	var failRec UpgradeRecord
	if mutationAttempted {
		restored = rollbackFn()
		if restored {
			failRec = mkRec("rolled_back", previous)
		} else {
			failRec = mkRec("rollback_failed", nil)
		}
	} else {
		failRec = mkRec("failed", nil)
	}
	histNote := ""
	if sErr := saveHistory(histPath, append(append([]UpgradeRecord(nil), records...), failRec)); sErr != nil {
		histNote = " Upgrade history could not be written."
	}
	msg := err.Error()
	var ue *UpgradeError
	if !errors.As(err, &ue) {
		msg = "Upgrade mutation or history write failed."
	}
	outcomeNote := ""
	if mutationAttempted {
		if restored {
			outcomeNote = " Previous installation restored."
		} else {
			outcomeNote = " Rollback could not be verified."
		}
	}
	return UpgradeRecord{}, &UpgradeError{
		Msg:     fmt.Sprintf("%s: %s%s%s", engine, msg, outcomeNote, histNote),
		Outcome: failRec.Outcome,
	}
}

func ApplyUpgrade(ctx context.Context, engine string, cfg *config.TarmacConfig, catalog *models.ModelCatalog, dryRun bool, sched *scheduler.Scheduler, checkRemote bool) (map[string]any, error) {
	home, _ := os.UserHomeDir()
	return ApplyUpgradeWithHome(ctx, engine, cfg, catalog, dryRun, sched, checkRemote, home)
}

func ApplyUpgradeWithHome(ctx context.Context, engine string, cfg *config.TarmacConfig, catalog *models.ModelCatalog, dryRun bool, sched *scheduler.Scheduler, checkRemote bool, home string) (map[string]any, error) {
	if !slices.Contains(Engines, engine) {
		return nil, &UpgradeError{Msg: "Unknown engine. Use an engine shown by tarmac upgrade."}
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if dryRun {
		plans, err := PlanUpgradesWithHome(cfg, catalog, engine, checkRemote, home)
		if err != nil {
			return nil, err
		}
		return map[string]any{"engine": engine, "dry_run": true, "plan": plans[0]}, nil
	}

	histPath := historyPath(cfg)
	protected := protectedRoots(cfg, catalog, home)
	if !trustedPath(histPath, protected, false) {
		return nil, &UpgradeError{Msg: "Upgrade history must be outside protected model and application directories."}
	}

	vol := memory.NewVolumeGuard(cfg.Storage).Status()
	byEngine := map[string][]models.ModelSpec{}
	for _, m := range catalog.Models {
		byEngine[m.Engine] = append(byEngine[m.Engine], m)
	}
	instVal := probeEngine(engine, byEngine[engine], cfg, home, vol.Mounted)
	inst := &instVal
	if checkRemote {
		fetchRemoteVersions([]*installation{inst})
	}
	plan := planForInstallation(inst, home, protected)
	if !plan.SafeAutoApply {
		reason := plan.BackupNote
		if plan.Availability != nil {
			switch *plan.Availability {
			case "check_remote":
				reason = "Check remote releases to find a verified upgrade."
			case "current":
				reason = "The installed version is already up to date."
			case "unavailable":
				reason = "The release directory is not eligible for automatic upgrades."
			}
		}
		return nil, &UpgradeError{Msg: fmt.Sprintf("%s: %s", engine, reason)}
	}

	env, err := memory.BuildSubprocessEnv(cfg.Storage)
	if err != nil {
		return nil, err
	}
	affected := []string{engine}
	if plan.Strategy == "pip_venv" && inst.Path != "" {
		owner := venvRoot(inst.Path)
		for _, other := range []string{"faster_whisper", "qwen3_tts", "pokka_tts", "ocr", "h3metal", "comfyui"} {
			if other == engine {
				continue
			}
			oInst := probeEngine(other, byEngine[other], cfg, home, vol.Mounted)
			for py := range oInst.RunningFrom {
				if venvRoot(py) == owner {
					affected = append(affected, other)
					break
				}
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(histPath), 0o755); err != nil {
		return nil, &UpgradeError{Msg: "Could not prepare upgrade history or SSD temporary storage."}
	}
	lockPath := histPath + ".lock"
	if isSymlink(lockPath) {
		return nil, &UpgradeError{Msg: "Could not prepare upgrade history or SSD temporary storage."}
	}
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, &UpgradeError{Msg: "Could not prepare upgrade history or SSD temporary storage."}
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, &UpgradeError{Msg: "Another Tarmac upgrade is in progress."}
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	records, err := readHistoryFile(histPath)
	if err != nil {
		return nil, err
	}

	if sched != nil {
		done, err := sched.EnterMaintenance(ctx, affected)
		if err != nil {
			return nil, err
		}
		defer done()
	}

	for _, kv := range env {
		if tmpDir, ok := strings.CutPrefix(kv, "TMPDIR="); ok && tmpDir != "" {
			if err := os.MkdirAll(tmpDir, 0o755); err != nil {
				return nil, &UpgradeError{Msg: "Could not prepare upgrade history or SSD temporary storage."}
			}
			break
		}
	}

	rec, err := mutateUpgrade(plan, inst, env, histPath, records)
	if err != nil {
		return nil, err
	}
	return map[string]any{"engine": engine, "dry_run": false, "record": rec}, nil
}
