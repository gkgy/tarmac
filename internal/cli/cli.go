package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/clients"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/doctor"
	"github.com/gkgy/tarmac/internal/gateway"
	"github.com/gkgy/tarmac/internal/launcher"
	"github.com/gkgy/tarmac/internal/mcp"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/naming"
	"github.com/gkgy/tarmac/internal/onboard"
	"github.com/gkgy/tarmac/internal/scheduler"
	"github.com/gkgy/tarmac/internal/version"
)

type multiString []string

func (m *multiString) String() string     { return strings.Join(*m, ",") }
func (m *multiString) Set(v string) error { *m = append(*m, v); return nil }

func daemonURL(override string) string {
	if override != "" {
		return strings.TrimRight(override, "/")
	}
	if env := os.Getenv("TARMAC_BASE_URL"); env != "" {
		return strings.TrimRight(env, "/")
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		return "http://127.0.0.1:19000"
	}
	return config.DashboardURL(cfg.Server)
}

func printJSON(w io.Writer, v any, indent bool) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	_ = enc.Encode(v)
}

func daemonRequest(method, baseURL, path string, body any, timeout time.Duration, extraHeaders map[string]string) (int, http.Header, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, daemonURL(baseURL)+path, rdr)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := memory.LoopbackClient(timeout).Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw, err
}

func RunDaemon() int {
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	srv, err := gateway.NewServer(cfg, cat, gateway.Options{StartWorker: true})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := srv.ListenAndServe(ctx, cfg.Server.Host, cfg.Server.Port); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// splitFlagsAndPositional separates flags (including their values when listed in valueFlags)
// from positional arguments so flags and positional args can appear in any order.
func splitFlagsAndPositional(args []string, valueFlags map[string]bool) (flagArgs, positional []string) {
	afterDashDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDashDash {
			positional = append(positional, a)
			continue
		}
		if a == "--" {
			afterDashDash = true
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flagArgs = append(flagArgs, a)
			name, _, hasEq := strings.Cut(a, "=")
			if !hasEq && valueFlags[name] && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		positional = append(positional, a)
	}
	return flagArgs, positional
}

func Run(args []string) int {
	globalJSON := false
	showVersion := false
	// Peel off leading global flags (--version, --json, -h/--help) safely.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "--version", "-V":
			showVersion = true
			args = args[1:]
		case "--json":
			globalJSON = true
			args = args[1:]
		case "-h", "--help":
			printHelp()
			return 0
		default:
			goto doneGlobal
		}
	}
doneGlobal:
	if showVersion {
		if globalJSON {
			printJSON(os.Stdout, map[string]string{"version": version.Version}, false)
		} else {
			fmt.Println(version.Version)
		}
		return 0
	}
	if len(args) == 0 {
		printHelp()
		return 0
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "up":
		return cmdUp(rest)
	case "open":
		return cmdOpen(rest)
	case "stop":
		return cmdStop()
	case "status":
		return cmdStatus(rest, globalJSON)
	case "models":
		return cmdModels(rest, globalJSON)
	case "run":
		return cmdRun(rest)
	case "evict":
		return cmdEvict(rest, globalJSON)
	case "prefill":
		return cmdPrefill(rest, globalJSON)
	case "scan":
		return cmdScan(rest, globalJSON)
	case "onboard":
		return cmdOnboard(rest)
	case "naming":
		return cmdNaming(rest)
	case "policy":
		return cmdPolicy(rest)
	case "connect":
		return cmdConnect(rest, globalJSON)
	case "doctor":
		return cmdDoctor(rest, globalJSON)
	case "verify-config":
		return cmdVerifyConfig(rest, globalJSON)
	case "upgrade":
		return cmdUpgrade(rest)
	case "migrate":
		return cmdMigrate(rest)
	case "scaffold":
		return cmdScaffold(rest)
	case "snapshot":
		return cmdSnapshot(rest, globalJSON)
	case "skill":
		return cmdSkill(rest)
	case "install-launcher":
		return cmdInstallLauncher(rest)
	case "uninstall-launcher":
		return cmdUninstallLauncher()
	case "mcp":
		return cmdMCP(rest)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", cmd)
		printHelp()
		return 2
	}
}

func printHelp() {
	fmt.Printf(`Tarmac %s — Local Multi-Modal AI Memory Runway & Gateway (Pure Go)

Usage: tarmac [--version] [--json] <command> [options]

Commands:
  up                 Run the local gateway in the foreground
  open               Start the local daemon if needed and open the dashboard
  stop               Gracefully stop the managed daemon
  status             Show daemon status or local inventory
  models             List the declarative model catalog
  run                Invoke a catalog model via daemon or --direct
  evict              Unload one model (--model ID) or all (--all)
  prefill            Warm KV prefix cache via POST /api/prefill
  scan               Discover local models or audit AI assets
  onboard            Scan and register candidates in the running gateway
  naming             Preview, apply, sync or roll back published model names
  policy             Change per-model policy or global memory budgets
  connect            Preview or install agent MCP & Skill config
  doctor             Inspect local engines, storage isolation and budgets
  verify-config      Verify Pi client model configuration consistency
  upgrade            Preview or apply reversible engine upgrades
  migrate            Inspect legacy LaunchAgents and export migration guide
  scaffold           Generate a local adapter template (scaffold adapter)
  snapshot           Capture or compare release config/signature snapshots
  skill              Export Tarmac SKILL.md (--export DIR)
  install-launcher   Install per-user terminal wrappers
  uninstall-launcher Remove Tarmac-owned wrappers/app
  mcp                Start the stdio MCP server (18 tools)
`, version.Version)
}

func cmdUp(args []string) int {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	host := fs.String("host", "", "Bind host")
	port := fs.Int("port", 0, "Bind port")
	mock := fs.Bool("mock", false, "Use mock engine adapters")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	opts := gateway.Options{StartWorker: true}
	if *mock {
		cfg.Memory.EnforceLivePressure = false
		opts.Adapters = adapters.BuildMockRegistry(cat)
	}
	srv, err := gateway.NewServer(cfg, cat, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := srv.ListenAndServe(ctx, *host, *port); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func cmdOpen(args []string) int {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	noBrowser := fs.Bool("no-browser", false, "Do not open browser")
	waitSec := fs.Float64("wait-sec", 15, "Startup wait seconds")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	res, err := launcher.OpenDashboard(cfg, !*noBrowser, *waitSec, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	verb := "Tarmac is running"
	if res.Started {
		verb = "Started tarmacd"
	}
	fmt.Printf("%s · %s\n", verb, res.URL)
	if res.LogPath != "" {
		fmt.Printf("Log: %s\n", res.LogPath)
	}
	return 0
}

func cmdStop() int {
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pid, err := launcher.StopDaemon(cfg, "", 10)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if pid > 0 {
		fmt.Printf("Stopped tarmacd (PID %d).\n", pid)
	} else {
		fmt.Println("Tarmac daemon is already stopped or unmanaged.")
	}
	return 0
}

func cmdStatus(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	baseURL := fs.String("url", "", "Gateway base URL")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	code, _, raw, err := daemonRequest("GET", *baseURL, "/api/status", nil, 2*time.Second, nil)
	if err == nil && code >= 200 && code < 300 {
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			printJSON(os.Stdout, parsed, !(*jsonOut || globalJSON))
			return 0
		}
	}
	fmt.Fprintf(os.Stderr, "Daemon status unavailable (%v). Reading local inventory.\n", err)
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cat, _ := config.LoadModelCatalog("")
	inv := map[string]any{}
	if cat != nil {
		for _, m := range cat.Models {
			_, sErr := os.Stat(m.ExpandedPath())
			inv[m.ID] = map[string]any{"engine": m.Engine, "path_exists": sErr == nil}
		}
	}
	printJSON(os.Stdout, map[string]any{
		"memory":  memory.ProbeMemory(),
		"volume":  memory.NewVolumeGuard(cfg.Storage).Status(),
		"catalog": inv,
	}, !(*jsonOut || globalJSON))
	return 0
}

func cmdModels(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *jsonOut || globalJSON {
		code, _, raw, err := daemonRequest("GET", "", "/api/models", nil, 5*time.Second, nil)
		if err == nil && code >= 200 && code < 300 {
			var parsed any
			if json.Unmarshal(raw, &parsed) == nil {
				printJSON(os.Stdout, parsed, false)
				return 0
			}
		}
		// Fallback to local catalog JSON when daemon is not running
		cfg, _ := config.LoadTarmacConfig("")
		cat, err := config.LoadModelCatalog("")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		data := make([]map[string]any, 0, len(cat.Models))
		for _, m := range cat.Models {
			row := m.CloneWithoutEngineConfig()
			row["loaded"] = false
			if cfg != nil {
				row["over_budget"] = m.EstRamGB > cfg.Memory.HardBudgetGB
			}
			data = append(data, row)
		}
		printJSON(os.Stdout, map[string]any{"data": data}, false)
		return 0
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "Model\tModality\tEngine\tTier\tGiB\tExists\tPath")
	for _, m := range cat.Models {
		exists := "no"
		if m.IsRemoteLlamaCpp() {
			exists = "remote"
		} else if _, err := os.Stat(m.ExpandedPath()); err == nil {
			exists = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%g\t%s\t%s\n", m.ID, m.Modality, m.Engine, m.Tier, m.EstRamGB, exists, m.Path)
	}
	_ = tw.Flush()
	return 0
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	payloadStr := fs.String("payload", "{}", "JSON payload")
	direct := fs.Bool("direct", false, "Run adapter directly")
	baseURL := fs.String("url", "", "Gateway URL")
	ocrPath := fs.String("path", "", "Local path for OCR")
	ocrPrompt := fs.String("prompt", "", "OCR prompt")
	flagArgs, pos := splitFlagsAndPositional(args, map[string]bool{
		"--payload": true, "-payload": true,
		"--url": true, "-url": true,
		"--path": true, "-path": true,
		"--prompt": true, "-prompt": true,
	})
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}
	pos = append(pos, fs.Args()...)
	if len(pos) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: tarmac run MODEL [PROMPT] [options]")
		return 2
	}
	modelID := pos[0]
	var prompt string
	if len(pos) > 1 {
		prompt = pos[1]
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var spec *models.ModelSpec
	for i := range cat.Models {
		if cat.Models[i].ID == modelID {
			spec = &cat.Models[i]
			break
		}
	}
	if spec == nil {
		fmt.Fprintf(os.Stderr, "Unknown model: %s\n", modelID)
		return 1
	}
	vals := map[string]any{}
	if err := json.Unmarshal([]byte(*payloadStr), &vals); err != nil {
		fmt.Fprintf(os.Stderr, "Invalid JSON payload: %v\n", err)
		return 2
	}
	if prompt != "" {
		switch spec.Modality {
		case models.ModalityLLM, models.ModalityVLM:
			vals["messages"] = []map[string]any{{"role": "user", "content": prompt}}
		case models.ModalityTTS:
			vals["input"] = prompt
		case models.ModalityASR, models.ModalityOCR:
			vals["path"] = prompt
		default:
			vals["prompt"] = prompt
		}
	}
	if *ocrPath != "" {
		vals["path"] = *ocrPath
	}
	if *ocrPrompt != "" {
		vals["prompt"] = *ocrPrompt
	}
	cfg, cfgErr := config.LoadTarmacConfig("")
	if *direct {
		if cfgErr != nil || cfg == nil {
			fmt.Fprintf(os.Stderr, "Failed to load Tarmac config: %v\n", cfgErr)
			return 1
		}
		if !cfg.SharedGateway {
			sched := scheduler.New(cfg.Memory, cat, adapters.BuildDefaultRegistry(cfg.Storage), memory.NewVolumeGuard(cfg.Storage), memory.ProbeMemory, nil)
			defer func() { _, _ = sched.EvictAll(context.Background(), true) }()
			res, err := sched.Invoke(context.Background(), models.InvokeRequest{ModelID: modelID, Payload: vals}, nil)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			if rawAudio, ok := res.Data["audio"].([]byte); ok {
				mt, _ := res.Data["media_type"].(string)
				if mt == "" {
					mt = "audio/wav"
				}
				p, _ := res.Data["path"].(string)
				printJSON(os.Stdout, map[string]any{"path": p, "media_type": mt, "bytes": len(rawAudio)}, true)
				return 0
			}
			printJSON(os.Stdout, res.Data, true)
			return 0
		}
	}
	code, hdr, raw, err := daemonRequest("POST", *baseURL, "/api/invoke", models.InvokeRequest{ModelID: modelID, Payload: vals}, 3600*time.Second, map[string]string{"X-Tarmac-Source": "tarmac-cli"})
	if err != nil || code >= 300 {
		fmt.Fprintf(os.Stderr, "Inference failed (%d): %v %s\n", code, err, string(raw))
		return 1
	}
	if strings.HasPrefix(hdr.Get("Content-Type"), "audio/") {
		op, _ := url.PathUnescape(hdr.Get("X-Tarmac-Output-Path"))
		printJSON(os.Stdout, map[string]any{"path": op, "media_type": hdr.Get("Content-Type"), "bytes": len(raw)}, true)
		return 0
	}
	var parsed any
	_ = json.Unmarshal(raw, &parsed)
	printJSON(os.Stdout, parsed, true)
	return 0
}

func cmdEvict(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("evict", flag.ContinueOnError)
	modelID := fs.String("model", "", "Model ID")
	all := fs.Bool("all", false, "Evict all non-micro")
	baseURL := fs.String("url", "", "Gateway URL")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if (*modelID != "") == *all {
		fmt.Fprintln(os.Stderr, "Choose exactly one of --model ID or --all")
		return 2
	}
	ep := "/api/onboard/clear"
	if !*all {
		ep = "/api/models/" + url.PathEscape(*modelID) + "/unload"
	}
	timeoutSec := 120.0
	if cfg, err := config.LoadTarmacConfig(""); err == nil && cfg != nil {
		drainSec := cfg.Memory.DrainTimeoutSec
		if drainSec <= 0 {
			drainSec = 15
		}
		count := 1
		if *all {
			if cat, err := config.LoadModelCatalog(""); err == nil && cat != nil && len(cat.Models) > count {
				count = len(cat.Models)
			}
		}
		scaled := drainSec*float64(count) + 10
		if scaled > timeoutSec {
			timeoutSec = scaled
		}
	}
	code, _, raw, err := daemonRequest("POST", *baseURL, ep, nil, time.Duration(timeoutSec*float64(time.Second)), nil)
	if err != nil || code >= 300 {
		fmt.Fprintf(os.Stderr, "Eviction failed (%d): %v %s\n", code, err, string(raw))
		return 1
	}
	var parsed any
	_ = json.Unmarshal(raw, &parsed)
	printJSON(os.Stdout, parsed, !(*jsonOut || globalJSON))
	return 0
}

func cmdPrefill(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("prefill", flag.ContinueOnError)
	model := fs.String("model", "", "Model ID or alias")
	fs.StringVar(model, "m", "", "Model ID or alias")
	file := fs.String("file", "", "File path or '-' for stdin")
	fs.StringVar(file, "f", "", "File path")
	text := fs.String("text", "", "Inline prompt text")
	fs.StringVar(text, "t", "", "Inline prompt text")
	baseURL := fs.String("url", "", "Gateway URL")
	ttl := fs.Float64("ttl", 60, "Dedup TTL seconds")
	source := fs.String("source", "speculative-prefill", "Caller source")
	timeout := fs.Float64("timeout", 30, "Timeout seconds")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	textFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "text" || f.Name == "t" {
			textFlagSet = true
		}
	})
	if *model == "" || ((*file == "") == (!textFlagSet && *text == "")) {
		fmt.Fprintln(os.Stderr, "Usage: tarmac prefill --model ID (--file PATH | --text TEXT)")
		return 2
	}
	if math.IsNaN(*ttl) || math.IsInf(*ttl, 0) || *ttl < 0 || *ttl > 86400 {
		fmt.Fprintln(os.Stderr, "--ttl must be a finite number between 0 and 86400")
		return 2
	}
	if math.IsNaN(*timeout) || math.IsInf(*timeout, 0) || *timeout <= 0 {
		fmt.Fprintln(os.Stderr, "--timeout must be a positive finite number")
		return 2
	}
	validateMessages := func(list []any) error {
		if len(list) == 0 {
			return errors.New("prefill messages must be non-empty")
		}
		for i, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("prefill message[%d] must be a JSON object", i)
			}
			role, ok := m["role"].(string)
			if !ok || strings.TrimSpace(role) == "" {
				return fmt.Errorf("prefill message[%d] requires a non-empty string role", i)
			}
		}
		return nil
	}
	var messages any
	extra := map[string]any{}
	if textFlagSet || *text != "" {
		if strings.TrimSpace(*text) == "" {
			fmt.Fprintln(os.Stderr, "--text must not be blank")
			return 2
		}
		messages = []map[string]any{{"role": "user", "content": *text}}
	} else {
		var raw []byte
		var err error
		if *file == "-" {
			raw, err = io.ReadAll(os.Stdin)
		} else {
			raw, err = os.ReadFile(models.ExpandUser(*file))
		}
		if err != nil || strings.TrimSpace(string(raw)) == "" {
			fmt.Fprintf(os.Stderr, "Could not read prefill file: %v\n", err)
			return 1
		}
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			switch v := parsed.(type) {
			case []any:
				if err := validateMessages(v); err != nil {
					fmt.Fprintln(os.Stderr, err)
					return 2
				}
				messages = v
			case map[string]any:
				if rawMsgs, hasMsgs := v["messages"]; hasMsgs {
					m, ok := rawMsgs.([]any)
					if !ok {
						fmt.Fprintln(os.Stderr, "prefill messages must be a JSON array")
						return 2
					}
					if err := validateMessages(m); err != nil {
						fmt.Fprintln(os.Stderr, err)
						return 2
					}
					messages = m
					if tools, ok := v["tools"].([]any); ok {
						extra["tools"] = tools
					}
				} else {
					messages = []map[string]any{{"role": "user", "content": string(raw)}}
				}
			default:
				messages = []map[string]any{{"role": "user", "content": string(raw)}}
			}
		} else {
			messages = []map[string]any{{"role": "user", "content": string(raw)}}
		}
	}
	body := map[string]any{"model": *model, "messages": messages, "ttl_sec": *ttl, "source": *source}
	for k, v := range extra {
		body[k] = v
	}
	code, _, raw, err := daemonRequest("POST", *baseURL, "/api/prefill", body, time.Duration(*timeout*float64(time.Second)), map[string]string{"X-Tarmac-Source": *source})
	if err != nil || code >= 300 {
		fmt.Fprintf(os.Stderr, "Prefill failed (%d): %v %s\n", code, err, string(raw))
		return 1
	}
	var parsed any
	_ = json.Unmarshal(raw, &parsed)
	printJSON(os.Stdout, parsed, !(*jsonOut || globalJSON))
	return 0
}

func cmdScan(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	writeReport := fs.String("write-report", "", "Write audit markdown report")
	dryRun := fs.Bool("dry-run", false, "Dry run")
	var sources, extraPaths multiString
	fs.Var(&sources, "source", "Filter source")
	fs.Var(&extraPaths, "extra-path", "Extra path")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *jsonOut || globalJSON || len(sources) > 0 || len(extraPaths) > 0 {
		res, err := onboard.Discover(sources, extraPaths, "", nil, true, &cfg.Memory)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		printJSON(os.Stdout, res, false)
		return 0
	}
	home, _ := os.UserHomeDir()
	mounted := memory.NewVolumeGuard(cfg.Storage).Status().Mounted
	report := onboard.RenderAuditMarkdown(cfg.Storage.ExternalRoot, home, mounted)
	if *writeReport != "" && !*dryRun {
		_ = os.MkdirAll(filepath.Dir(*writeReport), 0o755)
		_ = os.WriteFile(*writeReport, []byte(report), 0o644)
		fmt.Printf("Report written to %s\n", *writeReport)
	} else {
		fmt.Print(report)
	}
	return 0
}

func cmdOnboard(args []string) int {
	fs := flag.NewFlagSet("onboard", flag.ContinueOnError)
	var sources, extraPaths, ids multiString
	fs.Var(&sources, "source", "Source")
	fs.Var(&extraPaths, "extra-path", "Extra path")
	fs.Var(&ids, "id", "Model ID")
	mode := fs.String("mode", "merge", "merge or replace")
	dryRun := fs.Bool("dry-run", false, "Dry run")
	_ = fs.Bool("json", true, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	body := map[string]any{"mode": *mode, "dry_run": *dryRun}
	if len(sources) > 0 {
		body["sources"] = []string(sources)
	}
	if len(extraPaths) > 0 {
		body["extra_paths"] = []string(extraPaths)
	}
	if len(ids) > 0 {
		body["ids"] = []string(ids)
	}
	code, _, raw, err := daemonRequest("POST", "", "/api/onboard/apply", body, 180*time.Second, nil)
	if err != nil || code >= 300 {
		fmt.Fprintf(os.Stderr, "Onboard failed (%d): %v %s\n", code, err, string(raw))
		return 1
	}
	var parsed any
	_ = json.Unmarshal(raw, &parsed)
	printJSON(os.Stdout, parsed, false)
	return 0
}

func cmdNaming(args []string) int {
	fs := flag.NewFlagSet("naming", flag.ContinueOnError)
	badge := fs.String("badge-style", "", "Badge style")
	verb := fs.String("verbosity", "", "Verbosity")
	modelID := fs.String("model-id", "", "Model ID")
	custom := fs.String("custom-alias", "", "Custom alias")
	syncFlag := fs.Bool("sync", false, "Sync clients")
	apply := fs.Bool("apply", false, "Apply changes")
	rollback := fs.Bool("rollback", false, "Rollback last change")
	_ = fs.Bool("json", true, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	body := map[string]any{"sync": *syncFlag, "dry_run": !*apply, "rollback": *rollback}
	if *badge != "" {
		body["badge_style"] = *badge
	}
	if *verb != "" {
		body["verbosity"] = *verb
	}
	if *modelID != "" {
		body["model_id"] = *modelID
	}
	if *custom != "" {
		body["custom_alias"] = *custom
	}
	code, _, raw, err := daemonRequest("POST", "", "/api/naming", body, 60*time.Second, nil)
	if err != nil || code >= 300 {
		fmt.Fprintf(os.Stderr, "Naming failed (%d): %v %s\n", code, err, string(raw))
		return 1
	}
	var parsed any
	_ = json.Unmarshal(raw, &parsed)
	printJSON(os.Stdout, parsed, false)
	return 0
}

func cmdPolicy(args []string) int {
	fs := flag.NewFlagSet("policy", flag.ContinueOnError)
	modelID := fs.String("model-id", "", "Model ID")
	pol := fs.String("policy", "", "Policy")
	soft := fs.Float64("soft-budget-gb", -1, "Soft budget GiB")
	hard := fs.Float64("hard-budget-gb", -1, "Hard budget GiB")
	_ = fs.Bool("json", true, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	body := map[string]any{}
	if *modelID != "" {
		body["model_id"] = *modelID
	}
	if *pol != "" {
		body["policy"] = *pol
	}
	if *soft >= 0 {
		body["soft_budget_gb"] = *soft
	}
	if *hard >= 0 {
		body["hard_budget_gb"] = *hard
	}
	code, _, raw, err := daemonRequest("POST", "", "/api/onboard/policy", body, 60*time.Second, nil)
	if err != nil || code >= 300 {
		fmt.Fprintf(os.Stderr, "Policy failed (%d): %v %s\n", code, err, string(raw))
		return 1
	}
	var parsed any
	_ = json.Unmarshal(raw, &parsed)
	printJSON(os.Stdout, parsed, false)
	return 0
}

func cmdConnect(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "Apply configuration")
	allFlag := fs.Bool("all", false, "Apply to all clients (requires --yes)")
	yes := fs.Bool("yes", false, "Confirm bulk apply")
	jsonOut := fs.Bool("json", false, "JSON output")
	flagArgs, pos := splitFlagsAndPositional(args, nil)
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}
	pos = append(pos, fs.Args()...)
	var target string
	if len(pos) > 0 {
		target = pos[0]
	}
	if *apply && target == "" && !(*allFlag && *yes) {
		fmt.Fprintln(os.Stderr, "Refusing to modify all client configs without an explicit target; specify a target (e.g. `tarmac connect pi --apply`) or pass `--apply --all --yes`.")
		return 2
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	home, _ := os.UserHomeDir()
	targets := clients.ClientOrder
	if target != "" {
		targets = []string{target}
	}
	if *jsonOut || globalJSON || *apply {
		var results []map[string]any
		for _, t := range targets {
			res, err := clients.ConnectAgent(t, cat, *apply, home)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			results = append(results, res)
		}
		if target != "" {
			printJSON(os.Stdout, results[0], false)
		} else {
			printJSON(os.Stdout, results, false)
		}
		return 0
	}
	for _, t := range targets {
		fmt.Printf("%s\n%s\n\n", t, clients.PreviewConnection(t, cat, home))
	}
	return 0
}

func cmdDoctor(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	checkRemote := fs.Bool("check-remote", false, "Query remote versions")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	rep := doctor.RunDoctor(cfg, cat, *checkRemote)
	if *jsonOut || globalJSON {
		printJSON(os.Stdout, rep, false)
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "Engine\tVersion\tHealth\tNotes")
	for _, e := range rep.Engines {
		ver := "Unknown"
		if e.Version != nil {
			ver = *e.Version
		}
		st := "Check"
		if e.Healthy {
			st = "Healthy"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Engine, ver, st, strings.Join(e.Notes, "; "))
	}
	_ = tw.Flush()
	fmt.Printf("SSD: %s; caches_isolated=%v\n", rep.Volume.Message, rep.CachesIsolated)
	if len(rep.SSDCacheChecks) > 0 {
		warns := 0
		for _, c := range rep.SSDCacheChecks {
			if c.Status == "warn" {
				warns++
				label := c.Engine
				if c.ModelID != "" {
					label = fmt.Sprintf("%s (%s)", c.Engine, c.ModelID)
				}
				fmt.Printf("SSD cache [WARN] %s: %s", label, c.Message)
				if c.Recommendation != "" {
					fmt.Printf(" — %s", c.Recommendation)
				}
				fmt.Println()
			}
		}
		if warns == 0 {
			fmt.Printf("SSD cache wear guard: OK (%d checked)\n", len(rep.SSDCacheChecks))
		}
	}
	for _, cs := range rep.ClientSync {
		state := "not registered"
		if cs.Registered {
			if cs.Consistent {
				state = "OK"
			} else {
				state = "DRIFT"
			}
		}
		fmt.Printf("Client sync (%s): %s (%d models checked · %s)\n", cs.Client, state, cs.CheckedModels, cs.Path)
	}
	return 0
}

func cmdVerifyConfig(args []string, globalJSON bool) int {
	fs := flag.NewFlagSet("verify-config", flag.ContinueOnError)
	catPath := fs.String("catalog", "", "Catalog path")
	piModels := fs.String("pi-models", "", "Pi models.json path")
	reqReg := fs.Bool("require-registered", false, "Require Pi registered")
	incDisc := fs.Bool("include-discovered", false, "Include discovered models")
	checkEng := fs.Bool("check-engine-configs", true, "Check engine configs")
	noCheckEng := fs.Bool("no-check-engine-configs", false, "Skip engine configs")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cat, err := config.LoadModelCatalog(*catPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	home, _ := os.UserHomeDir()
	expURL := fmt.Sprintf("http://%s:%d/v1", cfg.Server.Host, cfg.Server.Port)
	rep := clients.CheckPiModelsConsistency(home, cat, expURL, *reqReg, *incDisc, *checkEng && !*noCheckEng, *piModels)
	if *jsonOut || globalJSON {
		printJSON(os.Stdout, rep, true)
	} else {
		st := "PASS"
		if !rep.Consistent {
			st = "FAIL"
		}
		fmt.Printf("Client sync (%s): %s (%d models · %s)\n", rep.Client, st, rep.CheckedModels, rep.Path)
		for _, d := range rep.Drifts {
			fmt.Printf("  [%s] %s\n", strings.ToUpper(d.Severity), d.Message)
		}
	}
	if !rep.Consistent {
		return 1
	}
	return 0
}

var planUpgradesFn = doctor.PlanUpgrades

func cmdUpgrade(args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	checkRemote := fs.Bool("check-remote", false, "Check remote")
	apply := fs.Bool("apply", false, "Apply upgrade")
	yes := fs.Bool("yes", false, "Skip confirmation")
	baseURL := fs.String("url", "", "Gateway URL")
	flagArgs, pos := splitFlagsAndPositional(args, map[string]bool{"--url": true, "-url": true})
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}
	pos = append(pos, fs.Args()...)
	engine := ""
	if len(pos) > 0 {
		engine = pos[0]
	}
	if *apply && engine == "" {
		fmt.Fprintln(os.Stderr, "--apply requires an explicit ENGINE")
		return 2
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	plans, err := planUpgradesFn(cfg, cat, engine, *checkRemote)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, p := range plans {
		cur, tgt := "unknown", "unspecified"
		if p.CurrentVersion != nil {
			cur = *p.CurrentVersion
		}
		if p.TargetVersion != nil {
			tgt = *p.TargetVersion
		}
		fmt.Printf("%s: %s -> %s (%s)\n  %s\n", p.Engine, cur, tgt, p.Strategy, p.BackupNote)
	}
	if *apply {
		if len(plans) == 0 || !plans[0].SafeAutoApply {
			if len(plans) > 0 && plans[0].BackupNote != "" {
				fmt.Fprintln(os.Stderr, plans[0].BackupNote)
			} else {
				fmt.Fprintf(os.Stderr, "Upgrade for %s cannot be auto-applied\n", engine)
			}
			return 1
		}
		if !*yes {
			fmt.Fprintf(os.Stderr, "Apply this upgrade to %s? [y/N]: ", engine)
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			ans := strings.ToLower(strings.TrimSpace(line))
			if ans != "y" && ans != "yes" {
				fmt.Fprintln(os.Stderr, "Upgrade cancelled; pass --yes to confirm non-interactively")
				return 1
			}
		}
		ep := fmt.Sprintf("/api/engines/upgrades/apply?check_remote=%t", *checkRemote)
		code, _, raw, gwErr := daemonRequest("POST", *baseURL, ep, map[string]any{
			"engine":  engine,
			"dry_run": false,
		}, 300*time.Second, nil)
		if gwErr != nil {
			if errors.Is(gwErr, syscall.ECONNREFUSED) {
				res, err := doctor.ApplyUpgrade(context.Background(), engine, cfg, cat, false, nil, *checkRemote)
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					return 1
				}
				printJSON(os.Stdout, res, true)
				return 0
			}
			fmt.Fprintf(os.Stderr, "Could not verify the local gateway connection: %v\n", gwErr)
			return 1
		}
		if code >= 300 {
			var errObj map[string]any
			if json.Unmarshal(raw, &errObj) == nil {
				if detail, ok := errObj["detail"].(string); ok && detail != "" {
					fmt.Fprintln(os.Stderr, detail)
					return 1
				}
			}
			fmt.Fprintf(os.Stderr, "Gateway refused the upgrade (HTTP %d): %s\n", code, strings.TrimSpace(string(raw)))
			return 1
		}
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			printJSON(os.Stdout, parsed, true)
		} else {
			fmt.Println(string(raw))
		}
	}
	return 0
}

func cmdMigrate(args []string) int {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	writeGuide := fs.String("write-guide", "", "Write migration guide markdown")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.LoadTarmacConfig("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cat, err := config.LoadModelCatalog("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	home, _ := os.UserHomeDir()
	entries := onboard.PlanMigration(home, cat, cfg.Server.Port)
	md := onboard.RenderMigrationMarkdown(entries)
	if *writeGuide != "" {
		if err := naming.AtomicWrite(models.ExpandUser(*writeGuide), []byte(md), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("Guide written to %s\n", *writeGuide)
		return 0
	}
	fmt.Print(md)
	return 0
}

func cmdScaffold(args []string) int {
	if len(args) == 0 || args[0] != "adapter" {
		fmt.Fprintln(os.Stderr, "Usage: tarmac scaffold adapter ENGINE --modality MODALITY [--write] [--force]")
		return 2
	}
	fs := flag.NewFlagSet("scaffold adapter", flag.ContinueOnError)
	modality := fs.String("modality", "llm", "Model modality")
	write := fs.Bool("write", false, "Write files")
	force := fs.Bool("force", false, "Overwrite existing")
	flagArgs, pos := splitFlagsAndPositional(args[1:], map[string]bool{
		"--modality": true, "-modality": true,
	})
	if err := fs.Parse(flagArgs); err != nil {
		fmt.Fprintln(os.Stderr, "Usage: tarmac scaffold adapter ENGINE --modality MODALITY [--write] [--force]")
		return 2
	}
	pos = append(pos, fs.Args()...)
	if len(pos) == 0 || pos[0] == "" {
		fmt.Fprintln(os.Stderr, "Usage: tarmac scaffold adapter ENGINE --modality MODALITY [--write] [--force]")
		return 2
	}
	engine := pos[0]
	cwd, _ := os.Getwd()
	res, err := onboard.ScaffoldAdapter(engine, models.Modality(*modality), cwd, *write, *force)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for p, content := range res.Files {
		if *write {
			fmt.Printf("Wrote %s\n", p)
		} else {
			fmt.Printf("Preview %s\n%s\n", p, content)
		}
	}
	fmt.Printf("config/models.yaml:\n%s\n%s\n", res.CatalogSnippet, res.RegistrySnippet)
	return 0
}

func cmdSnapshot(args []string, globalJSON bool) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: tarmac snapshot (capture|compare) [options]")
		return 2
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "capture":
		fs := flag.NewFlagSet("snapshot capture", flag.ContinueOnError)
		outPath := fs.String("output", "", "Output JSON path")
		fs.StringVar(outPath, "o", "", "Output JSON path")
		catPath := fs.String("catalog", "", "Catalog path")
		piPath := fs.String("pi-models", "", "Pi models.json path")
		appPath := fs.String("app-path", clients.DefaultAppPath, "App bundle path")
		jsonOut := fs.Bool("json", false, "JSON output")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		snap, err := clients.CaptureReleaseSnapshot(*catPath, *piPath, *appPath, "")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		b, _ := json.MarshalIndent(snap, "", "  ")
		b = append(b, '\n')
		if *outPath != "" {
			dest := models.ExpandUser(*outPath)
			if err := naming.AtomicWrite(dest, b, 0o644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			if *jsonOut || globalJSON {
				_, _ = os.Stdout.Write(b)
			} else {
				fmt.Printf("Snapshot written to %s\n", dest)
			}
			return 0
		}
		_, _ = os.Stdout.Write(b)
		return 0
	case "compare":
		fs := flag.NewFlagSet("snapshot compare", flag.ContinueOnError)
		afterPath := fs.String("after", "", "After snapshot path")
		catPath := fs.String("catalog", "", "Catalog path")
		piPath := fs.String("pi-models", "", "Pi models.json path")
		appPath := fs.String("app-path", clients.DefaultAppPath, "App bundle path")
		strictSig := fs.Bool("strict-signature", false, "Fail on signature warning")
		jsonOut := fs.Bool("json", false, "JSON output")
		flagArgs, pos := splitFlagsAndPositional(rest, map[string]bool{
			"--after": true, "-after": true,
			"--catalog": true, "-catalog": true,
			"--pi-models": true, "-pi-models": true,
			"--app-path": true, "-app-path": true,
		})
		if err := fs.Parse(flagArgs); err != nil {
			fmt.Fprintln(os.Stderr, "Usage: tarmac snapshot compare BEFORE_JSON [options]")
			return 2
		}
		pos = append(pos, fs.Args()...)
		if len(pos) == 0 || pos[0] == "" {
			fmt.Fprintln(os.Stderr, "Usage: tarmac snapshot compare BEFORE_JSON [options]")
			return 2
		}
		beforeFile := pos[0]
		rawBefore, err := os.ReadFile(models.ExpandUser(beforeFile))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		var before clients.ReleaseSnapshot
		if err := json.Unmarshal(rawBefore, &before); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		var after *clients.ReleaseSnapshot
		if *afterPath != "" {
			rawAfter, err := os.ReadFile(models.ExpandUser(*afterPath))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			var a clients.ReleaseSnapshot
			if err := json.Unmarshal(rawAfter, &a); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			after = &a
		} else {
			after, err = clients.CaptureReleaseSnapshot(*catPath, *piPath, *appPath, "")
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		comp := clients.CompareReleaseSnapshots(&before, after, *strictSig)
		if *jsonOut || globalJSON {
			printJSON(os.Stdout, comp, true)
		} else {
			st := "PASS"
			if !comp.Passed {
				st = "FAIL"
			}
			fmt.Printf("Snapshot comparison: %s (%d errors, %d warnings)\n", st, len(comp.Errors), len(comp.Warnings))
			for _, w := range comp.Warnings {
				fmt.Printf("  [WARNING] %s\n", w.Message)
			}
			for _, e := range comp.Errors {
				fmt.Fprintf(os.Stderr, "  [ERROR] %s\n", e.Message)
			}
		}
		if !comp.Passed {
			return 1
		}
		return 0
	default:
		fmt.Fprintf(os.Stderr, "Unknown snapshot command: %s\n", sub)
		return 2
	}
}

func cmdSkill(args []string) int {
	fs := flag.NewFlagSet("skill", flag.ContinueOnError)
	exportDir := fs.String("export", "", "Directory to export SKILL.md")
	if err := fs.Parse(args); err != nil || *exportDir == "" {
		fmt.Fprintln(os.Stderr, "Usage: tarmac skill --export DIR")
		return 2
	}
	dest, err := clients.ExportSkill(*exportDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(dest)
	return 0
}

func cmdInstallLauncher(args []string) int {
	fs := flag.NewFlagSet("install-launcher", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "Dry run")
	force := fs.Bool("force", false, "Force overwrite")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	paths, err := launcher.InstallLauncher("", *dryRun, *force)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	verb := "Installed"
	if *dryRun {
		verb = "Would install"
	}
	for _, p := range paths {
		fmt.Printf("%s %s\n", verb, p)
	}
	return 0
}

func cmdUninstallLauncher() int {
	paths, err := launcher.UninstallLauncher("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(paths) == 0 {
		fmt.Println("No Tarmac launcher files were found.")
		return 0
	}
	for _, p := range paths {
		fmt.Printf("Removed %s\n", p)
	}
	return 0
}

func cmdMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	direct := fs.Bool("direct", false, "Run scheduler in-process")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := mcp.RunStdio(*direct); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
