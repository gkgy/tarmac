package memory

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

const GiB = 1024.0 * 1024.0 * 1024.0

var (
	kernelPressureMap = map[int]string{1: "normal", 2: "warn", 4: "critical"}
	vmStatPageSizeRe  = regexp.MustCompile(`page size of (\d+) bytes`)
	vmStatCounterRe   = regexp.MustCompile(`(?m)^([^:\n]+):\s*(\d+)\.?\s*$`)
	swapUsageRe       = regexp.MustCompile(`\b(total|used)\s*=\s*(\d+(?:\.\d+)?)\s*([BKMGT])`)
	ioregUtilRe       = regexp.MustCompile(`<key>Device Utilization %</key>\s*<integer>(\d+)</integer>`)
)

func ParseKernelPressure(output string) *int {
	v, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil {
		return nil
	}
	if _, ok := kernelPressureMap[v]; !ok {
		return nil
	}
	return &v
}

func ParseVMStat(output string) (int64, map[string]int64, error) {
	m := vmStatPageSizeRe.FindStringSubmatch(output)
	if len(m) != 2 {
		return 0, nil, fmt.Errorf("vm_stat did not report a page size")
	}
	pageSize, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, nil, err
	}
	counters := map[string]int64{}
	for _, match := range vmStatCounterRe.FindAllStringSubmatch(output, -1) {
		name := strings.Trim(match[1], `"`)
		if name == "Mach Virtual Memory Statistics" {
			continue
		}
		if val, err := strconv.ParseInt(match[2], 10, 64); err == nil {
			counters[name] = val
		}
	}
	return pageSize, counters, nil
}

func ParseSwapUsage(output string) (usedGB, totalGB float64, err error) {
	exponents := map[string]float64{"B": 0, "K": 1, "M": 2, "G": 3, "T": 4}
	vals := map[string]float64{}
	for _, match := range swapUsageRe.FindAllStringSubmatch(output, -1) {
		amount, pErr := strconv.ParseFloat(match[2], 64)
		if pErr != nil {
			continue
		}
		vals[match[1]] = amount * math.Pow(1024, exponents[match[3]]) / GiB
	}
	u, okU := vals["used"]
	t, okT := vals["total"]
	if !okU || !okT {
		return 0, 0, fmt.Errorf("vm.swapusage did not report total and used swap")
	}
	return u, t, nil
}

func runShort(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

func ProbeMemory() models.MemorySnapshot {
	totalOut, err := runShort(5*time.Second, "/usr/sbin/sysctl", "-n", "hw.memsize")
	total := 32.0
	if err == nil {
		if n, pErr := strconv.ParseInt(strings.TrimSpace(totalOut), 10, 64); pErr == nil && n > 0 {
			total = float64(n) / GiB
		}
	}
	var available, wired float64
	if vmOut, err := runShort(5*time.Second, "/usr/bin/vm_stat"); err == nil {
		if pageSize, pages, err := ParseVMStat(vmOut); err == nil {
			availPages := pages["Pages free"] + pages["Pages inactive"] + pages["Pages speculative"] + pages["Pages purgeable"]
			available = math.Min(total, float64(availPages)*float64(pageSize)/GiB)
			wired = float64(pages["Pages wired down"]) * float64(pageSize) / GiB
		}
	}
	var swapUsed, swapTotal float64
	if swapOut, err := runShort(5*time.Second, "/usr/sbin/sysctl", "vm.swapusage"); err == nil {
		if u, t, err := ParseSwapUsage(swapOut); err == nil {
			swapUsed, swapTotal = u, t
		}
	}
	pressure := "normal"
	if available < 0.05*total {
		pressure = "critical"
	} else if available < 0.15*total {
		pressure = "warn"
	}
	var kernelLevel *int
	if kpOut, err := runShort(5*time.Second, "/usr/sbin/sysctl", "-n", "kern.memorystatus_vm_pressure_level"); err == nil {
		kernelLevel = ParseKernelPressure(kpOut)
	}
	if kernelLevel != nil {
		if mapped, ok := kernelPressureMap[*kernelLevel]; ok {
			pressure = mapped
		}
	}
	return models.MemorySnapshot{
		TotalGB:             total,
		UsedGB:              total - available,
		AvailableGB:         available,
		WiredGB:             wired,
		SwapUsedGB:          swapUsed,
		SwapTotalGB:         swapTotal,
		PressureLevel:       pressure,
		KernelPressureLevel: kernelLevel,
	}
}

// GPUBusy probes Apple Silicon AGXAccelerator utilization via ioreg.
func GPUBusy() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	out, err := runShort(2*time.Second, "/usr/sbin/ioreg", "-r", "-c", "AGXAccelerator", "-d", "1", "-a")
	if err != nil {
		return false
	}
	for _, m := range ioregUtilRe.FindAllStringSubmatch(out, -1) {
		if v, err := strconv.Atoi(m[1]); err == nil && v >= 20 {
			return true
		}
	}
	return false
}

// VolumeGuard verifies external SSD mount integrity and free capacity.
type VolumeGuard struct {
	Config config.StorageConfig
}

func NewVolumeGuard(cfg config.StorageConfig) *VolumeGuard {
	return &VolumeGuard{Config: cfg}
}

func isRelativeTo(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ResolvePathWithParents resolves symlinks on path or, when path does not exist yet,
// walks up to the deepest existing ancestor, resolves symlinks there, and re-joins
// the remaining path segments. This prevents symlinked parents from escaping a root.
func ResolvePathWithParents(path string) (string, error) {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
	}
}

func (g *VolumeGuard) Status() models.VolumeStatus {
	root := models.ExpandUser(g.Config.ExternalRoot)
	local := g.Config.UserStorage && !isRelativeTo(root, "/Volumes")
	if local {
		_ = os.MkdirAll(root, 0o755)
	}
	parent := filepath.Dir(root)
	fi, err := os.Lstat(root)
	if err != nil {
		return models.VolumeStatus{Mounted: false, Healthy: false, Message: fmt.Sprintf("Volume unavailable: %v", err)}
	}
	if root == parent || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || (!local && !config.IsMount(root)) {
		return models.VolumeStatus{Mounted: false, Healthy: false, Message: fmt.Sprintf("Volume not mounted: %s", root)}
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(root, &st); err != nil {
		return models.VolumeStatus{Mounted: false, Healthy: false, Message: fmt.Sprintf("Volume unavailable: %v", err)}
	}
	totalGB := float64(st.Blocks) * float64(st.Bsize) / GiB
	freeGB := float64(st.Bavail) * float64(st.Bsize) / GiB
	usedGB := float64(st.Blocks-st.Bfree) * float64(st.Bsize) / GiB
	healthy := freeGB >= g.Config.MinFreeGB
	msg := "Volume ready"
	if !healthy {
		msg = fmt.Sprintf("Low free space: %.1f GiB", freeGB)
	}
	return models.VolumeStatus{
		Mounted: true,
		TotalGB: totalGB,
		UsedGB:  usedGB,
		FreeGB:  freeGB,
		Healthy: healthy,
		Message: msg,
	}
}

// BuildSubprocessEnv returns os.Environ() with cache and output variables pinned to the verified external volume.
func BuildSubprocessEnv(cfg config.StorageConfig) ([]string, error) {
	st := NewVolumeGuard(cfg).Status()
	if !st.Healthy {
		return nil, &models.VolumeUnavailableError{Msg: st.Message}
	}
	root, err := filepath.EvalSymlinks(models.ExpandUser(cfg.ExternalRoot))
	if err != nil {
		root = filepath.Clean(models.ExpandUser(cfg.ExternalRoot))
	}
	cachesRoot := models.ExpandUser(cfg.CachesRoot)
	outputsRoot := models.ExpandUser(cfg.OutputsRoot)
	modelsRoot := models.ExpandUser(cfg.ModelsRoot)
	hfCache := filepath.Join(cachesRoot, "huggingface")

	overrides := map[string]string{
		"HF_HOME":               hfCache,
		"HUGGINGFACE_HUB_CACHE": filepath.Join(hfCache, "hub"),
		"HF_HUB_CACHE":          filepath.Join(hfCache, "hub"),
		"UV_CACHE_DIR":          filepath.Join(cachesRoot, "uv"),
		"TORCH_HOME":            filepath.Join(cachesRoot, "torch"),
		"XDG_CACHE_HOME":        cachesRoot,
		"TMPDIR":                filepath.Join(outputsRoot, "tmp"),
		"TARMAC_MODELS_ROOT":    modelsRoot,
		"TARMAC_OUTPUTS_ROOT":   outputsRoot,
		"LEGION_MODELS_ROOT":    modelsRoot,
		"LEGION_OUTPUTS_ROOT":   outputsRoot,
	}
	envMap := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range overrides {
		resolved, rErr := ResolvePathWithParents(v)
		if rErr != nil || !isRelativeTo(resolved, root) {
			return nil, &models.VolumeUnavailableError{Msg: "Configured engine paths must stay on the external volume"}
		}
		envMap[k] = resolved
	}
	envMap["HF_HUB_OFFLINE"] = "1"
	envMap["HF_HUB_DISABLE_TELEMETRY"] = "1"

	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out, nil
}
