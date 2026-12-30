package onboard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

var (
	Sources = []string{"ollama", "lmstudio", "huggingface", "gguf", "splash", "strata"}
	skipDir = map[string]bool{
		".venv": true, "venv": true, "node_modules": true, ".git": true, "__pycache__": true,
		"third_party": true, "build": true, "tests": true, "blobs": true, ".metadata": true,
		".selections": true, "tokenizer": true, "draft": true, "target": true, "vision": true, "Caches": true,
	}
	shardRe                = regexp.MustCompile(`(?i)^(.+)-(\d{5})-of-(\d{5})\.gguf$`)
	stShardRe              = regexp.MustCompile(`^(.+)-(\d{5})-of-(\d{5})\.safetensors$`)
	quantRe                = regexp.MustCompile(`(?i)(?:^|[-_. /])((?:I?Q\d+(?:_[A-Z0-9]+)*)|BF16|F16|F32|\d+[-_]?BIT|SQv?\d*[-_]\d+)(?:$|[-. /])`)
	safeIDRe               = regexp.MustCompile(`[^\w.-]+`)
	shaDigestRe            = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	engineNameRe           = regexp.MustCompile(`(?i)omlx|inkling|llama|strata|splash|whisper|magpie|ollama|lm.?studio|comfyui|h3metal|h3capp|qwen|mlx|vllm|model[-_.](switch|night)|pi[-_.]local[-_.]switch|hermes`)
	portOptRe              = regexp.MustCompile(`^--(?:port|listen-port|server-port|http-port)(?:=(\d+))?$`)
	localURLRe             = regexp.MustCompile(`https?://(?:localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1\]):(\d+)`)
	snakeIdentRe           = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$`)
	probeExternalEnginesFn = memory.ProbeExternalEnginesWithPorts
)

func readJSONMap(path string) map[string]any {
	st, err := os.Stat(path)
	if err != nil || st.Size() > 4*1024*1024 {
		return map[string]any{}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func weightsSize(paths []string) int64 {
	seen := map[string]bool{}
	var total int64
	for _, p := range paths {
		res, err := filepath.EvalSymlinks(p)
		if err != nil {
			return 0
		}
		if seen[res] {
			continue
		}
		seen[res] = true
		st, err := os.Stat(res)
		if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 {
			return 0
		}
		total += st.Size()
	}
	return total
}

func localAPI(port int, endpoint string) map[string]any {
	client := memory.LoopbackClient(700 * time.Millisecond)
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, endpoint))
	if err != nil || resp.StatusCode >= 300 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return map[string]any{}
	}
	defer resp.Body.Close()
	var doc map[string]any
	if json.NewDecoder(resp.Body).Decode(&doc) != nil {
		return map[string]any{}
	}
	return doc
}

func detectModality(name string, cfg map[string]any) string {
	text := strings.ToLower(fmt.Sprintf("%s %v %v", name, cfg["model_type"], cfg["architectures"]))
	for _, rule := range []struct {
		tokens []string
		mod    string
	}{
		{[]string{"ocr"}, "ocr"},
		{[]string{"whisper", "asr", "speech-to-text"}, "asr"},
		{[]string{"tts", "text-to-speech"}, "tts"},
		{[]string{"vision", "vlm", "-vl", "llava"}, "vlm"},
	} {
		for _, tok := range rule.tokens {
			if strings.Contains(text, tok) {
				return rule.mod
			}
		}
	}
	if _, ok := cfg["vision_config"]; ok {
		return "vlm"
	}
	return "llm"
}

func Discover(sources []string, extraPaths []string, home string, volumes []string, live bool, memCfg *config.MemoryConfig) (map[string]any, error) {
	selected := map[string]bool{}
	if len(sources) == 0 {
		for _, s := range Sources {
			selected[s] = true
		}
	} else {
		valid := map[string]bool{}
		for _, s := range Sources {
			valid[s] = true
		}
		for _, s := range sources {
			if !valid[s] {
				return nil, fmt.Errorf("Unknown sources: [%s]", s)
			}
			selected[s] = true
		}
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if volumes == nil {
		volumes = config.MountedVolumes()
	}
	mem := config.RecommendedMemory(0)
	if memCfg != nil {
		mem = *memCfg
	}

	items := map[string]map[string]any{}
	assemblies := map[string]bool{}
	known := map[string]string{}
	inventory := map[string]any{}
	warnings := []string{}

	type remoteKey struct {
		source string
		name   string
	}
	remotePorts := map[remoteKey]int{}
	remoteSizes := map[remoteKey]float64{}
	var strataServices []LaunchService
	if selected["strata"] {
		strataServices = ScanServices(filepath.Join(home, "Library", "LaunchAgents"))
	}
	if live && (selected["strata"] || selected["splash"]) {
		basePorts, _ := memory.ProbeTargets(nil)
		for port, eng := range memory.DeclaredEnginePorts() {
			basePorts[port] = eng
		}
		for _, svc := range strataServices {
			if strings.Contains(strings.ToLower(svc.Label), "strata") {
				for _, port := range svc.Ports {
					if _, exists := basePorts[port]; !exists {
						basePorts[port] = "Strata"
					}
				}
			}
		}
		extServices, _ := probeExternalEnginesFn(nil, nil, nil, basePorts)
		for _, svc := range extServices {
			lowName := strings.ToLower(svc.Name)
			if !selected[lowName] || (svc.Name != "Splash" && svc.Name != "Strata") {
				continue
			}
			if svc.PID == nil || !svc.Listening || svc.Residency == "port_conflict" {
				continue
			}
			fp := 0.0
			if svc.FootprintGB != nil {
				fp = *svc.FootprintGB
			}
			for _, mName := range svc.Models {
				rk := remoteKey{source: lowName, name: mName}
				remotePorts[rk] = svc.Port
				remoteSizes[rk] = fp
			}
		}
	}

	add := func(source, name, path string, size int64, fmtStr, engine string, cfg, ec map[string]any, quant, allocation string) {
		if !selected[source] || size <= 0 {
			return
		}
		if ec == nil {
			ec = map[string]any{}
		}
		if allocation == "" {
			allocation = "on_demand"
		}
		absPath, err := filepath.Abs(path)
		if err == nil {
			path = absPath
		}
		key := engine + "\x00" + path
		if _, dup := known[key]; dup {
			return
		}
		slug := strings.Trim(safeIDRe.ReplaceAllString(strings.ToLower(name), "-"), "-.")
		if len(slug) > 72 {
			slug = slug[:72]
		}
		if slug == "" {
			slug = "model"
		}
		sum := sha256.Sum256([]byte(path))
		id := fmt.Sprintf("%s-%s-%s", source, slug, hex.EncodeToString(sum[:])[:10])
		est := math.Max(0.01, math.Round((float64(size)/memory.GiB*1.12+0.25)*100)/100)
		policy := "interactive"
		if source == "strata" && allocation == "coop_active" && est <= 3 {
			allocation = "pinned_coop"
			policy = "pinned_coop"
		} else if source == "strata" {
			allocation = "on_demand"
		}
		if quant == "" {
			if m := quantRe.FindStringSubmatch(name); len(m) == 2 {
				quant = strings.ToUpper(m[1])
			}
		}
		kind := detectModality(name, cfg)
		if engine == "pokka_tts" {
			kind = "tts"
		} else if engine == "omlx" {
			if mapped, ok := map[string]string{"ocr": "ocr", "asr": "faster_whisper", "tts": "qwen3_tts"}[kind]; ok {
				engine = mapped
			}
		}
		var quantVal any
		if quant != "" {
			quantVal = quant
		}
		known[key] = id
		items[id] = map[string]any{
			"id":            id,
			"name":          name,
			"source":        source,
			"path":          path,
			"bytes":         size,
			"format":        fmtStr,
			"quantization":  quantVal,
			"modality":      kind,
			"engine":        engine,
			"est_ram_gb":    est,
			"policy":        policy,
			"allocation":    allocation,
			"over_budget":   est > mem.HardBudgetGB,
			"engine_config": ec,
		}
	}

	if selected["ollama"] {
		ollamaDir := os.Getenv("OLLAMA_MODELS")
		if ollamaDir == "" {
			ollamaDir = filepath.Join(home, ".ollama", "models")
		}
		tags := map[string]any{}
		if live {
			tags = localAPI(11434, "/api/tags")
		}
		_, online := tags["models"]
		inventory["ollama"] = map[string]any{"online": online}
		seen := map[string]bool{}
		stores := []string{ollamaDir}
		for _, ep := range extraPaths {
			e := models.ExpandUser(ep)
			stores = append(stores, e, filepath.Join(e, "models"), filepath.Join(e, ".ollama", "models"))
		}
		for _, stDir := range stores {
			manifestRoot := filepath.Join(stDir, "manifests")
			_ = filepath.WalkDir(manifestRoot, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				rel, err := filepath.Rel(manifestRoot, p)
				if err != nil {
					return nil
				}
				parts := strings.Split(rel, string(filepath.Separator))
				if len(parts) < 3 {
					return nil
				}
				repo := strings.TrimPrefix(strings.Join(parts[1:len(parts)-1], "/"), "library/")
				name := repo + ":" + parts[len(parts)-1]
				doc := readJSONMap(p)
				layers, _ := doc["layers"].([]any)
				if len(layers) == 0 {
					return nil
				}
				var blobs []string
				for _, l := range layers {
					lm, ok := l.(map[string]any)
					if !ok {
						return nil
					}
					dg, _ := lm["digest"].(string)
					if !shaDigestRe.MatchString(dg) {
						return nil
					}
					blobs = append(blobs, filepath.Join(stDir, "blobs", strings.ReplaceAll(dg, ":", "-")))
				}
				if sz := weightsSize(blobs); sz > 0 {
					add("ollama", name, p, sz, "manifest", "ollama", nil, map[string]any{"alias": name}, "", "on_demand")
					seen[name] = true
				}
				return nil
			})
		}
		if list, ok := tags["models"].([]any); ok {
			for _, item := range list {
				tm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name, _ := tm["name"].(string)
				sz, _ := tm["size"].(float64)
				if name != "" && !seen[name] && sz > 0 {
					sum := sha256.Sum256([]byte(name))
					det, _ := tm["details"].(map[string]any)
					q, _ := det["quantization_level"].(string)
					add("ollama", name, filepath.Join(ollamaDir, "manifests", hex.EncodeToString(sum[:])), int64(sz), "api", "ollama", nil, map[string]any{"alias": name}, q, "on_demand")
				}
			}
		}
	}

	lmModels := map[string]bool{}
	if selected["lmstudio"] {
		data := map[string]any{}
		if live {
			data = localAPI(1234, "/v1/models")
		}
		_, online := data["data"]
		var lmList []string
		if arr, ok := data["data"].([]any); ok {
			for _, item := range arr {
				if m, ok := item.(map[string]any); ok {
					if id, ok := m["id"].(string); ok {
						lmModels[id] = true
						lmList = append(lmList, id)
					}
				}
			}
		}
		cli, _ := exec.LookPath("lms")
		if cli == "" {
			cand := filepath.Join(home, ".lmstudio", "bin", "lms")
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				cli = cand
			}
		}
		inventory["lmstudio"] = map[string]any{"online": online, "models": lmList, "cli": cli}
	}
	if selected["strata"] {
		st, err := os.Stat("/Applications/Strata.app")
		la := []string{}
		for _, svc := range strataServices {
			if strings.Contains(strings.ToLower(svc.Label), "strata") {
				la = append(la, svc.Label)
			}
		}
		portSet := map[int]bool{}
		for rk, p := range remotePorts {
			if rk.source == "strata" {
				portSet[p] = true
			}
		}
		ports := make([]int, 0, len(portSet))
		for p := range portSet {
			ports = append(ports, p)
		}
		sort.Ints(ports)
		inventory["strata"] = map[string]any{"app": err == nil && st.IsDir(), "launch_agents": la, "ports": ports}
	}
	if selected["splash"] {
		_, e1 := os.Stat("/Applications/Splash.app")
		_, e2 := os.Stat("/Applications/Splash Local.app")
		cli, _ := exec.LookPath("splash")
		portSet := map[int]bool{}
		for rk, p := range remotePorts {
			if rk.source == "splash" {
				portSet[p] = true
			}
		}
		ports := make([]int, 0, len(portSet))
		for p := range portSet {
			ports = append(ports, p)
		}
		sort.Ints(ports)
		inventory["splash"] = map[string]any{"app": e1 == nil || e2 == nil, "cli": cli, "ports": ports}
	}

	type strataInstallEntry struct {
		file string
		cfg  map[string]any
	}
	strataConfigs := map[string]strataInstallEntry{}
	if selected["strata"] {
		matches, _ := filepath.Glob(filepath.Join(home, ".local", "share", "strata", "install", "*.json"))
		for _, f := range matches {
			cfg := readJSONMap(f)
			if rawArgs, ok := cfg["args"].([]any); ok {
				for i := 0; i+1 < len(rawArgs); i++ {
					if rawArgs[i] == "--native" {
						if pStr, ok := rawArgs[i+1].(string); ok && pStr != "" {
							exp := models.ExpandUser(pStr)
							if res, err := filepath.EvalSymlinks(exp); err == nil {
								exp = res
							} else if abs, err := filepath.Abs(exp); err == nil {
								exp = abs
							}
							strataConfigs[exp] = strataInstallEntry{file: f, cfg: cfg}
						}
					}
				}
			}
		}
	}

	type scanRoot struct {
		path  string
		fixed string
	}
	roots := []scanRoot{
		{filepath.Join(home, ".lmstudio", "models"), "lmstudio"},
		{filepath.Join(home, ".cache", "huggingface", "hub"), "huggingface"},
		{filepath.Join(home, ".cache", "strata"), "strata"},
		{filepath.Join(home, ".local", "share", "splash-qwen"), "splash"},
		{filepath.Join(home, ".splash", "models"), "splash"},
		{filepath.Join(home, "Library", "Application Support", "Splash", "models"), "splash"},
		{filepath.Join(home, "Models"), ""},
		{filepath.Join(home, "AI"), ""},
	}
	for _, v := range volumes {
		roots = append(roots, scanRoot{filepath.Join(v, "AI", "PolyStrata-data", "models"), "strata"})
		roots = append(roots, scanRoot{filepath.Join(v, "Models"), ""})
	}
	for _, ep := range extraPaths {
		roots = append(roots, scanRoot{models.ExpandUser(ep), ""})
	}

	for _, sr := range roots {
		if sr.fixed != "" && !selected[sr.fixed] {
			continue
		}
		st, err := os.Stat(sr.path)
		if err != nil || !st.IsDir() {
			continue
		}
		_ = filepath.WalkDir(sr.path, func(dir string, d fs.DirEntry, err error) error {
			if err != nil {
				warnings = append(warnings, err.Error())
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			if dir != sr.path && skipDir[d.Name()] {
				return filepath.SkipDir
			}
			if sr.fixed == "huggingface" && filepath.Dir(dir) == sr.path && !strings.HasPrefix(d.Name(), "models--") {
				return filepath.SkipDir
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return nil
			}
			files := map[string]bool{}
			for _, e := range entries {
				if !e.IsDir() {
					files[e.Name()] = true
				}
			}
			if files["model.json"] && (strings.Contains(strings.ToLower(dir), "splash") || sr.fixed == "splash") && selected["splash"] {
				cfg := readJSONMap(filepath.Join(dir, "model.json"))
				var wPaths []string
				if refs, ok := cfg["files"].(map[string]any); ok && len(refs) > 0 {
					for fn := range refs {
						ext := strings.ToLower(filepath.Ext(fn))
						if ext == ".gguf" || ext == ".safetensors" || ext == ".strata" || ext == ".bin" {
							wPaths = append(wPaths, filepath.Join(dir, fn))
						}
					}
				}
				if len(wPaths) == 0 {
					for fn := range files {
						ext := strings.ToLower(filepath.Ext(fn))
						if ext == ".gguf" || ext == ".safetensors" || ext == ".strata" || ext == ".bin" {
							wPaths = append(wPaths, filepath.Join(dir, fn))
						}
					}
				}
				sort.Strings(wPaths)
				var idParts []string
				for _, wp := range wPaths {
					if res, err := filepath.EvalSymlinks(wp); err == nil {
						idParts = append(idParts, res)
					} else {
						idParts = append(idParts, wp)
					}
				}
				sort.Strings(idParts)
				idKey := strings.Join(idParts, "\x00")
				if idKey != "" && assemblies[idKey] {
					return filepath.SkipDir
				}
				if idKey != "" {
					assemblies[idKey] = true
				}
				if sz := weightsSize(wPaths); sz > 0 {
					name := filepath.Base(dir)
					if mid, ok := cfg["model_id"].(string); ok && mid != "" {
						name = mid
					} else if fam, ok := cfg["family"].(string); ok && fam != "" {
						name = fam
					}
					alias := name
					if mFile, ok := cfg["model"].(string); ok && strings.HasSuffix(strings.ToLower(mFile), ".gguf") {
						name = strings.TrimSuffix(filepath.Base(mFile), filepath.Ext(mFile))
					}
					var ec map[string]any
					alloc := "on_demand"
					if port, ok := remotePorts[remoteKey{source: "splash", name: alias}]; ok && port > 0 {
						ec = map[string]any{
							"base_url":       fmt.Sprintf("http://127.0.0.1:%d", port),
							"remote_model":   alias,
							"max_cache_disk": "0",
						}
						alloc = "coop_active"
					} else {
						ec = map[string]any{
							"managed":             true,
							"prepared_model_path": dir,
							"remote_model":        alias,
							"max_cache_disk":      "0",
						}
					}
					add("splash", name, dir, sz, "splash", "splash", cfg, ec, "", alloc)
				}
				return filepath.SkipDir
			}

			type groupKey struct {
				name   string
				count  int
				source string
			}
			type part struct {
				idx  int
				path string
			}
			groups := map[groupKey][]part{}
			for fn := range files {
				low := strings.ToLower(fn)
				if strings.Contains(low, "mmproj") || strings.Contains(low, "speed-projection") ||
					strings.HasPrefix(low, "mtp-") || strings.HasPrefix(low, "projector") ||
					strings.HasPrefix(low, "tokenizer") || strings.HasPrefix(low, "vocab") {
					continue
				}
				if strings.HasSuffix(low, ".strata") && !strings.Contains(low, "vision") {
					k := groupKey{fn[:len(fn)-7], 1, "strata"}
					groups[k] = append(groups[k], part{1, filepath.Join(dir, fn)})
				}
				if strings.HasSuffix(low, ".gguf") {
					src := sr.fixed
					if src == "" {
						if strings.Contains(strings.ToLower(dir), "strata") {
							src = "strata"
						} else {
							src = "gguf"
						}
					}
					if src != "gguf" && src != "lmstudio" && src != "strata" {
						continue
					}
					if m := shardRe.FindStringSubmatch(fn); len(m) == 4 {
						idx, _ := strconv.Atoi(m[2])
						cnt, _ := strconv.Atoi(m[3])
						k := groupKey{m[1], cnt, src}
						groups[k] = append(groups[k], part{idx, filepath.Join(dir, fn)})
					} else {
						k := groupKey{fn[:len(fn)-5], 1, src}
						groups[k] = append(groups[k], part{1, filepath.Join(dir, fn)})
					}
				}
			}
			for gk, parts := range groups {
				if len(parts) != gk.count {
					continue
				}
				sort.Slice(parts, func(i, j int) bool { return parts[i].idx < parts[j].idx })
				valid := true
				var pList []string
				for i, pt := range parts {
					if pt.idx != i+1 {
						valid = false
						break
					}
					pList = append(pList, pt.path)
				}
				if !valid {
					continue
				}
				eng := "llama_cpp"
				ec := map[string]any{}
				alloc := "on_demand"
				candName := gk.name
				if gk.source == "strata" {
					eng = "strata"
					resolvedFirst := parts[0].path
					if r, err := filepath.EvalSymlinks(resolvedFirst); err == nil {
						resolvedFirst = r
					} else if a, err := filepath.Abs(resolvedFirst); err == nil {
						resolvedFirst = a
					}
					if entry, ok := strataConfigs[resolvedFirst]; ok {
						if mn, ok := entry.cfg["model_name"].(string); ok && mn != "" {
							candName = mn
						}
						ec["config_file"] = entry.file
						ec["model_name"] = candName
					}
					if port, ok := remotePorts[remoteKey{source: "strata", name: candName}]; ok && port > 0 {
						ec["base_url"] = fmt.Sprintf("http://127.0.0.1:%d", port)
						ec["model_name"] = candName
						alloc = "coop_active"
					}
				} else if gk.source == "lmstudio" {
					rel, _ := filepath.Rel(sr.path, filepath.Dir(parts[0].path))
					alias := rel
					if alias == "." || alias == "" {
						alias = gk.name
					}
					if lmModels[alias] {
						eng = "lmstudio"
						ec["alias"] = alias
					}
				}
				ext := strings.TrimPrefix(filepath.Ext(parts[0].path), ".")
				add(gk.source, candName, parts[0].path, weightsSize(pList), ext, eng, nil, ec, "", alloc)
			}

			hasStrataFile := false
			for fn := range files {
				if strings.HasSuffix(strings.ToLower(fn), ".strata") {
					hasStrataFile = true
					break
				}
			}
			lowDir := strings.ToLower(filepath.ToSlash(dir))
			if files["tokenizer-v5.json"] && sr.fixed != "splash" && !hasStrataFile {
				voicesManifest := filepath.Join(dir, "voices", "voices.json")
				if vInfo, vErr := os.Stat(voicesManifest); vErr == nil && vInfo.Mode().IsRegular() {
					var wPaths []string
					for fn := range files {
						if strings.HasSuffix(fn, ".safetensors") {
							wPaths = append(wPaths, filepath.Join(dir, fn))
						}
					}
					if len(wPaths) == 0 {
						wPaths = append(wPaths, filepath.Join(dir, "tokenizer-v5.json"), voicesManifest)
					}
					cfg := map[string]any{}
					if files["config.json"] {
						cfg = readJSONMap(filepath.Join(dir, "config.json"))
					}
					name := filepath.Base(dir)
					if filepath.Base(filepath.Dir(dir)) == "snapshots" {
						pp := filepath.Base(filepath.Dir(filepath.Dir(dir)))
						if strings.HasPrefix(pp, "models--") {
							name = strings.ReplaceAll(strings.TrimPrefix(pp, "models--"), "--", "/")
						}
					}
					quant := ""
					if qm, ok := cfg["quantization_mode"].(string); ok && qm != "" {
						quant = strings.ToUpper(qm)
					} else if qMap, ok := cfg["quantization"].(map[string]any); ok {
						if bits, ok := qMap["bits"].(float64); ok && bits > 0 {
							quant = fmt.Sprintf("%dbit", int(bits))
						}
					}
					src := sr.fixed
					if src == "" {
						src = "huggingface"
					}
					add(src, name, dir, weightsSize(wPaths), "safetensors", "pokka_tts", cfg, nil, quant, "on_demand")
					return filepath.SkipDir
				}
			}
			if files["config.json"] && sr.fixed != "splash" && !hasStrataFile &&
				!strings.Contains(lowDir, "speech_tokenizer") &&
				!strings.Contains(lowDir, "dflash2") &&
				!strings.Contains(lowDir, "/tokenizer/") {
				if sr.fixed == "huggingface" && (filepath.Base(filepath.Dir(dir)) != "snapshots" || !strings.HasPrefix(filepath.Base(filepath.Dir(filepath.Dir(dir))), "models--")) {
					return nil
				}
				cfg := readJSONMap(filepath.Join(dir, "config.json"))
				if cfg["model_type"] != nil || cfg["architectures"] != nil {
					var wPaths []string
					for fn := range files {
						if strings.HasSuffix(fn, ".safetensors") && !strings.HasPrefix(fn, "adapter_") && !strings.HasPrefix(fn, "dflash") {
							wPaths = append(wPaths, filepath.Join(dir, fn))
						}
					}
					// Verify safetensors.index.json weight_map completeness.
					for fn := range files {
						if strings.HasSuffix(fn, ".safetensors.index.json") {
							idxDoc := readJSONMap(filepath.Join(dir, fn))
							wm, ok := idxDoc["weight_map"].(map[string]any)
							if !ok || len(wm) == 0 {
								wPaths = nil
								break
							}
							for _, ref := range wm {
								refStr, ok := ref.(string)
								if !ok || !files[refStr] {
									wPaths = nil
									break
								}
							}
							if len(wPaths) == 0 {
								break
							}
						}
					}
					// Verify sharded *-00001-of-0000N.safetensors completeness.
					for _, wp := range wPaths {
						base := filepath.Base(wp)
						if m := stShardRe.FindStringSubmatch(base); len(m) == 4 {
							total, _ := strconv.Atoi(m[3])
							if total > len(wPaths) {
								wPaths = nil
								break
							}
							for i := 1; i <= total; i++ {
								expected := fmt.Sprintf("%s-%05d-of-%s.safetensors", m[1], i, m[3])
								if !files[expected] {
									wPaths = nil
									break
								}
							}
							if len(wPaths) == 0 {
								break
							}
						}
					}
					if len(wPaths) > 0 {
						name := filepath.Base(dir)
						if filepath.Base(filepath.Dir(dir)) == "snapshots" {
							pp := filepath.Base(filepath.Dir(filepath.Dir(dir)))
							if strings.HasPrefix(pp, "models--") {
								name = strings.ReplaceAll(strings.TrimPrefix(pp, "models--"), "--", "/")
							}
						}
						quant := ""
						qMap, _ := cfg["quantization"].(map[string]any)
						if qMap == nil {
							qMap, _ = cfg["quantization_config"].(map[string]any)
						}
						if qMap != nil {
							if bits, ok := qMap["bits"].(float64); ok && bits > 0 {
								quant = fmt.Sprintf("%dbit", int(bits))
							}
						}
						if quant == "" {
							switch dt, _ := cfg["torch_dtype"].(string); dt {
							case "bfloat16":
								quant = "bf16"
							case "float16":
								quant = "f16"
							}
						}
						src := sr.fixed
						if src == "" {
							src = "huggingface"
						}
						add(src, name, dir, weightsSize(wPaths), "safetensors", "omlx", cfg, nil, quant, "on_demand")
					}
				}
			}
			return nil
		})
	}

	// Add live Splash models not discovered on disk.
	for rk, port := range remotePorts {
		if rk.source != "splash" {
			continue
		}
		already := false
		for _, it := range items {
			if ec, ok := it["engine_config"].(map[string]any); ok && ec["remote_model"] == rk.name {
				already = true
				break
			}
		}
		if already {
			continue
		}
		sz := int64(remoteSizes[rk] * memory.GiB)
		if sz <= 0 {
			sz = 1
		}
		sum := sha256.Sum256([]byte(rk.name))
		p := filepath.Join(home, ".splash", fmt.Sprintf("port-%d", port), hex.EncodeToString(sum[:])[:12])
		add("splash", rk.name, p, sz, "live", "splash", nil, map[string]any{
			"remote_model":   rk.name,
			"base_url":       fmt.Sprintf("http://127.0.0.1:%d", port),
			"max_cache_disk": "0",
		}, "", "coop_active")
	}

	candidates := make([]map[string]any, 0, len(items))
	for _, it := range items {
		candidates = append(candidates, it)
	}
	sort.Slice(candidates, func(i, j int) bool {
		si, sj := fmt.Sprintf("%v", candidates[i]["source"]), fmt.Sprintf("%v", candidates[j]["source"])
		if si != sj {
			return si < sj
		}
		ni, nj := fmt.Sprintf("%v", candidates[i]["name"]), fmt.Sprintf("%v", candidates[j]["name"])
		if ni != nj {
			return ni < nj
		}
		return fmt.Sprintf("%v", candidates[i]["id"]) < fmt.Sprintf("%v", candidates[j]["id"])
	})
	activeSources := []string{}
	for _, s := range Sources {
		if selected[s] {
			activeSources = append(activeSources, s)
		}
	}
	return map[string]any{
		"sources":    activeSources,
		"candidates": candidates,
		"inventory":  inventory,
		"memory":     mem,
		"warnings":   warnings,
	}, nil
}

// --- LaunchAgent Scanner & Migration Planner ---

type LaunchService struct {
	Label string
	Path  string
	Ports []int
}

func ScanServices(root string) []LaunchService {
	matches, _ := filepath.Glob(filepath.Join(root, "*.plist"))
	sort.Strings(matches)
	var out []LaunchService
	for _, p := range matches {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 1024*1024 {
			continue
		}
		raw, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", p).Output()
		if err != nil {
			continue
		}
		var pl map[string]any
		if json.Unmarshal(raw, &pl) != nil {
			continue
		}
		label, _ := pl["Label"].(string)
		if label == "" {
			label = strings.TrimSuffix(filepath.Base(p), ".plist")
		}
		var args []string
		if rawArgs, ok := pl["ProgramArguments"].([]any); ok {
			for _, a := range rawArgs {
				args = append(args, fmt.Sprintf("%v", a))
			}
		}
		joined := strings.Join(append([]string{label, filepath.Base(p), fmt.Sprintf("%v", pl["Program"])}, args...), " ")
		if !engineNameRe.MatchString(joined) {
			continue
		}
		portSet := map[int]bool{}
		for i, arg := range args {
			for _, m := range localURLRe.FindAllStringSubmatch(arg, -1) {
				if v, err := strconv.Atoi(m[1]); err == nil && v >= 1 && v <= 65535 {
					portSet[v] = true
				}
			}
			if m := portOptRe.FindStringSubmatch(arg); len(m) == 2 {
				val := m[1]
				if val == "" && i+1 < len(args) {
					val = args[i+1]
				}
				if v, err := strconv.Atoi(val); err == nil && v >= 1 && v <= 65535 {
					portSet[v] = true
				}
			}
		}
		if envMap, ok := pl["EnvironmentVariables"].(map[string]any); ok {
			for k, v := range envMap {
				uk := strings.ToUpper(k)
				if uk == "PORT" || strings.HasSuffix(uk, "_PORT") {
					if pv, err := strconv.Atoi(fmt.Sprintf("%v", v)); err == nil && pv >= 1 && pv <= 65535 {
						portSet[pv] = true
					}
				}
			}
		}
		ports := make([]int, 0, len(portSet))
		for port := range portSet {
			ports = append(ports, port)
		}
		sort.Ints(ports)
		out = append(out, LaunchService{Label: label, Path: p, Ports: ports})
	}
	return out
}

type MigrationEntry struct {
	Service LaunchService
	Target  string
	Ports   []int
	Notes   []string
}

func PlanMigration(home string, catalog *models.ModelCatalog, gatewayPort int) []MigrationEntry {
	specs := map[string]models.ModelSpec{}
	for _, m := range catalog.Models {
		specs[m.ID] = m
	}
	var entries []MigrationEntry
	for _, svc := range ScanServices(filepath.Join(home, "Library", "LaunchAgents")) {
		norm := strings.NewReplacer("_", "-", ".", "-").Replace(strings.ToLower(svc.Label))
		engine, modelID := "", ""
		switch {
		case strings.Contains(norm, "model-night-rest"):
			engine = "night_rest"
		case strings.Contains(norm, "pi-local-switch") || strings.Contains(norm, "model-switch"):
			engine = "gateway"
		case strings.Contains(norm, "splash"):
			engine = "splash"
			if strings.Contains(norm, "27b") || strings.Contains(norm, "qwen-uncensored") {
				modelID = "splash-qwen3.8-27b-q8"
			}
		case strings.Contains(norm, "strata"):
			engine = "strata"
		case strings.Contains(norm, "omlx"):
			engine = "omlx"
		case strings.Contains(norm, "inkling"):
			engine = "llama_cpp"
		default:
			continue
		}
		ports := append([]int(nil), svc.Ports...)
		var notes []string
		if len(ports) == 0 && engine == "splash" {
			ports = []int{8000}
			notes = append(notes, "Port is inferred from the installed Splash convention.")
		}
		target := engine + " (catalog entry needs verification)"
		if m, ok := specs[modelID]; ok && m.Engine == engine {
			target = fmt.Sprintf("%s (%s)", m.ID, engine)
			if bu, ok := m.EngineConfig["base_url"].(string); ok && bu != "" {
				if u, err := url.Parse(bu); err == nil {
					notes = append(notes, fmt.Sprintf("Catalog attaches to port %s; keep its backing service running.", u.Port()))
				}
			}
		} else if engine == "gateway" {
			target = "Tarmac gateway / model catalog"
		} else if engine == "night_rest" {
			target = "Scheduler idle TTL / night_rest configuration"
		}
		for _, p := range ports {
			if p == gatewayPort {
				notes = append(notes, fmt.Sprintf("Port %d conflicts with the Tarmac gateway.", p))
			}
			if p >= 19100 && p <= 19199 {
				notes = append(notes, fmt.Sprintf("Port %d overlaps Tarmac's managed port range.", p))
			}
		}
		entries = append(entries, MigrationEntry{Service: svc, Target: target, Ports: ports, Notes: notes})
	}
	return entries
}

func RenderMigrationMarkdown(entries []MigrationEntry) string {
	var sb strings.Builder
	sb.WriteString("# Tarmac legacy LaunchAgent migration plan\n\n")
	sb.WriteString("| LaunchAgent | Ports | Tarmac target | Notes |\n| --- | --- | --- | --- |\n")
	for _, e := range entries {
		ps := make([]string, len(e.Ports))
		for i, p := range e.Ports {
			ps[i] = strconv.Itoa(p)
		}
		pStr := strings.Join(ps, ", ")
		if pStr == "" {
			pStr = "Undeclared"
		}
		sb.WriteString(fmt.Sprintf("| %s | %s | %s | %s |\n", e.Service.Label, pStr, e.Target, strings.Join(e.Notes, " ")))
	}
	return sb.String()
}

func RenderAuditMarkdown(externalRoot, home string, mounted bool) string {
	var sb strings.Builder
	sb.WriteString("# 本地 AI 资产盘点\n\n")
	svcs := ScanServices(filepath.Join(home, "Library", "LaunchAgents"))
	disc, _ := Discover(nil, nil, home, nil, false, nil)
	cands, _ := disc["candidates"].([]map[string]any)
	var totalBytes int64
	byName := map[string][]map[string]any{}
	for _, c := range cands {
		if b, ok := c["bytes"].(int64); ok {
			totalBytes += b
		}
		key := strings.ToLower(fmt.Sprintf("%v", c["name"]))
		byName[key] = append(byName[key], c)
	}
	var dupNames []string
	for k, list := range byName {
		if len(list) > 1 {
			dupNames = append(dupNames, k)
		}
	}
	sort.Strings(dupNames)

	sb.WriteString(fmt.Sprintf("- 外置存储根目录：`%s`（已挂载：%v）\n", externalRoot, mounted))
	sb.WriteString(fmt.Sprintf("- 发现本地模型资产：%d 个（合计 %.2f GiB）\n", len(cands), float64(totalBytes)/memory.GiB))
	sb.WriteString(fmt.Sprintf("- 疑似重复模型组：%d 组\n", len(dupNames)))
	sb.WriteString(fmt.Sprintf("- AI LaunchAgent 配置：%d\n\n", len(svcs)))

	if len(cands) > 0 {
		sb.WriteString("## 本地模型磁盘盘点\n\n| 来源 | 模型名 | 引擎 | 体积 (GiB) | 路径 |\n| --- | --- | --- | ---: | --- |\n")
		for _, c := range cands {
			b, _ := c["bytes"].(int64)
			sb.WriteString(fmt.Sprintf("| %v | %v | %v | %.2f | `%v` |\n", c["source"], c["name"], c["engine"], float64(b)/memory.GiB, c["path"]))
		}
		sb.WriteString("\n")
	}
	if len(dupNames) > 0 {
		sb.WriteString("## 重复模型审计\n\n")
		for _, k := range dupNames {
			sb.WriteString(fmt.Sprintf("- **%s**（%d 份）：\n", k, len(byName[k])))
			for _, c := range byName[k] {
				b, _ := c["bytes"].(int64)
				sb.WriteString(fmt.Sprintf("  - `%v`（%.2f GiB · %v）\n", c["path"], float64(b)/memory.GiB, c["source"]))
			}
		}
		sb.WriteString("\n")
	}

	sb.WriteString("## AI LaunchAgent 配置\n\n| 服务 | 配置文件 | 声明端口 |\n| --- | --- | --- |\n")
	for _, s := range svcs {
		ps := make([]string, len(s.Ports))
		for i, p := range s.Ports {
			ps[i] = strconv.Itoa(p)
		}
		pStr := strings.Join(ps, ", ")
		if pStr == "" {
			pStr = "未识别"
		}
		sb.WriteString(fmt.Sprintf("| %s | `%s` | %s |\n", s.Label, s.Path, pStr))
	}
	return sb.String()
}

// --- Adapter Scaffold Generator ---

type ScaffoldResult struct {
	Files           map[string]string
	CatalogSnippet  string
	RegistrySnippet string
}

func ScaffoldAdapter(engine string, modality models.Modality, projectRoot string, write, force bool) (*ScaffoldResult, error) {
	if !snakeIdentRe.MatchString(engine) || engine == "base" || engine == "registry" {
		return nil, fmt.Errorf("Engine name must be a non-reserved snake_case identifier: %q", engine)
	}
	if !models.ValidModality(modality) {
		return nil, fmt.Errorf("Invalid modality: %q", modality)
	}
	parts := strings.Split(engine, "_")
	var typeName strings.Builder
	for _, p := range parts {
		if len(p) > 0 {
			typeName.WriteString(strings.ToUpper(p[:1]) + p[1:])
		}
	}
	typeName.WriteString("Adapter")
	goCode := fmt.Sprintf(`package adapters

import (
	"context"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

type %s struct {
	ManagedHTTPBase
}

func New%s(cfg config.StorageConfig) *%s {
	return &%s{ManagedHTTPBase: NewManagedHTTPBase(cfg, %q, models.Modality(%q))}
}

func (a *%s) Start(ctx context.Context, model models.ModelSpec) error {
	raw, _ := model.EngineConfig["base_url"].(string)
	origin, err := LoopbackOrigin(raw, model)
	if err != nil {
		return err
	}
	srv := &ChatServer{URL: origin, Alias: model.ID}
	if err := a.WaitReady(ctx, model, srv); err != nil {
		return err
	}
	a.setServer(model.ID, srv)
	return nil
}
`, typeName.String(), typeName.String(), typeName.String(), typeName.String(), engine, string(modality), typeName.String())

	testCode := fmt.Sprintf(`package adapters

import "testing"

func Test%sContract(t *testing.T) {
	t.Log("Implement local HTTP contract test for %s")
}
`, typeName.String(), engine)

	adPath := filepath.Join(projectRoot, "internal", "adapters", engine+".go")
	testPath := filepath.Join(projectRoot, "internal", "adapters", engine+"_test.go")
	files := map[string]string{adPath: goCode, testPath: testCode}
	if write {
		for p, content := range files {
			if _, err := os.Stat(p); err == nil && !force {
				return nil, fmt.Errorf("Scaffold file already exists: %s", p)
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return nil, err
			}
		}
	}
	return &ScaffoldResult{
		Files: files,
		CatalogSnippet: fmt.Sprintf(`  - id: %s-local
    name: %s
    modality: %s
    engine: %s
    path: "/Volumes/AI-SSD/Models/%s"
    est_ram_gb: 1.0
    tier: warm
    idle_ttl_sec: 120
    engine_config:
      base_url: "http://127.0.0.1:19190"
`, engine, engine, modality, engine, engine),
		RegistrySnippet: fmt.Sprintf("  // Add to BuildDefaultRegistry in internal/adapters/engines.go:\n  New%s(cfg),\n", typeName.String()),
	}, nil
}
