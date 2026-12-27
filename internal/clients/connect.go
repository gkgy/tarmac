package clients

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/naming"
	"github.com/gkgy/tarmac/internal/parameters"
	"github.com/gkgy/tarmac/internal/webui"
	"gopkg.in/yaml.v3"
)

const (
	MCPCommand = "~/.local/bin/tarmac-mcp"
	PiMCPAdd   = "pi mcp add tarmac -- ~/.local/bin/tarmac-mcp"
)

var (
	AgentTools = []string{
		"tarmac_status", "tarmac_scan_models", "tarmac_onboard_models", "tarmac_list_models",
		"tarmac_configure_naming", "tarmac_set_model_policy", "tarmac_manage_runway", "tarmac_connect_agent",
	}
	ClientDirs = map[string]string{
		"pi":       ".pi/agent",
		"codex":    ".codex",
		"claude":   ".claude",
		"cursor":   ".cursor",
		"opencode": ".config/opencode",
		"generic":  ".tarmac",
		"harness":  ".dsh/profiles/desktop",
	}
	ClientOrder = []string{"pi", "codex", "claude", "cursor", "opencode", "generic", "harness"}
)

// removeTomlTable removes a single [table] section (including its sub-keys) from TOML text
// using a line-by-line state machine that preserves all subsequent [table] / [[array]] headers.
func removeTomlTable(content, tableName string) string {
	lines := strings.Split(content, "\n")
	var kept []string
	inTarget := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Check if line starts a TOML table header ([...] or [[...]])
		if strings.HasPrefix(trimmed, "[") {
			header := stripTomlInlineComment(trimmed)
			if strings.HasPrefix(header, "[[") && strings.HasSuffix(header, "]]") {
				inTarget = false
				kept = append(kept, line)
				continue
			}
			if strings.HasPrefix(header, "[") && strings.HasSuffix(header, "]") {
				name := strings.TrimSpace(header[1 : len(header)-1])
				if name == tableName {
					inTarget = true
					continue
				}
				inTarget = false
				kept = append(kept, line)
				continue
			}
		}
		if inTarget {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func stripTomlInlineComment(s string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && c == '\\' {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '#' && !inSingle && !inDouble {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

// validateTomlSyntax performs structural validation of TOML before writing to disk.
func validateTomlSyntax(content string) error {
	lines := strings.Split(content, "\n")
	inMultiLineBasic := false
	inMultiLineLiteral := false
	bracketDepth := 0
	for idx, raw := range lines {
		lineNum := idx + 1
		if inMultiLineBasic {
			if strings.Contains(raw, `"""`) {
				inMultiLineBasic = false
			}
			continue
		}
		if inMultiLineLiteral {
			if strings.Contains(raw, `'''`) {
				inMultiLineLiteral = false
			}
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		noComment := stripTomlInlineComment(trimmed)
		if bracketDepth > 0 {
			bracketDepth += countUnquotedBracketDelta(noComment)
			if bracketDepth < 0 {
				return fmt.Errorf("invalid TOML at line %d: unmatched ']'", lineNum)
			}
			continue
		}
		if strings.HasPrefix(noComment, "[") {
			if strings.HasPrefix(noComment, "[[") {
				if !strings.HasSuffix(noComment, "]]") || len(strings.TrimSpace(noComment[2:len(noComment)-2])) == 0 {
					return fmt.Errorf("invalid TOML array table header at line %d", lineNum)
				}
				continue
			}
			if !strings.HasSuffix(noComment, "]") || len(strings.TrimSpace(noComment[1:len(noComment)-1])) == 0 {
				return fmt.Errorf("invalid TOML table header at line %d", lineNum)
			}
			continue
		}
		eq := strings.IndexByte(noComment, '=')
		if eq <= 0 {
			return fmt.Errorf("invalid TOML entry at line %d: missing '=' or malformed table header", lineNum)
		}
		val := strings.TrimSpace(noComment[eq+1:])
		if val == "" {
			return fmt.Errorf("invalid TOML entry at line %d: missing value", lineNum)
		}
		if strings.HasPrefix(val, `"""`) && strings.Count(val, `"""`) == 1 {
			inMultiLineBasic = true
			continue
		}
		if strings.HasPrefix(val, `'''`) && strings.Count(val, `'''`) == 1 {
			inMultiLineLiteral = true
			continue
		}
		bracketDepth += countUnquotedBracketDelta(val)
		if bracketDepth < 0 {
			return fmt.Errorf("invalid TOML at line %d: unmatched ']'", lineNum)
		}
	}
	if inMultiLineBasic || inMultiLineLiteral || bracketDepth != 0 {
		return errors.New("invalid TOML: unterminated multiline string or array")
	}
	return nil
}

func countUnquotedBracketDelta(s string) int {
	delta := 0
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && c == '\\' {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if !inSingle && !inDouble {
			if c == '[' || c == '{' {
				delta++
			} else if c == ']' || c == '}' {
				delta--
			}
		}
	}
	return delta
}

type PiConnection struct {
	PiMCPConnected    bool   `json:"pi_mcp_connected"`
	PiModelsConnected bool   `json:"pi_models_connected"`
	OpenAIBaseURL     string `json:"openai_base_url"`
	MCPCommand        string `json:"mcp_command"`
}

type PiApplyResult struct {
	BackupDir        string   `json:"backup_dir,omitempty"`
	RollbackCommands []string `json:"rollback_commands"`
}

func ExportSkill(directory string) (string, error) {
	dir := models.ExpandUser(directory)
	dest := filepath.Join(dir, "SKILL.md")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if existing, err := os.ReadFile(dest); err == nil {
		if !bytes.Equal(existing, webui.SkillMarkdown) && !strings.HasPrefix(string(existing), "---\nname: tarmac\n") {
			return "", fmt.Errorf("Another skill exists at %s", dest)
		}
	}
	if err := naming.AtomicWrite(dest, webui.SkillMarkdown, 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

func AcquireMCPSession() func() {
	home, _ := os.UserHomeDir()
	root := filepath.Join(home, "Library", "Application Support", "Tarmac", "mcp-sessions")
	_ = os.MkdirAll(root, 0o700)
	f, err := os.CreateTemp(root, "tmp*")
	if err != nil {
		return func() {}
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	name := f.Name()
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		_ = os.Remove(name)
	}
}

func MCPConnections() int {
	home, _ := os.UserHomeDir()
	matches, _ := filepath.Glob(filepath.Join(home, "Library", "Application Support", "Tarmac", "mcp-sessions", "tmp*"))
	count := 0
	for _, p := range matches {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			count++
		} else {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		}
		_ = f.Close()
	}
	return count
}

func DetectedClients(home string) []map[string]any {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	out := make([]map[string]any, 0, len(ClientOrder))
	for _, key := range ClientOrder {
		folder := ClientDirs[key]
		detected := false
		if st, err := os.Stat(filepath.Join(home, folder)); err == nil && st.IsDir() {
			detected = true
		} else if _, err := exec.LookPath(key); err == nil {
			detected = true
		}
		out = append(out, map[string]any{"id": key, "detected": detected})
	}
	return out
}

func InspectPi(home string) PiConnection {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	check := func(section, filename string) bool {
		raw, err := os.ReadFile(filepath.Join(home, ".pi", "agent", filename))
		if err != nil {
			return false
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil {
			return false
		}
		sec, _ := doc[section].(map[string]any)
		_, ok := sec["tarmac"]
		return ok
	}
	return PiConnection{
		PiMCPConnected:    check("mcpServers", "mcp.json"),
		PiModelsConnected: check("providers", "models.json"),
		OpenAIBaseURL:     parameters.OpenAIBaseURL,
		MCPCommand:        MCPCommand,
	}
}

func PiEntries(catalog *models.ModelCatalog, cfg *config.TarmacConfig) map[string]any {
	if cfg == nil {
		cfg, _ = config.LoadTarmacConfig("")
	}
	display := naming.Published(catalog, cfg)
	chat := parameters.ChatModels(catalog)
	rows := make([]map[string]any, 0, len(chat))
	for _, m := range chat {
		caps := parameters.ClientModelCapabilities(m)
		rows = append(rows, map[string]any{
			"id":            m.ID,
			"name":          display[m.ID],
			"input":         caps.Input,
			"contextWindow": caps.ContextWindow,
			"maxTokens":     caps.MaxTokens,
			"reasoning":     caps.Reasoning,
		})
	}
	return map[string]any{
		"providers": map[string]any{
			"api":     "openai-completions",
			"baseUrl": parameters.OpenAIBaseURL,
			"apiKey":  "tarmac-local",
			"headers": map[string]any{"X-Tarmac-Catalog": "2"},
			"models":  rows,
		},
		"mcpServers": map[string]any{"command": MCPCommand},
	}
}

func prettyJSON(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

func PreviewConnection(target string, catalog *models.ModelCatalog, home string) string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	cfg, _ := config.LoadTarmacConfig("")
	switch target {
	case "pi":
		st := InspectPi(home)
		entries := PiEntries(catalog, cfg)
		mcpState, modState := "absent", "absent"
		if st.PiMCPConnected {
			mcpState = "present"
		}
		if st.PiModelsConnected {
			modState = "present"
		}
		return strings.Join([]string{
			"Pi MCP registration: " + mcpState,
			"Pi model provider: " + modState,
			"~/.pi/agent/models.json", prettyJSON(map[string]any{"providers": map[string]any{"tarmac": entries["providers"]}}),
			"~/.pi/agent/mcp.json", prettyJSON(map[string]any{"mcpServers": map[string]any{"tarmac": entries["mcpServers"]}}),
			PiMCPAdd, "Verify registration: pi mcp list",
		}, "\n")
	case "codex":
		cmd := filepath.Join(home, ".local", "bin", "tarmac-mcp")
		cmdJSON, _ := json.Marshal(cmd)
		return strings.Join([]string{
			"~/.codex/config.toml",
			"[mcp_servers.tarmac]",
			"command = " + string(cmdJSON),
			"",
			"Use MCP in Codex. Its native model provider requires the Responses API.",
			fmt.Sprintf(`For Chat Completions clients, base_url = %q.`, parameters.OpenAIBaseURL),
		}, "\n")
	case "opencode":
		cmd := filepath.Join(home, ".local", "bin", "tarmac-mcp")
		display := naming.Published(catalog, cfg)
		mods := map[string]any{}
		for _, m := range parameters.ChatModels(catalog) {
			mods[m.ID] = map[string]any{"name": display[m.ID]}
		}
		return "opencode.json\n" + prettyJSON(map[string]any{
			"mcp": map[string]any{"tarmac": map[string]any{"type": "local", "command": []string{cmd}, "enabled": true}},
			"provider": map[string]any{"tarmac": map[string]any{
				"npm":     "@ai-sdk/openai-compatible",
				"name":    "Tarmac",
				"options": map[string]any{"baseURL": parameters.OpenAIBaseURL},
				"models":  mods,
			}},
		})
	default:
		return prettyJSON(map[string]any{
			"mcpServers": map[string]any{"tarmac": map[string]any{"command": MCPCommand}},
			"base_url":   parameters.OpenAIBaseURL,
			"api_key":    "tarmac-local",
		})
	}
}

func ApplyPiConnection(home string, catalog *models.ModelCatalog, syncModels bool) (*PiApplyResult, error) {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	backupRoot := filepath.Join(home, "Library", "Application Support", "Tarmac", "connect-backups")
	if err := os.MkdirAll(backupRoot, 0o700); err != nil {
		return nil, err
	}
	lockFile, err := os.OpenFile(filepath.Join(backupRoot, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	cfg, _ := config.LoadTarmacConfig("")
	entries := PiEntries(catalog, cfg)
	piPaths := map[string]string{
		"providers":  filepath.Join(home, ".pi", "agent", "models.json"),
		"mcpServers": filepath.Join(home, ".pi", "agent", "mcp.json"),
	}
	originals := map[string][]byte{}
	existed := map[string]bool{}
	changes := map[string][]byte{}
	targetedProviders := false

	for _, section := range []string{"providers", "mcpServers"} {
		if syncModels && section != "providers" {
			continue
		}
		path := piPaths[section]
		if fi, err := os.Lstat(path); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular()) {
			return nil, fmt.Errorf("Expected a regular Pi config file at %s.", path)
		}
		orig, rErr := os.ReadFile(path)
		originals[path] = orig
		existed[path] = rErr == nil
		doc := map[string]any{}
		if rErr == nil && len(orig) > 0 {
			if err := json.Unmarshal(orig, &doc); err != nil {
				return nil, fmt.Errorf("Invalid JSON in Pi config %s.", path)
			}
		}
		sec, _ := doc[section].(map[string]any)
		if sec == nil {
			sec = map[string]any{}
			doc[section] = sec
		}
		entry, _ := entries[section].(map[string]any)
		if syncModels {
			existing, ok := sec["tarmac"].(map[string]any)
			if !ok || existing["baseUrl"] != parameters.OpenAIBaseURL {
				continue
			}
			targetedProviders = true
			prevNames := map[string]string{}
			if em, ok := existing["models"].([]any); ok {
				for _, item := range em {
					if row, ok := item.(map[string]any); ok {
						id, _ := row["id"].(string)
						name, _ := row["name"].(string)
						if id != "" && name != "" {
							prevNames[id] = name
						}
					}
				}
			}
			discovered := map[string]bool{}
			for _, m := range catalog.Models {
				if m.Source != nil && *m.Source != "" {
					discovered[m.ID] = true
				}
			}
			rawNewModels, _ := entry["models"].([]map[string]any)
			filtered := make([]map[string]any, 0, len(rawNewModels))
			for _, row := range rawNewModels {
				id, _ := row["id"].(string)
				if prevName, ok := prevNames[id]; ok {
					row["name"] = prevName
					filtered = append(filtered, row)
				} else if !discovered[id] {
					filtered = append(filtered, row)
				}
			}
			merged := map[string]any{}
			for k, v := range existing {
				merged[k] = v
			}
			hdrs := map[string]any{}
			if eh, ok := existing["headers"].(map[string]any); ok {
				for k, v := range eh {
					hdrs[k] = v
				}
			}
			hdrs["X-Tarmac-Catalog"] = "2"
			merged["headers"] = hdrs
			merged["models"] = filtered
			entry = merged
		} else if section == "providers" {
			targetedProviders = true
		}
		beforeJSON, _ := json.Marshal(sec["tarmac"])
		afterJSON, _ := json.Marshal(entry)
		if !bytes.Equal(beforeJSON, afterJSON) {
			sec["tarmac"] = entry
			changes[path] = []byte(prettyJSON(doc) + "\n")
		}
	}

	if len(changes) == 0 {
		if targetedProviders {
			rep := CheckPiModelsConsistency(home, catalog, parameters.OpenAIBaseURL, !syncModels, !syncModels, false, "")
			if rep.Registered && !rep.Consistent {
				return nil, fmt.Errorf("Pi model consistency check failed: %s", rep.Drifts[0].Message)
			}
		}
		return &PiApplyResult{RollbackCommands: []string{}}, nil
	}

	ts := time.Now().UTC().Format("20060102T150405.000000Z")
	backupDir := filepath.Join(backupRoot, ts)
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return nil, err
	}
	for p, orig := range originals {
		if existed[p] {
			_ = naming.AtomicWrite(filepath.Join(backupDir, filepath.Base(p)), orig, 0o600)
		}
	}

	var written []string
	var rollback []string
	restore := func() {
		for i := len(written) - 1; i >= 0; i-- {
			p := written[i]
			if !existed[p] {
				_ = os.Remove(p)
			} else {
				_ = naming.AtomicWrite(p, originals[p], 0o644)
			}
		}
	}

	for p, payload := range changes {
		if err := naming.AtomicWrite(p, payload, 0o644); err != nil {
			restore()
			return nil, err
		}
		written = append(written, p)
		if !existed[p] {
			rollback = append(rollback, fmt.Sprintf("rm -- %q", p))
		} else {
			rollback = append(rollback, fmt.Sprintf("cp -- %q %q", filepath.Join(backupDir, filepath.Base(p)), p))
		}
	}
	if _, ok := changes[piPaths["providers"]]; ok {
		rep := CheckPiModelsConsistency(home, catalog, parameters.OpenAIBaseURL, true, !syncModels, false, "")
		if !rep.Consistent {
			restore()
			return nil, fmt.Errorf("Post-sync Pi model consistency check failed: %s", rep.Drifts[0].Message)
		}
	}
	return &PiApplyResult{BackupDir: backupDir, RollbackCommands: rollback}, nil
}

func ConnectAgent(target string, catalog *models.ModelCatalog, apply bool, home string) (map[string]any, error) {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	folder, ok := ClientDirs[target]
	if !ok {
		return nil, errors.New("Unknown agent client")
	}
	cfg, _ := config.LoadTarmacConfig("")
	display := naming.Published(catalog, cfg)
	root := filepath.Join(home, folder)
	exe := filepath.Join(home, ".local", "bin", "tarmac")
	entry := map[string]any{"command": exe, "args": []string{"mcp"}}
	var doc any = map[string]any{"mcpServers": map[string]any{"tarmac": entry}}
	path := filepath.Join(root, "mcp.json")
	skillDir := filepath.Join(root, "skills", "tarmac")

	switch target {
	case "codex":
		path = filepath.Join(root, "config.toml")
		exeJSON, _ := json.Marshal(exe)
		doc = fmt.Sprintf("[mcp_servers.tarmac]\ncommand = %s\nargs = [\"mcp\"]\n", string(exeJSON))
	case "claude":
		path = filepath.Join(home, ".claude.json")
	case "opencode":
		path = filepath.Join(root, "opencode.json")
		mods := map[string]any{}
		for _, m := range parameters.ChatModels(catalog) {
			mods[m.ID] = map[string]any{"name": display[m.ID]}
		}
		doc = map[string]any{
			"mcp": map[string]any{"tarmac": map[string]any{"type": "local", "command": []string{exe, "mcp"}, "enabled": true}},
			"provider": map[string]any{"tarmac": map[string]any{
				"npm":     "@ai-sdk/openai-compatible",
				"name":    "Tarmac",
				"options": map[string]any{"baseURL": parameters.OpenAIBaseURL},
				"models":  mods,
			}},
		}
	case "harness":
		path = filepath.Join(root, "cordis.patch.yml")
		piProv := PiEntries(catalog, cfg)["providers"].(map[string]any)
		doc = map[string]any{
			"displayName": "✈ Tarmac 本地算力底座",
			"api":         "openai-completions",
			"baseURL":     parameters.OpenAIBaseURL,
			"models":      piProv["models"],
		}
	case "pi":
		m := doc.(map[string]any)
		m["providers"] = map[string]any{"tarmac": PiEntries(catalog, cfg)["providers"]}
	}

	result := map[string]any{
		"target":   target,
		"path":     path,
		"skill":    filepath.Join(skillDir, "SKILL.md"),
		"snippet":  doc,
		"applied":  false,
		"models":   display,
		"provider": "✈ Tarmac 本地算力底座",
		"catalog":  parameters.OpenAIBaseURL + "/models",
	}
	if !apply {
		return result, nil
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	if target == "pi" {
		if _, err := ApplyPiConnection(home, catalog, false); err != nil {
			return nil, err
		}
	} else {
		lockPath := path + ".tarmac.lock"
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
			return nil, err
		}
		lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		defer lockFile.Close()
		if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
			return nil, err
		}
		defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

		oldBytes, _ := os.ReadFile(path)
		old := string(oldBytes)
		var next string
		switch target {
		case "codex":
			clean := removeTomlTable(old, "mcp_servers.tarmac")
			if clean != "" {
				next = clean + "\n\n" + doc.(string)
			} else {
				next = doc.(string)
			}
			if err := validateTomlSyntax(next); err != nil {
				return nil, fmt.Errorf("Codex config %s failed TOML validation: %w", path, err)
			}
		case "harness":
			var err error
			next, err = mergeHarnessTarmacProvider(oldBytes, doc, path)
			if err != nil {
				return nil, err
			}
		default:
			data := map[string]any{}
			if strings.TrimSpace(old) != "" {
				if err := json.Unmarshal(oldBytes, &data); err != nil {
					return nil, err
				}
			}
			for sec, entries := range doc.(map[string]any) {
				sub, _ := data[sec].(map[string]any)
				if sub == nil {
					sub = map[string]any{}
					data[sec] = sub
				}
				for k, v := range entries.(map[string]any) {
					sub[k] = v
				}
			}
			next = prettyJSON(data) + "\n"
		}
		if next != old {
			if old != "" {
				_ = naming.AtomicWrite(path+".tarmac-backup", oldBytes, 0o644)
			}
			if err := naming.AtomicWrite(path, []byte(next), 0o644); err != nil {
				return nil, err
			}
		}
	}
	if _, err := ExportSkill(skillDir); err != nil {
		return nil, err
	}
	result["applied"] = true
	return result, nil
}

func yamlMapGet(m *yaml.Node, key string) (*yaml.Node, int) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, -1
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1], i
		}
	}
	return nil, -1
}

func yamlMapSetNode(m *yaml.Node, key string, val *yaml.Node) {
	if _, idx := yamlMapGet(m, key); idx >= 0 {
		m.Content[idx+1] = val
		return
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		val,
	)
}

func yamlEnsureMapChild(m *yaml.Node, key string) *yaml.Node {
	if child, idx := yamlMapGet(m, key); idx >= 0 && child.Kind == yaml.MappingNode {
		return child
	}
	child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	yamlMapSetNode(m, key, child)
	return child
}

func mergeHarnessTarmacProvider(oldBytes []byte, doc any, path string) (string, error) {
	var docNode yaml.Node
	if err := docNode.Encode(doc); err != nil {
		return "", err
	}
	var root yaml.Node
	if strings.TrimSpace(string(oldBytes)) == "" {
		root = yaml.Node{
			Kind: yaml.DocumentNode,
			Content: []*yaml.Node{
				{Kind: yaml.SequenceNode, Tag: "!!seq"},
			},
		}
	} else {
		if err := yaml.Unmarshal(oldBytes, &root); err != nil {
			return "", fmt.Errorf("Expected a Cordis plugin list in %s", path)
		}
		if root.Kind != yaml.DocumentNode || len(root.Content) == 0 || root.Content[0].Kind != yaml.SequenceNode {
			return "", fmt.Errorf("Expected a Cordis plugin list in %s", path)
		}
	}
	seq := root.Content[0]
	var pluginNode *yaml.Node
	for _, item := range seq.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		if idNode, _ := yamlMapGet(item, "id"); idNode != nil && idNode.Value == "llm-pi-ai" {
			pluginNode = item
			break
		}
	}
	if pluginNode == nil {
		pluginNode = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		yamlMapSetNode(pluginNode, "id", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "llm-pi-ai"})
		yamlMapSetNode(pluginNode, "name", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "@deepseek-ai/dsh-llm-pi-ai"})
		seq.Content = append(seq.Content, pluginNode)
	}
	cfgNode := yamlEnsureMapChild(pluginNode, "config")
	provsNode := yamlEnsureMapChild(cfgNode, "providers")
	yamlMapSetNode(provsNode, "tarmac", &docNode)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&root); err != nil {
		_ = enc.Close()
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}
