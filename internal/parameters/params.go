package parameters

import (
	"maps"
	"regexp"
	"strings"

	"github.com/gkgy/tarmac/internal/models"
)

const (
	OpenAIBaseURL          = "http://127.0.0.1:19000/v1"
	DefaultContextWindow   = 32768
	DefaultMediumMaxTokens = 8192
	DefaultLargeMaxTokens  = 16384
	LargeContextThreshold  = 65536
)

var reasoningModelPattern = regexp.MustCompile(
	`(?i)(?:^|[^a-z0-9])(qwen\s*[34](?:\.\d+)?|qwq|flash-?next|kimi-?k2(?:\.\d+)?-?thinking|inkling-?2|deepseek-?r1)(?:$|[^a-z0-9])`,
)

func ChatModels(catalog *models.ModelCatalog) []models.ModelSpec {
	out := make([]models.ModelSpec, 0, len(catalog.Models))
	for _, m := range catalog.Models {
		if m.Modality == models.ModalityLLM || m.Modality == models.ModalityVLM {
			out = append(out, m)
		}
	}
	return out
}

func PositiveInt(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		if v > 0 {
			return v, true
		}
	case int64:
		if v > 0 {
			return int(v), true
		}
	case float64:
		if v > 0 && float64(int(v)) == v {
			return int(v), true
		}
	}
	return 0, false
}

func RequestDefaults(cfg map[string]any) map[string]any {
	out := map[string]any{}
	if raw, ok := cfg["request_defaults"].(map[string]any); ok {
		maps.Copy(out, raw)
	}
	return out
}

func ContextWindow(model models.ModelSpec) int {
	if v, ok := PositiveInt(model.EngineConfig["context_size"]); ok {
		return v
	}
	if v, ok := PositiveInt(model.EngineConfig["working_context"]); ok {
		return v
	}
	return DefaultContextWindow
}

func ClientMaxTokens(model models.ModelSpec, ctx int) int {
	if ctx <= 0 {
		ctx = ContextWindow(model)
	}
	cfg := model.EngineConfig
	for _, key := range []string{"client_max_tokens", "max_output_tokens", "max_tokens"} {
		if override, ok := PositiveInt(cfg[key]); ok {
			if override > ctx {
				return ctx
			}
			return override
		}
	}
	var scaleDefault int
	switch {
	case ctx >= LargeContextThreshold:
		scaleDefault = DefaultLargeMaxTokens
	case ctx >= DefaultContextWindow:
		scaleDefault = DefaultMediumMaxTokens
	default:
		scaleDefault = max(1, ctx/4)
	}
	reqDef := RequestDefaults(cfg)
	candidate := scaleDefault
	if rd, ok := PositiveInt(reqDef["max_tokens"]); ok && rd > candidate {
		candidate = rd
	}
	if candidate > ctx {
		return ctx
	}
	return candidate
}

func SupportsReasoning(model models.ModelSpec) bool {
	cfg := model.EngineConfig
	if explicit, ok := cfg["reasoning"].(bool); ok {
		return explicit
	}
	for _, tag := range model.Tags {
		if strings.EqualFold(tag, "no-reasoning") {
			return false
		}
	}
	for _, tag := range model.Tags {
		if strings.EqualFold(tag, "reasoning") {
			return true
		}
	}
	if rawArgs, ok := cfg["extra_args"].([]any); ok {
		for _, item := range rawArgs {
			if s, ok := item.(string); ok && (s == "--reasoning-format" || strings.HasPrefix(s, "--reasoning-format=")) {
				return true
			}
		}
	}
	parts := []string{model.ID, model.Name}
	if rm, ok := cfg["remote_model"].(string); ok && rm != "" {
		parts = append(parts, rm)
	}
	return reasoningModelPattern.MatchString(strings.Join(parts, " "))
}

type ClientCapabilities struct {
	Input         []string `json:"input"`
	ContextWindow int      `json:"contextWindow"`
	MaxTokens     int      `json:"maxTokens"`
	Reasoning     bool     `json:"reasoning"`
}

func ClientModelCapabilities(model models.ModelSpec) ClientCapabilities {
	ctx := ContextWindow(model)
	input := []string{"text"}
	if model.Modality == models.ModalityVLM {
		input = []string{"text", "image"}
	}
	return ClientCapabilities{
		Input:         input,
		ContextWindow: ctx,
		MaxTokens:     ClientMaxTokens(model, ctx),
		Reasoning:     SupportsReasoning(model),
	}
}

func Recommendation(model models.ModelSpec, pressure string) map[string]any {
	cfg := model.EngineConfig
	var window any = cfg["context_size"]
	working := cfg["working_context"]
	if working == nil {
		working = window
	}
	defaults := RequestDefaults(cfg)
	if wInt, ok := PositiveInt(working); ok && (pressure == "warn" || pressure == "critical") {
		if wInt > 32768 {
			wInt = 32768
		}
		working = wInt
		if mt, ok := PositiveInt(defaults["max_tokens"]); ok && mt > 2048 {
			defaults["max_tokens"] = 2048
		}
	}
	var inputTarget any
	if wInt, ok := PositiveInt(working); ok {
		if mt, ok := PositiveInt(defaults["max_tokens"]); ok {
			inputTarget = wInt - mt
		}
	}
	normalCtx := cfg["working_context"]
	if normalCtx == nil {
		normalCtx = window
	}
	return map[string]any{
		"model":             model.ID,
		"name":              model.Name,
		"engine":            model.Engine,
		"modality":          string(model.Modality),
		"normal_context":    normalCtx,
		"observed_tokens":   cfg["observed_tokens"],
		"context_limit":     window,
		"working_context":   working,
		"input_target":      inputTarget,
		"defaults":          defaults,
		"est_ram_gb":        model.EstRamGB,
		"idle_ttl_sec":      model.IdleTTLSec,
		"reasoning":         SupportsReasoning(model),
		"client_max_tokens": ClientMaxTokens(model, 0),
	}
}

func ApplyDefaults(req models.InvokeRequest, defaults map[string]any) models.InvokeRequest {
	if len(defaults) == 0 {
		return req
	}
	missing := map[string]any{}
	for k, v := range defaults {
		if req.Payload[k] == nil {
			missing[k] = v
		}
	}
	if req.Payload["max_completion_tokens"] != nil {
		delete(missing, "max_tokens")
	}
	if req.Payload["lang"] != nil {
		delete(missing, "language")
	}
	if req.Payload["language"] != nil {
		delete(missing, "lang")
	}
	if len(missing) == 0 {
		return req
	}
	copied := make(map[string]any, len(req.Payload)+len(missing))
	maps.Copy(copied, req.Payload)
	maps.Copy(copied, missing)
	req.Payload = copied
	return req
}
