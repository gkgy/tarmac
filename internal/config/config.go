package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/gkgy/tarmac/internal/models"
	"gopkg.in/yaml.v3"
)

type ServerConfig struct {
	Host string `yaml:"host" json:"host"`
	Port int    `yaml:"port" json:"port"`
}

type MemoryConfig struct {
	TotalSystemGB       float64 `yaml:"total_system_gb" json:"total_system_gb"`
	SoftBudgetGB        float64 `yaml:"soft_budget_gb" json:"soft_budget_gb"`
	HardBudgetGB        float64 `yaml:"hard_budget_gb" json:"hard_budget_gb"`
	MicroBudgetGB       float64 `yaml:"micro_budget_gb" json:"micro_budget_gb"`
	SystemReserveGB     float64 `yaml:"system_reserve_gb" json:"system_reserve_gb"`
	ReaperIntervalSec   float64 `yaml:"reaper_interval_sec" json:"reaper_interval_sec"`
	DrainTimeoutSec     float64 `yaml:"drain_timeout_sec" json:"drain_timeout_sec"`
	ForegroundGraceSec  float64 `yaml:"foreground_grace_sec" json:"foreground_grace_sec"`
	EnforceLivePressure bool    `yaml:"enforce_live_pressure" json:"enforce_live_pressure"`
	SwapHardLimitGB     float64 `yaml:"swap_hard_limit_gb" json:"swap_hard_limit_gb"`
}

func (m *MemoryConfig) Validate() error {
	for name, v := range map[string]float64{
		"total_system_gb":     m.TotalSystemGB,
		"soft_budget_gb":      m.SoftBudgetGB,
		"hard_budget_gb":      m.HardBudgetGB,
		"reaper_interval_sec": m.ReaperIntervalSec,
		"drain_timeout_sec":   m.DrainTimeoutSec,
		"swap_hard_limit_gb":  m.SwapHardLimitGB,
	} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return fmt.Errorf("memory.%s must be positive finite", name)
		}
	}
	for name, v := range map[string]float64{
		"micro_budget_gb":      m.MicroBudgetGB,
		"system_reserve_gb":    m.SystemReserveGB,
		"foreground_grace_sec": m.ForegroundGraceSec,
	} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("memory.%s must be non-negative finite", name)
		}
	}
	if !(m.MicroBudgetGB <= m.SoftBudgetGB && m.SoftBudgetGB <= m.HardBudgetGB) {
		return errors.New("Memory budgets must be ordered micro <= soft <= hard")
	}
	if m.HardBudgetGB+m.SystemReserveGB > m.TotalSystemGB+1e-6 {
		return errors.New("Hard budget and system reserve exceed total system memory")
	}
	return nil
}

type StorageConfig struct {
	UserStorage  bool    `yaml:"user_storage,omitempty" json:"user_storage"`
	ExternalRoot string  `yaml:"external_root" json:"external_root"`
	ModelsRoot   string  `yaml:"models_root" json:"models_root"`
	CachesRoot   string  `yaml:"caches_root" json:"caches_root"`
	OutputsRoot  string  `yaml:"outputs_root" json:"outputs_root"`
	MinFreeGB    float64 `yaml:"min_free_gb" json:"min_free_gb"`
}

type DatabaseConfig struct {
	Path string `yaml:"path" json:"path"`
}

type NightRestConfig struct {
	Enabled   bool `yaml:"enabled" json:"enabled"`
	StartHour int  `yaml:"start_hour" json:"start_hour"`
	EndHour   int  `yaml:"end_hour" json:"end_hour"`
}

type TarmacConfig struct {
	BrandingStyle         string            `yaml:"branding_style,omitempty" json:"branding_style"`
	BadgeStyle            *string           `yaml:"badge_style,omitempty" json:"badge_style"`
	Verbosity             string            `yaml:"verbosity,omitempty" json:"verbosity"`
	CustomAliases         map[string]string `yaml:"custom_aliases,omitempty" json:"custom_aliases"`
	NamingHistory         map[string]string `yaml:"naming_history,omitempty" json:"naming_history"`
	SyncOrcaModels        bool              `yaml:"sync_orca_models" json:"sync_orca_models"`
	SharedGateway         bool              `yaml:"shared_gateway" json:"shared_gateway"`
	ExternalCoordination  bool              `yaml:"external_coordination" json:"external_coordination"`
	ExternalLaunchctlStop bool              `yaml:"external_launchctl_stop" json:"external_launchctl_stop"`
	ToolLoopGuard         *bool             `yaml:"tool_loop_guard,omitempty" json:"tool_loop_guard"`
	Server                ServerConfig      `yaml:"server" json:"server"`
	Memory                MemoryConfig      `yaml:"memory" json:"memory"`
	Storage               StorageConfig     `yaml:"storage" json:"storage"`
	Database              DatabaseConfig    `yaml:"database" json:"database"`
	NightRest             NightRestConfig   `yaml:"night_rest" json:"night_rest"`
}

func (c *TarmacConfig) ToolLoopGuardEnabled() bool {
	if c.ToolLoopGuard == nil {
		return true
	}
	return *c.ToolLoopGuard
}

func (c *TarmacConfig) NormalizeAndValidate() error {
	if c.BrandingStyle == "" {
		c.BrandingStyle = "classic"
	}
	switch c.BrandingStyle {
	case "prefix", "base_first", "status_tag", "classic":
	default:
		return fmt.Errorf("invalid branding_style: %q", c.BrandingStyle)
	}
	if c.BadgeStyle != nil && *c.BadgeStyle != "" {
		switch *c.BadgeStyle {
		case "prefix_full", "plane_icon", "base_first", "classic", "status_tag":
		default:
			return fmt.Errorf("invalid badge_style: %q", *c.BadgeStyle)
		}
	}
	if c.Verbosity == "" {
		c.Verbosity = "full"
	}
	switch c.Verbosity {
	case "full", "compact", "ultra_short":
	default:
		return fmt.Errorf("invalid verbosity: %q", c.Verbosity)
	}
	if c.CustomAliases == nil {
		c.CustomAliases = map[string]string{}
	}
	if c.NamingHistory == nil {
		c.NamingHistory = map[string]string{}
	}
	if c.ToolLoopGuard == nil {
		v := true
		c.ToolLoopGuard = &v
	}
	if c.Server.Host == "" {
		c.Server.Host = "127.0.0.1"
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server port: %d", c.Server.Port)
	}
	if err := c.Memory.Validate(); err != nil {
		return err
	}
	if c.Storage.MinFreeGB < 0 || math.IsNaN(c.Storage.MinFreeGB) || math.IsInf(c.Storage.MinFreeGB, 0) {
		return errors.New("storage.min_free_gb must be non-negative finite")
	}
	if c.NightRest.StartHour < 0 || c.NightRest.StartHour > 23 || c.NightRest.EndHour < 0 || c.NightRest.EndHour > 23 {
		return errors.New("night_rest hours must be in 0..23")
	}
	return nil
}

func DashboardURL(server ServerConfig) string {
	host := server.Host
	switch host {
	case "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	if strings.Contains(host, ":") {
		return fmt.Sprintf("http://[%s]:%d", host, server.Port)
	}
	return fmt.Sprintf("http://%s:%d", host, server.Port)
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func ResolveTarmacHome() string {
	if configured := os.Getenv("TARMAC_HOME"); configured != "" {
		abs, err := filepath.Abs(models.ExpandUser(configured))
		if err == nil {
			return abs
		}
		return models.ExpandUser(configured)
	}
	cwd, err := os.Getwd()
	if err == nil {
		if fileExists(filepath.Join(cwd, "config", "tarmac.yaml")) || fileExists(filepath.Join(cwd, "config", "legion.yaml")) {
			return cwd
		}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for range 4 {
			if fileExists(filepath.Join(dir, "config", "tarmac.yaml")) {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return cwd
}

func ConfigDirectory() string {
	if dir := os.Getenv("TARMAC_CONFIG_DIR"); dir != "" {
		abs, err := filepath.Abs(models.ExpandUser(dir))
		if err == nil {
			return abs
		}
		return models.ExpandUser(dir)
	}
	legacy := filepath.Join(ResolveTarmacHome(), "config")
	home, _ := os.UserHomeDir()
	personal := filepath.Join(home, ".tarmac")
	if (os.Getenv("TARMAC_HOME") != "" || !fileExists(filepath.Join(personal, "tarmac.yaml"))) &&
		(fileExists(filepath.Join(legacy, "tarmac.yaml")) || fileExists(filepath.Join(legacy, "legion.yaml"))) {
		return legacy
	}
	return personal
}

func IsMount(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false
	}
	parent := filepath.Dir(path)
	if parent == path {
		return true
	}
	pfi, err := os.Stat(parent)
	if err != nil {
		return false
	}
	st1, ok1 := fi.Sys().(*syscall.Stat_t)
	st2, ok2 := pfi.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return false
	}
	return st1.Dev != st2.Dev
}

func MountedVolumes() []string {
	entries, err := os.ReadDir("/Volumes")
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		p := filepath.Join("/Volumes", entry.Name())
		if IsMount(p) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func RecommendedMemory(totalGB float64) MemoryConfig {
	if totalGB <= 0 {
		out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output()
		if err == nil {
			if n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil && n > 0 {
				totalGB = float64(n) / (1024 * 1024 * 1024)
			}
		}
		if totalGB <= 0 {
			totalGB = 32.0
		}
	}
	hard := math.Round(totalGB*0.77*100) / 100
	soft := math.Round(totalGB*0.62*100) / 100
	micro := math.Min(6, math.Max(3, totalGB/16))
	reserve := math.Round((totalGB-hard)*100) / 100
	return MemoryConfig{
		TotalSystemGB:       totalGB,
		SoftBudgetGB:        soft,
		HardBudgetGB:        hard,
		MicroBudgetGB:       micro,
		SystemReserveGB:     reserve,
		ReaperIntervalSec:   15,
		DrainTimeoutSec:     60,
		ForegroundGraceSec:  15,
		EnforceLivePressure: true,
		SwapHardLimitGB:     32.0,
	}
}

func FreshConfig(directory string) *TarmacConfig {
	volumes := MountedVolumes()
	root := filepath.Join(directory, "storage")
	userStorage := true
	for _, v := range volumes {
		if info, err := os.Stat(filepath.Join(v, "Models")); err == nil && info.IsDir() {
			root = v
			userStorage = false
			break
		}
	}
	port := 19000
	if rawPort := os.Getenv("TARMAC_PORT"); rawPort != "" {
		if p, err := strconv.Atoi(rawPort); err == nil && p >= 1 && p <= 65535 {
			port = p
		}
	}
	tlg := true
	return &TarmacConfig{
		BrandingStyle: "prefix",
		Verbosity:     "full",
		CustomAliases: map[string]string{},
		NamingHistory: map[string]string{},
		ToolLoopGuard: &tlg,
		Server:        ServerConfig{Host: "127.0.0.1", Port: port},
		Memory:        RecommendedMemory(0),
		Storage: StorageConfig{
			UserStorage:  userStorage,
			ExternalRoot: root,
			ModelsRoot:   filepath.Join(root, "Models"),
			CachesRoot:   filepath.Join(root, "Caches"),
			OutputsRoot:  filepath.Join(root, "outputs"),
			MinFreeGB:    5,
		},
		Database:  DatabaseConfig{Path: filepath.Join(directory, "tarmac.db")},
		NightRest: NightRestConfig{Enabled: false, StartHour: 1, EndHour: 7},
	}
}

func LoadTarmacConfig(path string) (*TarmacConfig, error) {
	if path != "" {
		raw, err := os.ReadFile(models.ExpandUser(path))
		if err != nil {
			return nil, err
		}
		cfg := &TarmacConfig{
			Memory: MemoryConfig{
				ForegroundGraceSec: 15,
				SwapHardLimitGB:    32.0,
			},
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, err
		}
		cfg.Database.Path = models.ExpandUser(cfg.Database.Path)
		if err := cfg.NormalizeAndValidate(); err != nil {
			return nil, err
		}
		return cfg, nil
	}

	directory := ConfigDirectory()
	source := filepath.Join(directory, "tarmac.yaml")
	if !fileExists(source) {
		source = filepath.Join(directory, "legion.yaml")
	}
	if !fileExists(source) {
		return FreshConfig(directory), nil
	}
	cfg, err := LoadTarmacConfig(source)
	if err != nil {
		return nil, err
	}
	cfg.Database.Path = models.ExpandUser(cfg.Database.Path)
	if !filepath.IsAbs(cfg.Database.Path) {
		base := directory
		if directory == filepath.Join(ResolveTarmacHome(), "config") {
			base = filepath.Dir(directory)
		}
		cfg.Database.Path = filepath.Join(base, cfg.Database.Path)
	}
	return cfg, nil
}

func LoadModelCatalog(path string) (*models.ModelCatalog, error) {
	catalogPath := models.ExpandUser(path)
	if catalogPath == "" {
		catalogPath = filepath.Join(ConfigDirectory(), "models.yaml")
		if !fileExists(catalogPath) {
			return &models.ModelCatalog{Models: []models.ModelSpec{}}, nil
		}
	}
	raw, err := os.ReadFile(catalogPath)
	if err != nil {
		return nil, err
	}
	cat := &models.ModelCatalog{}
	if err := yaml.Unmarshal(raw, cat); err != nil {
		return nil, err
	}
	if err := cat.Validate(); err != nil {
		return nil, err
	}
	return cat, nil
}
