package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/google/uuid"
)

type ProgressCallback func(progress *float64, phase *string)

type StreamBody struct {
	Chunks <-chan []byte
	Err    func() error
	Close  func() error
}

// EngineAdapter is the unified interface for all local multi-modal engines.
type EngineAdapter interface {
	Name() string
	SupportedModalities() map[models.Modality]bool
	GetMemoryGB(model models.ModelSpec) float64
	Start(ctx context.Context, model models.ModelSpec) error
	Stop(ctx context.Context, model models.ModelSpec) error
	Health(ctx context.Context, model models.ModelSpec) bool
	ActiveHTTPPort(model models.ModelSpec) *int
	Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error)
	StreamInvoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest) (*StreamBody, error)
}

type Registry struct {
	mu       sync.RWMutex
	adapters map[string]EngineAdapter
}

func NewRegistry() *Registry {
	return &Registry{adapters: map[string]EngineAdapter{}}
}

func (r *Registry) Register(a EngineAdapter) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.adapters[a.Name()]; exists {
		return fmt.Errorf("Adapter already registered: %s", a.Name())
	}
	r.adapters[a.Name()] = a
	return nil
}

func (r *Registry) Get(engine string) (EngineAdapter, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[engine]
	if !ok {
		return nil, &models.AdapterUnavailableError{Msg: fmt.Sprintf("No adapter registered for engine %s", engine)}
	}
	return a, nil
}

// --- Port Reservation (19100..19199) with flock ---

type PortReservation struct {
	Port     int
	lockFile *os.File
}

func (p *PortReservation) Release() {
	if p != nil && p.lockFile != nil {
		_ = syscall.Flock(int(p.lockFile.Fd()), syscall.LOCK_UN)
		_ = p.lockFile.Close()
		p.lockFile = nil
	}
}

func ReserveManagedPort() (*PortReservation, error) {
	dir := filepath.Join(memory.RuntimeDirectory(), "ports")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	for port := 19100; port <= 19199; port++ {
		lockPath := filepath.Join(dir, fmt.Sprintf("%d.lock", port))
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			continue
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
			continue
		}
		_ = ln.Close()
		return &PortReservation{Port: port, lockFile: f}, nil
	}
	return nil, &models.AdapterOperationError{Msg: "No free managed port in 19100..19199"}
}

// --- LocalAdapter Base ---

type LocalBase struct {
	StorageCfg config.StorageConfig
}

func (b *LocalBase) GetMemoryGB(model models.ModelSpec) float64 {
	return model.EstRamGB
}

func (b *LocalBase) Environment(extra map[string]string) ([]string, error) {
	env, err := memory.BuildSubprocessEnv(b.StorageCfg)
	if err != nil {
		return nil, err
	}
	if len(extra) == 0 {
		return env, nil
	}
	filtered := make([]string, 0, len(env)+len(extra))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, overridden := extra[k]; overridden {
				continue
			}
		}
		filtered = append(filtered, kv)
	}
	for k, v := range extra {
		filtered = append(filtered, k+"="+v)
	}
	return filtered, nil
}

func (b *LocalBase) externalTempEnv() (map[string]string, error) {
	tmpDir, err := b.OutputDirectory("tmp")
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"TMPDIR":  tmpDir,
		"TMP":     tmpDir,
		"TEMP":    tmpDir,
		"TEMPDIR": tmpDir,
	}, nil
}

func (b *LocalBase) OutputDirectory(sub string) (string, error) {
	st := memory.NewVolumeGuard(b.StorageCfg).Status()
	if !st.Healthy {
		return "", &models.VolumeUnavailableError{Msg: st.Message}
	}
	if sub == "" || filepath.IsAbs(sub) {
		return "", &models.VolumeUnavailableError{Msg: "Output subdirectory must be a relative path"}
	}
	for _, part := range strings.Split(filepath.ToSlash(sub), "/") {
		if part == ".." {
			return "", &models.VolumeUnavailableError{Msg: "Output subdirectory must not contain '..'"}
		}
	}
	extRoot, err := memory.ResolvePathWithParents(models.ExpandUser(b.StorageCfg.ExternalRoot))
	if err != nil {
		return "", &models.VolumeUnavailableError{Msg: fmt.Sprintf("Cannot resolve external root: %v", err)}
	}
	root, err := memory.ResolvePathWithParents(models.ExpandUser(b.StorageCfg.OutputsRoot))
	if err != nil {
		return "", &models.VolumeUnavailableError{Msg: fmt.Sprintf("Cannot resolve outputs root: %v", err)}
	}
	dir, err := memory.ResolvePathWithParents(filepath.Join(root, sub))
	if err != nil {
		return "", &models.VolumeUnavailableError{Msg: fmt.Sprintf("Cannot resolve output directory: %v", err)}
	}
	relRoot, err1 := filepath.Rel(extRoot, root)
	relDir, err2 := filepath.Rel(root, dir)
	if err1 != nil || err2 != nil || relRoot == ".." || strings.HasPrefix(relRoot, ".."+string(filepath.Separator)) ||
		relDir == ".." || strings.HasPrefix(relDir, ".."+string(filepath.Separator)) {
		return "", &models.VolumeUnavailableError{Msg: "Output directory escapes configured external storage"}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

type ManagedProc struct {
	Cmd     *exec.Cmd
	SlotRec *memory.ManagedSlotRecord
	Done    chan struct{}
	ExitErr error
	mu      sync.Mutex
	exited  bool
}

func (p *ManagedProc) Exited() (bool, int) {
	if p == nil {
		return false, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.exited {
		return false, 0
	}
	if p.ExitErr == nil {
		return true, 0
	}
	if ee, ok := p.ExitErr.(*exec.ExitError); ok {
		return true, ee.ExitCode()
	}
	return true, 1
}

func (b *LocalBase) Spawn(args []string, modelID, cwd string, extraEnv map[string]string, stdout, stderr io.Writer) (*ManagedProc, error) {
	env, err := b.Environment(extraEnv)
	if err != nil {
		return nil, err
	}
	for _, kv := range env {
		if tmpDir, ok := strings.CutPrefix(kv, "TMPDIR="); ok && tmpDir != "" {
			if err := os.MkdirAll(tmpDir, 0o755); err != nil {
				return nil, err
			}
			break
		}
	}
	env = append(env, fmt.Sprintf("TARMAC_MANAGED_BY_PID=%d", os.Getpid()))
	if modelID != "" {
		env = append(env, "TARMAC_SLOT_MODEL="+modelID)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = env
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var rec *memory.ManagedSlotRecord
	if modelID != "" {
		rec = memory.RegisterManagedSlot(cmd.Process.Pid, modelID)
	}
	mp := &ManagedProc{Cmd: cmd, SlotRec: rec, Done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		mp.mu.Lock()
		mp.ExitErr = err
		mp.exited = true
		mp.mu.Unlock()
		memory.ForgetManagedSlot(rec)
		close(mp.Done)
	}()
	return mp, nil
}

func TerminateProc(mp *ManagedProc) {
	if mp == nil || mp.Cmd == nil || mp.Cmd.Process == nil {
		return
	}
	// Always stop the full process group even if the leader already exited,
	// preventing orphaned child engine processes from surviving.
	memory.StopGroup(mp.Cmd.Process.Pid)
	select {
	case <-mp.Done:
	case <-time.After(1 * time.Second):
	}
	memory.ForgetManagedSlot(mp.SlotRec)
}

func (b *LocalBase) RunCommand(ctx context.Context, model models.ModelSpec, args []string, stdin []byte, onOutput func([]byte)) (string, error) {
	return b.runCommandWithHook(ctx, model, args, stdin, nil, onOutput, nil)
}

func (b *LocalBase) RunCommandWithEnv(ctx context.Context, model models.ModelSpec, args []string, stdin []byte, extraEnv map[string]string, onOutput func([]byte)) (string, error) {
	return b.runCommandWithHook(ctx, model, args, stdin, extraEnv, onOutput, nil)
}

func (b *LocalBase) runCommandWithHook(ctx context.Context, model models.ModelSpec, args []string, stdin []byte, extraEnv map[string]string, onOutput func([]byte), onStart func(pid int) func()) (string, error) {
	env, err := b.Environment(extraEnv)
	if err != nil {
		return "", err
	}
	for _, kv := range env {
		if tmpDir, ok := strings.CutPrefix(kv, "TMPDIR="); ok && tmpDir != "" {
			_ = os.MkdirAll(tmpDir, 0o755)
			break
		}
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			memory.StopGroup(cmd.Process.Pid)
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf bytes.Buffer
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: failed to start %s: %v", model.ID, args[0], err)}
	}
	pid := cmd.Process.Pid
	rec := memory.RegisterManagedSlot(pid, model.ID)
	var untrack func()
	if onStart != nil {
		untrack = onStart(pid)
	}
	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		buf := make([]byte, 4096)
		for {
			n, rErr := pr.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				outBuf.Write(chunk)
				if onOutput != nil {
					onOutput(chunk)
				}
			}
			if rErr != nil {
				break
			}
		}
	}()
	waitErr := cmd.Wait()
	// Always clean up any remaining processes in the group after leader exit.
	memory.StopGroup(pid)
	_ = pw.Close()
	<-doneRead
	_ = pr.Close()
	if untrack != nil {
		untrack()
	}
	memory.ForgetManagedSlot(rec)
	if waitErr != nil {
		diag := FormatStartupLog(outBuf.String())
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: command failed: %v; %s", model.ID, waitErr, diag)}
	}
	return outBuf.String(), nil
}

// --- ManagedHttpAdapter & ChatAdapter ---

type ChatServer struct {
	URL     string
	Alias   string
	Proc    *ManagedProc
	UserDir string
}

var mdnsLocalHostRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*\.local$`)

// IsLoopbackHost reports whether host is a local loopback address or localhost.
func IsLoopbackHost(host string) bool {
	low := strings.ToLower(strings.TrimSpace(host))
	if low == "localhost" {
		return true
	}
	ip := net.ParseIP(low)
	return ip != nil && ip.IsLoopback()
}

// AllowedLocalOrLANHost validates that host is loopback, RFC1918 private IPv4,
// link-local 169.254.0.0/16, or a strict *.local mDNS hostname (blocks public IPs/domains).
func AllowedLocalOrLANHost(host string) bool {
	if host == "" || host != strings.TrimSpace(host) {
		return false
	}
	low := strings.ToLower(host)
	if low == "localhost" || mdnsLocalHostRe.MatchString(low) {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4[0] == 10 || (ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) ||
		(ip4[0] == 192 && ip4[1] == 168) || (ip4[0] == 169 && ip4[1] == 254)
}

func isASCIIPortDigits(p string) bool {
	if p == "" {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}

// LANOrLoopbackOrigin validates a local or RFC1918 LAN origin URL (SSRF protection).
func LANOrLoopbackOrigin(rawURL string, model models.ModelSpec) (string, error) {
	if rawURL == "" || rawURL != strings.TrimSpace(rawURL) {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a loopback or RFC1918 LAN origin", model.ID)}
	}
	raw := rawURL
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 32 || raw[i] == 127 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a loopback or RFC1918 LAN origin", model.ID)}
		}
	}
	if strings.ContainsAny(raw, "@?#") {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must not contain userinfo, query, or fragment", model.ID)}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a loopback or RFC1918 LAN origin", model.ID)}
	}
	if u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url has an invalid host or empty port", model.ID)}
	}
	if u.Path != "" && u.Path != "/" {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must not contain a path", model.ID)}
	}
	host := u.Hostname()
	if !AllowedLocalOrLANHost(host) {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url host %q is not loopback or RFC1918 LAN", model.ID, host)}
	}
	if p := u.Port(); p != "" {
		if !isASCIIPortDigits(p) {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url port %q is invalid", model.ID, p)}
		}
		pv, err := strconv.Atoi(p)
		if err != nil || pv < 1 || pv > 65535 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url port must be in 1..65535", model.ID)}
		}
	}
	return strings.TrimRight(raw, "/"), nil
}

func LoopbackOrigin(rawURL string, model models.ModelSpec) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a loopback origin", model.ID)}
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a loopback origin", model.ID)}
	}
	if u.Path != "" && u.Path != "/" {
		return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a loopback origin", model.ID)}
	}
	if p := u.Port(); p != "" {
		if pv, err := strconv.Atoi(p); err != nil || pv <= 0 {
			return "", &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a loopback origin", model.ID)}
		}
	}
	return strings.TrimRight(rawURL, "/"), nil
}

var (
	sseDoneRe      = regexp.MustCompile(`[\r\n]data: ?\[DONE\](?:\r\n\r\n|\n\n|\r\r)`)
	promptTooLngRe = regexp.MustCompile(`^Prompt too long: (\d+) tokens exceeds max context window of (\d+) tokens$`)
	streamClient   = &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: 300 * time.Second,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
		},
	}
)

type ManagedHTTPBase struct {
	LocalBase
	AdapterName       string
	Modalities        map[models.Modality]bool
	ReadyEndpoint     string
	IncludeStartupLog bool
	HeadersFn         func(model models.ModelSpec, srv *ChatServer) (map[string]string, error)
	ReadyFn           func(ctx context.Context, model models.ModelSpec, srv *ChatServer) (bool, error)

	mu      sync.RWMutex
	servers map[string]*ChatServer
}

func NewManagedHTTPBase(cfg config.StorageConfig, name string, mods ...models.Modality) ManagedHTTPBase {
	m := make(map[models.Modality]bool, len(mods))
	for _, mod := range mods {
		m[mod] = true
	}
	return ManagedHTTPBase{
		LocalBase:         LocalBase{StorageCfg: cfg},
		AdapterName:       name,
		Modalities:        m,
		ReadyEndpoint:     "/health",
		IncludeStartupLog: true,
		servers:           map[string]*ChatServer{},
	}
}

func (a *ManagedHTTPBase) Name() string                                  { return a.AdapterName }
func (a *ManagedHTTPBase) SupportedModalities() map[models.Modality]bool { return a.Modalities }

func (a *ManagedHTTPBase) getServer(modelID string) *ChatServer {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.servers[modelID]
}

func (a *ManagedHTTPBase) setServer(modelID string, srv *ChatServer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.servers[modelID] = srv
}

func (a *ManagedHTTPBase) delServer(modelID string) *ChatServer {
	a.mu.Lock()
	defer a.mu.Unlock()
	srv := a.servers[modelID]
	delete(a.servers, modelID)
	return srv
}

func (a *ManagedHTTPBase) headers(model models.ModelSpec, srv *ChatServer) (map[string]string, error) {
	if a.HeadersFn != nil {
		return a.HeadersFn(model, srv)
	}
	return map[string]string{}, nil
}

func (a *ManagedHTTPBase) ready(ctx context.Context, model models.ModelSpec, srv *ChatServer) (bool, error) {
	if a.ReadyFn != nil {
		return a.ReadyFn(ctx, model, srv)
	}
	if srv.Proc != nil {
		if exited, _ := srv.Proc.Exited(); exited {
			return false, nil
		}
	}
	hdrs, err := a.headers(model, srv)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+a.ReadyEndpoint, nil)
	if err != nil {
		return false, nil
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := memory.LoopbackClient(2 * time.Second).Do(req)
	if err != nil {
		return false, nil
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300, nil
}

func (a *ManagedHTTPBase) WaitReady(ctx context.Context, model models.ModelSpec, srv *ChatServer) error {
	timeoutSec := 180.0
	if raw, ok := model.EngineConfig["startup_timeout"].(float64); ok && raw > 0 {
		timeoutSec = raw
	} else if raw, ok := model.EngineConfig["startup_timeout"].(int); ok && raw > 0 {
		timeoutSec = float64(raw)
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
	defer cancel()
	for {
		ok, err := a.ready(waitCtx, model, srv)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if srv.Proc != nil {
			if exited, code := srv.Proc.Exited(); exited {
				return &models.AdapterOperationError{Msg: fmt.Sprintf("process exited %d", code)}
			}
		}
		select {
		case <-waitCtx.Done():
			return &models.AdapterOperationError{Msg: "readiness probe timed out"}
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (a *ManagedHTTPBase) StartManaged(ctx context.Context, model models.ModelSpec, srv *ChatServer, args []string, cwd string, extraEnv map[string]string) error {
	logsDir, err := a.OutputDirectory("logs")
	if err != nil {
		return err
	}
	portPart := srv.URL
	if idx := strings.LastIndex(srv.URL, ":"); idx >= 0 {
		portPart = srv.URL[idx+1:]
	}
	logPath := filepath.Join(logsDir, fmt.Sprintf("%s-%s-%s.log", a.AdapterName, portPart, uuid.New().String()))
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: could not open log %s: %v", model.ID, logPath, err)}
	}
	proc, err := a.Spawn(args, model.ID, cwd, extraEnv, logFile, logFile)
	_ = logFile.Close()
	if err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s at %s: %v", model.ID, a.AdapterName, srv.URL, err)}
	}
	srv.Proc = proc
	if err := a.WaitReady(ctx, model, srv); err != nil {
		TerminateProc(proc)
		diag := ""
		if a.IncludeStartupLog {
			if raw, rErr := os.ReadFile(logPath); rErr == nil {
				diag = FormatStartupLog(string(raw))
			}
		}
		safeLogPath := SanitizeStartupLog(logPath)
		if diag != "" {
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s at %s: %v; log=%s; %s", model.ID, a.AdapterName, srv.URL, err, safeLogPath, diag)}
		}
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s at %s: %v; log=%s", model.ID, a.AdapterName, srv.URL, err, safeLogPath)}
	}
	a.setServer(model.ID, srv)
	return nil
}

func (a *ManagedHTTPBase) Stop(_ context.Context, model models.ModelSpec) error {
	if srv := a.delServer(model.ID); srv != nil && srv.Proc != nil {
		TerminateProc(srv.Proc)
	}
	return nil
}

func (a *ManagedHTTPBase) Health(ctx context.Context, model models.ModelSpec) bool {
	srv := a.getServer(model.ID)
	if srv == nil {
		return false
	}
	ok, err := a.ready(ctx, model, srv)
	return err == nil && ok
}

func (a *ManagedHTTPBase) ActiveHTTPPort(model models.ModelSpec) *int {
	srv := a.getServer(model.ID)
	if srv == nil {
		return nil
	}
	if srv.Proc != nil {
		if exited, _ := srv.Proc.Exited(); exited {
			return nil
		}
	}
	u, err := url.Parse(srv.URL)
	if err != nil || !IsLoopbackHost(u.Hostname()) {
		return nil
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if p := u.Port(); p != "" {
		if pv, err := strconv.Atoi(p); err == nil {
			port = pv
		}
	}
	return &port
}

func (a *ManagedHTTPBase) requestModel(model models.ModelSpec, req models.InvokeRequest, srv *ChatServer) string {
	if model.Engine == "splash" {
		managed, _ := model.EngineConfig["managed"].(bool)
		if !managed && req.ChatAlias != "" {
			for _, alias := range model.ClientAliases() {
				if alias == req.ChatAlias {
					return req.ChatAlias
				}
			}
		}
	}
	return srv.Alias
}

func (a *ManagedHTTPBase) chatError(model models.ModelSpec, resp *http.Response) error {
	if resp.StatusCode == 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var data map[string]any
		if json.Unmarshal(raw, &data) == nil {
			detail := ""
			if errObj, ok := data["error"].(map[string]any); ok {
				detail, _ = errObj["message"].(string)
			} else if d, ok := data["detail"].(string); ok {
				detail = d
			}
			if m := promptTooLngRe.FindStringSubmatch(detail); len(m) == 3 {
				return &models.ContextLengthExceeded{
					Msg: fmt.Sprintf("%s: input exceeds the context window (%s > %s tokens). 请压缩对话和工具结果，为回复预留空间后重试。",
						model.ID, m[1], m[2]),
					UpstreamStatus: 400,
				}
			}
		}
	}
	return &models.AdapterOperationError{
		Msg:            fmt.Sprintf("%s: %s chat returned HTTP %d", model.ID, a.AdapterName, resp.StatusCode),
		UpstreamStatus: resp.StatusCode,
	}
}

func (a *ManagedHTTPBase) Invoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest, progress ProgressCallback) (models.InvokeResult, error) {
	srv := a.getServer(model.ID)
	if srv == nil {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s model is not loaded", model.ID, a.AdapterName)}
	}
	payload := make(map[string]any, len(req.Payload)+1)
	for k, v := range req.Payload {
		payload[k] = v
	}
	payload["model"] = a.requestModel(model, req, srv)
	if st, ok := payload["stream"].(bool); ok && st {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: use the streaming chat endpoint", model.ID)}
	}
	if progress != nil {
		ph := "generating"
		progress(nil, &ph)
	}
	hdrs, err := a.headers(model, srv)
	if err != nil {
		return models.InvokeResult{}, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return models.InvokeResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return models.InvokeResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range hdrs {
		httpReq.Header.Set(k, v)
	}
	resp, err := memory.LoopbackClient(300 * time.Second).Do(httpReq)
	if err != nil {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s chat failed at %s", model.ID, a.AdapterName, srv.URL)}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return models.InvokeResult{}, a.chatError(model, resp)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return models.InvokeResult{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s chat returned invalid JSON", model.ID, a.AdapterName)}
	}
	return models.InvokeResult{Data: out}, nil
}

func (a *ManagedHTTPBase) StreamInvoke(ctx context.Context, model models.ModelSpec, req models.InvokeRequest) (*StreamBody, error) {
	srv := a.getServer(model.ID)
	if srv == nil {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s model is not loaded", model.ID, a.AdapterName)}
	}
	payload := make(map[string]any, len(req.Payload)+2)
	for k, v := range req.Payload {
		payload[k] = v
	}
	payload["model"] = a.requestModel(model, req, srv)
	payload["stream"] = true
	hdrs, err := a.headers(model, srv)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for k, v := range hdrs {
		httpReq.Header.Set(k, v)
	}
	resp, err := streamClient.Do(httpReq)
	if err != nil {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s stream failed at %s", model.ID, a.AdapterName, srv.URL)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := a.chatError(model, resp)
		_ = resp.Body.Close()
		return nil, err
	}
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if ct != "text/event-stream" {
		_ = resp.Body.Close()
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s returned a non-SSE chat response", model.ID, a.AdapterName)}
	}

	ch := make(chan []byte, 16)
	done := make(chan struct{})
	var closeOnce sync.Once
	closeStream := func() error {
		var err error
		closeOnce.Do(func() {
			close(done)
			err = resp.Body.Close()
		})
		return err
	}
	var streamErr error
	var errMu sync.Mutex
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		buf := make([]byte, 4096)
		tail := []byte("\n")
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			default:
			}
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				window := append(append([]byte(nil), tail...), chunk...)
				if loc := sseDoneRe.FindIndex(window); loc != nil {
					end := loc[1] - len(tail)
					if end > 0 && end <= len(chunk) {
						select {
						case ch <- chunk[:end]:
						case <-ctx.Done():
						case <-done:
						}
					}
					return
				}
				if len(window) > 20 {
					tail = window[len(window)-20:]
				} else {
					tail = window
				}
				select {
				case ch <- chunk:
				case <-ctx.Done():
					return
				case <-done:
					return
				}
			}
			if rErr != nil {
				select {
				case <-done:
					return
				default:
				}
				errMu.Lock()
				if errors.Is(rErr, io.EOF) {
					streamErr = &models.IncompleteStreamError{Msg: "Upstream SSE stream ended before [DONE]"}
				} else {
					streamErr = rErr
				}
				errMu.Unlock()
				return
			}
		}
	}()

	return &StreamBody{
		Chunks: ch,
		Err: func() error {
			errMu.Lock()
			defer errMu.Unlock()
			return streamErr
		},
		Close: closeStream,
	}, nil
}

// --- CommandAdapter Base ---

type CommandBase struct {
	LocalBase
	AdapterName string
	Modalities  map[models.Modality]bool
	mu          sync.RWMutex
	loaded      map[string]bool
	activePIDs  map[string]map[int]context.CancelFunc
}

func NewCommandBase(cfg config.StorageConfig, name string, mods ...models.Modality) CommandBase {
	m := make(map[models.Modality]bool, len(mods))
	for _, mod := range mods {
		m[mod] = true
	}
	return CommandBase{
		LocalBase:   LocalBase{StorageCfg: cfg},
		AdapterName: name,
		Modalities:  m,
		loaded:      map[string]bool{},
		activePIDs:  map[string]map[int]context.CancelFunc{},
	}
}

func (c *CommandBase) Name() string                                  { return c.AdapterName }
func (c *CommandBase) SupportedModalities() map[models.Modality]bool { return c.Modalities }
func (c *CommandBase) ActiveHTTPPort(models.ModelSpec) *int          { return nil }

func (c *CommandBase) RunCommand(ctx context.Context, model models.ModelSpec, args []string, stdin []byte, onOutput func([]byte)) (string, error) {
	return c.RunCommandWithEnv(ctx, model, args, stdin, nil, onOutput)
}

func (c *CommandBase) RunCommandWithEnv(ctx context.Context, model models.ModelSpec, args []string, stdin []byte, extraEnv map[string]string, onOutput func([]byte)) (string, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	return c.LocalBase.runCommandWithHook(runCtx, model, args, stdin, extraEnv, onOutput, func(pid int) func() {
		c.mu.Lock()
		if c.activePIDs[model.ID] == nil {
			c.activePIDs[model.ID] = map[int]context.CancelFunc{}
		}
		c.activePIDs[model.ID][pid] = cancel
		c.mu.Unlock()
		return func() {
			c.mu.Lock()
			if m := c.activePIDs[model.ID]; m != nil {
				delete(m, pid)
				if len(m) == 0 {
					delete(c.activePIDs, model.ID)
				}
			}
			c.mu.Unlock()
		}
	})
}

func (c *CommandBase) Start(_ context.Context, model models.ModelSpec) error {
	if _, err := c.Environment(nil); err != nil {
		return err
	}
	if _, err := os.Stat(model.ExpandedPath()); err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: model path not found: %s", model.ID, model.Path)}
	}
	c.mu.Lock()
	c.loaded[model.ID] = true
	c.mu.Unlock()
	return nil
}

func (c *CommandBase) Stop(_ context.Context, model models.ModelSpec) error {
	c.mu.Lock()
	delete(c.loaded, model.ID)
	pids := make([]int, 0, len(c.activePIDs[model.ID]))
	var cancels []context.CancelFunc
	for pid, cancel := range c.activePIDs[model.ID] {
		pids = append(pids, pid)
		cancels = append(cancels, cancel)
	}
	delete(c.activePIDs, model.ID)
	c.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	for _, pid := range pids {
		memory.StopGroup(pid)
	}
	return nil
}

func (c *CommandBase) Health(_ context.Context, model models.ModelSpec) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.loaded[model.ID]
}

func (c *CommandBase) StreamInvoke(context.Context, models.ModelSpec, models.InvokeRequest) (*StreamBody, error) {
	return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s does not support streaming", c.AdapterName)}
}
