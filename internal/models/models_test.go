package models

import (
	"math"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestModelSpecConcurrencyGuardParsingAndValidation(t *testing.T) {
	// 1. Omitting both optional fields remains 100% backward compatible.
	rawOmitted := `
models:
  - id: legacy-model
    name: Legacy Model
    modality: llm
    engine: llama_cpp
    path: /tmp/legacy.gguf
    est_ram_gb: 12
    tier: warm
    idle_ttl_sec: 300
`
	var cat ModelCatalog
	if err := yaml.Unmarshal([]byte(rawOmitted), &cat); err != nil {
		t.Fatalf("unmarshal omitted: %v", err)
	}
	if err := cat.Validate(); err != nil {
		t.Fatalf("validate omitted: %v", err)
	}
	m := cat.Models[0]
	if m.EffectiveMaxConcurrent() != 0 || m.EffectiveKVHeadroomGB() != 0 {
		t.Fatalf("expected 0 defaults when omitted, got max_concurrent=%d kv_headroom_gb=%v",
			m.EffectiveMaxConcurrent(), m.EffectiveKVHeadroomGB())
	}
	cloned := m.CloneWithoutEngineConfig()
	if _, ok := cloned["max_concurrent"]; ok {
		t.Fatalf("expected max_concurrent omitted from CloneWithoutEngineConfig when unset")
	}
	if _, ok := cloned["kv_headroom_gb"]; ok {
		t.Fatalf("expected kv_headroom_gb omitted from CloneWithoutEngineConfig when unset")
	}

	// 2. Top-level fields parse, validate, and take precedence over engine_config.
	rawPrecedence := `
models:
  - id: top-wins
    name: Top Wins
    modality: llm
    engine: llama_cpp
    path: /tmp/top.gguf
    est_ram_gb: 12
    tier: warm
    idle_ttl_sec: 300
    max_concurrent: 2
    kv_headroom_gb: 6.5
    engine_config:
      max_concurrent: 4
      kv_headroom_gb: 10.0
  - id: ec-fallback
    name: Engine Config Fallback
    modality: llm
    engine: llama_cpp
    path: /tmp/ec.gguf
    est_ram_gb: 12
    tier: warm
    idle_ttl_sec: 300
    engine_config:
      max_concurrent: 3
      kv_headroom_gb: 5.5
`
	var cat2 ModelCatalog
	if err := yaml.Unmarshal([]byte(rawPrecedence), &cat2); err != nil {
		t.Fatalf("unmarshal precedence: %v", err)
	}
	if err := cat2.Validate(); err != nil {
		t.Fatalf("validate precedence: %v", err)
	}
	if got := cat2.Models[0].EffectiveMaxConcurrent(); got != 2 {
		t.Fatalf("top-level max_concurrent should win, got %d", got)
	}
	if got := cat2.Models[0].EffectiveKVHeadroomGB(); got != 6.5 {
		t.Fatalf("top-level kv_headroom_gb should win, got %v", got)
	}
	clonedTop := cat2.Models[0].CloneWithoutEngineConfig()
	if clonedTop["max_concurrent"] != 2 || clonedTop["kv_headroom_gb"] != 6.5 {
		t.Fatalf("unexpected cloned guards: %+v", clonedTop)
	}
	if got := cat2.Models[1].EffectiveMaxConcurrent(); got != 3 {
		t.Fatalf("engine_config max_concurrent fallback failed, got %d", got)
	}
	if got := cat2.Models[1].EffectiveKVHeadroomGB(); got != 5.5 {
		t.Fatalf("engine_config kv_headroom_gb fallback failed, got %v", got)
	}

	// 3. Invalid values rejected by Validate().
	intPtr := func(v int) *int { return &v }
	fltPtr := func(v float64) *float64 { return &v }
	base := func() ModelSpec {
		return ModelSpec{
			ID: "bad-model", Name: "Bad", Modality: ModalityLLM, Engine: "llama_cpp",
			Path: "/tmp/bad", EstRamGB: 10, Tier: TierWarm, IdleTTLSec: 60,
		}
	}
	cases := []struct {
		name   string
		mutate func(*ModelSpec)
		substr string
	}{
		{"top_max_concurrent_zero", func(s *ModelSpec) { s.MaxConcurrent = intPtr(0) }, "max_concurrent"},
		{"top_max_concurrent_neg", func(s *ModelSpec) { s.MaxConcurrent = intPtr(-2) }, "max_concurrent"},
		{"ec_max_concurrent_zero", func(s *ModelSpec) { s.EngineConfig = map[string]any{"max_concurrent": 0} }, "engine_config.max_concurrent"},
		{"ec_max_concurrent_neg", func(s *ModelSpec) { s.EngineConfig = map[string]any{"max_concurrent": -1} }, "engine_config.max_concurrent"},
		{"ec_max_concurrent_float", func(s *ModelSpec) { s.EngineConfig = map[string]any{"max_concurrent": 1.5} }, "engine_config.max_concurrent"},
		{"ec_max_concurrent_str", func(s *ModelSpec) { s.EngineConfig = map[string]any{"max_concurrent": "2"} }, "engine_config.max_concurrent"},
		{"top_kv_zero", func(s *ModelSpec) { s.KVHeadroomGB = fltPtr(0) }, "kv_headroom_gb"},
		{"top_kv_neg", func(s *ModelSpec) { s.KVHeadroomGB = fltPtr(-1.5) }, "kv_headroom_gb"},
		{"top_kv_nan", func(s *ModelSpec) { s.KVHeadroomGB = fltPtr(math.NaN()) }, "kv_headroom_gb"},
		{"top_kv_inf", func(s *ModelSpec) { s.KVHeadroomGB = fltPtr(math.Inf(1)) }, "kv_headroom_gb"},
		{"ec_kv_zero", func(s *ModelSpec) { s.EngineConfig = map[string]any{"kv_headroom_gb": 0.0} }, "engine_config.kv_headroom_gb"},
		{"ec_kv_neg", func(s *ModelSpec) { s.EngineConfig = map[string]any{"kv_headroom_gb": -3.0} }, "engine_config.kv_headroom_gb"},
		{"ec_kv_nan", func(s *ModelSpec) { s.EngineConfig = map[string]any{"kv_headroom_gb": math.NaN()} }, "engine_config.kv_headroom_gb"},
		{"ec_kv_str", func(s *ModelSpec) { s.EngineConfig = map[string]any{"kv_headroom_gb": "6"} }, "engine_config.kv_headroom_gb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := base()
			tc.mutate(&spec)
			c := ModelCatalog{Models: []ModelSpec{spec}}
			err := c.Validate()
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("expected error containing %q, got %v", tc.substr, err)
			}
		})
	}
}
