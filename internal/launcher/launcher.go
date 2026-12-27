package launcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/naming"
	"github.com/gkgy/tarmac/internal/version"
)

const (
	BundleID      = "local.tarmac.launcher"
	WrapperMarker = "# TARMAC_MANAGED_WRAPPER"
)

var Commands = []string{"tarmac", "tarmacd", "tarmac-mcp"}

type LaunchResult struct {
	URL     string
	Started bool
	PID     int
	LogPath string
}

type DaemonState struct {
	PID              int       `json:"pid"`
	Host             string    `json:"host"`
	Port             int       `json:"port"`
	URL              string    `json:"url"`
	StartedAt        time.Time `json:"started_at"`
	LogPath          string    `json:"log_path"`
	ProjectRoot      string    `json:"project_root"`
	Command          string    `json:"command"`
	ProcessStartedAt string    `json:"process_started_at"`
}

func stateDirPath(stateDir string) string {
	if stateDir != "" {
		return stateDir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "Tarmac")
}

func withLockedState(stateDir string, fn func(statePath string) error) error {
	root := stateDirPath(stateDir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	lockFile, err := os.OpenFile(filepath.Join(root, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	return fn(filepath.Join(root, "daemon.json"))
}

func readState(path string) (*DaemonState, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st DaemonState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("Invalid Tarmac daemon state at %s", path)
	}
	return &st, nil
}

var healthCheckFn = healthCheck

func healthCheck(client *http.Client, baseURL string) (bool, int) {
	resp, err := client.Get(baseURL + "/health")
	if err != nil || resp.StatusCode != 200 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return false, 0
	}
	_ = resp.Body.Close()
	pid, _ := strconv.Atoi(resp.Header.Get("X-Tarmac-Pid"))
	if pid < 2 {
		pid = 0
	}
	return true, pid
}

func openLog(cfg *config.TarmacConfig) (string, *os.File, *os.File, error) {
	home, _ := os.UserHomeDir()
	stderrPath := filepath.Join(home, "Library", "Logs", "Tarmac", "gateway.stderr.log")
	if err := os.MkdirAll(filepath.Dir(stderrPath), 0o755); err != nil {
		return "", nil, nil, err
	}
	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", nil, nil, err
	}
	if memory.NewVolumeGuard(cfg.Storage).Status().Healthy {
		p := filepath.Join(cfg.Storage.OutputsRoot, "logs", "tarmacd.log")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
			if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				return p, f, stderrFile, nil
			}
		}
	}
	p := filepath.Join(home, "Library", "Logs", "Tarmac", "tarmacd.log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		_ = stderrFile.Close()
		return "", nil, nil, err
	}
	return p, f, stderrFile, nil
}

func waitForHealthyPID(client *http.Client, baseURL string, pid int, waitSec float64) bool {
	deadline := time.Now().Add(time.Duration(waitSec * float64(time.Second)))
	for time.Now().Before(deadline) {
		if ok, hpid := healthCheckFn(client, baseURL); ok && hpid == pid {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func ownsProcess(st *DaemonState, cmd, lstart string) bool {
	return (strings.Contains(st.Command, "tarmacd") || strings.Contains(st.Command, "tarmac")) &&
		cmd == st.Command && lstart == st.ProcessStartedAt
}

func OpenDashboard(cfg *config.TarmacConfig, openBrowser bool, waitSec float64, stateDir string) (*LaunchResult, error) {
	baseURL := config.DashboardURL(cfg.Server)
	client := memory.LoopbackClient(500 * time.Millisecond)
	var result *LaunchResult

	err := withLockedState(stateDir, func(statePath string) error {
		st, err := readState(statePath)
		if err != nil {
			return err
		}
		if ok, pid := healthCheck(client, baseURL); ok {
			logPath := ""
			if st != nil && st.PID == pid && st.URL == baseURL {
				logPath = st.LogPath
			}
			result = &LaunchResult{URL: baseURL + "/", Started: false, PID: pid, LogPath: logPath}
			return nil
		}
		if st != nil {
			if cmd, lstart, alive := memory.ProcessIdentity(st.PID); alive && ownsProcess(st, cmd, lstart) {
				return fmt.Errorf("Managed tarmacd PID %d is already running at %s; see %s", st.PID, st.URL, st.LogPath)
			}
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		root := config.ResolveTarmacHome()
		logPath, logFile, stderrFile, err := openLog(cfg)
		if err != nil {
			return err
		}
		cmd := exec.Command(exe, "up")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "TARMAC_HOME="+root, "TARMAC_ENTRYPOINT=tarmacd")
		cmd.Stdin = nil
		cmd.Stdout = logFile
		cmd.Stderr = stderrFile
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			_ = logFile.Close()
			_ = stderrFile.Close()
			return err
		}
		_ = logFile.Close()
		_ = stderrFile.Close()

		pid := cmd.Process.Pid
		procCmd, procStart, ok := memory.ProcessIdentity(pid)
		if !ok {
			procCmd = exe + " up"
			procStart = time.Now().UTC().Format(time.RFC3339)
		}
		newState := DaemonState{
			PID:              pid,
			Host:             cfg.Server.Host,
			Port:             cfg.Server.Port,
			URL:              baseURL,
			StartedAt:        time.Now().UTC(),
			LogPath:          logPath,
			ProjectRoot:      root,
			Command:          procCmd,
			ProcessStartedAt: procStart,
		}
		b, _ := json.Marshal(newState)
		if err := naming.AtomicWrite(statePath, b, 0o600); err != nil {
			return err
		}

		if waitForHealthyPID(client, baseURL, pid, waitSec) {
			result = &LaunchResult{URL: baseURL + "/", Started: true, PID: pid, LogPath: logPath}
			return nil
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
		_ = os.Remove(statePath)
		return fmt.Errorf("tarmacd did not become healthy at %s in %gs; see %s", baseURL, waitSec, logPath)
	})
	if err != nil {
		return nil, err
	}
	if openBrowser {
		if err := exec.Command("/usr/bin/open", result.URL).Run(); err != nil {
			return nil, fmt.Errorf("Could not open %s: %v", result.URL, err)
		}
	}
	return result, nil
}

func StopDaemon(cfg *config.TarmacConfig, stateDir string, timeoutSec float64) (int, error) {
	if timeoutSec <= 0 {
		timeoutSec = 10
	}
	var stoppedPID int
	err := withLockedState(stateDir, func(statePath string) error {
		st, err := readState(statePath)
		if err != nil || st == nil {
			return err
		}
		expected := config.DashboardURL(config.ServerConfig{Host: st.Host, Port: st.Port})
		if expected != st.URL || config.DashboardURL(cfg.Server) != st.URL {
			return fmt.Errorf("Managed tarmacd is configured for %s; use its original Tarmac configuration", st.URL)
		}
		cmd, lstart, alive := memory.ProcessIdentity(st.PID)
		if !alive {
			_ = os.Remove(statePath)
			return nil
		}
		if !ownsProcess(st, cmd, lstart) {
			return fmt.Errorf("Refusing to stop PID %d: it is not the recorded Tarmac daemon", st.PID)
		}
		client := memory.LoopbackClient(1 * time.Second)
		if ok, hpid := healthCheck(client, st.URL); ok && hpid == st.PID {
			req, _ := http.NewRequest("POST", st.URL+"/api/memory/evict-all?include_micro=true", nil)
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
		_ = syscall.Kill(st.PID, syscall.SIGTERM)
		deadline := time.Now().Add(time.Duration(timeoutSec * float64(time.Second)))
		for time.Now().Before(deadline) {
			if _, _, still := memory.ProcessIdentity(st.PID); !still {
				_ = os.Remove(statePath)
				stoppedPID = st.PID
				return nil
			}
			time.Sleep(150 * time.Millisecond)
		}
		return fmt.Errorf("tarmacd PID %d is still shutting down; see %s", st.PID, st.LogPath)
	})
	return stoppedPID, err
}

func ownedWrapper(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	lines := strings.SplitN(string(raw), "\n", 3)
	return len(lines) >= 2 && lines[0] == "#!/bin/sh" && strings.TrimSpace(lines[1]) == WrapperMarker
}

func ownedApp(appPath string) bool {
	fi, err := os.Lstat(appPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(appPath, "Contents", "Info.plist"))
	return err == nil && strings.Contains(string(raw), BundleID)
}

func findSourceAppBundle(exe string) string {
	// If running from inside Tarmac.app/Contents/Resources/bin/tarmac, walk up to Tarmac.app.
	cur := filepath.Dir(exe)
	for range 6 {
		if strings.EqualFold(filepath.Base(cur), "Tarmac.app") {
			if ownedApp(cur) {
				return cur
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func copyAppBundle(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(dst), ".Tarmac.app.*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	stagedApp := filepath.Join(stage, "Tarmac.app")
	if err := exec.Command("/usr/bin/ditto", src, stagedApp).Run(); err != nil {
		return fmt.Errorf("failed to copy %s to %s: %w", src, dst, err)
	}
	if _, err := os.Lstat(dst); err == nil {
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
	}
	return os.Rename(stagedApp, dst)
}

func InstallLauncher(home string, dryRun, force bool) ([]string, error) {
	customHome := home != ""
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	exe, _ = filepath.Abs(exe)
	srcApp := findSourceAppBundle(exe)

	appPath := "/Applications/Tarmac.app"
	if customHome {
		appPath = filepath.Join(home, "Applications", "Tarmac.app")
	}
	var targets []string
	installApp := false
	if srcApp != "" {
		resSrc, _ := filepath.EvalSymlinks(srcApp)
		resDst, _ := filepath.EvalSymlinks(appPath)
		if resSrc != resDst {
			if _, err := os.Lstat(appPath); err == nil && !force && !ownedApp(appPath) {
				return nil, fmt.Errorf("Refusing to overwrite non-Tarmac app at %s; use --force to replace it", appPath)
			}
			installApp = true
			targets = append(targets, appPath)
		}
	}
	wrappers := make([]string, 0, len(Commands))
	for _, name := range Commands {
		p := filepath.Join(home, ".local", "bin", name)
		wrappers = append(wrappers, p)
		targets = append(targets, p)
	}
	for _, w := range wrappers {
		if _, err := os.Lstat(w); err == nil && !force && !ownedWrapper(w) {
			return nil, fmt.Errorf("Refusing to overwrite non-Tarmac wrapper %s; use --force to replace it", w)
		}
	}
	if dryRun {
		return targets, nil
	}
	if installApp {
		if err := copyAppBundle(srcApp, appPath); err != nil {
			return nil, err
		}
		installedExe := filepath.Join(appPath, "Contents", "Resources", "bin", "tarmac")
		if _, err := os.Stat(installedExe); err == nil {
			exe = installedExe
		}
	}
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
		return nil, err
	}
	for _, w := range wrappers {
		name := filepath.Base(w)
		script := fmt.Sprintf("#!/bin/sh\n%s\nexport TARMAC_CONFIG_DIR=\"${TARMAC_CONFIG_DIR:-$HOME/.tarmac}\"\nexport TARMAC_ENTRYPOINT=%q\nexec %q \"$@\"\n", WrapperMarker, name, exe)
		if err := naming.AtomicWrite(w, []byte(script), 0o755); err != nil {
			return nil, err
		}
	}
	_ = version.Version
	return targets, nil
}

func UninstallLauncher(home string) ([]string, error) {
	customHome := home != ""
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	appPath := "/Applications/Tarmac.app"
	if customHome {
		appPath = filepath.Join(home, "Applications", "Tarmac.app")
	}
	var removed []string
	if ownedApp(appPath) {
		if err := os.RemoveAll(appPath); err != nil {
			return nil, err
		}
		removed = append(removed, appPath)
	}
	for _, name := range Commands {
		w := filepath.Join(home, ".local", "bin", name)
		if ownedWrapper(w) {
			if err := os.Remove(w); err != nil {
				return nil, err
			}
			removed = append(removed, w)
		}
	}
	return removed, nil
}
