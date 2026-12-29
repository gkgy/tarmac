package adapters

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

const (
	defaultRemoteStartupTimeoutSec = 120.0
	defaultWoLTimeoutSec           = 45.0
	maxWoLTimeoutSec               = 180.0
	defaultWoLProbePort            = 22
	defaultWoLBroadcast            = "255.255.255.255:9"
	defaultRemoteProbeTimeout      = 1500 * time.Millisecond
	defaultRemoteHealthTimeout     = 2 * time.Second
	defaultWoLPollInterval         = 500 * time.Millisecond
	defaultWoLRetryInterval        = 2500 * time.Millisecond
	defaultRemoteHealthPoll        = 250 * time.Millisecond
	wolMagicPacketLen              = 102
)

var (
	sshHostRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	envVarKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	tarmacPIDRe = regexp.MustCompile(`(?m)^TARMAC_PID=(\d+)\s*$`)
)

// RemoteStartConfig holds validated structured launch configuration for remote llama-server.
type RemoteStartConfig struct {
	Executable string
	Args       []string
	Workdir    string
	LogFile    string
	PIDFile    string
	OS         string // "windows" or "posix"
	Env        map[string]string
}

// RemoteLlamaConfig holds validated engine_config parameters for a LAN/remote llama_cpp slot.
type RemoteLlamaConfig struct {
	BaseURL          string
	Host             string
	Port             int
	Alias            string
	StartupTimeout   time.Duration
	WoLMAC           string
	WoLMACBytes      [6]byte
	HasWoL           bool
	WoLBroadcast     string
	WoLTimeout       time.Duration
	WoLProbePort     int
	SSHHost          string
	RemoteStart      *RemoteStartConfig
	RemoteStopOnIdle bool
}

type remoteLlamaState struct {
	Config          RemoteLlamaConfig
	RemotePID       int
	StartedByTarmac bool
}

type remoteStartFlight struct {
	done    chan struct{}
	err     error
	waiters int
	cancel  context.CancelFunc
}

func configFloat(raw any) (float64, bool) {
	switch v := raw.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func configInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || float64(int(v)) != v {
			return 0, false
		}
		return int(v), true
	default:
		return 0, false
	}
}

// ParseMACAddress strictly parses XX:XX:XX:XX:XX:XX or XX-XX-XX-XX-XX-XX (6 hex bytes).
func ParseMACAddress(raw string) ([6]byte, error) {
	var out [6]byte
	s := strings.TrimSpace(raw)
	if len(s) != 17 || s != raw || hasASCIIControl(s) {
		return out, fmt.Errorf("invalid MAC address %q: expected XX:XX:XX:XX:XX:XX or XX-XX-XX-XX-XX-XX", raw)
	}
	sep := s[2]
	if sep != ':' && sep != '-' {
		return out, fmt.Errorf("invalid MAC address %q: unsupported separator", raw)
	}
	parts := strings.Split(s, string(sep))
	if len(parts) != 6 {
		return out, fmt.Errorf("invalid MAC address %q: expected 6 octets", raw)
	}
	allZero := true
	allFF := true
	for i, part := range parts {
		if len(part) != 2 {
			return out, fmt.Errorf("invalid MAC address %q: invalid octet %q", raw, part)
		}
		b, err := hex.DecodeString(part)
		if err != nil || len(b) != 1 {
			return out, fmt.Errorf("invalid MAC address %q: invalid hex octet %q", raw, part)
		}
		out[i] = b[0]
		if b[0] != 0x00 {
			allZero = false
		}
		if b[0] != 0xFF {
			allFF = false
		}
	}
	if allZero || allFF {
		return [6]byte{}, fmt.Errorf("invalid MAC address %q: must be a unicast NIC address", raw)
	}
	return out, nil
}

// BuildWoLMagicPacket constructs a standard 102-byte Wake-on-LAN magic packet
// (6 bytes of 0xFF followed by 16 repetitions of the 6-byte target MAC).
func BuildWoLMagicPacket(mac [6]byte) []byte {
	pkt := make([]byte, wolMagicPacketLen)
	for i := 0; i < 6; i++ {
		pkt[i] = 0xFF
	}
	for i := 0; i < 16; i++ {
		copy(pkt[6+i*6:], mac[:])
	}
	return pkt
}

// ValidateWoLBroadcast validates a WoL UDP broadcast target (IPv4 broadcast or RFC1918/LAN + port 1..65535).
func ValidateWoLBroadcast(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultWoLBroadcast, nil
	}
	if s != raw || hasASCIIControl(s) || strings.ContainsAny(s, " \t[]") {
		return "", fmt.Errorf("invalid wol_broadcast %q", raw)
	}
	host := s
	portStr := "9"
	if strings.Contains(s, ":") {
		h, p, err := net.SplitHostPort(s)
		if err != nil || p == "" {
			return "", fmt.Errorf("invalid wol_broadcast %q: expected ipv4:port", raw)
		}
		host = h
		portStr = p
	}
	if !isASCIIPortDigits(portStr) {
		return "", fmt.Errorf("invalid wol_broadcast port in %q", raw)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid wol_broadcast port in %q: must be 1..65535", raw)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", fmt.Errorf("invalid wol_broadcast host %q: must be an IPv4 address", host)
	}
	ip4 := ip.To4()
	if ip4 == nil || ip4.String() != host {
		return "", fmt.Errorf("invalid wol_broadcast host %q: must be canonical IPv4", host)
	}
	isGlobalBroadcast := ip4[0] == 255 && ip4[1] == 255 && ip4[2] == 255 && ip4[3] == 255
	isRFC1918 := ip4[0] == 10 || (ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) || (ip4[0] == 192 && ip4[1] == 168)
	isLinkLocal := ip4[0] == 169 && ip4[1] == 254
	isLoopback := ip4[0] == 127
	if !isGlobalBroadcast && !isRFC1918 && !isLinkLocal && !isLoopback {
		return "", fmt.Errorf("wol_broadcast host %q must be 255.255.255.255 or an RFC1918/LAN IPv4 address", host)
	}
	return fmt.Sprintf("%s:%d", host, port), nil
}

// ValidateSSHHost strictly validates an SSH host alias or LAN IP to prevent option/shell injection.
func ValidateSSHHost(raw string) (string, error) {
	if raw == "" || raw != strings.TrimSpace(raw) || hasASCIIControl(raw) {
		return "", fmt.Errorf("invalid ssh_host %q", raw)
	}
	if !sshHostRe.MatchString(raw) {
		return "", fmt.Errorf("invalid ssh_host %q: allowed pattern is [A-Za-z0-9][A-Za-z0-9._-]*", raw)
	}
	if ip := net.ParseIP(raw); ip != nil && !AllowedLocalOrLANHost(raw) {
		return "", fmt.Errorf("ssh_host IP %q must be loopback or RFC1918 LAN", raw)
	}
	return raw, nil
}

// BuildSSHArgs builds fixed, hardened ssh CLI arguments (no shell invocation).
func BuildSSHArgs(sshHost, remoteCmd string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		"-o", "StrictHostKeyChecking=accept-new",
		"--",
		sshHost,
		remoteCmd,
	}
}

func inferRemoteOS(executable, explicitOS string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(explicitOS))
	switch norm {
	case "":
		lowExe := strings.ToLower(executable)
		if strings.HasSuffix(lowExe, ".exe") || strings.Contains(executable, `\`) ||
			(len(executable) >= 2 && executable[1] == ':') {
			return "windows", nil
		}
		return "posix", nil
	case "windows", "win", "win32":
		return "windows", nil
	case "posix", "linux", "darwin", "macos", "unix":
		return "posix", nil
	default:
		return "", fmt.Errorf("unsupported remote_start.os %q (expected windows or posix)", explicitOS)
	}
}

func parseRemoteStartConfig(modelID string, raw any) (*RemoteStartConfig, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start must be a structured map with executable/args", modelID)}
	}
	exeRaw, ok := m["executable"].(string)
	if !ok || strings.TrimSpace(exeRaw) == "" || hasASCIIControl(exeRaw) {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start.executable must be a non-empty string without control characters", modelID)}
	}
	cfg := &RemoteStartConfig{
		Executable: strings.TrimSpace(exeRaw),
	}
	if rawArgs, exists := m["args"]; exists && rawArgs != nil {
		switch items := rawArgs.(type) {
		case []string:
			for i, s := range items {
				if hasASCIIControl(s) {
					return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start.args[%d] contains control characters", modelID, i)}
				}
				cfg.Args = append(cfg.Args, s)
			}
		case []any:
			for i, item := range items {
				s, ok := item.(string)
				if !ok || hasASCIIControl(s) {
					return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start.args[%d] must be a string without control characters", modelID, i)}
				}
				cfg.Args = append(cfg.Args, s)
			}
		default:
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start.args must be a list of strings", modelID)}
		}
	}
	for _, pair := range []struct {
		key string
		dst *string
	}{
		{"workdir", &cfg.Workdir},
		{"log_file", &cfg.LogFile},
		{"pid_file", &cfg.PIDFile},
	} {
		if rawVal, exists := m[pair.key]; exists && rawVal != nil {
			s, ok := rawVal.(string)
			if !ok || hasASCIIControl(s) {
				return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start.%s must be a string without control characters", modelID, pair.key)}
			}
			*pair.dst = strings.TrimSpace(s)
		}
	}
	explicitOS := ""
	if rawOS, exists := m["os"]; exists && rawOS != nil {
		s, ok := rawOS.(string)
		if !ok || hasASCIIControl(s) {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start.os must be a string", modelID)}
		}
		explicitOS = s
	}
	ros, err := inferRemoteOS(cfg.Executable, explicitOS)
	if err != nil {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %v", modelID, err)}
	}
	cfg.OS = ros

	if rawEnv, exists := m["env"]; exists && rawEnv != nil {
		envMap := map[string]string{}
		switch em := rawEnv.(type) {
		case map[string]string:
			for k, v := range em {
				if !envVarKeyRe.MatchString(k) || hasASCIIControl(v) {
					return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid remote_start.env entry %q", modelID, k)}
				}
				envMap[k] = v
			}
		case map[string]any:
			for k, rv := range em {
				v, ok := rv.(string)
				if !envVarKeyRe.MatchString(k) || !ok || hasASCIIControl(v) {
					return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid remote_start.env entry %q", modelID, k)}
				}
				envMap[k] = v
			}
		default:
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_start.env must be a string map", modelID)}
		}
		if len(envMap) > 0 {
			cfg.Env = envMap
		}
	}
	return cfg, nil
}

// ParseRemoteLlamaConfig parses and strictly validates all remote/WoL engine_config fields.
func ParseRemoteLlamaConfig(model models.ModelSpec) (*RemoteLlamaConfig, error) {
	rawBase, exists := model.EngineConfig["base_url"]
	if !exists || rawBase == nil {
		return nil, nil
	}
	baseStr, ok := rawBase.(string)
	if !ok {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: base_url must be a string", model.ID)}
	}
	if strings.TrimSpace(baseStr) == "" {
		return nil, nil
	}
	origin, err := LANOrLoopbackOrigin(baseStr, model)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(origin)
	if err != nil {
		return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: invalid base_url: %v", model.ID, err)}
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
	alias := model.ID
	if rawAlias, exists := model.EngineConfig["alias"]; exists && rawAlias != nil {
		s, ok := rawAlias.(string)
		if !ok || strings.TrimSpace(s) == "" || hasASCIIControl(s) {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: alias must be a non-empty string without control characters", model.ID)}
		}
		alias = strings.TrimSpace(s)
	}
	startupSec := defaultRemoteStartupTimeoutSec
	if rawTimeout, exists := model.EngineConfig["startup_timeout"]; exists && rawTimeout != nil {
		v, ok := configFloat(rawTimeout)
		if !ok || v <= 0 {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: startup_timeout must be a positive number", model.ID)}
		}
		startupSec = v
	}

	cfg := &RemoteLlamaConfig{
		BaseURL:        origin,
		Host:           u.Hostname(),
		Port:           port,
		Alias:          alias,
		StartupTimeout: time.Duration(startupSec * float64(time.Second)),
		WoLBroadcast:   defaultWoLBroadcast,
		WoLTimeout:     time.Duration(defaultWoLTimeoutSec * float64(time.Second)),
		WoLProbePort:   defaultWoLProbePort,
	}

	if rawMAC, exists := model.EngineConfig["wol_mac"]; exists && rawMAC != nil {
		s, ok := rawMAC.(string)
		if !ok {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: wol_mac must be a string", model.ID)}
		}
		if strings.TrimSpace(s) != "" {
			macBytes, err := ParseMACAddress(s)
			if err != nil {
				return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %v", model.ID, err)}
			}
			cfg.WoLMAC = s
			cfg.WoLMACBytes = macBytes
			cfg.HasWoL = true
		}
	}

	if rawBcast, exists := model.EngineConfig["wol_broadcast"]; exists && rawBcast != nil {
		s, ok := rawBcast.(string)
		if !ok {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: wol_broadcast must be a string", model.ID)}
		}
		bcast, err := ValidateWoLBroadcast(s)
		if err != nil {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %v", model.ID, err)}
		}
		cfg.WoLBroadcast = bcast
	}

	if rawWoLTimeout, exists := model.EngineConfig["wol_timeout_sec"]; exists && rawWoLTimeout != nil {
		v, ok := configFloat(rawWoLTimeout)
		if !ok || v <= 0 {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: wol_timeout_sec must be a positive number", model.ID)}
		}
		if v > maxWoLTimeoutSec {
			v = maxWoLTimeoutSec
		}
		cfg.WoLTimeout = time.Duration(v * float64(time.Second))
	}

	if rawProbePort, exists := model.EngineConfig["wol_probe_port"]; exists && rawProbePort != nil {
		p, ok := configInt(rawProbePort)
		if !ok || p < 1 || p > 65535 {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: wol_probe_port must be an integer in 1..65535", model.ID)}
		}
		cfg.WoLProbePort = p
	}

	if rawSSH, exists := model.EngineConfig["ssh_host"]; exists && rawSSH != nil {
		s, ok := rawSSH.(string)
		if !ok {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: ssh_host must be a string", model.ID)}
		}
		if s != "" {
			host, err := ValidateSSHHost(s)
			if err != nil {
				return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %v", model.ID, err)}
			}
			cfg.SSHHost = host
		}
	}

	if rawStart, exists := model.EngineConfig["remote_start"]; exists && rawStart != nil {
		rs, err := parseRemoteStartConfig(model.ID, rawStart)
		if err != nil {
			return nil, err
		}
		cfg.RemoteStart = rs
	}

	if rawStop, exists := model.EngineConfig["remote_stop_on_idle"]; exists && rawStop != nil {
		b, ok := rawStop.(bool)
		if !ok {
			return nil, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote_stop_on_idle must be a boolean", model.ID)}
		}
		cfg.RemoteStopOnIdle = b
	} else {
		cfg.RemoteStopOnIdle = cfg.SSHHost != "" && cfg.RemoteStart != nil
	}

	return cfg, nil
}

// ValidateRemoteLlamaConfig validates a remote llama_cpp model spec without performing network I/O.
func ValidateRemoteLlamaConfig(model models.ModelSpec) error {
	_, err := ParseRemoteLlamaConfig(model)
	return err
}

// --- Zero-Injection Remote Command Builders ---

func encodeUTF16LEBase64(script string) string {
	u16 := utf16.Encode([]rune(script))
	raw := make([]byte, len(u16)*2)
	for i, v := range u16 {
		raw[i*2] = byte(v)
		raw[i*2+1] = byte(v >> 8)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// windowsQuoteArg quotes a single argument according to Windows CommandLineToArgvW rules.
func windowsQuoteArg(arg string) string {
	if arg == "" {
		return `""`
	}
	needsQuote := false
	for i := 0; i < len(arg); i++ {
		if arg[i] == ' ' || arg[i] == '\t' || arg[i] == '"' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return arg
	}
	var sb strings.Builder
	sb.WriteByte('"')
	slashes := 0
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '\\':
			slashes++
		case '"':
			for j := 0; j < slashes*2+1; j++ {
				sb.WriteByte('\\')
			}
			sb.WriteByte('"')
			slashes = 0
		default:
			for j := 0; j < slashes; j++ {
				sb.WriteByte('\\')
			}
			slashes = 0
			sb.WriteByte(arg[i])
		}
	}
	for j := 0; j < slashes*2; j++ {
		sb.WriteByte('\\')
	}
	sb.WriteByte('"')
	return sb.String()
}

func windowsJoinArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = windowsQuoteArg(a)
	}
	return strings.Join(quoted, " ")
}

func expectedRemoteProcessName(executable string) string {
	// Normalize both Windows backslashes and POSIX slashes.
	norm := strings.ReplaceAll(strings.TrimSpace(executable), `\`, "/")
	base := path.Base(norm)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	low := strings.ToLower(base)
	return strings.TrimSuffix(low, ".exe")
}

func hasLogFileFlag(args []string) bool {
	for _, a := range args {
		if a == "--log-file" || strings.HasPrefix(a, "--log-file=") {
			return true
		}
	}
	return false
}

// BuildWindowsStartCommand generates a zero-injection powershell.exe -EncodedCommand invocation
// that launches the target executable directly via WMI/CIM Win32_Process.Create (escaping
// Windows OpenSSH's session Job Object so the process survives SSH disconnect with zero temp
// scripts, sub-second return, and command length well below cmd.exe's 8191-char limit).
func BuildWindowsStartCommand(cfg RemoteStartConfig) (string, error) {
	launchArgs := append([]string(nil), cfg.Args...)
	if cfg.LogFile != "" && expectedRemoteProcessName(cfg.Executable) == "llama-server" && !hasLogFileFlag(launchArgs) {
		launchArgs = append(launchArgs, "--log-file", cfg.LogFile)
	}
	cmdLine := windowsQuoteArg(cfg.Executable)
	if joined := windowsJoinArgs(launchArgs); joined != "" {
		cmdLine += " " + joined
	}
	payload := map[string]any{
		"command_line": cmdLine,
		"workdir":      cfg.Workdir,
		"log_file":     cfg.LogFile,
		"pid_file":     cfg.PIDFile,
		"env":          cfg.Env,
	}
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	b64JSON := base64.StdEncoding.EncodeToString(jsonBytes)

	outerScript := fmt.Sprintf(`$ProgressPreference='SilentlyContinue';$ErrorActionPreference='Stop'
$c=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))|ConvertFrom-Json
foreach($f in @($c.log_file,$c.pid_file)){if($f){$d=Split-Path $f;if($d -and -not (Test-Path -LiteralPath $d)){New-Item -ItemType Directory -Path $d -Force|Out-Null}}}
$siProps=@{ShowWindow=[uint16]0}
if($c.env){
  $envMap=@{}
  foreach($e in [Environment]::GetEnvironmentVariables().GetEnumerator()){$envMap[[string]$e.Key]=[string]$e.Value}
  foreach($pr in $c.env.PSObject.Properties){$envMap[$pr.Name]=[string]$pr.Value}
  $siProps['EnvironmentVariables']=[string[]]@($envMap.GetEnumerator()|ForEach-Object{"$($_.Key)=$($_.Value)"})
}
$si=New-CimInstance -ClassName Win32_ProcessStartup -Property $siProps -ClientOnly
$a=@{CommandLine=[string]$c.command_line;ProcessStartupInformation=$si}
if($c.workdir){$a['CurrentDirectory']=[string]$c.workdir}
$res=Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments $a
if($res.ReturnValue -ne 0){throw ('Win32_Process.Create failed rv='+$res.ReturnValue)}
if($c.pid_file){[IO.File]::WriteAllText([string]$c.pid_file,[string]$res.ProcessId)}
Write-Output ('TARMAC_PID='+$res.ProcessId)
`, b64JSON)
	return "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand " + encodeUTF16LEBase64(outerScript), nil
}

// BuildWindowsStopCommand generates a zero-injection powershell.exe -EncodedCommand invocation
// that stops only the exact recorded PID (or exact port listener) after verifying process name.
func BuildWindowsStopCommand(pid int, pidFile string, port int, expectedName string) (string, error) {
	payload := map[string]any{
		"pid":           pid,
		"pid_file":      pidFile,
		"port":          port,
		"expected_name": strings.ToLower(strings.TrimSuffix(strings.TrimSpace(expectedName), ".exe")),
	}
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	b64JSON := base64.StdEncoding.EncodeToString(jsonBytes)
	script := fmt.Sprintf(`$ProgressPreference = 'SilentlyContinue'
$ErrorActionPreference = 'SilentlyContinue'
$cfg = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s')) | ConvertFrom-Json
$expected = [string]$cfg.expected_name
$targetPid = [int]$cfg.pid
if ($targetPid -le 0 -and $cfg.pid_file -and (Test-Path -LiteralPath ([string]$cfg.pid_file))) {
  $raw = (Get-Content -LiteralPath ([string]$cfg.pid_file) -Raw).Trim()
  [void][int]::TryParse($raw, [ref]$targetPid)
}
if ($targetPid -gt 0) {
  $candProc = Get-Process -Id $targetPid -ErrorAction SilentlyContinue
  if (-not $candProc -or ($expected -and ($candProc.ProcessName.ToLowerInvariant() -ne $expected))) {
    $targetPid = 0
  }
}
if ($targetPid -le 0 -and [int]$cfg.port -gt 0 -and $expected) {
  $conns = Get-NetTCPConnection -LocalPort ([int]$cfg.port) -State Listen -ErrorAction SilentlyContinue
  foreach ($c in $conns) {
    $cand = Get-Process -Id $c.OwningProcess -ErrorAction SilentlyContinue
    if ($cand -and ($cand.ProcessName.ToLowerInvariant() -eq $expected)) {
      $targetPid = [int]$cand.Id
      break
    }
  }
}
if ($targetPid -gt 0) {
  $proc = Get-Process -Id $targetPid -ErrorAction SilentlyContinue
  if ($proc) {
    $pname = $proc.ProcessName.ToLowerInvariant()
    if (-not $expected -or $pname -eq $expected) {
      Stop-Process -Id $targetPid -ErrorAction SilentlyContinue
      $deadline = (Get-Date).AddSeconds(5)
      while ((Get-Date) -lt $deadline) {
        if (-not (Get-Process -Id $targetPid -ErrorAction SilentlyContinue)) { break }
        Start-Sleep -Milliseconds 200
      }
      if (Get-Process -Id $targetPid -ErrorAction SilentlyContinue) {
        Stop-Process -Id $targetPid -Force -ErrorAction SilentlyContinue
      }
    }
  }
}
if ($cfg.pid_file -and (Test-Path -LiteralPath ([string]$cfg.pid_file))) {
  Remove-Item -LiteralPath ([string]$cfg.pid_file) -Force -ErrorAction SilentlyContinue
}
Write-Output 'TARMAC_STOP_OK'
`, b64JSON)
	return "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand " + encodeUTF16LEBase64(script), nil
}

func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// BuildPOSIXStartCommand generates a POSIX sh command with strict single-quoting for all parameters.
func BuildPOSIXStartCommand(cfg RemoteStartConfig) (string, error) {
	var parts []string
	parts = append(parts, "set -e")
	if len(cfg.Env) > 0 {
		keys := make([]string, 0, len(cfg.Env))
		for k := range cfg.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("export %s=%s", k, posixSingleQuote(cfg.Env[k])))
		}
	}
	if cfg.Workdir != "" {
		parts = append(parts, "cd "+posixSingleQuote(cfg.Workdir))
	}
	logTarget := "/dev/null"
	if cfg.LogFile != "" {
		logTarget = cfg.LogFile
		if logDir := path.Dir(cfg.LogFile); logDir != "" && logDir != "." && logDir != "/" {
			parts = append(parts, "mkdir -p "+posixSingleQuote(logDir))
		}
	}
	if cfg.PIDFile != "" {
		if pidDir := path.Dir(cfg.PIDFile); pidDir != "" && pidDir != "." && pidDir != "/" {
			parts = append(parts, "mkdir -p "+posixSingleQuote(pidDir))
		}
	}
	cmdParts := make([]string, 0, 1+len(cfg.Args))
	cmdParts = append(cmdParts, posixSingleQuote(cfg.Executable))
	for _, a := range cfg.Args {
		cmdParts = append(cmdParts, posixSingleQuote(a))
	}
	parts = append(parts, fmt.Sprintf("nohup %s >%s 2>&1 </dev/null & pid=$!", strings.Join(cmdParts, " "), posixSingleQuote(logTarget)))
	if cfg.PIDFile != "" {
		parts = append(parts, fmt.Sprintf("printf '%%s' \"$pid\" > %s", posixSingleQuote(cfg.PIDFile)))
	}
	parts = append(parts, `printf 'TARMAC_PID=%s\n' "$pid"`)
	return "sh -c " + posixSingleQuote(strings.Join(parts, "; ")), nil
}

// BuildPOSIXStopCommand generates a POSIX sh command that verifies process name before terminating PID.
func BuildPOSIXStopCommand(pid int, pidFile string, port int, expectedName string) (string, error) {
	exp := strings.ToLower(strings.TrimSpace(expectedName))
	script := fmt.Sprintf(`pid=%d
pid_file=%s
port=%d
expected=%s
if [ "$pid" -le 0 ] && [ -n "$pid_file" ] && [ -f "$pid_file" ]; then
  raw=$(tr -dc '0-9' < "$pid_file")
  if [ -n "$raw" ]; then pid="$raw"; fi
fi
if [ "$pid" -gt 0 ]; then
  if ! kill -0 "$pid" 2>/dev/null; then
    pid=0
  elif [ -n "$expected" ]; then
    comm=$(ps -p "$pid" -o comm= 2>/dev/null | xargs basename 2>/dev/null | tr '[:upper:]' '[:lower:]')
    if [ "$comm" != "$expected" ]; then
      pid=0
    fi
  fi
fi
if [ "$pid" -le 0 ] && [ "$port" -gt 0 ] && [ -n "$expected" ] && command -v lsof >/dev/null 2>&1; then
  for cand in $(lsof -t -nP -iTCP:"$port" -sTCP:LISTEN 2>/dev/null); do
    comm=$(ps -p "$cand" -o comm= 2>/dev/null | xargs basename 2>/dev/null | tr '[:upper:]' '[:lower:]')
    if [ "$comm" = "$expected" ]; then
      pid="$cand"
      break
    fi
  done
fi
if [ "$pid" -gt 0 ] && kill -0 "$pid" 2>/dev/null; then
  comm=$(ps -p "$pid" -o comm= 2>/dev/null | xargs basename 2>/dev/null | tr '[:upper:]' '[:lower:]')
  if [ -z "$expected" ] || [ "$comm" = "$expected" ]; then
    kill -TERM "$pid" 2>/dev/null || true
    i=0
    while [ "$i" -lt 25 ] && kill -0 "$pid" 2>/dev/null; do
      sleep 0.2
      i=$((i+1))
    done
    if kill -0 "$pid" 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null || true
    fi
  fi
fi
if [ -n "$pid_file" ] && [ -f "$pid_file" ]; then
  rm -f "$pid_file" 2>/dev/null || true
fi
printf 'TARMAC_STOP_OK\n'`, pid, posixSingleQuote(pidFile), port, posixSingleQuote(exp))
	return "sh -c " + posixSingleQuote(script), nil
}

// --- Default Network & SSH Implementations ---

func defaultTCPProbe(ctx context.Context, addr string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = defaultRemoteProbeTimeout
	}
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func defaultSendWoL(broadcastAddr string, packet []byte) error {
	if len(packet) != wolMagicPacketLen {
		return fmt.Errorf("invalid WoL magic packet length %d", len(packet))
	}
	udpAddr, err := net.ResolveUDPAddr("udp4", broadcastAddr)
	if err != nil {
		return fmt.Errorf("resolve wol_broadcast %s: %w", broadcastAddr, err)
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return fmt.Errorf("open UDP socket for WoL: %w", err)
	}
	defer conn.Close()

	if rawConn, err := conn.SyscallConn(); err == nil {
		var sockErr error
		_ = rawConn.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
		})
		if sockErr != nil {
			return fmt.Errorf("enable SO_BROADCAST for WoL: %w", sockErr)
		}
	}
	n, err := conn.WriteToUDP(packet, udpAddr)
	if err != nil {
		return fmt.Errorf("send WoL packet to %s: %w", broadcastAddr, err)
	}
	if n != wolMagicPacketLen {
		return fmt.Errorf("short WoL write (%d/%d bytes)", n, wolMagicPacketLen)
	}
	return nil
}

func defaultSSHRun(ctx context.Context, args []string) (string, error) {
	cmd := exec.CommandContext(ctx, "ssh", args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func parseRemotePID(output string) int {
	m := tarmacPIDRe.FindStringSubmatch(output)
	if len(m) != 2 {
		return 0
	}
	v, err := strconv.Atoi(m[1])
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// --- LlamaCppAdapter Remote Lifecycle ---

func (a *LlamaCppAdapter) probeRemoteHealth(ctx context.Context, baseURL string, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = defaultRemoteHealthTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, "GET", baseURL+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := memory.LoopbackClient(timeout).Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (a *LlamaCppAdapter) tcpProbe(ctx context.Context, addr string, timeout time.Duration) bool {
	if a.tcpProbeFn != nil {
		return a.tcpProbeFn(ctx, addr, timeout)
	}
	return defaultTCPProbe(ctx, addr, timeout)
}

func (a *LlamaCppAdapter) sendWoL(broadcastAddr string, packet []byte) error {
	if a.sendWoLFn != nil {
		return a.sendWoLFn(broadcastAddr, packet)
	}
	return defaultSendWoL(broadcastAddr, packet)
}

func (a *LlamaCppAdapter) sshRun(ctx context.Context, args []string) (string, error) {
	if a.sshRunFn != nil {
		return a.sshRunFn(ctx, args)
	}
	return defaultSSHRun(ctx, args)
}

func (a *LlamaCppAdapter) getRemoteIntervals() (probeTimeout, wolPoll, wolRetry, healthPoll time.Duration) {
	probeTimeout = a.probeTimeout
	if probeTimeout <= 0 {
		probeTimeout = defaultRemoteProbeTimeout
	}
	wolPoll = a.wolPollEvery
	if wolPoll <= 0 {
		wolPoll = defaultWoLPollInterval
	}
	wolRetry = a.wolRetryEvery
	if wolRetry <= 0 {
		wolRetry = defaultWoLRetryInterval
	}
	healthPoll = a.healthPollEvery
	if healthPoll <= 0 {
		healthPoll = defaultRemoteHealthPoll
	}
	return probeTimeout, wolPoll, wolRetry, healthPoll
}

func (a *LlamaCppAdapter) setRemoteState(modelID string, st *remoteLlamaState) {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	if a.remoteStates == nil {
		a.remoteStates = map[string]*remoteLlamaState{}
	}
	a.remoteStates[modelID] = st
}

func (a *LlamaCppAdapter) attachRemoteState(modelID string, cfg RemoteLlamaConfig) {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	if a.remoteStates == nil {
		a.remoteStates = map[string]*remoteLlamaState{}
	}
	if prev, ok := a.remoteStates[modelID]; ok && prev != nil && prev.Config.BaseURL == cfg.BaseURL {
		prev.Config = cfg
		return
	}
	a.remoteStates[modelID] = &remoteLlamaState{Config: cfg, StartedByTarmac: false}
}

func (a *LlamaCppAdapter) delRemoteState(modelID string) *remoteLlamaState {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	st := a.remoteStates[modelID]
	delete(a.remoteStates, modelID)
	return st
}

func (a *LlamaCppAdapter) startRemote(ctx context.Context, model models.ModelSpec, cfg *RemoteLlamaConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	a.remoteMu.Lock()
	if a.flights == nil {
		a.flights = map[string]*remoteStartFlight{}
	}
	f, existing := a.flights[model.ID]
	if existing {
		f.waiters++
		a.remoteMu.Unlock()
	} else {
		flightCtx, cancel := context.WithCancel(context.Background())
		f = &remoteStartFlight{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  cancel,
		}
		a.flights[model.ID] = f
		a.remoteMu.Unlock()

		go func() {
			err := a.startRemoteInner(flightCtx, model, *cfg)
			a.remoteMu.Lock()
			f.err = err
			delete(a.flights, model.ID)
			close(f.done)
			a.remoteMu.Unlock()
			cancel()
		}()
	}

	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		a.remoteMu.Lock()
		f.waiters--
		shouldCancel := f.waiters <= 0
		a.remoteMu.Unlock()
		if shouldCancel {
			f.cancel()
		}
		return ctx.Err()
	}
}

func (a *LlamaCppAdapter) wakeRemoteHost(ctx context.Context, model models.ModelSpec, cfg RemoteLlamaConfig) error {
	probeTimeout, wolPoll, wolRetry, _ := a.getRemoteIntervals()
	probeAddr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.WoLProbePort))
	if a.tcpProbe(ctx, probeAddr, probeTimeout) {
		return nil
	}
	packet := BuildWoLMagicPacket(cfg.WoLMACBytes)
	wakeCtx, cancel := context.WithTimeout(ctx, cfg.WoLTimeout)
	defer cancel()

	if err := a.sendWoL(cfg.WoLBroadcast, packet); err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: WoL send failed (%s): %v", model.ID, cfg.WoLBroadcast, err)}
	}
	lastSent := time.Now()

	pollTimer := time.NewTimer(wolPoll)
	defer pollTimer.Stop()
	for {
		select {
		case <-wakeCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: WoL wake timed out after %v waiting for %s", model.ID, cfg.WoLTimeout, probeAddr)}
		case <-pollTimer.C:
			if a.tcpProbe(wakeCtx, probeAddr, probeTimeout) {
				return nil
			}
			if time.Since(lastSent) >= wolRetry {
				if err := a.sendWoL(cfg.WoLBroadcast, packet); err != nil {
					return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: WoL retry send failed (%s): %v", model.ID, cfg.WoLBroadcast, err)}
				}
				lastSent = time.Now()
			}
			pollTimer.Reset(wolPoll)
		}
	}
}

func (a *LlamaCppAdapter) startRemoteInner(ctx context.Context, model models.ModelSpec, cfg RemoteLlamaConfig) error {
	probeTimeout, _, _, healthPoll := a.getRemoteIntervals()

	// Step 1: Fast attach if remote /health is already HTTP 200 (0 extra overhead).
	if a.probeRemoteHealth(ctx, cfg.BaseURL, defaultRemoteHealthTimeout) {
		a.setServer(model.ID, &ChatServer{URL: cfg.BaseURL, Alias: cfg.Alias})
		a.attachRemoteState(model.ID, cfg)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Step 2: Wake remote host via WoL if configured and host TCP probe is unreachable.
	if cfg.HasWoL {
		if err := a.wakeRemoteHost(ctx, model, cfg); err != nil {
			return err
		}
		// Host is now online; re-check /health in case service auto-started on boot/resume.
		if a.probeRemoteHealth(ctx, cfg.BaseURL, defaultRemoteHealthTimeout) {
			a.setServer(model.ID, &ChatServer{URL: cfg.BaseURL, Alias: cfg.Alias})
			a.attachRemoteState(model.ID, cfg)
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Step 3: Launch remote llama-server via SSH if ssh_host + remote_start are configured.
	if cfg.SSHHost == "" || cfg.RemoteStart == nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote llama_cpp at %s is unreachable and ssh_host/remote_start is not configured", model.ID, cfg.BaseURL)}
	}
	var remoteCmd string
	var err error
	if cfg.RemoteStart.OS == "windows" {
		remoteCmd, err = BuildWindowsStartCommand(*cfg.RemoteStart)
	} else {
		remoteCmd, err = BuildPOSIXStartCommand(*cfg.RemoteStart)
	}
	if err != nil {
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: failed to build remote start command: %v", model.ID, err)}
	}
	sshCtx, sshCancel := context.WithTimeout(ctx, 20*time.Second)
	out, sshErr := a.sshRun(sshCtx, BuildSSHArgs(cfg.SSHHost, remoteCmd))
	sshCancel()
	if sshErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		tail := strings.TrimSpace(out)
		if len(tail) > 512 {
			tail = tail[len(tail)-512:]
		}
		return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote SSH start on %s failed: %v; %s", model.ID, cfg.SSHHost, sshErr, tail)}
	}
	remotePID := parseRemotePID(out)

	// Step 4: Poll /health until HTTP 200 or startup_timeout / ctx.Done().
	waitCtx, waitCancel := context.WithTimeout(ctx, cfg.StartupTimeout)
	defer waitCancel()
	for {
		if a.probeRemoteHealth(waitCtx, cfg.BaseURL, defaultRemoteHealthTimeout) {
			a.setServer(model.ID, &ChatServer{URL: cfg.BaseURL, Alias: cfg.Alias})
			a.setRemoteState(model.ID, &remoteLlamaState{
				Config:          cfg,
				RemotePID:       remotePID,
				StartedByTarmac: true,
			})
			return nil
		}
		select {
		case <-waitCtx.Done():
			// Best-effort cleanup of the remote process we just started so we don't leak remote VRAM.
			if remotePID > 0 && cfg.RemoteStopOnIdle {
				cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = a.stopRemoteProcess(cleanCtx, cfg, remotePID, probeTimeout)
				cleanCancel()
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &models.AdapterOperationError{Msg: fmt.Sprintf("%s: remote llama_cpp at %s did not become healthy within %v", model.ID, cfg.BaseURL, cfg.StartupTimeout)}
		case <-time.After(healthPoll):
		}
	}
}

func (a *LlamaCppAdapter) stopRemoteProcess(ctx context.Context, cfg RemoteLlamaConfig, remotePID int, probeTimeout time.Duration) error {
	if !cfg.RemoteStopOnIdle || cfg.SSHHost == "" {
		return nil
	}
	probeAddr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.WoLProbePort))
	hostOnline := a.tcpProbe(ctx, probeAddr, probeTimeout)
	healthOnline := a.probeRemoteHealth(ctx, cfg.BaseURL, probeTimeout)
	if !hostOnline && !healthOnline {
		// Remote host is already offline/asleep; idempotent fast return.
		return nil
	}

	var pidFile, expectedName, remoteOS string
	if cfg.RemoteStart != nil {
		pidFile = cfg.RemoteStart.PIDFile
		expectedName = expectedRemoteProcessName(cfg.RemoteStart.Executable)
		remoteOS = cfg.RemoteStart.OS
	} else {
		remoteOS = "windows"
	}
	var stopCmd string
	var err error
	if remoteOS == "windows" {
		stopCmd, err = BuildWindowsStopCommand(remotePID, pidFile, cfg.Port, expectedName)
	} else {
		stopCmd, err = BuildPOSIXStopCommand(remotePID, pidFile, cfg.Port, expectedName)
	}
	if err != nil {
		return err
	}
	sshCtx, sshCancel := context.WithTimeout(ctx, 15*time.Second)
	out, sshErr := a.sshRun(sshCtx, BuildSSHArgs(cfg.SSHHost, stopCmd))
	sshCancel()
	if sshErr != nil {
		// If remote became unreachable (went to sleep mid-stop), treat as idempotent.
		if !a.probeRemoteHealth(ctx, cfg.BaseURL, probeTimeout) && !a.tcpProbe(ctx, probeAddr, probeTimeout) {
			return nil
		}
		tail := strings.TrimSpace(out)
		if len(tail) > 256 {
			tail = tail[len(tail)-256:]
		}
		return &models.AdapterOperationError{Msg: fmt.Sprintf("remote SSH stop on %s failed: %v; %s", cfg.SSHHost, sshErr, tail)}
	}

	// Briefly verify /health has dropped so remote VRAM release is confirmed.
	_, _, _, healthPoll := a.getRemoteIntervals()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !a.probeRemoteHealth(ctx, cfg.BaseURL, probeTimeout) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(healthPoll):
		}
	}
	return nil
}

// Stop stops a local managed llama-server or gracefully stops a remote managed instance.
func (a *LlamaCppAdapter) Stop(ctx context.Context, model models.ModelSpec) error {
	// If a remote start flight is currently in progress, cancel it and wait briefly before stopping.
	a.remoteMu.Lock()
	f := a.flights[model.ID]
	a.remoteMu.Unlock()
	if f != nil {
		f.cancel()
		select {
		case <-f.done:
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}

	srv := a.delServer(model.ID)
	rem := a.delRemoteState(model.ID)
	if rem != nil {
		probeTimeout, _, _, _ := a.getRemoteIntervals()
		return a.stopRemoteProcess(ctx, rem.Config, rem.RemotePID, probeTimeout)
	}
	if srv != nil && srv.Proc != nil {
		TerminateProc(srv.Proc)
	}
	return nil
}
