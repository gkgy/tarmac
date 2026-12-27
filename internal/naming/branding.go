package naming

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

var (
	BrandStyles = []string{"prefix", "base_first", "status_tag", "classic"}
	Badges      = []string{"prefix_full", "plane_icon", "base_first", "classic", "status_tag"}
	Levels      = []string{"full", "compact", "ultra_short"}
	EngineNames = map[string]string{
		"llama_cpp":  "llama.cpp",
		"omlx":       "oMLX",
		"splash":     "Splash",
		"strata":     "Strata",
		"ollama":     "Ollama",
		"lmstudio":   "LM Studio",
		"laya_mlx":   "Laya",
		"auto_route": "Auto",
	}

	reFamily       = regexp.MustCompile(`(?i)(Qwen[\d.]+|Inkling2|MiniMax[- ]H3|Kimi|GLM[- ]?[\d.]*|Llama[- ]?[\d.]*|DeepSeek(?:[- ]?V[\d.]+)?)`)
	reSize         = regexp.MustCompile(`(?i)(?:^|[^\d.])(\d+(?:\.\d+)?B)(?:$|[^a-zA-Z])`)
	reQuant        = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(SQ\d+|I?Q\d+(?:_[A-Z0-9]+)*|[48]b|bf16|f16)(?:$|[^a-z0-9])`)
	reIDQuant      = regexp.MustCompile(`(?i)(?:[-_ ])(Q\d(?:_[A-Z0-9]+)*|\d+[- ]?bit|bf16)(?:$|[- ])`)
	reStdEd        = regexp.MustCompile(`(?i)标准版|standard edition`)
	reUncensored   = regexp.MustCompile(`(?i)无限制|Uncensored|abliterated`)
	reMLXBit       = regexp.MustCompile(`(?i)(?:MLX[ -]*)?(4|8)[ -]?bit`)
	reQShort       = regexp.MustCompile(`(?i)\b(Q[468])_(?:K(?:_[MSL])?|0)\b`)
	reQwenSize     = regexp.MustCompile(`(?i)(Qwen[\d.]+)[ -]+(\d+[Bb])`)
	reMoESize      = regexp.MustCompile(`(?i)(\d+B)-A\d+B`)
	reInkling      = regexp.MustCompile(`(?i)Inkling[ -]+2(?:[ -]+Mini)?`)
	reSQ           = regexp.MustCompile(`(?i)SQ-(\d+)`)
	reQwenPrefix   = regexp.MustCompile(`(?i)qwen`)
	reDeepSeekPref = regexp.MustCompile(`(?i)deepseek(?:[- ]?v)?`)
	reSplitSep     = regexp.MustCompile(`[- ·_]+`)
)

func ValidBadge(b string) bool {
	for _, x := range Badges {
		if x == b {
			return true
		}
	}
	return false
}

func ValidVerbosity(v string) bool {
	for _, x := range Levels {
		if x == v {
			return true
		}
	}
	return false
}

func CellWidth(text string) int {
	w := 0
	for _, r := range text {
		if r == '\ufe0f' || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		if r == '✈' || isWideEastAsian(r) {
			w += 2
		} else {
			w++
		}
	}
	return w
}

func isWideEastAsian(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) ||
		(r >= 0x2E80 && r <= 0xA4CF) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE19) ||
		(r >= 0xFE30 && r <= 0xFE6F) ||
		(r >= 0xFF00 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x1F300 && r <= 0x1FAFF)
}

func NarrowBody(name, engine string) string {
	body := name + "·" + engine
	if CellWidth("✈️ "+body) <= 18 {
		return body
	}
	family := reFamily.FindString(name)
	if family == "" {
		parts := reSplitSep.Split(name, -1)
		if len(parts) > 0 {
			family = parts[0]
		}
	}
	family = reQwenPrefix.ReplaceAllString(family, "Qw")
	family = strings.ReplaceAll(family, "Inkling2", "Ink2")
	family = reDeepSeekPref.ReplaceAllString(family, "DS")

	shortEng := map[string]string{
		"Splash": "Spl", "Strata": "Str", "PolyStrata": "Str",
		"LM Studio": "LM", "llama": "cpp", "llama.cpp": "cpp", "Ollama": "Oll",
	}[engine]
	if shortEng != "" {
		engine = shortEng
	}
	size := ""
	if m := reSize.FindStringSubmatch(name); len(m) == 2 {
		size = "-" + strings.ToUpper(m[1])
	}
	quant := ""
	if m := reQuant.FindStringSubmatch(name); len(m) == 2 {
		quant = " " + m[1]
	}
	tail := size + quant + "·" + engine
	if CellWidth(tail) > 11 {
		if engine == "oMLX" {
			engine = "MLX"
		} else if len(engine) > 3 {
			engine = engine[:3]
		}
		tail = size + quant + "·" + engine
	}
	if strings.HasPrefix(family, "Qw") && CellWidth(family+tail) > 15 {
		family = strings.Replace(family, "Qw", "Q", 1)
	}
	runes := []rune(family)
	for len(runes) > 1 && CellWidth(string(runes)+tail) > 15 {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + tail
}

func Label(model models.ModelSpec, style, verbosity, custom string, fit bool) string {
	engine := EngineNames[model.Engine]
	if engine == "" {
		engine = model.Engine
	}
	rawName := strings.TrimSuffix(model.Name, " 〔Tarmac〕")
	rawParts := strings.Split(rawName, " · ")
	parts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		parts = append(parts, strings.TrimSpace(p))
	}
	if len(parts) > 1 {
		last := parts[len(parts)-1]
		if strings.EqualFold(last, engine) || strings.EqualFold(last, "polystrata") {
			engine = last
			parts = parts[:len(parts)-1]
		}
	}
	name := strings.Join(parts, " · ")
	if name == "" {
		name = model.ID
	}
	if model.Quantization != nil && *model.Quantization != "" {
		if !strings.Contains(strings.ToLower(name), strings.ToLower(*model.Quantization)) {
			name += " · " + *model.Quantization
		}
	} else if len(parts) == 1 {
		if m := reIDQuant.FindStringSubmatch(model.ID); len(m) == 2 {
			if !strings.Contains(strings.ToLower(name), strings.ToLower(m[1])) {
				name += " · " + m[1]
			}
		}
	}
	if verbosity != "full" {
		name = reStdEd.ReplaceAllString(name, "")
		rep := ""
		if verbosity == "compact" {
			rep = "U"
		}
		name = reUncensored.ReplaceAllString(name, rep)
		name = reMLXBit.ReplaceAllString(name, "${1}b")
		name = reQShort.ReplaceAllString(name, "${1}")
		name = reQwenSize.ReplaceAllString(name, "${1}-${2}")
		if engine == "llama.cpp" {
			engine = "llama"
		}
		name = strings.Trim(strings.Join(strings.Fields(name), " "), " ·-")
	}
	sep := " · "
	if verbosity == "ultra_short" {
		name = reMoESize.ReplaceAllString(name, "${1}")
		name = reInkling.ReplaceAllString(name, "Inkling2")
		name = reSQ.ReplaceAllString(name, "SQ${1}")
		name = strings.Join(strings.Fields(strings.ReplaceAll(name, "·", " ")), " ")
		sep = "·"
	}
	if custom != "" {
		name = custom
	}
	body := name
	if custom == "" {
		body = name + sep + engine
	}
	switch style {
	case "prefix", "prefix_full":
		return "〔✈️ Tarmac〕" + body
	case "plane_icon":
		if verbosity == "ultra_short" && custom == "" && fit {
			body = NarrowBody(name, engine)
		}
		return "✈️ " + body
	case "base_first":
		return fmt.Sprintf("%s 〔✈️ Tarmac · %s〕", name, engine)
	case "status_tag":
		state := "⚡按需"
		if model.Policy == "pinned_coop" || model.Tier == models.TierMicro {
			state = "📌常驻"
		}
		return fmt.Sprintf("%s 〔Tarmac｜%s %s〕", name, engine, state)
	default:
		return body + " 〔Tarmac〕"
	}
}

func Names(catalog *models.ModelCatalog, style, verbosity string, custom map[string]string) map[string]string {
	values := make(map[string]string, len(catalog.Models))
	counts := map[string]int{}
	reserved := map[string]bool{}
	for _, m := range catalog.Models {
		reserved[m.ID] = true
		for _, a := range m.ClientAliases() {
			reserved[a] = true
		}
		c := ""
		if custom != nil {
			c = custom[m.ID]
		}
		v := Label(m, style, verbosity, c, true)
		values[m.ID] = v
		counts[v]++
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		if counts[v] == 1 && !reserved[v] {
			out[k] = v
		} else {
			out[k] = fmt.Sprintf("%s [%s]", v, k)
		}
	}
	return out
}

func Published(catalog *models.ModelCatalog, cfg *config.TarmacConfig) map[string]string {
	style := cfg.BrandingStyle
	if cfg.BadgeStyle != nil && *cfg.BadgeStyle != "" {
		style = *cfg.BadgeStyle
	}
	return Names(catalog, style, cfg.Verbosity, cfg.CustomAliases)
}

func Aliases(catalog *models.ModelCatalog, cfg *config.TarmacConfig) map[string]models.ModelSpec {
	byID := make(map[string]models.ModelSpec, len(catalog.Models))
	result := map[string]models.ModelSpec{}
	for _, m := range catalog.Models {
		byID[m.ID] = m
		result[m.Name+" 〔Tarmac〕"] = m
	}
	var custom map[string]string
	if cfg != nil {
		custom = cfg.CustomAliases
	}
	overrideSets := []map[string]string{nil}
	if len(custom) > 0 {
		overrideSets = append(overrideSets, custom)
	}
	for _, style := range Badges {
		for _, level := range Levels {
			for _, ov := range overrideSets {
				disp := Names(catalog, style, level, ov)
				for _, m := range catalog.Models {
					result[disp[m.ID]] = m
				}
			}
		}
	}
	if cfg != nil {
		for alias, mid := range cfg.NamingHistory {
			if m, ok := byID[mid]; ok {
				result[alias] = m
			}
		}
	}
	for _, m := range catalog.Models {
		result[Label(m, "plane_icon", "ultra_short", "", false)] = m
	}
	for mid, alias := range custom {
		if m, ok := byID[mid]; ok && alias != "" {
			result[alias] = m
		}
	}
	for _, m := range catalog.Models {
		for _, a := range m.ClientAliases() {
			result[a] = m
		}
	}
	for _, m := range catalog.Models {
		result[m.ID] = m
	}
	return result
}
