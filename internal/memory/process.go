package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/models"
)

var LegacyPorts = map[int]string{
	8000:  "Splash",
	8420:  "H3cApp",
	8188:  "ComfyUI",
	8080:  "PolyStrata",
	18083: "llama-server",
	18084: "Strata",
	18085: "Strata",
	18086: "Strata",
	18765: "oMLX",
	18766: "pi-local-switch",
	18088: "Laya-MLX",
	3425:  "magpie",
}

var (
	layaAliases = map[string]string{
		"multilingual":    "laya-multilingual-mlx",
		"typed-decisions": "laya-typed-decisions-mlx",
		"english":         "laya-typed-decisions-mlx",
	}
	interpRe      = regexp.MustCompile(`^(?:python(?:w|[\d.]*)?|node|bun)$`)
	splashPyRe    = regexp.MustCompile(`/splash-(?:current|[\d.]+)/python/`)
	piSwitchRe    = regexp.MustCompile(`/pi-local-switch/[^/]+\.py$`)
	portFlagRe    = regexp.MustCompile(`(?:^|\s)--port(?:=|\s+)([0-9]{1,5})(?:\s|$)`)
	lsofEndptRe   = regexp.MustCompile(`^n(?:127\.0\.0\.1|\*):([0-9]+)$`)
	topFootRe     = regexp.MustCompile(`(?m)^\s*(\d+)\s+(\d+(?:\.\d+)?)([BKMGTP]?)\+?\s*$`)
	modelIDRe     = regexp.MustCompile(`^[\w.-]+(?:/[\w.-]+)?(?::[\w.-]+)?$`)
	keyPrefixRe   = regexp.MustCompile(`(?i)(?:^|/)(?:sk[-_]|hf_|gh[pousr]_|` + strings.Join([]string{"github", "pat", ""}, "_") + `|xox[baprs]-|eyJ)`)
	opaqueTokenRe = regexp.MustCompile(`[A-Za-z0-9_]{32,}`)
	launchPidRe   = regexp.MustCompile(`(?m)^\s*pid = (\d+)\s*$`)
)

const (
	probeTimeout     = 500 * time.Millisecond
	maxResponseBytes = 128 * 1024
	maxModels        = 8
)

var sharedLoopbackTransport = &http.Transport{
	Proxy: nil,
	DialContext: (&net.Dialer{
		Timeout:   2 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	MaxIdleConns:        64,
	MaxIdleConnsPerHost: 16,
	IdleConnTimeout:     90 * time.Second,
}

// LoopbackClient returns an HTTP client that strictly bypasses environment proxies
// while reusing a shared connection pool so repeated calls do not leak transports or goroutines.
func LoopbackClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: sharedLoopbackTransport,
	}
}

type OSProcess struct {
	PID     int
	Parent  int
	Group   int
	Command string
}

func (p OSProcess) Entrypoint() string {
	words := strings.Fields(p.Command)
	if len(words) == 0 {
		return ""
	}
	bin := strings.ToLower(filepath.Base(words[0]))
	if interpRe.MatchString(bin) {
		for i := 1; i < len(words); i++ {
			arg := words[i]
			if arg == "-m" && i+1 < len(words) {
				return words[i+1]
			}
			if arg == "-c" || arg == "-e" {
				break
			}
			if arg == "-u" || arg == "-B" || arg == "-O" || arg == "-I" {
				continue
			}
			if !strings.HasPrefix(arg, "-") {
				return arg
			}
			break
		}
	}
	return words[0]
}

func (p OSProcess) Engine() string {
	entry := strings.ToLower(p.Entrypoint())
	name := filepath.Base(entry)
	words := strings.Fields(p.Command)
	if name == "splash" {
		for _, w := range words {
			if w == "serve-native" {
				return "Splash"
			}
		}
	}
	if strings.HasSuffix(entry, "/splash-qwen/server-entry.py") || (entry == "server.server" && len(words) > 0 && splashPyRe.MatchString(words[0])) {
		return "Splash"
	}
	if strings.HasSuffix(entry, "/polystrata/serve/server.py") {
		return "PolyStrata"
	}
	if name == "strata" || strings.HasSuffix(entry, "/strata.app/contents/resources/control/serve/server.py") {
		return "Strata"
	}
	if strings.HasSuffix(entry, "/comfyui/main.py") {
		return "ComfyUI"
	}
	if piSwitchRe.MatchString(entry) {
		return "pi-local-switch"
	}
	if strings.HasSuffix(entry, "/laya-jev/server.py") || name == "laya-mlx" || name == "laya_mlx" || strings.HasPrefix(name, "laya_mlx.") {
		return "Laya-MLX"
	}
	for _, mod := range []string{"mlx_lm", "mlx_vlm", "omlx"} {
		if name == mod || strings.HasPrefix(name, mod+".") {
			if mod == "omlx" {
				return "oMLX"
			}
			return mod
		}
	}
	switch name {
	case "omlx-server":
		return "oMLX"
	case "h3capp":
		return "H3cApp"
	case "llama-server":
		return "llama-server"
	case "h3metal":
		return "h3metal"
	case "magpie":
		return "magpie"
	}
	return ""
}

func (p OSProcess) Describe(footprint *float64) models.ProcessStatus {
	words := strings.Fields(p.Command)
	binary := ""
	if len(words) > 0 {
		binary = filepath.Base(words[0])
	}
	entry := filepath.Base(p.Entrypoint())
	summary := binary
	if entry != "" && entry != binary {
		summary = binary + " " + entry
	}
	name := p.Engine()
	if name == "" {
		name = "unrecognized"
	}
	return models.ProcessStatus{
		Name:           name,
		PID:            p.PID,
		ProcessName:    binary,
		CmdlineSummary: summary,
		FootprintGB:    footprint,
	}
}

func runAllowExit1(timeout time.Duration, name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return string(out)
		}
		return ""
	}
	return string(out)
}

func DeclaredEnginePorts() map[int]string {
	result := map[int]string{}
	rows := runAllowExit1(2*time.Second, "/bin/ps", "-ww", "-axo", "pid=,ppid=,pgid=,command=")
	for _, line := range strings.Split(rows, "\n") {
		fields := splitNWhitespace(line, 4)
		if len(fields) != 4 {
			continue
		}
		pid, e1 := strconv.Atoi(fields[0])
		ppid, e2 := strconv.Atoi(fields[1])
		pgid, e3 := strconv.Atoi(fields[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		proc := OSProcess{PID: pid, Parent: ppid, Group: pgid, Command: fields[3]}
		eng := proc.Engine()
		if eng == "Splash" || eng == "Strata" {
			if m := portFlagRe.FindStringSubmatch(proc.Command); len(m) == 2 {
				if port, err := strconv.Atoi(m[1]); err == nil && port > 0 && port <= 65535 {
					result[port] = eng
				}
			}
		}
	}
	return result
}

func Listeners(ports []int) map[int]map[int]struct{} {
	out := map[int]map[int]struct{}{}
	if len(ports) == 0 {
		return out
	}
	sorted := append([]int(nil), ports...)
	sort.Ints(sorted)
	parts := make([]string, len(sorted))
	for i, p := range sorted {
		parts[i] = strconv.Itoa(p)
	}
	raw := runAllowExit1(2*time.Second, "/usr/sbin/lsof", "-nP", "-a", "-iTCP:"+strings.Join(parts, ","), "-sTCP:LISTEN", "-Fpcn")
	var pid int
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "p") {
			if v, err := strconv.Atoi(line[1:]); err == nil {
				pid = v
			}
		} else if pid > 0 {
			if m := lsofEndptRe.FindStringSubmatch(line); len(m) == 2 {
				if port, err := strconv.Atoi(m[1]); err == nil {
					if out[port] == nil {
						out[port] = map[int]struct{}{}
					}
					out[port][pid] = struct{}{}
				}
			}
		}
	}
	return out
}

func topFootprints(pids []int) map[int]int64 {
	sizes := map[int]int64{}
	if len(pids) == 0 || runtime.GOOS != "darwin" {
		return sizes
	}
	args := []string{"-l", "1", "-stats", "pid,mem"}
	for _, pid := range pids {
		args = append(args, "-pid", strconv.Itoa(pid))
	}
	raw := runAllowExit1(3*time.Second, "/usr/bin/top", args...)
	units := "BKMGTP"
	for _, m := range topFootRe.FindAllStringSubmatch(raw, -1) {
		pid, err1 := strconv.Atoi(m[1])
		val, err2 := strconv.ParseFloat(m[2], 64)
		if err1 != nil || err2 != nil {
			continue
		}
		unit := m[3]
		if unit == "" {
			unit = "B"
		}
		idx := strings.Index(units, unit)
		if idx < 0 {
			idx = 0
		}
		mult := int64(1)
		for range idx {
			mult *= 1024
		}
		sizes[pid] = int64(val * float64(mult))
	}
	return sizes
}

type ProcessSnapshot struct {
	Owners       map[int]models.ProcessStatus
	Unmanaged    []models.ProcessStatus
	Ambiguous    map[int]struct{}
	ManagedPorts map[int]struct{}
}

func splitNWhitespace(s string, n int) []string {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return nil
	}
	var out []string
	for len(out) < n-1 {
		idx := strings.IndexAny(s, " \t")
		if idx < 0 {
			break
		}
		out = append(out, s[:idx])
		s = strings.TrimLeft(s[idx:], " \t")
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

func TakeProcessSnapshot(ports []int, managedGroups map[int]struct{}) ProcessSnapshot {
	byPort := Listeners(ports)
	rows := runAllowExit1(2*time.Second, "/bin/ps", "-ww", "-axo", "pid=,ppid=,pgid=,command=")
	processes := map[int]OSProcess{}
	children := map[int][]int{}
	for _, line := range strings.Split(rows, "\n") {
		fields := splitNWhitespace(line, 4)
		if len(fields) != 4 {
			continue
		}
		if fields[3] == "/bin/ps -ww -axo pid=,ppid=,pgid=,command=" {
			continue
		}
		pid, e1 := strconv.Atoi(fields[0])
		ppid, e2 := strconv.Atoi(fields[1])
		pgid, e3 := strconv.Atoi(fields[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		proc := OSProcess{PID: pid, Parent: ppid, Group: pgid, Command: fields[3]}
		processes[pid] = proc
		children[ppid] = append(children[ppid], pid)
	}

	owned := map[int]struct{}{}
	for _, p := range processes {
		if _, ok := managedGroups[p.Group]; ok {
			owned[p.PID] = struct{}{}
		}
	}
	listenerRoots := map[int]struct{}{}
	for _, pids := range byPort {
		for pid := range pids {
			listenerRoots[pid] = struct{}{}
		}
	}
	used := map[int]struct{}{}
	for pid := range owned {
		used[pid] = struct{}{}
	}
	tree := func(root int) map[int]struct{} {
		found := map[int]struct{}{}
		pending := []int{root}
		for len(pending) > 0 {
			pid := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if _, ok := used[pid]; ok {
				continue
			}
			if _, ok := processes[pid]; !ok {
				continue
			}
			used[pid] = struct{}{}
			found[pid] = struct{}{}
			for _, child := range children[pid] {
				if _, isRoot := listenerRoots[child]; !isRoot {
					pending = append(pending, child)
				}
			}
		}
		return found
	}

	trees := map[int]map[int]struct{}{}
	sortedListeners := make([]int, 0, len(listenerRoots))
	for pid := range listenerRoots {
		sortedListeners = append(sortedListeners, pid)
	}
	sort.Ints(sortedListeners)
	for _, pid := range sortedListeners {
		trees[pid] = tree(pid)
	}

	heavy := map[string]bool{
		"h3metal": true, "llama-server": true, "mlx_lm": true, "mlx_vlm": true,
		"ComfyUI": true, "Strata": true, "Splash": true,
	}
	candidates := map[int]struct{}{}
	for _, p := range processes {
		if _, ok := used[p.PID]; !ok && heavy[p.Engine()] {
			candidates[p.PID] = struct{}{}
		}
	}
	sortedCand := make([]int, 0, len(candidates))
	for pid := range candidates {
		sortedCand = append(sortedCand, pid)
	}
	sort.Ints(sortedCand)
	var roots []int
	for _, pid := range sortedCand {
		anc := processes[pid].Parent
		for anc > 1 {
			if _, ok := candidates[anc]; ok {
				break
			}
			p, ok := processes[anc]
			if !ok {
				break
			}
			anc = p.Parent
		}
		if _, hasAnc := candidates[anc]; !hasAnc {
			if _, isUsed := used[pid]; !isUsed {
				roots = append(roots, pid)
				trees[pid] = tree(pid)
			}
		}
	}

	allPIDsMap := map[int]struct{}{}
	for _, members := range trees {
		for pid := range members {
			allPIDsMap[pid] = struct{}{}
		}
	}
	allPIDs := make([]int, 0, len(allPIDsMap))
	for pid := range allPIDsMap {
		allPIDs = append(allPIDs, pid)
	}
	sizes := topFootprints(allPIDs)

	describe := func(pid int) models.ProcessStatus {
		members := trees[pid]
		var totalBytes int64
		allFound := len(members) > 0
		for m := range members {
			sz, ok := sizes[m]
			if !ok {
				allFound = false
				break
			}
			totalBytes += sz
		}
		var fp *float64
		if allFound {
			v := float64(totalBytes) / GiB
			fp = &v
		}
		return processes[pid].Describe(fp)
	}

	owners := map[int]models.ProcessStatus{}
	attributed := map[int]struct{}{}
	ambiguous := map[int]struct{}{}
	managedPorts := map[int]struct{}{}

	for port, pids := range byPort {
		isOwned := false
		for pid := range pids {
			if _, ok := owned[pid]; ok {
				isOwned = true
				break
			}
		}
		if isOwned {
			managedPorts[port] = struct{}{}
			continue
		}
		if len(pids) != 1 {
			ambiguous[port] = struct{}{}
			continue
		}
		var pid int
		for p := range pids {
			pid = p
		}
		if _, ok := processes[pid]; ok {
			info := describe(pid)
			if _, seen := attributed[pid]; seen {
				info.FootprintGB = nil
			}
			attributed[pid] = struct{}{}
			owners[port] = info
		}
	}

	unmanaged := make([]models.ProcessStatus, 0, len(roots))
	for _, pid := range roots {
		unmanaged = append(unmanaged, describe(pid))
	}
	return ProcessSnapshot{
		Owners:       owners,
		Unmanaged:    unmanaged,
		Ambiguous:    ambiguous,
		ManagedPorts: managedPorts,
	}
}

// Attachment identifies an external loopback service that a catalog model attaches to.
type Attachment struct {
	Name  string
	Port  int
	Alias string
}

func ModelAttachment(model models.ModelSpec) *Attachment {
	names := map[string]string{
		"splash": "Splash", "omlx": "oMLX", "strata": "Strata",
		"h3capp": "H3cApp", "laya_mlx": "Laya-MLX",
	}
	svcName, ok := names[model.Engine]
	if !ok {
		return nil
	}
	if managed, ok := model.EngineConfig["managed"].(bool); ok && managed {
		return nil
	}
	defaults := map[string]string{
		"splash":   "http://127.0.0.1:8000",
		"h3capp":   "http://127.0.0.1:8420",
		"laya_mlx": "http://127.0.0.1:18088",
	}
	rawURL, _ := model.EngineConfig["base_url"].(string)
	if rawURL == "" {
		rawURL = defaults[model.Engine]
	}
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" {
		return nil
	}
	if u.Path != "" && u.Path != "/" {
		return nil
	}
	port := 80
	if p := u.Port(); p != "" {
		pv, err := strconv.Atoi(p)
		if err != nil || pv <= 0 {
			return nil
		}
		port = pv
	}
	alias := model.ID
	switch model.Engine {
	case "splash":
		if rm, ok := model.EngineConfig["remote_model"].(string); ok && rm != "" {
			alias = rm
		}
	case "omlx":
		if a, ok := model.EngineConfig["alias"].(string); ok && a != "" {
			alias = a
		} else {
			alias = filepath.Base(model.Path)
		}
	case "strata":
		if mn, ok := model.EngineConfig["model_name"].(string); ok && mn != "" {
			alias = mn
		}
	}
	return &Attachment{Name: svcName, Port: port, Alias: alias}
}

func ProbeTargets(specs []models.ModelSpec) (map[int]string, map[int]string) {
	ports := make(map[int]string, len(LegacyPorts))
	for k, v := range LegacyPorts {
		ports[k] = v
	}
	keys := map[int]string{}
	for _, m := range specs {
		att := ModelAttachment(m)
		if att == nil {
			continue
		}
		if existing, exists := ports[att.Port]; exists && existing != att.Name {
			continue
		}
		ports[att.Port] = att.Name
		key, _ := m.EngineConfig["api_key_file"].(string)
		switch att.Name {
		case "oMLX":
			if readKey, ok := m.EngineConfig["read_api_key"].(bool); ok && !readKey {
				continue
			}
			if key == "" {
				if sf, ok := m.EngineConfig["settings_file"].(string); ok && sf != "" {
					key = sf
				} else {
					key = "~/.omlx/settings.json"
				}
			}
		case "Splash":
			if key == "" {
				key = "~/.omlx/settings.json"
			}
		case "H3cApp":
			if key == "" {
				key = "~/Library/Application Support/H3cApp/api-token"
			}
		}
		if key != "" && (att.Name == "Splash" || att.Name == "H3cApp" || att.Name == "oMLX") {
			keys[att.Port] = models.ExpandUser(key)
		}
	}
	return ports, keys
}

func AuthHeaders(path string) map[string]string {
	if path == "" {
		return map[string]string{}
	}
	raw, err := os.ReadFile(models.ExpandUser(path))
	if err != nil {
		return map[string]string{}
	}
	key := strings.TrimSpace(string(raw))
	if strings.HasPrefix(key, "{") {
		var data map[string]any
		if err := json.Unmarshal([]byte(key), &data); err != nil {
			return map[string]string{}
		}
		key = ""
		if auth, ok := data["auth"].(map[string]any); ok {
			if k, ok := auth["api_key"].(string); ok {
				key = k
			}
		}
		if key == "" {
			if k, ok := data["api_key"].(string); ok {
				key = k
			}
		}
	}
	if key == "" || len(key) > 8192 {
		return map[string]string{}
	}
	for _, r := range key {
		if r < 33 || r > 126 {
			return map[string]string{}
		}
	}
	return map[string]string{"Authorization": "Bearer " + key}
}

func cleanModelID(val any) string {
	s, ok := val.(string)
	if !ok || len(s) == 0 || len(s) > 120 {
		return ""
	}
	if !modelIDRe.MatchString(s) || keyPrefixRe.MatchString(s) || opaqueTokenRe.MatchString(s) {
		return ""
	}
	for _, part := range strings.Split(s, "/") {
		if part == "." || part == ".." {
			return ""
		}
	}
	return s
}

func appendModel(svc *models.ExternalServiceStatus, val any, loaded bool) {
	id := cleanModelID(val)
	if id == "" {
		return
	}
	if len(svc.Models) < maxModels && !containsStr(svc.Models, id) {
		svc.Models = append(svc.Models, id)
	}
	if loaded && len(svc.LoadedModels) < maxModels && !containsStr(svc.LoadedModels, id) {
		svc.LoadedModels = append(svc.LoadedModels, id)
	}
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func activeState(v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "loaded"
		}
		return "idle"
	case string:
		if x == "loaded" {
			return "loaded"
		}
		if x == "idle" || x == "unloaded" {
			return "idle"
		}
	}
	return "unknown"
}

func applyExternalStatus(svc *models.ExternalServiceStatus, data map[string]any) {
	rawModels := data["data"]
	if rawModels == nil {
		rawModels = data["models"]
	}
	summary := data
	if m, ok := rawModels.(map[string]any); ok {
		summary = m
	}
	entries, _ := rawModels.([]any)
	var states []string
	for _, item := range entries {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		reported := m["status"]
		if rm, ok := reported.(map[string]any); ok {
			reported = rm["value"]
		}
		val := m["loaded"]
		if val == nil {
			val = m["is_loaded"]
		}
		if val == nil {
			val = reported
		}
		st := activeState(val)
		states = append(states, st)
		appendModel(svc, m["id"], st == "loaded")
	}

	if svc.Name == "oMLX" {
		for _, k := range []string{"loaded_models", "models_loaded", "active_models", "loaded", "active"} {
			v := summary[k]
			switch x := v.(type) {
			case float64:
				if x > 0 {
					states = append(states, "loaded")
				} else if x == 0 {
					states = append(states, "idle")
				}
			case []any:
				if len(x) > 0 {
					states = append(states, "loaded")
				} else {
					states = append(states, "idle")
				}
				for _, item := range x {
					if m, ok := item.(map[string]any); ok {
						appendModel(svc, m["id"], true)
					} else {
						appendModel(svc, item, true)
					}
				}
			}
		}
		if ar, ok := data["active_requests"].(float64); ok && ar > 0 {
			states = append(states, "loaded")
		}
	}

	if svc.Name == "Splash" {
		if w, ok := data["weights"].(map[string]any); ok {
			if rel, ok := w["released"].(bool); ok {
				if rel {
					states = append(states, "idle")
				} else if ready, _ := data["ready"].(bool); ready {
					tr, _ := data["transport"].(map[string]any)
					stale, _ := tr["status_stale"].(bool)
					if !stale {
						states = append(states, "loaded")
						svc.LoadedModels = append([]string(nil), svc.Models...)
					}
				}
			}
		}
	}

	if svc.Name == "H3cApp" {
		if gen, _ := data["is_generating"].(bool); gen {
			states = append(states, "loaded")
		}
	}

	if svc.Name == "Laya-MLX" {
		for _, item := range entries {
			if s, ok := item.(string); ok {
				if mapped, ok := layaAliases[s]; ok {
					s = mapped
				}
				appendModel(svc, s, false)
			}
		}
		if loaded, ok := data["loaded_models"].([]any); ok {
			if len(loaded) > 0 {
				states = append(states, "loaded")
				for _, item := range loaded {
					var raw any = item
					if m, ok := item.(map[string]any); ok {
						raw = m["id"]
					}
					if s, ok := raw.(string); ok {
						if mapped, ok := layaAliases[s]; ok {
							s = mapped
						}
						appendModel(svc, s, true)
					}
				}
			} else if ok1, _ := data["ok"].(bool); ok1 {
				states = append(states, "idle")
			} else if ok2, _ := data["ready"].(bool); ok2 {
				states = append(states, "idle")
			}
		}
	}

	if containsStr(states, "loaded") {
		svc.Residency = "loaded"
	} else if svc.Residency != "loaded" && containsStr(states, "idle") {
		svc.Residency = "idle"
	}
}

func inspectHTTP(client *http.Client, svc *models.ExternalServiceStatus, path string, headers map[string]string) {
	req, err := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d%s", svc.Port, path), nil)
	if err != nil {
		return
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		svc.AuthRequired = true
		svc.Residency = "auth_required"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return
	}
	if svc.AuthRequired {
		svc.AuthRequired = false
		svc.Residency = "unknown"
	}
	applyExternalStatus(svc, data)
}

func ProbePort(client *http.Client, port int, name string, snap ProcessSnapshot, keyFile string) models.ExternalServiceStatus {
	svc := models.ExternalServiceStatus{
		Name:         name,
		Port:         port,
		Residency:    "unknown",
		Models:       []string{},
		LoadedModels: []string{},
		Category:     "unmanaged",
	}
	owner, hasOwner := snap.Owners[port]
	if hasOwner {
		pid := owner.PID
		pn := owner.ProcessName
		cs := owner.CmdlineSummary
		svc.PID = &pid
		svc.ProcessName = &pn
		svc.CmdlineSummary = &cs
		svc.FootprintGB = owner.FootprintGB
	}
	_, isAmb := snap.Ambiguous[port]
	if isAmb || (hasOwner && owner.Name != name) {
		svc.Listening = true
		svc.Residency = "port_conflict"
		return svc
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), probeTimeout)
	if err != nil {
		return svc
	}
	_ = conn.Close()
	svc.Listening = true
	if !hasOwner {
		return svc
	}
	headers := AuthHeaders(keyFile)
	paths := []string{"/v1/models", "/api/status"}
	switch name {
	case "oMLX":
		paths = []string{"/api/status", "/v1/models"}
	case "Splash":
		paths = []string{"/v1/models", "/status"}
	case "H3cApp":
		paths = []string{"/api/status", "/v1/models"}
	case "Laya-MLX":
		paths = []string{"/status", "/v1/models"}
	}
	for _, p := range paths {
		inspectHTTP(client, &svc, p, headers)
		if (svc.AuthRequired && len(headers) == 0) || len(svc.LoadedModels) > 0 || (name == "Laya-MLX" && (svc.Residency == "loaded" || svc.Residency == "idle")) {
			break
		}
	}
	return svc
}

func ProbeExternalEngines(managedPorts map[int]struct{}, snap *ProcessSnapshot, specs []models.ModelSpec) ([]models.ExternalServiceStatus, ProcessSnapshot) {
	return ProbeExternalEnginesWithPorts(managedPorts, snap, specs, nil)
}

func ProbeExternalEnginesWithPorts(managedPorts map[int]struct{}, snap *ProcessSnapshot, specs []models.ModelSpec, extraTargets map[int]string) ([]models.ExternalServiceStatus, ProcessSnapshot) {
	targets, keys := ProbeTargets(specs)
	for p, name := range extraTargets {
		if p > 0 && p <= 65535 && strings.TrimSpace(name) != "" {
			if _, exists := targets[p]; !exists {
				targets[p] = name
			}
		}
	}
	if snap == nil {
		portList := make([]int, 0, len(targets))
		for p := range targets {
			portList = append(portList, p)
		}
		s := TakeProcessSnapshot(portList, ManagedGroups())
		snap = &s
	}
	type pair struct {
		port int
		name string
	}
	var pairs []pair
	for p, n := range targets {
		if _, ok := managedPorts[p]; ok {
			continue
		}
		if _, ok := snap.ManagedPorts[p]; ok {
			continue
		}
		pairs = append(pairs, pair{p, n})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].port < pairs[j].port })
	if len(pairs) == 0 {
		return []models.ExternalServiceStatus{}, *snap
	}
	client := LoopbackClient(probeTimeout)
	results := make([]models.ExternalServiceStatus, len(pairs))
	var wg sync.WaitGroup
	for i, pr := range pairs {
		wg.Add(1)
		go func(idx int, p pair) {
			defer wg.Done()
			results[idx] = ProbePort(client, p.port, p.name, *snap, keys[p.port])
		}(i, pr)
	}
	wg.Wait()

	configured := map[string]struct{}{}
	for _, m := range specs {
		if att := ModelAttachment(m); att != nil {
			configured[fmt.Sprintf("%s:%d", att.Name, att.Port)] = struct{}{}
		}
	}
	permanent := map[string]struct{}{
		"magpie:3425":    {},
		"Splash:8000":    {},
		"Laya-MLX:18088": {},
		"Strata:18084":   {},
		"Strata:18085":   {},
		"Strata:18086":   {},
	}
	for i := range results {
		svc := &results[i]
		if svc.Residency == "port_conflict" {
			svc.Category = "conflict"
		} else {
			key := fmt.Sprintf("%s:%d", svc.Name, svc.Port)
			_, inPerm := permanent[key]
			_, inConf := configured[key]
			if svc.PID != nil && (inPerm || inConf) {
				svc.Category = "cooperative"
			} else {
				svc.Category = "unmanaged"
			}
		}
	}
	return results, *snap
}

// ReclaimServices performs explicit soft memory release on verified external services.
func ReclaimServices(services []models.ExternalServiceStatus, keys map[int]string, allowStop bool) []map[string]any {
	launchLabels := map[string]string{"Splash": "local.splash.qwen-uncensored"}
	actions := []map[string]any{}
	client := LoopbackClient(5 * time.Second)

	for _, svc := range services {
		if svc.PID == nil || svc.Residency == "port_conflict" || svc.Residency == "idle" || svc.Residency == "auth_required" {
			continue
		}
		type ep struct {
			path    string
			payload map[string]any
		}
		var endpoints []ep
		switch svc.Name {
		case "Splash":
			endpoints = []ep{{path: "/v1/memory/release", payload: map[string]any{}}}
		case "oMLX":
			for _, m := range svc.LoadedModels {
				endpoints = append(endpoints, ep{path: "/v1/models/" + url.PathEscape(m) + "/unload", payload: map[string]any{}})
			}
		case "ComfyUI":
			endpoints = []ep{{path: "/free", payload: map[string]any{"unload_models": true, "free_memory": true}}}
		case "H3cApp":
			if svc.Residency == "loaded" {
				endpoints = []ep{{path: "/api/cancel", payload: map[string]any{}}}
			}
		}
		for _, item := range endpoints {
			act := map[string]any{
				"service": svc.Name,
				"port":    svc.Port,
				"pid":     *svc.PID,
				"action":  item.path,
			}
			cur := Listeners([]int{svc.Port})[svc.Port]
			if len(cur) != 1 {
				act["status"] = "ownership_changed"
				actions = append(actions, act)
				break
			}
			if _, ok := cur[*svc.PID]; !ok {
				act["status"] = "ownership_changed"
				actions = append(actions, act)
				break
			}
			bodyBytes, _ := json.Marshal(item.payload)
			req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d%s", svc.Port, item.path), bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range AuthHeaders(keys[svc.Port]) {
				req.Header.Set(k, v)
			}
			resp, err := client.Do(req)
			if err != nil {
				act["status"] = "unavailable"
				actions = append(actions, act)
				continue
			}
			rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
			status := "refused"
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				status = "requested"
			}
			if svc.Name == "Splash" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var state map[string]any
				released := false
				if json.Unmarshal(rawResp, &state) == nil {
					w, _ := state["weights"].(map[string]any)
					r1, _ := state["released"].(bool)
					r2, ok2 := w["restoring"].(bool)
					released = r1 && ok2 && !r2
				}
				if !released {
					status = "unconfirmed"
				}
			}
			act["status"] = status
			act["http_status"] = resp.StatusCode
			actions = append(actions, act)
			if allowStop && (resp.StatusCode == 404 || resp.StatusCode == 405 || resp.StatusCode == 501) {
				if lbl, ok := launchLabels[svc.Name]; ok {
					stopAct := map[string]any{
						"service": svc.Name,
						"port":    svc.Port,
						"pid":     *svc.PID,
						"action":  "launchctl stop " + lbl,
						"status":  stopLaunchJob(lbl, *svc.PID),
					}
					actions = append(actions, stopAct)
				}
			}
		}
	}
	return actions
}

func stopLaunchJob(label string, pid int) string {
	out, err := runShort(3*time.Second, "/bin/launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), label))
	if err != nil {
		return "ownership_changed"
	}
	m := launchPidRe.FindStringSubmatch(out)
	if len(m) != 2 || m[1] != strconv.Itoa(pid) {
		return "ownership_changed"
	}
	if _, err := runShort(5*time.Second, "/bin/launchctl", "stop", label); err != nil {
		return "failed"
	}
	return "requested"
}

// --- Managed Process Ownership & Orphan Sweep ---

type ManagedSlotRecord struct {
	PID         int    `json:"pid"`
	PGID        int    `json:"pgid"`
	OwnerPID    int    `json:"owner_pid"`
	ModelID     string `json:"model_id"`
	Command     string `json:"command"`
	LStart      string `json:"lstart"`
	OwnerLStart string `json:"owner_lstart"`
}

func RuntimeDirectory() string {
	if env := os.Getenv("TARMAC_RUNTIME_DIR"); env != "" {
		return models.ExpandUser(env)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "Tarmac", "runtime")
}

// ProcessIdentity returns (command, lstart) for a non-zombie PID, or nil if gone.
func ProcessIdentity(pid int) (string, string, bool) {
	if pid <= 0 {
		return "", "", false
	}
	out, err := exec.Command("/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "stat=", "-o", "lstart=", "-o", "command=").Output()
	if err != nil {
		return "", "", false
	}
	fields := splitNWhitespace(strings.TrimSpace(string(out)), 7)
	if len(fields) != 7 || strings.HasPrefix(fields[0], "Z") {
		return "", "", false
	}
	return fields[6], strings.Join(fields[1:6], " "), true
}

func hashedIdentity(pid int) (string, string, bool) {
	cmd, lstart, ok := ProcessIdentity(pid)
	if !ok {
		return "", "", false
	}
	sum := sha256.Sum256([]byte(cmd))
	return hex.EncodeToString(sum[:]), lstart, true
}

func withManagedRecords(fn func([]ManagedSlotRecord) ([]ManagedSlotRecord, bool)) error {
	dir := RuntimeDirectory()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lockFile, err := os.OpenFile(filepath.Join(dir, "managed-slots.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	path := filepath.Join(dir, "managed-slots.json")
	var entries []ManagedSlotRecord
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &entries)
	}
	updated, changed := fn(entries)
	if !changed {
		return nil
	}
	data, err := json.Marshal(updated)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".managed-slots-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	_ = tmp.Sync()
	_ = tmp.Close()
	return os.Rename(tmpName, path)
}

func RegisterManagedSlot(pid int, modelID string) *ManagedSlotRecord {
	cmdHash, lstart, ok := hashedIdentity(pid)
	if !ok {
		return nil
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid != pid {
		return nil
	}
	_, ownerLStart, _ := ProcessIdentity(os.Getpid())
	rec := ManagedSlotRecord{
		PID:         pid,
		PGID:        pid,
		OwnerPID:    os.Getpid(),
		ModelID:     modelID,
		Command:     cmdHash,
		LStart:      lstart,
		OwnerLStart: ownerLStart,
	}
	_ = withManagedRecords(func(entries []ManagedSlotRecord) ([]ManagedSlotRecord, bool) {
		out := make([]ManagedSlotRecord, 0, len(entries)+1)
		for _, item := range entries {
			if item.PID != pid {
				out = append(out, item)
			}
		}
		out = append(out, rec)
		return out, true
	})
	return &rec
}

func ForgetManagedSlot(rec *ManagedSlotRecord) {
	if rec == nil {
		return
	}
	_ = withManagedRecords(func(entries []ManagedSlotRecord) ([]ManagedSlotRecord, bool) {
		out := make([]ManagedSlotRecord, 0, len(entries))
		changed := false
		for _, item := range entries {
			if item == *rec {
				changed = true
				continue
			}
			out = append(out, item)
		}
		return out, changed
	})
}

func matchesManaged(rec ManagedSlotRecord) bool {
	if rec.PID <= 1 || rec.PGID != rec.PID {
		return false
	}
	pgid, err := syscall.Getpgid(rec.PID)
	if err != nil || pgid != rec.PID {
		return false
	}
	cmdHash, lstart, ok := hashedIdentity(rec.PID)
	return ok && cmdHash == rec.Command && lstart == rec.LStart
}

func ManagedGroups() map[int]struct{} {
	groups := map[int]struct{}{}
	path := filepath.Join(RuntimeDirectory(), "managed-slots.json")
	if _, err := os.Stat(path); err != nil {
		return groups
	}
	_ = withManagedRecords(func(entries []ManagedSlotRecord) ([]ManagedSlotRecord, bool) {
		for _, r := range entries {
			if matchesManaged(r) {
				groups[r.PGID] = struct{}{}
			}
		}
		return entries, false
	})
	return groups
}

func groupExists(group int) bool {
	err := syscall.Kill(-group, 0)
	if err == nil {
		return true
	}
	if err == syscall.ESRCH {
		return false
	}
	out, _ := exec.Command("/bin/ps", "-axo", "pgid=,stat=").Output()
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == strconv.Itoa(group) && !strings.HasPrefix(f[1], "Z") {
			return true
		}
	}
	return false
}

func StopGroup(group int) {
	if group <= 1 || group == syscall.Getpgrp() {
		return
	}
	if err := syscall.Kill(-group, syscall.SIGTERM); err == syscall.ESRCH {
		return
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !groupExists(group) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-group, syscall.SIGKILL)
}

func SweepOrphans() {
	dir := RuntimeDirectory()
	if _, err := os.Stat(filepath.Join(dir, "managed-slots.json")); err != nil {
		return
	}
	lockFile, err := os.OpenFile(filepath.Join(dir, "sweep.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	var candidates []ManagedSlotRecord
	_ = withManagedRecords(func(entries []ManagedSlotRecord) ([]ManagedSlotRecord, bool) {
		candidates = append([]ManagedSlotRecord(nil), entries...)
		return entries, false
	})
	for _, rec := range candidates {
		_, ownerStart, ownerAlive := ProcessIdentity(rec.OwnerPID)
		if ownerAlive && (rec.OwnerLStart == "" || ownerStart == rec.OwnerLStart) {
			continue
		}
		if matchesManaged(rec) {
			StopGroup(rec.PGID)
		}
		r := rec
		ForgetManagedSlot(&r)
	}
}
