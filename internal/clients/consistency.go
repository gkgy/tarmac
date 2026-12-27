package clients

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/parameters"
)

const DefaultAppPath = "/Applications/Tarmac.app"

type ConfigDrift struct {
	Client   string `json:"client"`
	Field    string `json:"field"`
	ModelID  string `json:"model_id,omitempty"`
	Expected any    `json:"expected,omitempty"`
	Actual   any    `json:"actual,omitempty"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

type ClientSyncReport struct {
	Client        string        `json:"client"`
	Path          string        `json:"path"`
	Registered    bool          `json:"registered"`
	Consistent    bool          `json:"consistent"`
	CheckedModels int           `json:"checked_models"`
	Drifts        []ConfigDrift `json:"drifts"`
}

type AppSignatureInfo struct {
	Path           string  `json:"path"`
	Exists         bool    `json:"exists"`
	Signed         bool    `json:"signed"`
	Adhoc          bool    `json:"adhoc"`
	Signature      *string `json:"signature"`
	CDHash         *string `json:"cdhash"`
	TeamIdentifier *string `json:"team_identifier"`
	Identifier     *string `json:"identifier"`
}

type SnapshotFinding struct {
	Area     string `json:"area"`
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	ModelID  string `json:"model_id,omitempty"`
	Provider string `json:"provider,omitempty"`
	Before   any    `json:"before,omitempty"`
	After    any    `json:"after,omitempty"`
}

type ReleaseSnapshot struct {
	CapturedAt   string           `json:"captured_at"`
	Catalog      map[string]any   `json:"catalog"`
	PiModels     map[string]any   `json:"pi_models"`
	AppSignature AppSignatureInfo `json:"app_signature"`
}

type SnapshotComparison struct {
	Passed   bool              `json:"passed"`
	Errors   []SnapshotFinding `json:"errors"`
	Warnings []SnapshotFinding `json:"warnings"`
}

func providerDigest(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func strataConfiguredContext(model models.ModelSpec) (int, bool) {
	if model.Engine != "strata" {
		return 0, false
	}
	cf, ok := model.EngineConfig["config_file"].(string)
	if !ok || cf == "" {
		return 0, false
	}
	raw, err := os.ReadFile(models.ExpandUser(cf))
	if err != nil {
		return 0, false
	}
	var doc struct {
		Args []string `json:"args"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return 0, false
	}
	for i := 0; i+1 < len(doc.Args); i++ {
		if doc.Args[i] == "--max-context" {
			if v, err := strconv.Atoi(doc.Args[i+1]); err == nil && v > 0 {
				return v, true
			}
		}
	}
	return 0, false
}

func CheckPiModelsConsistency(
	home string,
	catalog *models.ModelCatalog,
	expectedBaseURL string,
	requireRegistered, includeDiscovered, checkEngineConfigs bool,
	piModelsPath string,
) ClientSyncReport {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if expectedBaseURL == "" {
		expectedBaseURL = parameters.OpenAIBaseURL
	}
	path := piModelsPath
	if path == "" {
		path = filepath.Join(home, ".pi", "agent", "models.json")
	} else {
		path = models.ExpandUser(path)
	}
	drifts := []ConfigDrift{}

	raw, err := os.ReadFile(path)
	if err != nil {
		if requireRegistered {
			drifts = append(drifts, ConfigDrift{
				Client: "pi", Field: "provider", Expected: "present", Actual: "missing_file", Severity: "error",
				Message: fmt.Sprintf("Pi models config not found at %s.", path),
			})
		}
		return ClientSyncReport{Client: "pi", Path: path, Registered: false, Consistent: len(drifts) == 0, Drifts: drifts}
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		drifts = append(drifts, ConfigDrift{
			Client: "pi", Field: "provider", Expected: "valid_json", Actual: "invalid_json", Severity: "error",
			Message: fmt.Sprintf("Pi models config at %s is unreadable or invalid JSON.", path),
		})
		return ClientSyncReport{Client: "pi", Path: path, Registered: false, Consistent: false, Drifts: drifts}
	}
	providers, _ := doc["providers"].(map[string]any)
	tarmacProv, ok := providers["tarmac"].(map[string]any)
	if !ok {
		if requireRegistered {
			drifts = append(drifts, ConfigDrift{
				Client: "pi", Field: "provider", Expected: "present", Actual: "absent", Severity: "error",
				Message: fmt.Sprintf("providers.tarmac is absent in %s.", path),
			})
		}
		return ClientSyncReport{Client: "pi", Path: path, Registered: false, Consistent: len(drifts) == 0, Drifts: drifts}
	}
	if actualURL, _ := tarmacProv["baseUrl"].(string); actualURL != expectedBaseURL {
		drifts = append(drifts, ConfigDrift{
			Client: "pi", Field: "baseUrl", Expected: expectedBaseURL, Actual: actualURL, Severity: "error",
			Message: fmt.Sprintf("Pi providers.tarmac.baseUrl drift: expected %q, got %q.", expectedBaseURL, actualURL),
		})
	}
	rawModels, ok := tarmacProv["models"].([]any)
	if !ok {
		drifts = append(drifts, ConfigDrift{
			Client: "pi", Field: "models", Expected: "list", Actual: "invalid", Severity: "error",
			Message: "Pi providers.tarmac.models is not a list.",
		})
		return ClientSyncReport{Client: "pi", Path: path, Registered: true, Consistent: false, Drifts: drifts}
	}
	actualByID := map[string]map[string]any{}
	for _, item := range rawModels {
		if row, ok := item.(map[string]any); ok {
			if id, ok := row["id"].(string); ok {
				actualByID[id] = row
			}
		}
	}
	checked := 0
	for _, m := range parameters.ChatModels(catalog) {
		if m.Source != nil && *m.Source != "" && !includeDiscovered && actualByID[m.ID] == nil {
			continue
		}
		checked++
		expected := parameters.ClientModelCapabilities(m)
		actual := actualByID[m.ID]
		if actual == nil {
			drifts = append(drifts, ConfigDrift{
				Client: "pi", ModelID: m.ID, Field: "model", Expected: "present", Actual: "missing", Severity: "error",
				Message: fmt.Sprintf("%s: missing from Pi providers.tarmac.models.", m.ID),
			})
			continue
		}
		actCtx, okCtx := parameters.PositiveInt(actual["contextWindow"])
		if !okCtx || actCtx != expected.ContextWindow {
			kind := "mismatch"
			if okCtx && actCtx < expected.ContextWindow {
				kind = "shrunk"
			}
			drifts = append(drifts, ConfigDrift{
				Client: "pi", ModelID: m.ID, Field: "contextWindow", Expected: expected.ContextWindow, Actual: actual["contextWindow"], Severity: "error",
				Message: fmt.Sprintf("%s: contextWindow %s (expected %d, actual %v).", m.ID, kind, expected.ContextWindow, actual["contextWindow"]),
			})
		}
		actMax, okMax := parameters.PositiveInt(actual["maxTokens"])
		if !okMax || actMax != expected.MaxTokens {
			drifts = append(drifts, ConfigDrift{
				Client: "pi", ModelID: m.ID, Field: "maxTokens", Expected: expected.MaxTokens, Actual: actual["maxTokens"], Severity: "error",
				Message: fmt.Sprintf("%s: maxTokens drift (expected %d, actual %v).", m.ID, expected.MaxTokens, actual["maxTokens"]),
			})
		}
		actReas, hasReas := actual["reasoning"].(bool)
		if !hasReas || actReas != expected.Reasoning {
			drifts = append(drifts, ConfigDrift{
				Client: "pi", ModelID: m.ID, Field: "reasoning", Expected: expected.Reasoning, Actual: actual["reasoning"], Severity: "error",
				Message: fmt.Sprintf("%s: reasoning drift (expected %v, actual %v).", m.ID, expected.Reasoning, actual["reasoning"]),
			})
		}
		var actInput []string
		if rawIn, ok := actual["input"].([]any); ok {
			for _, x := range rawIn {
				if s, ok := x.(string); ok {
					actInput = append(actInput, s)
				}
			}
		}
		if !slices.Equal(actInput, expected.Input) {
			drifts = append(drifts, ConfigDrift{
				Client: "pi", ModelID: m.ID, Field: "input", Expected: expected.Input, Actual: actual["input"], Severity: "error",
				Message: fmt.Sprintf("%s: input modalities drift (expected %v, actual %v).", m.ID, expected.Input, actual["input"]),
			})
		}
		if checkEngineConfigs {
			if engCtx, ok := strataConfiguredContext(m); ok && engCtx != parameters.ContextWindow(m) {
				drifts = append(drifts, ConfigDrift{
					Client: "pi", ModelID: m.ID, Field: "engine_context", Expected: engCtx, Actual: parameters.ContextWindow(m), Severity: "warning",
					Message: fmt.Sprintf("%s: catalog context_size (%d) differs from Strata config_file --max-context (%d).", m.ID, parameters.ContextWindow(m), engCtx),
				})
			}
		}
	}
	consistent := true
	for _, d := range drifts {
		if d.Severity == "error" {
			consistent = false
			break
		}
	}
	return ClientSyncReport{
		Client:        "pi",
		Path:          path,
		Registered:    true,
		Consistent:    consistent,
		CheckedModels: checked,
		Drifts:        drifts,
	}
}

func InspectAppSignature(appPath string) AppSignatureInfo {
	if appPath == "" {
		appPath = DefaultAppPath
	}
	p := models.ExpandUser(appPath)
	if _, err := os.Stat(p); err != nil {
		return AppSignatureInfo{Path: p, Exists: false}
	}
	cmd := exec.Command("/usr/bin/codesign", "-dvvv", p)
	out, _ := cmd.CombinedOutput()
	info := AppSignatureInfo{Path: p, Exists: true}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Identifier="):
			v := strings.TrimSpace(strings.TrimPrefix(line, "Identifier="))
			if v != "" {
				info.Identifier = &v
			}
		case strings.HasPrefix(line, "CDHash="):
			v := strings.TrimSpace(strings.TrimPrefix(line, "CDHash="))
			if v != "" {
				info.CDHash = &v
				info.Signed = true
			}
		case strings.HasPrefix(line, "Signature="):
			v := strings.TrimSpace(strings.TrimPrefix(line, "Signature="))
			if v != "" {
				info.Signature = &v
				info.Signed = true
				if v == "adhoc" {
					info.Adhoc = true
				}
			}
		case strings.HasPrefix(line, "TeamIdentifier="):
			v := strings.TrimSpace(strings.TrimPrefix(line, "TeamIdentifier="))
			if v != "" && v != "not set" {
				info.TeamIdentifier = &v
			}
		case strings.HasPrefix(line, "CodeDirectory ") && strings.Contains(line, "(adhoc)"):
			info.Signed = true
			info.Adhoc = true
		}
	}
	return info
}

func CaptureReleaseSnapshot(catalogPath, piModelsPath, appPath, home string) (*ReleaseSnapshot, error) {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if catalogPath == "" {
		catalogPath = filepath.Join(config.ConfigDirectory(), "models.yaml")
	} else {
		catalogPath = models.ExpandUser(catalogPath)
	}
	if piModelsPath == "" {
		piModelsPath = filepath.Join(home, ".pi", "agent", "models.json")
	} else {
		piModelsPath = models.ExpandUser(piModelsPath)
	}
	if appPath == "" {
		appPath = DefaultAppPath
	}

	catData := map[string]any{"path": catalogPath, "exists": false, "model_ids": []string{}, "models": map[string]any{}}
	if st, err := os.Stat(catalogPath); err == nil && !st.IsDir() {
		cat, err := config.LoadModelCatalog(catalogPath)
		if err != nil {
			return nil, err
		}
		catData["exists"] = true
		ids := make([]string, 0, len(cat.Models))
		modMap := map[string]any{}
		for _, m := range cat.Models {
			ids = append(ids, m.ID)
			entry := map[string]any{
				"modality":        string(m.Modality),
				"engine":          m.Engine,
				"context_size":    m.EngineConfig["context_size"],
				"working_context": m.EngineConfig["working_context"],
			}
			if m.Modality == models.ModalityLLM || m.Modality == models.ModalityVLM {
				caps := parameters.ClientModelCapabilities(m)
				entry["expected_context_window"] = caps.ContextWindow
				entry["expected_max_tokens"] = caps.MaxTokens
				entry["expected_reasoning"] = caps.Reasoning
				entry["expected_input"] = caps.Input
			}
			modMap[m.ID] = entry
		}
		catData["model_ids"] = ids
		catData["models"] = modMap
	}

	piData := map[string]any{
		"path":                piModelsPath,
		"exists":              false,
		"tarmac_present":      false,
		"tarmac_base_url":     nil,
		"tarmac_models_valid": true,
		"tarmac_models":       map[string]any{},
		"other_providers":     map[string]any{},
	}
	if raw, err := os.ReadFile(piModelsPath); err == nil {
		piData["exists"] = true
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil {
			if provs, ok := doc["providers"].(map[string]any); ok {
				tm := map[string]any{}
				other := map[string]any{}
				for name, pv := range provs {
					prov, ok := pv.(map[string]any)
					if !ok {
						continue
					}
					if name == "tarmac" {
						piData["tarmac_present"] = true
						piData["tarmac_base_url"] = prov["baseUrl"]
						list, ok := prov["models"].([]any)
						if !ok {
							piData["tarmac_models_valid"] = false
							continue
						}
						for _, item := range list {
							if row, ok := item.(map[string]any); ok {
								if id, ok := row["id"].(string); ok {
									tm[id] = map[string]any{
										"name":          row["name"],
										"input":         row["input"],
										"contextWindow": row["contextWindow"],
										"maxTokens":     row["maxTokens"],
										"reasoning":     row["reasoning"],
									}
								}
							}
						}
					} else {
						var mids []string
						if list, ok := prov["models"].([]any); ok {
							for _, item := range list {
								if row, ok := item.(map[string]any); ok {
									if id, ok := row["id"].(string); ok {
										mids = append(mids, id)
									}
								}
							}
						}
						other[name] = map[string]any{
							"sha256":      providerDigest(prov),
							"model_count": len(mids),
							"model_ids":   mids,
							"base_url":    prov["baseUrl"],
						}
					}
				}
				piData["tarmac_models"] = tm
				piData["other_providers"] = other
			}
		}
	}

	return &ReleaseSnapshot{
		CapturedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		Catalog:      catData,
		PiModels:     piData,
		AppSignature: InspectAppSignature(appPath),
	}, nil
}

func CompareReleaseSnapshots(before, after *ReleaseSnapshot, strictSignature bool) SnapshotComparison {
	errs := []SnapshotFinding{}
	warns := []SnapshotFinding{}

	if bEx, _ := before.Catalog["exists"].(bool); bEx {
		if aEx, _ := after.Catalog["exists"].(bool); !aEx {
			errs = append(errs, SnapshotFinding{Area: "catalog", Code: "catalog_missing", Severity: "error", Message: "Model catalog missing after update."})
		} else {
			bMods, _ := before.Catalog["models"].(map[string]any)
			aMods, _ := after.Catalog["models"].(map[string]any)
			for mid, bv := range bMods {
				bi, _ := bv.(map[string]any)
				ai, ok := aMods[mid].(map[string]any)
				if !ok {
					errs = append(errs, SnapshotFinding{Area: "catalog", Code: "catalog_model_lost", Severity: "error", ModelID: mid, Before: "present", After: "missing", Message: fmt.Sprintf("Catalog model lost after update: %s.", mid)})
					continue
				}
				for _, f := range []string{"expected_context_window", "expected_max_tokens"} {
					bVal, bOk := parameters.PositiveInt(bi[f])
					aVal, aOk := parameters.PositiveInt(ai[f])
					if bOk && (!aOk || aVal < bVal) {
						errs = append(errs, SnapshotFinding{Area: "catalog", Code: "catalog_" + f + "_regressed", Severity: "error", ModelID: mid, Before: bVal, After: ai[f], Message: fmt.Sprintf("Catalog %s: %s regressed (%d -> %v).", mid, f, bVal, ai[f])})
					}
				}
				if bR, _ := bi["expected_reasoning"].(bool); bR {
					if aR, _ := ai["expected_reasoning"].(bool); !aR {
						errs = append(errs, SnapshotFinding{Area: "catalog", Code: "catalog_reasoning_regressed", Severity: "error", ModelID: mid, Before: true, After: ai["expected_reasoning"], Message: fmt.Sprintf("Catalog %s: reasoning regressed.", mid)})
					}
				}
			}
		}
	}

	if bEx, _ := before.PiModels["exists"].(bool); bEx {
		if aEx, _ := after.PiModels["exists"].(bool); !aEx {
			errs = append(errs, SnapshotFinding{Area: "pi_models", Code: "pi_models_missing", Severity: "error", Message: "Pi models.json missing after update."})
		} else {
			bPresent, _ := before.PiModels["tarmac_present"].(bool)
			aPresent, _ := after.PiModels["tarmac_present"].(bool)
			if bPresent && !aPresent {
				errs = append(errs, SnapshotFinding{
					Area: "pi_models", Code: "tarmac_provider_lost", Severity: "error", Provider: "tarmac",
					Message: "Pi providers.tarmac was removed after update.",
				})
			} else if bPresent && aPresent {
				bURL := before.PiModels["tarmac_base_url"]
				aURL := after.PiModels["tarmac_base_url"]
				if bURL != nil && aURL != bURL {
					errs = append(errs, SnapshotFinding{
						Area: "pi_models", Code: "tarmac_base_url_changed", Severity: "error", Provider: "tarmac",
						Before: bURL, After: aURL,
						Message: fmt.Sprintf("Pi providers.tarmac.baseUrl changed or missing (%v -> %v).", bURL, aURL),
					})
				}
				if valid, ok := after.PiModels["tarmac_models_valid"].(bool); ok && !valid {
					errs = append(errs, SnapshotFinding{
						Area: "pi_models", Code: "tarmac_models_invalid", Severity: "error", Provider: "tarmac",
						Before: "list", After: "invalid",
						Message: "Pi providers.tarmac.models is invalid (expected a list).",
					})
				}
			}
			bOther, _ := before.PiModels["other_providers"].(map[string]any)
			aOther, _ := after.PiModels["other_providers"].(map[string]any)
			for pname, bpv := range bOther {
				bp, _ := bpv.(map[string]any)
				ap, ok := aOther[pname].(map[string]any)
				if !ok {
					errs = append(errs, SnapshotFinding{Area: "pi_models", Code: "non_tarmac_provider_lost", Severity: "error", Provider: pname, Message: fmt.Sprintf("Non-Tarmac Pi provider %q was deleted.", pname)})
				} else if ap["sha256"] != bp["sha256"] {
					errs = append(errs, SnapshotFinding{Area: "pi_models", Code: "non_tarmac_provider_modified", Severity: "error", Provider: pname, Before: bp["sha256"], After: ap["sha256"], Message: fmt.Sprintf("Non-Tarmac Pi provider %q was modified.", pname)})
				}
			}
			bTM, _ := before.PiModels["tarmac_models"].(map[string]any)
			aTM, _ := after.PiModels["tarmac_models"].(map[string]any)
			for mid, bmv := range bTM {
				bm, _ := bmv.(map[string]any)
				am, ok := aTM[mid].(map[string]any)
				if !ok {
					errs = append(errs, SnapshotFinding{Area: "pi_models", Code: "pi_model_lost", Severity: "error", ModelID: mid, Message: fmt.Sprintf("Pi Tarmac model lost: %s.", mid)})
					continue
				}
				for _, f := range []string{"contextWindow", "maxTokens"} {
					bVal, bOk := parameters.PositiveInt(bm[f])
					aVal, aOk := parameters.PositiveInt(am[f])
					if bOk && (!aOk || aVal < bVal) {
						errs = append(errs, SnapshotFinding{Area: "pi_models", Code: "pi_" + f + "_regressed", Severity: "error", ModelID: mid, Before: bVal, After: am[f], Message: fmt.Sprintf("Pi %s: %s regressed (%d -> %v).", mid, f, bVal, am[f])})
					}
				}
				if bReas, _ := bm["reasoning"].(bool); bReas {
					if aReas, _ := am["reasoning"].(bool); !aReas {
						errs = append(errs, SnapshotFinding{
							Area: "pi_models", Code: "pi_reasoning_regressed", Severity: "error", ModelID: mid,
							Before: true, After: am["reasoning"],
							Message: fmt.Sprintf("Pi %s: reasoning flag regressed (true -> %v).", mid, am["reasoning"]),
						})
					}
				}
				if hasStringInSlice(bm["input"], "image") && !hasStringInSlice(am["input"], "image") {
					errs = append(errs, SnapshotFinding{
						Area: "pi_models", Code: "pi_vision_lost", Severity: "error", ModelID: mid,
						Before: bm["input"], After: am["input"],
						Message: fmt.Sprintf("Pi %s: multimodal 'image' input capability was lost.", mid),
					})
				}
			}
		}
	}

	bs, as := before.AppSignature, after.AppSignature
	if bs.Exists && !as.Exists {
		errs = append(errs, SnapshotFinding{Area: "app_signature", Code: "app_bundle_missing", Severity: "error", Message: fmt.Sprintf("Application bundle missing: %s.", as.Path)})
	} else if bs.Exists && as.Exists {
		if bs.Signed && !as.Signed {
			errs = append(errs, SnapshotFinding{Area: "app_signature", Code: "app_unsigned", Severity: "error", Message: fmt.Sprintf("%s is no longer signed.", as.Path)})
		}
		if as.Adhoc && bs.CDHash != nil && as.CDHash != nil && *bs.CDHash != *as.CDHash {
			warns = append(warns, SnapshotFinding{
				Area: "app_signature", Code: "adhoc_cdhash_changed_tcc_warning", Severity: "warning",
				Before: *bs.CDHash, After: *as.CDHash,
				Message: fmt.Sprintf("[WARNING] %s is ad-hoc signed and CDHash changed (%s -> %s): macOS Removable Volumes (可移动宗卷) TCC permission will be invalidated and must be re-granted for /Volumes access.", as.Path, *bs.CDHash, *as.CDHash),
			})
		} else if bs.TeamIdentifier != nil && (as.TeamIdentifier == nil || *as.TeamIdentifier != *bs.TeamIdentifier) {
			afterTeam := "not set"
			if as.TeamIdentifier != nil {
				afterTeam = *as.TeamIdentifier
			}
			warns = append(warns, SnapshotFinding{
				Area: "app_signature", Code: "team_identifier_changed", Severity: "warning",
				Before: *bs.TeamIdentifier, After: as.TeamIdentifier,
				Message: fmt.Sprintf("[WARNING] %s TeamIdentifier changed (%s -> %s).", as.Path, *bs.TeamIdentifier, afterTeam),
			})
		}
	}

	passed := len(errs) == 0
	if passed && strictSignature {
		for _, w := range warns {
			if w.Area == "app_signature" {
				passed = false
				break
			}
		}
	}
	return SnapshotComparison{Passed: passed, Errors: errs, Warnings: warns}
}

func hasStringInSlice(raw any, needle string) bool {
	switch list := raw.(type) {
	case []string:
		return slices.Contains(list, needle)
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok && s == needle {
				return true
			}
		}
	}
	return false
}
