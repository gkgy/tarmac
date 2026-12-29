package models

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Modality enumerates supported model modalities.
type Modality string

const (
	ModalityLLM       Modality = "llm"
	ModalityVLM       Modality = "vlm"
	ModalityImage     Modality = "image"
	ModalityVideo     Modality = "video"
	ModalityASR       Modality = "asr"
	ModalityTTS       Modality = "tts"
	ModalityOCR       Modality = "ocr"
	ModalityEmbedding Modality = "embedding"
	ModalityDecision  Modality = "decision"
)

func ValidModality(m Modality) bool {
	switch m {
	case ModalityLLM, ModalityVLM, ModalityImage, ModalityVideo,
		ModalityASR, ModalityTTS, ModalityOCR, ModalityEmbedding, ModalityDecision:
		return true
	}
	return false
}

// ResidencyTier enumerates memory residency tiers.
type ResidencyTier string

const (
	TierMicro       ResidencyTier = "micro"
	TierWarm        ResidencyTier = "warm"
	TierExclusive   ResidencyTier = "exclusive"
	TierCooperative ResidencyTier = "cooperative"
)

func ValidTier(t ResidencyTier) bool {
	return t == TierMicro || t == TierWarm || t == TierExclusive || t == TierCooperative
}

// SlotState enumerates lifecycle states for a loaded slot.
type SlotState string

const (
	SlotLoading   SlotState = "loading"
	SlotReady     SlotState = "ready"
	SlotDraining  SlotState = "draining"
	SlotUnloading SlotState = "unloading"
)

// JobStatus enumerates persisted job states.
type JobStatus string

const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobCompleted JobStatus = "completed"
	JobFailed    JobStatus = "failed"
	JobCancelled JobStatus = "cancelled"
)

// ModelSpec defines a declarative model entry from models.yaml.
type ModelSpec struct {
	ID                 string         `yaml:"id" json:"id"`
	Name               string         `yaml:"name" json:"name"`
	Modality           Modality       `yaml:"modality" json:"modality"`
	Engine             string         `yaml:"engine" json:"engine"`
	Path               string         `yaml:"path" json:"path"`
	EstRamGB           float64        `yaml:"est_ram_gb" json:"est_ram_gb"`
	Tier               ResidencyTier  `yaml:"tier" json:"tier"`
	IdleTTLSec         float64        `yaml:"idle_ttl_sec" json:"idle_ttl_sec"`
	Policy             string         `yaml:"policy,omitempty" json:"policy"`
	Allocation         string         `yaml:"allocation,omitempty" json:"allocation"`
	Quantization       *string        `yaml:"quantization,omitempty" json:"quantization"`
	Source             *string        `yaml:"source,omitempty" json:"source"`
	RequiresExternalSD *bool          `yaml:"requires_external_ssd,omitempty" json:"requires_external_ssd"`
	Tags               []string       `yaml:"tags,omitempty" json:"tags"`
	MaxConcurrent      *int           `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
	KVHeadroomGB       *float64       `yaml:"kv_headroom_gb,omitempty" json:"kv_headroom_gb,omitempty"`
	ServerBinTop       *string        `yaml:"server_bin,omitempty" json:"-"`
	EngineConfig       map[string]any `yaml:"engine_config,omitempty" json:"engine_config,omitempty"`
}

func (m *ModelSpec) Normalize() {
	if m.Policy == "" {
		m.Policy = "interactive"
	}
	if m.Allocation == "" {
		m.Allocation = "on_demand"
	}
	if m.RequiresExternalSD == nil {
		v := !m.IsRemoteLlamaCpp()
		m.RequiresExternalSD = &v
	}
	if m.Tags == nil {
		m.Tags = []string{}
	}
	if m.EngineConfig == nil {
		m.EngineConfig = map[string]any{}
	}
	if m.ServerBinTop != nil && *m.ServerBinTop != "" {
		if _, exists := m.EngineConfig["server_bin"]; !exists {
			m.EngineConfig["server_bin"] = *m.ServerBinTop
		}
	}
}

func (m ModelSpec) RequiresExternalSSD() bool {
	if m.RequiresExternalSD == nil {
		return !m.IsRemoteLlamaCpp()
	}
	return *m.RequiresExternalSD
}

// IsRemoteLlamaCpp reports whether this model uses a remote/LAN llama_cpp endpoint via engine_config.base_url.
func (m ModelSpec) IsRemoteLlamaCpp() bool {
	if m.Engine != "llama_cpp" || m.EngineConfig == nil {
		return false
	}
	raw, ok := m.EngineConfig["base_url"].(string)
	return ok && strings.TrimSpace(raw) != ""
}

// AllowsZeroLocalRAM reports whether this model may declare est_ram_gb == 0 (remote or cooperative off-host).
func (m ModelSpec) AllowsZeroLocalRAM() bool {
	return m.Tier == TierCooperative || m.IsRemoteLlamaCpp()
}

func (m ModelSpec) ExpandedPath() string {
	return ExpandUser(m.Path)
}

func (m ModelSpec) ServerBin() string {
	if raw, ok := m.EngineConfig["server_bin"].(string); ok {
		return raw
	}
	return ""
}

func (m ModelSpec) ClientAliases() []string {
	raw, ok := m.EngineConfig["client_aliases"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func parsePositiveIntConfig(raw any) (int, error) {
	switch v := raw.(type) {
	case int:
		if v < 1 {
			return 0, fmt.Errorf("must be >= 1, got %d", v)
		}
		return v, nil
	case int64:
		if v < 1 {
			return 0, fmt.Errorf("must be >= 1, got %d", v)
		}
		return int(v), nil
	case uint64:
		if v < 1 || v > math.MaxInt {
			return 0, fmt.Errorf("must be >= 1, got %d", v)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 1 || math.Trunc(v) != v {
			return 0, fmt.Errorf("must be an integer >= 1, got %v", v)
		}
		return int(v), nil
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 1 || math.Trunc(f) != f {
			return 0, fmt.Errorf("must be an integer >= 1, got %v", v)
		}
		return int(f), nil
	default:
		return 0, fmt.Errorf("must be an integer >= 1, got %T", raw)
	}
}

func parsePositiveFloatConfig(raw any) (float64, error) {
	var f float64
	switch v := raw.(type) {
	case int:
		f = float64(v)
	case int64:
		f = float64(v)
	case uint64:
		f = float64(v)
	case float64:
		f = v
	case float32:
		f = float64(v)
	default:
		return 0, fmt.Errorf("must be a positive finite number, got %T", raw)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
		return 0, fmt.Errorf("must be a positive finite number, got %v", f)
	}
	return f, nil
}

// EffectiveMaxConcurrent returns the configured per-model concurrency cap
// (top-level max_concurrent takes precedence over engine_config.max_concurrent).
// Returns 0 when unset (unlimited).
func (m ModelSpec) EffectiveMaxConcurrent() int {
	if m.MaxConcurrent != nil && *m.MaxConcurrent >= 1 {
		return *m.MaxConcurrent
	}
	if m.EngineConfig != nil {
		if raw, ok := m.EngineConfig["max_concurrent"]; ok && raw != nil {
			if v, err := parsePositiveIntConfig(raw); err == nil {
				return v
			}
		}
	}
	return 0
}

// EffectiveKVHeadroomGB returns the configured live available_gb guard required
// before admitting concurrent (ActiveRequests >= 1) requests on this model.
// Top-level kv_headroom_gb takes precedence over engine_config.kv_headroom_gb.
// Returns 0 when unset (disabled).
func (m ModelSpec) EffectiveKVHeadroomGB() float64 {
	if m.KVHeadroomGB != nil && !math.IsNaN(*m.KVHeadroomGB) && !math.IsInf(*m.KVHeadroomGB, 0) && *m.KVHeadroomGB > 0 {
		return *m.KVHeadroomGB
	}
	if m.EngineConfig != nil {
		if raw, ok := m.EngineConfig["kv_headroom_gb"]; ok && raw != nil {
			if v, err := parsePositiveFloatConfig(raw); err == nil {
				return v
			}
		}
	}
	return 0
}

func (m ModelSpec) CloneWithoutEngineConfig() map[string]any {
	out := map[string]any{
		"id":                    m.ID,
		"name":                  m.Name,
		"modality":              string(m.Modality),
		"engine":                m.Engine,
		"path":                  m.Path,
		"est_ram_gb":            m.EstRamGB,
		"tier":                  string(m.Tier),
		"idle_ttl_sec":          m.IdleTTLSec,
		"policy":                m.Policy,
		"allocation":            m.Allocation,
		"quantization":          m.Quantization,
		"source":                m.Source,
		"requires_external_ssd": m.RequiresExternalSSD(),
		"tags":                  m.Tags,
	}
	if mc := m.EffectiveMaxConcurrent(); mc > 0 {
		out["max_concurrent"] = mc
	}
	if kv := m.EffectiveKVHeadroomGB(); kv > 0 {
		out["kv_headroom_gb"] = kv
	}
	return out
}

// ModelCatalog holds the full list of configured models.
type ModelCatalog struct {
	Models []ModelSpec `yaml:"models" json:"models"`
}

func (c *ModelCatalog) Validate() error {
	if c.Models == nil {
		c.Models = []ModelSpec{}
	}
	seenIDs := make(map[string]struct{}, len(c.Models))
	names := make(map[string]struct{}, len(c.Models))
	for i := range c.Models {
		m := &c.Models[i]
		m.Normalize()
		if strings.TrimSpace(m.ID) == "" {
			return errors.New("model id must not be empty")
		}
		if !ValidModality(m.Modality) {
			return fmt.Errorf("model %s: invalid modality %q", m.ID, m.Modality)
		}
		if !ValidTier(m.Tier) {
			return fmt.Errorf("model %s: invalid tier %q", m.ID, m.Tier)
		}
		if math.IsNaN(m.EstRamGB) || math.IsInf(m.EstRamGB, 0) || m.EstRamGB < 0 {
			return fmt.Errorf("model %s: est_ram_gb must be non-negative finite", m.ID)
		}
		if m.EstRamGB == 0 && !m.AllowsZeroLocalRAM() {
			return fmt.Errorf("model %s: est_ram_gb must be positive finite", m.ID)
		}
		if math.IsNaN(m.IdleTTLSec) || math.IsInf(m.IdleTTLSec, 0) || m.IdleTTLSec < 0 {
			return fmt.Errorf("model %s: idle_ttl_sec must be non-negative finite", m.ID)
		}
		if m.MaxConcurrent != nil && *m.MaxConcurrent < 1 {
			return fmt.Errorf("model %s: max_concurrent must be >= 1", m.ID)
		}
		if raw, ok := m.EngineConfig["max_concurrent"]; ok && raw != nil {
			if _, err := parsePositiveIntConfig(raw); err != nil {
				return fmt.Errorf("model %s: engine_config.max_concurrent %v", m.ID, err)
			}
		}
		if m.KVHeadroomGB != nil {
			if math.IsNaN(*m.KVHeadroomGB) || math.IsInf(*m.KVHeadroomGB, 0) || *m.KVHeadroomGB <= 0 {
				return fmt.Errorf("model %s: kv_headroom_gb must be positive finite", m.ID)
			}
		}
		if raw, ok := m.EngineConfig["kv_headroom_gb"]; ok && raw != nil {
			if _, err := parsePositiveFloatConfig(raw); err != nil {
				return fmt.Errorf("model %s: engine_config.kv_headroom_gb %v", m.ID, err)
			}
		}
		if _, dup := seenIDs[m.ID]; dup {
			return errors.New("Model IDs must be unique")
		}
		seenIDs[m.ID] = struct{}{}
		names[m.ID] = struct{}{}
	}
	for _, m := range c.Models {
		for _, alias := range m.ClientAliases() {
			if _, dup := names[alias]; dup {
				return fmt.Errorf("Duplicate client alias: %s", alias)
			}
			names[alias] = struct{}{}
		}
	}
	return nil
}

// MemorySnapshot captures macOS unified memory and swap usage.
type MemorySnapshot struct {
	TotalGB             float64 `json:"total_gb"`
	UsedGB              float64 `json:"used_gb"`
	AvailableGB         float64 `json:"available_gb"`
	WiredGB             float64 `json:"wired_gb"`
	SwapUsedGB          float64 `json:"swap_used_gb"`
	SwapTotalGB         float64 `json:"swap_total_gb"`
	PressureLevel       string  `json:"pressure_level"`
	KernelPressureLevel *int    `json:"kernel_pressure_level"`
}

// VolumeStatus describes external SSD mount & free space health.
type VolumeStatus struct {
	Mounted bool    `json:"mounted"`
	TotalGB float64 `json:"total_gb"`
	UsedGB  float64 `json:"used_gb"`
	FreeGB  float64 `json:"free_gb"`
	Healthy bool    `json:"healthy"`
	Message string  `json:"message"`
}

// LoadedSlotInfo is the JSON-serializable summary of a loaded slot.
type LoadedSlotInfo struct {
	Model           map[string]any `json:"model"`
	State           SlotState      `json:"state"`
	AllocatedGB     float64        `json:"allocated_gb"`
	ActiveRequests  int            `json:"active_requests"`
	BackgroundOwned bool           `json:"background_owned"`
	LoadedAt        *float64       `json:"loaded_at"`
	LastUsedAt      float64        `json:"last_used_at"`
}

// LeaseHandle represents an acquired model lease.
type LeaseHandle struct {
	ID      string `json:"id"`
	ModelID string `json:"model_id"`
	Source  string `json:"source"`
}

// JobRecord represents a persisted asynchronous job in SQLite.
type JobRecord struct {
	Activity  map[string]any `json:"activity"`
	ID        string         `json:"id"`
	ModelID   string         `json:"model_id"`
	Modality  Modality       `json:"modality"`
	Payload   map[string]any `json:"payload"`
	Priority  int            `json:"priority"`
	Status    JobStatus      `json:"status"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	Result    map[string]any `json:"result"`
	Error     *string        `json:"error"`
	Progress  *float64       `json:"progress"`
	Phase     *string        `json:"phase"`
}

// InvokeRequest is a normalized inference call.
type InvokeRequest struct {
	ChatAlias string         `json:"chat_alias,omitempty"`
	ModelID   string         `json:"model_id"`
	Payload   map[string]any `json:"payload"`
}

// InvokeResult wraps engine output data.
type InvokeResult struct {
	Data map[string]any `json:"data"`
}

// ProcessStatus describes an observed OS process tree.
type ProcessStatus struct {
	Name           string   `json:"name"`
	PID            int      `json:"pid"`
	ProcessName    string   `json:"process_name"`
	CmdlineSummary string   `json:"cmdline_summary"`
	FootprintGB    *float64 `json:"footprint_gb"`
}

// ExternalServiceStatus describes an observed loopback AI service.
type ExternalServiceStatus struct {
	Name           string   `json:"name"`
	Port           int      `json:"port"`
	Listening      bool     `json:"listening"`
	Residency      string   `json:"residency"`
	Models         []string `json:"models"`
	AuthRequired   bool     `json:"auth_required"`
	PID            *int     `json:"pid"`
	ProcessName    *string  `json:"process_name"`
	CmdlineSummary *string  `json:"cmdline_summary"`
	FootprintGB    *float64 `json:"footprint_gb"`
	UncompressedGB *float64 `json:"uncompressed_gb"`
	LoadedModels   []string `json:"loaded_models"`
	Category       string   `json:"category"`
}

// --- Structured Scheduler & Adapter Errors ---

const (
	DefaultBusyRetryAfterSec         = 5
	DefaultDrainTimeoutRetryAfterSec = 15
	MaxRetryAfterSec                 = 60
)

type ModelNotFoundError struct{ Msg string }

func (e *ModelNotFoundError) Error() string { return e.Msg }

type AdapterUnavailableError struct{ Msg string }

func (e *AdapterUnavailableError) Error() string { return e.Msg }

type VolumeUnavailableError struct{ Msg string }

func (e *VolumeUnavailableError) Error() string { return e.Msg }

type MemoryBlocker struct {
	Name        string  `json:"name"`
	PID         int     `json:"pid"`
	FootprintGB float64 `json:"footprint_gb"`
}

type MemoryBudgetError struct {
	BaseMsg  string
	Blockers []MemoryBlocker
	Guidance string
}

func NewMemoryBudgetError(msg string) *MemoryBudgetError {
	return &MemoryBudgetError{
		BaseMsg:  msg,
		Blockers: []MemoryBlocker{},
		Guidance: "Unload an idle Tarmac slot or release an external model, then retry.",
	}
}

func (e *MemoryBudgetError) AddBlockers(services []ExternalServiceStatus, procs []ProcessStatus) {
	type item struct {
		name string
		pid  int
		gb   float64
	}
	var measured []item
	for _, s := range services {
		if s.FootprintGB != nil && s.PID != nil {
			name := s.Name
			if s.Residency == "port_conflict" {
				if s.CmdlineSummary != nil && *s.CmdlineSummary != "" {
					name = *s.CmdlineSummary
				} else if s.ProcessName != nil {
					name = *s.ProcessName
				}
			}
			measured = append(measured, item{name: name, pid: *s.PID, gb: *s.FootprintGB})
		}
	}
	for _, p := range procs {
		if p.FootprintGB != nil {
			measured = append(measured, item{name: p.Name, pid: p.PID, gb: *p.FootprintGB})
		}
	}
	sort.Slice(measured, func(i, j int) bool { return measured[i].gb > measured[j].gb })
	if len(measured) > 5 {
		measured = measured[:5]
	}
	e.Blockers = make([]MemoryBlocker, 0, len(measured))
	for _, m := range measured {
		e.Blockers = append(e.Blockers, MemoryBlocker{Name: m.name, PID: m.pid, FootprintGB: m.gb})
	}
}

func (e *MemoryBudgetError) Error() string {
	detail := ""
	if len(e.Blockers) > 0 {
		parts := make([]string, 0, len(e.Blockers))
		for _, b := range e.Blockers {
			parts = append(parts, fmt.Sprintf("%s (PID %d, %.1f GiB)", b.Name, b.PID, b.FootprintGB))
		}
		detail = " Top memory users: " + strings.Join(parts, ", ") + "."
	}
	return fmt.Sprintf("%s.%s %s", e.BaseMsg, detail, e.Guidance)
}

type DrainTimeoutError struct {
	Msg        string
	RetryAfter *float64
}

func (e *DrainTimeoutError) Error() string { return e.Msg }

type ModelBusyError struct {
	Msg        string
	RetryAfter *float64
}

func (e *ModelBusyError) Error() string { return e.Msg }

type AdapterOperationError struct {
	Msg            string
	UpstreamStatus int
}

func (e *AdapterOperationError) Error() string { return e.Msg }

type ContextLengthExceeded struct {
	Msg            string
	UpstreamStatus int
}

func (e *ContextLengthExceeded) Error() string { return e.Msg }

type AdapterBusyError struct {
	Msg            string
	UpstreamStatus int
	RetryAfter     *float64
}

func (e *AdapterBusyError) Error() string { return e.Msg }

type IncompleteStreamError struct{ Msg string }

func (e *IncompleteStreamError) Error() string { return e.Msg }

// RetryAfterHeader computes an RFC 9110 integer seconds header value for retryable 409 errors.
func RetryAfterHeader(err error) (string, bool) {
	var raw *float64
	defaultSec := DefaultBusyRetryAfterSec

	var drain *DrainTimeoutError
	var busy *ModelBusyError
	var adapterBusy *AdapterBusyError
	switch {
	case errors.As(err, &drain):
		defaultSec = DefaultDrainTimeoutRetryAfterSec
		raw = drain.RetryAfter
	case errors.As(err, &adapterBusy):
		defaultSec = DefaultBusyRetryAfterSec
		raw = adapterBusy.RetryAfter
	case errors.As(err, &busy):
		defaultSec = DefaultBusyRetryAfterSec
		raw = busy.RetryAfter
	default:
		return "", false
	}

	sec := defaultSec
	if raw != nil && !math.IsNaN(*raw) && !math.IsInf(*raw, 0) && *raw >= 0 {
		if *raw >= float64(MaxRetryAfterSec) {
			sec = MaxRetryAfterSec
		} else {
			sec = int(math.Ceil(*raw))
		}
	}
	if sec > MaxRetryAfterSec {
		sec = MaxRetryAfterSec
	}
	return fmt.Sprintf("%d", sec), true
}

// ExpandUser expands a leading ~/ to the user's home directory.
func ExpandUser(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
