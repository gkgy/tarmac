package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gkgy/tarmac/internal/clients"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/gateway"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/version"
)

const DefaultBaseURL = "http://127.0.0.1:19000"

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func objSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// AllTools returns all 18 Tarmac MCP tool definitions matching v0.7.7.
func AllTools() []ToolDef {
	return []ToolDef{
		{
			Name:        "tarmac_status",
			Description: "Read the host memory and swap, external SSD health, model leases, budgets, and queued job count.",
			InputSchema: objSchema(map[string]any{}),
		},
		{
			Name:        "tarmac_list_models",
			Description: "List registered local models and optionally filter by modality.",
			InputSchema: objSchema(map[string]any{
				"modality": map[string]any{"type": "string", "enum": []string{"llm", "vlm", "image", "video", "asr", "tts", "ocr", "embedding", "decision"}},
			}),
		},
		{
			Name:        "tarmac_scan_models",
			Description: "Discover local models and preview their recommended allocation without loading weights.",
			InputSchema: objSchema(map[string]any{
				"sources":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"extra_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			}),
		},
		{
			Name:        "tarmac_onboard_models",
			Description: "Register selected scan IDs, or all candidates. Replace discards entries outside the selection.",
			InputSchema: objSchema(map[string]any{
				"ids":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"sources":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"extra_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"mode":        map[string]any{"type": "string", "enum": []string{"merge", "replace"}, "default": "merge"},
				"dry_run":     map[string]any{"type": "boolean", "default": false},
			}),
		},
		{
			Name:        "tarmac_set_model_policy",
			Description: "Change one model's allocation priority or the host memory budget.",
			InputSchema: objSchema(map[string]any{
				"model_id":       map[string]any{"type": "string"},
				"policy":         map[string]any{"type": "string", "enum": []string{"pinned_coop", "interactive", "background"}},
				"soft_budget_gb": map[string]any{"type": "number"},
				"hard_budget_gb": map[string]any{"type": "number"},
			}),
		},
		{
			Name:        "tarmac_manage_runway",
			Description: "Load or unload one model, or explicitly clear the runway and release idle Splash weights.",
			InputSchema: objSchema(map[string]any{
				"action":   map[string]any{"type": "string", "enum": []string{"load", "unload", "evict_all"}},
				"model_id": map[string]any{"type": "string"},
			}, "action"),
		},
		{
			Name:        "tarmac_configure_naming",
			Description: "Preview, apply or roll back published model names and optionally sync registered clients.",
			InputSchema: objSchema(map[string]any{
				"badge_style":  map[string]any{"type": "string", "enum": []string{"prefix_full", "plane_icon", "base_first", "classic", "status_tag"}},
				"verbosity":    map[string]any{"type": "string", "enum": []string{"full", "compact", "ultra_short"}},
				"model_id":     map[string]any{"type": "string"},
				"custom_alias": map[string]any{"type": "string"},
				"sync":         map[string]any{"type": "boolean", "default": false},
				"dry_run":      map[string]any{"type": "boolean", "default": true},
				"rollback":     map[string]any{"type": "boolean", "default": false},
			}),
		},
		{
			Name:        "tarmac_connect_agent",
			Description: "Preview or install this client's Tarmac MCP configuration and Skill.",
			InputSchema: objSchema(map[string]any{
				"target": map[string]any{"type": "string", "enum": []string{"pi", "codex", "claude", "cursor", "opencode", "generic", "harness"}},
				"apply":  map[string]any{"type": "boolean", "default": false},
			}, "target"),
		},
		{
			Name:        "tarmac_doctor",
			Description: "Inspect installed engines, storage and model budgets with optional remote version checks.",
			InputSchema: objSchema(map[string]any{
				"check_remote": map[string]any{"type": "boolean", "default": false},
			}),
		},
		{
			Name:        "tarmac_upgrade_plan",
			Description: "Preview upgrade and rollback steps for one engine or all ten engines.",
			InputSchema: objSchema(map[string]any{
				"engine":       map[string]any{"type": "string"},
				"check_remote": map[string]any{"type": "boolean", "default": false},
			}),
		},
		{
			Name:        "tarmac_chat",
			Description: "Run non-streaming chat on a local LLM or VLM. Supply one prompt or a list of chat messages.",
			InputSchema: objSchema(map[string]any{
				"model":       map[string]any{"type": "string"},
				"prompt":      map[string]any{"type": "string"},
				"messages":    map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				"temperature": map[string]any{"type": "number"},
				"max_tokens":  map[string]any{"type": "integer"},
			}, "model"),
		},
		{
			Name:        "tarmac_generate_image",
			Description: "Generate images with a prompt-based image model. Returns the generated image records.",
			InputSchema: objSchema(map[string]any{
				"model":  map[string]any{"type": "string"},
				"prompt": map[string]any{"type": "string"},
				"size":   map[string]any{"type": "string", "default": "2048x2048"},
				"n":      map[string]any{"type": "integer", "default": 1},
				"seed":   map[string]any{"type": "integer"},
				"steps":  map[string]any{"type": "integer"},
			}, "model", "prompt"),
		},
		{
			Name:        "tarmac_transcribe",
			Description: "Transcribe an audio file at a local path on the Tarmac host.",
			InputSchema: objSchema(map[string]any{
				"model": map[string]any{"type": "string"},
				"path":  map[string]any{"type": "string"},
			}, "model", "path"),
		},
		{
			Name:        "tarmac_speak",
			Description: "Synthesize speech and return the local WAV path, media type, and byte count. Optional voice, language, and instruct parameters are forwarded as supported by the selected TTS model.",
			InputSchema: objSchema(map[string]any{
				"model":    map[string]any{"type": "string"},
				"text":     map[string]any{"type": "string"},
				"voice":    map[string]any{"type": "string"},
				"language": map[string]any{"type": "string"},
				"instruct": map[string]any{"type": "string"},
			}, "model", "text"),
		},
		{
			Name:        "tarmac_generate_video",
			Description: "Queue a video generation job. Returns a job ID and its initial status.",
			InputSchema: objSchema(map[string]any{
				"model":             map[string]any{"type": "string"},
				"prompt":            map[string]any{"type": "string"},
				"seconds":           map[string]any{"type": "integer", "default": 5},
				"steps":             map[string]any{"type": "integer", "default": 6},
				"size":              map[string]any{"type": "string"},
				"first_frame_path":  map[string]any{"type": "string"},
				"reference_paths":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"forced_audio_path": map[string]any{"type": "string"},
			}, "model", "prompt"),
		},
		{
			Name:        "tarmac_ocr",
			Description: "Extract text from an image at a local path with an optional OCR instruction.",
			InputSchema: objSchema(map[string]any{
				"model":  map[string]any{"type": "string"},
				"path":   map[string]any{"type": "string"},
				"prompt": map[string]any{"type": "string"},
			}, "model", "path"),
		},
		{
			Name:        "tarmac_job_status",
			Description: "Read a queued job's status, progress, phase, result, or error.",
			InputSchema: objSchema(map[string]any{
				"job_id": map[string]any{"type": "string"},
			}, "job_id"),
		},
		{
			Name:        "tarmac_evict_memory",
			Description: "Evict one model or all idle-eligible models. Include micro models in bulk eviction on request.",
			InputSchema: objSchema(map[string]any{
				"model_id":      map[string]any{"type": "string"},
				"include_micro": map[string]any{"type": "boolean", "default": false},
			}),
		},
	}
}

type Server struct {
	baseURL string
	client  *http.Client
	cleanup func()
}

func validateOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("TARMAC_BASE_URL must be an HTTP origin without credentials")
	}
	return strings.TrimRight(raw, "/"), nil
}

func NewServer(direct bool, baseURL string) (*Server, error) {
	var cleanups []func()
	releaseSession := clients.AcquireMCPSession()
	cleanups = append(cleanups, releaseSession)

	if direct {
		cfg, err := config.LoadTarmacConfig("")
		if err != nil {
			releaseSession()
			return nil, err
		}
		if !cfg.SharedGateway {
			ext := filepath.Ext(cfg.Database.Path)
			stem := strings.TrimSuffix(cfg.Database.Path, ext)
			cfg.Database.Path = stem + "-mcp" + ext
			cat, err := config.LoadModelCatalog("")
			if err != nil {
				releaseSession()
				return nil, err
			}
			gw, err := gateway.NewServer(cfg, cat, gateway.Options{StartWorker: true})
			if err != nil {
				releaseSession()
				return nil, err
			}
			gw.StartBackground()
			ts := httptest.NewServer(gw.Handler())
			cleanups = append(cleanups, func() {
				ts.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				gw.Shutdown(ctx)
			})
			return &Server{
				baseURL: ts.URL,
				client:  memory.LoopbackClient(3600 * time.Second),
				cleanup: func() {
					for i := len(cleanups) - 1; i >= 0; i-- {
						cleanups[i]()
					}
				},
			}, nil
		}
		if baseURL == "" {
			baseURL = config.DashboardURL(cfg.Server)
		}
	}
	if baseURL == "" {
		baseURL = os.Getenv("TARMAC_BASE_URL")
	}
	if baseURL == "" {
		if cfg, err := config.LoadTarmacConfig(""); err == nil {
			baseURL = config.DashboardURL(cfg.Server)
		} else {
			baseURL = DefaultBaseURL
		}
	}
	origin, err := validateOrigin(baseURL)
	if err != nil {
		releaseSession()
		return nil, err
	}
	return &Server{
		baseURL: origin,
		client:  memory.LoopbackClient(3600 * time.Second),
		cleanup: func() {
			for i := len(cleanups) - 1; i >= 0; i-- {
				cleanups[i]()
			}
		},
	}, nil
}

func (s *Server) Close() {
	if s.cleanup != nil {
		s.cleanup()
	}
}

func extractHTTPError(status string, raw []byte) string {
	msg := status
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) == nil {
		if errObj, ok := parsed["error"].(map[string]any); ok {
			if m, ok := errObj["message"].(string); ok && m != "" {
				return m
			}
		}
		if d, ok := parsed["detail"].(string); ok && d != "" {
			return d
		}
	}
	return msg
}

func (s *Server) doJSON(method, path string, body any) (any, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, s.baseURL+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Tarmac-Source", "tarmac-mcp")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Tarmac request failed for %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Tarmac HTTP %d: %s", resp.StatusCode, extractHTTPError(resp.Status, raw))
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func nonNilMap(in map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := in[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

func (s *Server) CallTool(name string, args map[string]any) (any, error) {
	if args == nil {
		args = map[string]any{}
	}
	switch name {
	case "tarmac_status":
		return s.doJSON("GET", "/api/status", nil)
	case "tarmac_list_models":
		p := "/api/models"
		if mod, ok := args["modality"].(string); ok && mod != "" {
			p += "?modality=" + url.QueryEscape(mod)
		}
		return s.doJSON("GET", p, nil)
	case "tarmac_scan_models":
		return s.doJSON("POST", "/api/onboard/scan", nonNilMap(args, "sources", "extra_paths"))
	case "tarmac_onboard_models":
		payload := nonNilMap(args, "ids", "sources", "extra_paths", "mode", "dry_run")
		if _, ok := payload["mode"]; !ok {
			payload["mode"] = "merge"
		}
		return s.doJSON("POST", "/api/onboard/apply", payload)
	case "tarmac_set_model_policy":
		return s.doJSON("POST", "/api/onboard/policy", nonNilMap(args, "model_id", "policy", "soft_budget_gb", "hard_budget_gb"))
	case "tarmac_manage_runway":
		action, _ := args["action"].(string)
		mid, _ := args["model_id"].(string)
		if action == "evict_all" && mid == "" {
			return s.doJSON("POST", "/api/onboard/clear", map[string]any{})
		}
		if mid == "" || (action != "load" && action != "unload") {
			return nil, fmt.Errorf("Supply a model ID for load/unload only")
		}
		return s.doJSON("POST", fmt.Sprintf("/api/models/%s/%s", url.PathEscape(mid), action), nil)
	case "tarmac_configure_naming":
		payload := nonNilMap(args, "badge_style", "verbosity", "model_id", "custom_alias", "sync", "dry_run", "rollback")
		if _, ok := payload["dry_run"]; !ok {
			payload["dry_run"] = true
		}
		return s.doJSON("POST", "/api/naming", payload)
	case "tarmac_connect_agent":
		target, _ := args["target"].(string)
		apply, _ := args["apply"].(bool)
		return s.doJSON("POST", "/api/onboard/connect", map[string]any{"target": target, "apply": apply})
	case "tarmac_doctor":
		cr, _ := args["check_remote"].(bool)
		return s.doJSON("GET", fmt.Sprintf("/api/engines/doctor?check_remote=%t", cr), nil)
	case "tarmac_upgrade_plan":
		q := url.Values{}
		if eng, ok := args["engine"].(string); ok && eng != "" {
			q.Set("engine", eng)
		}
		if cr, ok := args["check_remote"].(bool); ok {
			q.Set("check_remote", strconv.FormatBool(cr))
		}
		p := "/api/engines/upgrades"
		if enc := q.Encode(); enc != "" {
			p += "?" + enc
		}
		return s.doJSON("GET", p, nil)
	case "tarmac_chat":
		model, _ := args["model"].(string)
		prompt, hasP := args["prompt"].(string)
		msgs, hasM := args["messages"].([]any)
		if (hasP && prompt != "") == (hasM && len(msgs) > 0) {
			return nil, fmt.Errorf("Provide either a nonempty prompt or a nonempty list of messages")
		}
		if !hasM || len(msgs) == 0 {
			msgs = []any{map[string]any{"role": "user", "content": prompt}}
		}
		payload := nonNilMap(args, "temperature", "max_tokens")
		payload["model"] = model
		payload["messages"] = msgs
		return s.doJSON("POST", "/v1/chat/completions", payload)
	case "tarmac_generate_image":
		payload := nonNilMap(args, "model", "prompt", "size", "n", "seed", "steps")
		if _, ok := payload["size"]; !ok {
			payload["size"] = "2048x2048"
		}
		if _, ok := payload["n"]; !ok {
			payload["n"] = 1
		}
		return s.doJSON("POST", "/v1/images/generations", payload)
	case "tarmac_transcribe":
		return s.doJSON("POST", "/v1/audio/transcriptions", nonNilMap(args, "model", "path"))
	case "tarmac_speak":
		payload := nonNilMap(args, "model", "voice", "language", "instruct")
		if v, ok := payload["voice"].(string); ok && strings.TrimSpace(v) == "" {
			delete(payload, "voice")
		}
		if l, ok := payload["language"].(string); ok && strings.TrimSpace(l) == "" {
			delete(payload, "language")
		}
		payload["input"] = args["text"]
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest("POST", s.baseURL+"/v1/audio/speech", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tarmac-Source", "tarmac-mcp")
		resp, err := s.client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("Tarmac HTTP %d: %s", resp.StatusCode, extractHTTPError(resp.Status, raw))
		}
		outPath := resp.Header.Get("X-Tarmac-Output-Path")
		if outPath == "" {
			outPath = resp.Header.Get("X-Legion-Output-Path")
		}
		if strings.TrimSpace(outPath) == "" {
			return nil, fmt.Errorf("Tarmac speech response missing X-Tarmac-Output-Path header")
		}
		unesc, err := url.PathUnescape(outPath)
		if err != nil || strings.TrimSpace(unesc) == "" {
			return nil, fmt.Errorf("Tarmac speech response contained invalid output path header")
		}
		return map[string]any{
			"path":       unesc,
			"media_type": resp.Header.Get("Content-Type"),
			"bytes":      len(raw),
		}, nil
	case "tarmac_generate_video":
		payload := nonNilMap(args, "model", "prompt", "seconds", "steps", "size", "first_frame_path", "reference_paths", "forced_audio_path")
		payload["async_mode"] = true
		if _, ok := payload["seconds"]; !ok {
			payload["seconds"] = 5
		}
		if _, ok := payload["steps"]; !ok {
			payload["steps"] = 6
		}
		res, err := s.doJSON("POST", "/v1/videos/generations", payload)
		if err != nil {
			return nil, err
		}
		if m, ok := res.(map[string]any); ok {
			return map[string]any{"job_id": m["id"], "status": m["status"]}, nil
		}
		return res, nil
	case "tarmac_ocr":
		return s.doJSON("POST", "/v1/ocr", nonNilMap(args, "model", "path", "prompt"))
	case "tarmac_job_status":
		jid, _ := args["job_id"].(string)
		return s.doJSON("GET", "/api/jobs/"+url.PathEscape(jid), nil)
	case "tarmac_evict_memory":
		if rawID, present := args["model_id"]; present && rawID != nil {
			mid, ok := rawID.(string)
			if !ok || strings.TrimSpace(mid) == "" {
				return nil, fmt.Errorf("model_id must be a non-empty string when provided")
			}
			return s.doJSON("POST", fmt.Sprintf("/api/models/%s/unload", url.PathEscape(strings.TrimSpace(mid))), nil)
		}
		inc, _ := args["include_micro"].(bool)
		return s.doJSON("POST", fmt.Sprintf("/api/memory/evict-all?include_micro=%t", inc), nil)
	default:
		return nil, fmt.Errorf("Unknown tool: %s", name)
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id"`
	Result  any    `json:"result,omitempty"`
	Error   any    `json:"error,omitempty"`
}

// ServeStdio serves JSON-RPC 2.0 MCP over newline-delimited JSON on r/w.
func (s *Server) ServeStdio(r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", ID: nil, Error: map[string]any{"code": -32700, "message": "Parse error"}})
			continue
		}
		if req.ID == nil && strings.HasPrefix(req.Method, "notifications/") {
			continue
		}
		switch req.Method {
		case "initialize":
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
					"serverInfo":      map[string]any{"name": "Tarmac", "version": version.Version},
				},
			})
		case "ping":
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}})
		case "tools/list":
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": AllTools()}})
		case "tools/call":
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				_ = enc.Encode(rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: map[string]any{"code": -32602, "message": "Invalid params"}})
				continue
			}
			res, err := s.CallTool(params.Name, params.Arguments)
			if err != nil {
				_ = enc.Encode(rpcResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Result: map[string]any{
						"content": []map[string]any{{"type": "text", "text": err.Error()}},
						"isError": true,
					},
				})
				continue
			}
			resBytes, _ := json.Marshal(res)
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content":           []map[string]any{{"type": "text", "text": string(resBytes)}},
					"structuredContent": res,
					"isError":           false,
				},
			})
		default:
			if req.ID != nil {
				_ = enc.Encode(rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: map[string]any{"code": -32601, "message": "Method not found: " + req.Method}})
			}
		}
	}
	return scanner.Err()
}

func RunStdio(direct bool) error {
	srv, err := NewServer(direct, "")
	if err != nil {
		return err
	}
	defer srv.Close()
	return srv.ServeStdio(os.Stdin, os.Stdout)
}
