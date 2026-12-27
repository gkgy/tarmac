package naming

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/parameters"
	"gopkg.in/yaml.v3"
)

type ConfigureRequest struct {
	BadgeStyle  *string `json:"badge_style,omitempty"`
	Verbosity   *string `json:"verbosity,omitempty"`
	ModelID     *string `json:"model_id,omitempty"`
	CustomAlias *string `json:"custom_alias,omitempty"`
	Sync        bool    `json:"sync"`
	DryRun      bool    `json:"dry_run"`
	Rollback    bool    `json:"rollback"`
}

type clientChange struct {
	path string
	old  []byte
	new  []byte
}

type rollbackClientRecord struct {
	Original string `json:"original"`
	SHA256   string `json:"sha256"`
}

type rollbackSettings struct {
	BrandingStyle string            `json:"branding_style"`
	BadgeStyle    *string           `json:"badge_style"`
	Verbosity     string            `json:"verbosity"`
	CustomAliases map[string]string `json:"custom_aliases"`
}

type rollbackJournal struct {
	Before  rollbackSettings                `json:"before"`
	After   rollbackSettings                `json:"after"`
	Clients map[string]rollbackClientRecord `json:"clients"`
}

func AtomicWrite(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func clientFiles(home string) map[string]string {
	return map[string]string{
		"pi":       filepath.Join(home, ".pi", "agent", "models.json"),
		"harness":  filepath.Join(home, ".dsh", "profiles", "desktop", "cordis.patch.yml"),
		"opencode": filepath.Join(home, ".config", "opencode", "opencode.json"),
	}
}

func harnessLabels(raw []byte, display map[string]string, prevNames map[string]string) ([]byte, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 {
		return nil, false
	}
	root := doc.Content[0]
	if root.Kind != yaml.SequenceNode {
		return nil, false
	}
	findMapVal := func(m *yaml.Node, key string) *yaml.Node {
		if m == nil || m.Kind != yaml.MappingNode {
			return nil
		}
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				return m.Content[i+1]
			}
		}
		return nil
	}
	for _, plugin := range root.Content {
		idNode := findMapVal(plugin, "id")
		if idNode == nil || idNode.Value != "llm-pi-ai" {
			continue
		}
		cfgNode := findMapVal(plugin, "config")
		providers := findMapVal(cfgNode, "providers")
		provider := findMapVal(providers, "tarmac")
		baseURL := findMapVal(provider, "baseURL")
		if baseURL == nil || baseURL.Value != parameters.OpenAIBaseURL {
			continue
		}
		changed := false
		if dn := findMapVal(provider, "displayName"); dn != nil && dn.Kind == yaml.ScalarNode && dn.Value != "✈ Tarmac 本地算力底座" {
			dn.Value = "✈ Tarmac 本地算力底座"
			changed = true
		}
		modelsNode := findMapVal(provider, "models")
		if modelsNode != nil && modelsNode.Kind == yaml.SequenceNode {
			for _, row := range modelsNode.Content {
				keyNode := findMapVal(row, "id")
				nameNode := findMapVal(row, "name")
				if keyNode == nil || nameNode == nil {
					continue
				}
				if newName, ok := display[keyNode.Value]; ok {
					prevNames[nameNode.Value] = keyNode.Value
					if nameNode.Value != newName {
						nameNode.Value = newName
						changed = true
					}
				}
			}
		}
		if !changed {
			return raw, true
		}
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&doc); err != nil {
			return nil, false
		}
		return buf.Bytes(), true
	}
	return nil, false
}

func clientLabels(home string, display map[string]string, prevNames map[string]string) map[string]clientChange {
	changes := map[string]clientChange{}
	for _, name := range []string{"pi", "harness", "opencode"} {
		path := clientFiles(home)[name]
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if name == "harness" {
			if next, ok := harnessLabels(raw, display, prevNames); ok {
				changes[name] = clientChange{path: path, old: raw, new: next}
			}
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		section := "provider"
		if name == "pi" {
			section = "providers"
		}
		secMap, _ := doc[section].(map[string]any)
		prov, _ := secMap["tarmac"].(map[string]any)
		if prov == nil {
			continue
		}
		baseURL, _ := prov["baseUrl"].(string)
		if baseURL == "" {
			if opts, ok := prov["options"].(map[string]any); ok {
				baseURL, _ = opts["baseURL"].(string)
			}
		}
		if baseURL != parameters.OpenAIBaseURL {
			continue
		}
		var beforeNorm any
		_ = json.Unmarshal(raw, &beforeNorm)
		if name == "pi" {
			if rows, ok := prov["models"].([]any); ok {
				for _, item := range rows {
					if row, ok := item.(map[string]any); ok {
						id, _ := row["id"].(string)
						if newName, ok := display[id]; ok {
							oldName, _ := row["name"].(string)
							prevNames[oldName] = id
							row["name"] = newName
						}
					}
				}
			}
		} else {
			prov["name"] = "✈ Tarmac 本地算力底座"
			if rows, ok := prov["models"].(map[string]any); ok {
				for k, item := range rows {
					if row, ok := item.(map[string]any); ok {
						if newName, ok := display[k]; ok {
							oldName, _ := row["name"].(string)
							prevNames[oldName] = k
							row["name"] = newName
						}
					}
				}
			}
		}
		next := raw
		b1, _ := json.Marshal(beforeNorm)
		b2, _ := json.Marshal(doc)
		if !bytes.Equal(b1, b2) {
			pretty, err := json.MarshalIndent(doc, "", "  ")
			if err == nil {
				next = append(pretty, '\n')
			}
		}
		changes[name] = clientChange{path: path, old: raw, new: next}
	}
	return changes
}

func currentSettings(cfg *config.TarmacConfig) rollbackSettings {
	aliasesCopy := map[string]string{}
	maps.Copy(aliasesCopy, cfg.CustomAliases)
	var badge *string
	if cfg.BadgeStyle != nil {
		v := *cfg.BadgeStyle
		badge = &v
	}
	return rollbackSettings{
		BrandingStyle: cfg.BrandingStyle,
		BadgeStyle:    badge,
		Verbosity:     cfg.Verbosity,
		CustomAliases: aliasesCopy,
	}
}

func settingsEqual(a, b rollbackSettings) bool {
	if a.BrandingStyle != b.BrandingStyle || a.Verbosity != b.Verbosity {
		return false
	}
	if (a.BadgeStyle == nil) != (b.BadgeStyle == nil) {
		return false
	}
	if a.BadgeStyle != nil && *a.BadgeStyle != *b.BadgeStyle {
		return false
	}
	return maps.Equal(a.CustomAliases, b.CustomAliases)
}

func isPrintable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func setYAMLMapField(mapping *yaml.Node, key string, val any) error {
	var valNode yaml.Node
	if err := valNode.Encode(val); err != nil {
		return err
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			valNode.HeadComment = mapping.Content[i+1].HeadComment
			valNode.LineComment = mapping.Content[i+1].LineComment
			valNode.FootComment = mapping.Content[i+1].FootComment
			*mapping.Content[i+1] = valNode
			return nil
		}
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	valCopy := valNode
	mapping.Content = append(mapping.Content, keyNode, &valCopy)
	return nil
}

func updateTarmacYAMLLossless(original []byte, cfg *config.TarmacConfig, proposed rollbackSettings, history map[string]string) ([]byte, error) {
	var doc yaml.Node
	if len(bytes.TrimSpace(original)) > 0 {
		if err := yaml.Unmarshal(original, &doc); err != nil {
			return nil, err
		}
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		b, err := yaml.Marshal(cfg)
		if err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return nil, err
		}
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		doc = yaml.Node{
			Kind:    yaml.DocumentNode,
			Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}},
		}
	}
	root := doc.Content[0]
	if err := setYAMLMapField(root, "branding_style", proposed.BrandingStyle); err != nil {
		return nil, err
	}
	if proposed.BadgeStyle != nil {
		if err := setYAMLMapField(root, "badge_style", *proposed.BadgeStyle); err != nil {
			return nil, err
		}
	} else {
		if err := setYAMLMapField(root, "badge_style", nil); err != nil {
			return nil, err
		}
	}
	if err := setYAMLMapField(root, "verbosity", proposed.Verbosity); err != nil {
		return nil, err
	}
	if err := setYAMLMapField(root, "custom_aliases", proposed.CustomAliases); err != nil {
		return nil, err
	}
	if err := setYAMLMapField(root, "naming_history", history); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

func Configure(catalog *models.ModelCatalog, cfg *config.TarmacConfig, directory, home string, body ConfigureRequest) (map[string]any, error) {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	path := filepath.Join(directory, "tarmac.yaml")
	original, err := os.ReadFile(path)
	fileExisted := err == nil
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if len(bytes.TrimSpace(original)) > 0 {
		var checkDoc yaml.Node
		if err := yaml.Unmarshal(original, &checkDoc); err != nil {
			return nil, err
		}
	}

	previous := currentSettings(cfg)
	proposed := currentSettings(cfg)
	journalPath := filepath.Join(directory, "naming-rollback.json")
	var undo *rollbackJournal

	if body.Rollback {
		jBytes, err := os.ReadFile(journalPath)
		if err != nil {
			return nil, errors.New("No naming change to roll back")
		}
		var j rollbackJournal
		if err := json.Unmarshal(jBytes, &j); err != nil {
			return nil, err
		}
		if !settingsEqual(j.After, previous) {
			return nil, errors.New("Naming settings changed since the last sync")
		}
		proposed = j.Before
		undo = &j
	} else {
		if body.BadgeStyle != nil {
			if !ValidBadge(*body.BadgeStyle) {
				return nil, fmt.Errorf("invalid badge_style: %s", *body.BadgeStyle)
			}
			v := *body.BadgeStyle
			proposed.BadgeStyle = &v
			switch v {
			case "prefix_full", "plane_icon":
				proposed.BrandingStyle = "prefix"
			default:
				proposed.BrandingStyle = v
			}
		}
		if body.Verbosity != nil {
			if !ValidVerbosity(*body.Verbosity) {
				return nil, fmt.Errorf("invalid verbosity: %s", *body.Verbosity)
			}
			proposed.Verbosity = *body.Verbosity
		}
		if body.ModelID != nil && *body.ModelID != "" {
			found := false
			for _, m := range catalog.Models {
				if m.ID == *body.ModelID {
					found = true
					break
				}
			}
			if !found {
				return nil, errors.New("Unknown model")
			}
			overrides := map[string]string{}
			maps.Copy(overrides, proposed.CustomAliases)
			if body.CustomAlias != nil && strings.TrimSpace(*body.CustomAlias) != "" {
				overrides[*body.ModelID] = strings.TrimSpace(*body.CustomAlias)
			} else {
				delete(overrides, *body.ModelID)
			}
			proposed.CustomAliases = overrides
		}
	}

	updatedCfg := *cfg
	updatedCfg.BrandingStyle = proposed.BrandingStyle
	updatedCfg.BadgeStyle = proposed.BadgeStyle
	updatedCfg.Verbosity = proposed.Verbosity
	updatedCfg.CustomAliases = proposed.CustomAliases

	display := Published(catalog, &updatedCfg)
	oldAliases := Aliases(catalog, cfg)
	history := map[string]string{}
	maps.Copy(history, cfg.NamingHistory)

	if body.ModelID != nil && body.CustomAlias != nil && *body.CustomAlias != "" {
		alias := strings.TrimSpace(*body.CustomAlias)
		if alias == "" || !isPrintable(alias) {
			return nil, errors.New("Custom alias is empty, reserved, or already used")
		}
		if existing, ok := oldAliases[alias]; ok && existing.ID != *body.ModelID {
			return nil, errors.New("Custom alias is empty, reserved, or already used")
		}
	}
	for k, v := range display {
		if existing, ok := oldAliases[v]; ok && existing.ID != k {
			return nil, fmt.Errorf("Display name already routes to another model: %s", v)
		}
	}
	if !settingsEqual(proposed, previous) {
		for alias, m := range oldAliases {
			if alias != m.ID {
				history[alias] = m.ID
			}
		}
	}

	clientNames := map[string]string{}
	changes := map[string]clientChange{}
	if body.Sync || undo != nil || body.DryRun {
		changes = clientLabels(home, display, clientNames)
	}
	if body.Sync && undo == nil {
		for oldName, key := range clientNames {
			if oldName != "" {
				if existing, ok := oldAliases[oldName]; !ok || existing.ID == key {
					history[oldName] = key
				}
			}
		}
	}
	if undo != nil {
		for name, rec := range undo.Clients {
			ch, ok := changes[name]
			if !ok || sha256Hex(ch.old) != rec.SHA256 {
				return nil, fmt.Errorf("%s configuration changed since synchronization", name)
			}
		}
		nextChanges := map[string]clientChange{}
		for name, ch := range changes {
			if rec, ok := undo.Clients[name]; ok {
				ch.new = []byte(rec.Original)
				nextChanges[name] = ch
			}
		}
		changes = nextChanges
	}

	clientList := make([]string, 0, len(changes))
	for k := range changes {
		clientList = append(clientList, k)
	}
	sort.Strings(clientList)

	effectiveBadge := proposed.BrandingStyle
	if proposed.BadgeStyle != nil && *proposed.BadgeStyle != "" {
		effectiveBadge = *proposed.BadgeStyle
	} else if effectiveBadge == "prefix" {
		effectiveBadge = "prefix_full"
	}

	answer := map[string]any{
		"badge_style":    effectiveBadge,
		"verbosity":      proposed.Verbosity,
		"custom_aliases": proposed.CustomAliases,
		"models":         display,
		"clients":        clientList,
		"dry_run":        body.DryRun,
	}
	if body.DryRun {
		return answer, nil
	}

	type pendingWrite struct {
		dest    string
		before  []byte
		existed bool
		after   []byte
	}
	var pending []pendingWrite
	for _, name := range clientList {
		ch := changes[name]
		if !bytes.Equal(ch.old, ch.new) {
			pending = append(pending, pendingWrite{dest: ch.path, before: ch.old, existed: true, after: ch.new})
		}
	}
	yamlBytes, err := updateTarmacYAMLLossless(original, cfg, proposed, history)
	if err != nil {
		return nil, err
	}
	pending = append(pending, pendingWrite{dest: path, before: original, existed: fileExisted, after: yamlBytes})

	if undo == nil {
		hasClientChange := false
		recClients := map[string]rollbackClientRecord{}
		for name, ch := range changes {
			if !bytes.Equal(ch.old, ch.new) {
				hasClientChange = true
				recClients[name] = rollbackClientRecord{
					Original: string(ch.old),
					SHA256:   sha256Hex(ch.new),
				}
			}
		}
		if !settingsEqual(proposed, previous) || hasClientChange {
			rec := rollbackJournal{Before: previous, After: proposed, Clients: recClients}
			recBytes, _ := json.Marshal(rec)
			oldJ, jErr := os.ReadFile(journalPath)
			pending = append(pending, pendingWrite{dest: journalPath, before: oldJ, existed: jErr == nil, after: recBytes})
		}
	}

	var written []pendingWrite
	rollbackWritten := func() {
		for i := len(written) - 1; i >= 0; i-- {
			w := written[i]
			cur, err := os.ReadFile(w.dest)
			if err == nil && bytes.Equal(cur, w.after) {
				if !w.existed {
					_ = os.Remove(w.dest)
				} else {
					_ = AtomicWrite(w.dest, w.before, 0o644)
				}
			}
		}
	}

	for _, item := range pending {
		if fi, err := os.Lstat(item.dest); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			rollbackWritten()
			return nil, fmt.Errorf("Concurrent edit detected in %s", item.dest)
		}
		cur, readErr := os.ReadFile(item.dest)
		if (readErr == nil) != item.existed || (item.existed && !bytes.Equal(cur, item.before)) {
			rollbackWritten()
			return nil, fmt.Errorf("Concurrent edit detected in %s", item.dest)
		}
		if err := AtomicWrite(item.dest, item.after, 0o644); err != nil {
			rollbackWritten()
			return nil, err
		}
		written = append(written, item)
	}
	if undo != nil {
		_ = os.Remove(journalPath)
	}

	cfg.BrandingStyle = proposed.BrandingStyle
	cfg.BadgeStyle = proposed.BadgeStyle
	cfg.Verbosity = proposed.Verbosity
	cfg.CustomAliases = proposed.CustomAliases
	cfg.NamingHistory = history
	return answer, nil
}
