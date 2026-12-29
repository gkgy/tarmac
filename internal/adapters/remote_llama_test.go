package adapters

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/models"
)

func TestLANOrLoopbackOrigin(t *testing.T) {
	model := models.ModelSpec{ID: "remote-llm", Engine: "llama_cpp"}

	allowed := []struct {
		raw  string
		want string
	}{
		{"http://127.0.0.1:18095", "http://127.0.0.1:18095"},
		{"http://localhost:8080/", "http://localhost:8080"},
		{"http://[::1]:18095", "http://[::1]:18095"},
		{"https://127.0.0.1:8443", "https://127.0.0.1:8443"},
		{"http://10.0.0.5:18095", "http://10.0.0.5:18095"},
		{"http://172.16.0.10:18095", "http://172.16.0.10:18095"},
		{"http://172.31.255.254:8080", "http://172.31.255.254:8080"},
		{"http://192.168.10.20:18095", "http://192.168.10.20:18095"},
		{"http://192.168.10.20/", "http://192.168.10.20"},
		{"http://169.254.1.2:8080", "http://169.254.1.2:8080"},
		{"http://gpu-node.local:18095", "http://gpu-node.local:18095"},
		{"http://workstation.lan.local:8080", "http://workstation.lan.local:8080"},
	}
	for _, tc := range allowed {
		got, err := LANOrLoopbackOrigin(tc.raw, model)
		if err != nil {
			t.Errorf("LANOrLoopbackOrigin(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("LANOrLoopbackOrigin(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	rejected := []string{
		"",
		"   ",
		"http://8.8.8.8:8080",
		"http://1.1.1.1:18095",
		"https://93.184.216.34:443",
		"http://172.15.0.1:8080",
		"http://172.32.0.1:8080",
		"http://192.169.1.1:8080",
		"http://100.64.0.1:8080",
		"http://0.0.0.0:8080",
		"http://example.com:8080",
		"https://api.openai.com",
		"http://192.168.10.20.evil.com:8080",
		"ftp://192.168.10.20:8080",
		"file:///etc/passwd",
		"http://user@192.168.10.20:8080",
		"http://user:pass@192.168.10.20:8080",
		"http://192.168.10.20@8.8.8.8:8080",
		"http://192.168.10.20:8080/v1",
		"http://192.168.10.20:8080?x=1",
		"http://192.168.10.20:8080?",
		"http://192.168.10.20:8080#frag",
		"http://192.168.10.20:8080#",
		"http://192.168.10.20:0",
		"http://192.168.10.20:",
		"http://[::1]:",
		"http://192.168.10.20:65536",
		"http://192.168.10.20:+80",
		"http://192.168.10.20:abc",
		"http://.local:8080",
		"http://-bad.local:8080",
		"http://192.168.10.20:8080\n",
	}
	for _, raw := range rejected {
		if got, err := LANOrLoopbackOrigin(raw, model); err == nil {
			t.Errorf("LANOrLoopbackOrigin(%q) unexpectedly succeeded with %q", raw, got)
		}
	}

	// Verify LoopbackOrigin remains strictly loopback-only and rejects LAN IPs.
	if _, err := LoopbackOrigin("http://192.168.10.20:18095", model); err == nil {
		t.Fatalf("LoopbackOrigin must continue rejecting RFC1918 LAN origins")
	}
}

func TestWoLMagicPacketAndValidation(t *testing.T) {
	macColon, err := ParseMACAddress("02:11:22:33:44:55")
	if err != nil {
		t.Fatalf("ParseMACAddress colon failed: %v", err)
	}
	macDash, err := ParseMACAddress("02-11-22-33-44-55")
	if err != nil {
		t.Fatalf("ParseMACAddress dash failed: %v", err)
	}
	if macColon != macDash {
		t.Fatalf("expected identical MAC bytes, got %x vs %x", macColon, macDash)
	}

	pkt := BuildWoLMagicPacket(macColon)
	if len(pkt) != 102 {
		t.Fatalf("expected 102-byte magic packet, got %d", len(pkt))
	}
	for i := 0; i < 6; i++ {
		if pkt[i] != 0xFF {
			t.Fatalf("sync stream byte %d = %02x, want ff", i, pkt[i])
		}
	}
	for rep := 0; rep < 16; rep++ {
		got := pkt[6+rep*6 : 6+(rep+1)*6]
		if !bytes.Equal(got, macColon[:]) {
			t.Fatalf("repetition %d = %x, want %x", rep, got, macColon)
		}
	}

	badMACs := []string{
		"",
		"02:11:22:33:44",
		"02:11:22:33:44:55:66",
		"02:11-22:33:44:55",
		"0211.2233.4455",
		"GG:11:22:33:44:55",
		"00:00:00:00:00:00",
		"FF:FF:FF:FF:FF:FF",
		" 02:11:22:33:44:55",
		"02:11:22:33:44:55\n",
	}
	for _, raw := range badMACs {
		if _, err := ParseMACAddress(raw); err == nil {
			t.Errorf("ParseMACAddress(%q) unexpectedly succeeded", raw)
		}
	}

	goodBcast := map[string]string{
		"":                  "255.255.255.255:9",
		"255.255.255.255:9": "255.255.255.255:9",
		"192.168.10.255:9":  "192.168.10.255:9",
		"10.0.0.255:7":      "10.0.0.255:7",
		"172.16.255.255:9":  "172.16.255.255:9",
		"169.254.255.255:9": "169.254.255.255:9",
		"192.168.10.255":    "192.168.10.255:9",
		"127.0.0.1:9999":    "127.0.0.1:9999",
	}
	for raw, want := range goodBcast {
		got, err := ValidateWoLBroadcast(raw)
		if err != nil {
			t.Errorf("ValidateWoLBroadcast(%q) failed: %v", raw, err)
			continue
		}
		if got != want {
			t.Errorf("ValidateWoLBroadcast(%q) = %q, want %q", raw, got, want)
		}
	}

	badBcast := []string{
		"8.8.8.8:9",
		"1.2.3.255:9",
		"0.0.0.0:9",
		"example.com:9",
		"192.168.10.255:0",
		"192.168.10.255:",
		"192.168.10.255:70000",
		"[::1]:9",
		"192.168.10.255:9\n",
	}
	for _, raw := range badBcast {
		if got, err := ValidateWoLBroadcast(raw); err == nil {
			t.Errorf("ValidateWoLBroadcast(%q) unexpectedly succeeded with %q", raw, got)
		}
	}
}

func TestRemoteLlamaInjectionDefenseAndCommandEncoding(t *testing.T) {
	badHosts := []string{
		"",
		"-oProxyCommand=id",
		"-v",
		"host;rm -rf /",
		"host&whoami",
		"host|cat",
		"host$(id)",
		"host name",
		"host\nid",
		"user@192.168.10.20",
		"8.8.8.8",
		"1.1.1.1",
	}
	for _, h := range badHosts {
		if _, err := ValidateSSHHost(h); err == nil {
			t.Errorf("ValidateSSHHost(%q) unexpectedly succeeded", h)
		}
	}
	for _, h := range []string{"lan-gpu-host", "gpu_node.01", "192.168.10.20", "10.0.1.5"} {
		if _, err := ValidateSSHHost(h); err != nil {
			t.Errorf("ValidateSSHHost(%q) failed: %v", h, err)
		}
	}

	// Reject raw string remote_start and control characters in structured fields.
	badModels := []models.ModelSpec{
		{
			ID: "m1", Engine: "llama_cpp",
			EngineConfig: map[string]any{
				"base_url":     "http://192.168.10.20:18095",
				"ssh_host":     "lan-gpu-host",
				"remote_start": "llama-server.exe; calc.exe",
			},
		},
		{
			ID: "m2", Engine: "llama_cpp",
			EngineConfig: map[string]any{
				"base_url": "http://192.168.10.20:18095",
				"ssh_host": "lan-gpu-host",
				"remote_start": map[string]any{
					"executable": "C:\\llama\\llama-server.exe\nwhoami",
				},
			},
		},
		{
			ID: "m3", Engine: "llama_cpp",
			EngineConfig: map[string]any{
				"base_url": "http://192.168.10.20:18095",
				"ssh_host": "lan-gpu-host",
				"remote_start": map[string]any{
					"executable": "C:\\llama\\llama-server.exe",
					"args":       []any{"--port", "18095\x00evil"},
				},
			},
		},
		{
			ID: "m4", Engine: "llama_cpp",
			EngineConfig: map[string]any{
				"base_url": "http://192.168.10.20:18095",
				"ssh_host": "lan-gpu-host",
				"remote_start": map[string]any{
					"executable": "C:\\llama\\llama-server.exe",
					"env":        map[string]any{"BAD-KEY": "1"},
				},
			},
		},
	}
	for _, m := range badModels {
		if _, err := ParseRemoteLlamaConfig(m); err == nil {
			t.Errorf("ParseRemoteLlamaConfig(%s) unexpectedly succeeded", m.ID)
		}
	}

	// Verify hardened SSH args and zero-injection PowerShell -EncodedCommand.
	sshArgs := BuildSSHArgs("lan-gpu-host", "echo ok")
	joined := strings.Join(sshArgs, " ")
	for _, required := range []string{"BatchMode=yes", "ConnectTimeout=5", "StrictHostKeyChecking=accept-new", "-- lan-gpu-host"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("BuildSSHArgs missing %q: %v", required, sshArgs)
		}
	}

	// Args containing shell/PS metacharacters must be safely Base64-JSON encoded inside -EncodedCommand.
	winCmd, err := BuildWindowsStartCommand(RemoteStartConfig{
		Executable: `C:\llama\llama-server.exe`,
		Args:       []string{"--model", `D:\Models\my model; $(whoami).gguf`, "--port", "18095"},
		Workdir:    `C:\llama`,
		LogFile:    `C:\llama\logs\srv.log`,
		PIDFile:    `C:\llama\logs\srv.pid`,
		OS:         "windows",
	})
	if err != nil {
		t.Fatalf("BuildWindowsStartCommand failed: %v", err)
	}
	const prefix = "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand "
	if !strings.HasPrefix(winCmd, prefix) {
		t.Fatalf("unexpected Windows command prefix: %q", winCmd)
	}
	b64Part := strings.TrimPrefix(winCmd, prefix)
	if strings.ContainsAny(b64Part, " ;&|$`\"'") {
		t.Fatalf("encoded command contains non-base64 characters: %q", b64Part)
	}
	decodedUTF16, err := base64.StdEncoding.DecodeString(b64Part)
	if err != nil {
		t.Fatalf("failed decoding UTF-16LE base64: %v", err)
	}
	u16 := make([]uint16, len(decodedUTF16)/2)
	for i := range u16 {
		u16[i] = uint16(decodedUTF16[2*i]) | uint16(decodedUTF16[2*i+1])<<8
	}
	psScript := string(utf16.Decode(u16))
	if strings.Contains(psScript, "$(whoami)") {
		t.Fatalf("raw argument leaked into PowerShell script instead of Base64 JSON: %s", psScript)
	}
	if !strings.Contains(psScript, "Win32_Process") || !strings.Contains(psScript, "Invoke-CimMethod") || !strings.Contains(psScript, "TARMAC_PID=") {
		t.Fatalf("expected Win32_Process.Create detached launcher in PowerShell start script: %s", psScript)
	}
	// Ensure realistic 24-arg llama-server command stays well under Windows cmd.exe's 8191-char limit.
	longWinCmd, err := BuildWindowsStartCommand(RemoteStartConfig{
		Executable: `D:\Models\llama-cuda\llama-server.exe`,
		Args: []string{
			"--host", "0.0.0.0", "--port", "18095",
			"-m", `D:\Models\example-q6_k.gguf`, "-a", "remote-alias",
			"-c", "131072", "-fa", "on", "-ctk", "q8_0", "-ctv", "q8_0",
			"--fit", "on", "--fit-target", "1024", "-t", "16", "-tb", "16", "-np", "1", "--jinja",
		},
		Workdir: `D:\Models\llama-cuda`,
		LogFile: `D:\Models\logs\tarmac-18095.log`,
		PIDFile: `D:\Models\logs\tarmac-18095.pid`,
		OS:      "windows",
	})
	if err != nil {
		t.Fatalf("BuildWindowsStartCommand long args failed: %v", err)
	}
	if len(longWinCmd) >= 7500 {
		t.Fatalf("Windows start command length %d approaches cmd.exe 8191-char limit", len(longWinCmd))
	}

	// Verify Windows stop command uses -EncodedCommand and verifies expected process name.
	winStop, err := BuildWindowsStopCommand(4242, `C:\llama\srv.pid`, 18095, "llama-server")
	if err != nil || !strings.HasPrefix(winStop, prefix) {
		t.Fatalf("unexpected BuildWindowsStopCommand: %v %q", err, winStop)
	}

	// Verify POSIX start/stop commands use strict single-quoting.
	posixStart, err := BuildPOSIXStartCommand(RemoteStartConfig{
		Executable: "/usr/local/bin/llama-server",
		Args:       []string{"--model", "/models/it's $(id).gguf", "--port", "18095"},
		Workdir:    "/tmp",
		LogFile:    "/tmp/llama.log",
		PIDFile:    "/tmp/llama.pid",
		OS:         "posix",
	})
	if err != nil || !strings.HasPrefix(posixStart, "sh -c '") || !strings.Contains(posixStart, "TARMAC_PID=") {
		t.Fatalf("unexpected BuildPOSIXStartCommand: %v %q", err, posixStart)
	}
	posixStop, err := BuildPOSIXStopCommand(4242, "/tmp/llama.pid", 18095, "llama-server")
	if err != nil || !strings.HasPrefix(posixStop, "sh -c '") || !strings.Contains(posixStop, "TARMAC_STOP_OK") {
		t.Fatalf("unexpected BuildPOSIXStopCommand: %v %q", err, posixStop)
	}
}

func newRemoteTestModel(baseURL string, extra map[string]any) models.ModelSpec {
	cfg := map[string]any{
		"base_url":        baseURL,
		"alias":           "remote-alias",
		"startup_timeout": 5,
		"wol_mac":         "02:11:22:33:44:55",
		"wol_broadcast":   "192.168.10.255:9",
		"wol_timeout_sec": 3,
		"wol_probe_port":  22,
		"ssh_host":        "lan-gpu-host",
		"remote_start": map[string]any{
			"executable": `C:\llama\llama-server.exe`,
			"args":       []any{"--host", "0.0.0.0", "--port", "18095"},
			"workdir":    `C:\llama`,
			"log_file":   `C:\llama\srv.log`,
			"pid_file":   `C:\llama\srv.pid`,
		},
	}
	for k, v := range extra {
		if v == nil {
			delete(cfg, k)
		} else {
			cfg[k] = v
		}
	}
	reqSSD := false
	return models.ModelSpec{
		ID:                 "remote-qwen",
		Name:               "Remote Qwen",
		Modality:           models.ModalityLLM,
		Engine:             "llama_cpp",
		Path:               "/nonexistent/remote/path",
		EstRamGB:           0,
		Tier:               models.TierCooperative,
		IdleTTLSec:         600,
		RequiresExternalSD: &reqSSD,
		EngineConfig:       cfg,
	}
}

func fastRemoteAdapter() *LlamaCppAdapter {
	ad := NewLlamaCppAdapter(config.StorageConfig{})
	ad.wolPollEvery = 15 * time.Millisecond
	ad.wolRetryEvery = 40 * time.Millisecond
	ad.healthPollEvery = 15 * time.Millisecond
	ad.probeTimeout = 200 * time.Millisecond
	return ad
}

func TestRemoteLlamaAlreadyOnlineFastAttachAndStream(t *testing.T) {
	var lastReqModel atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastReqModel.Store(fmt.Sprintf("%v", body["model"]))
			if st, _ := body["stream"].(bool); st {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"pong"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var wolCalls, sshCalls atomic.Int32
	ad := fastRemoteAdapter()
	ad.tcpProbeFn = func(ctx context.Context, addr string, timeout time.Duration) bool { return true }
	ad.sendWoLFn = func(broadcastAddr string, packet []byte) error {
		wolCalls.Add(1)
		return nil
	}
	ad.sshRunFn = func(ctx context.Context, args []string) (string, error) {
		sshCalls.Add(1)
		return "TARMAC_PID=1001\n", nil
	}

	model := newRemoteTestModel(srv.URL, map[string]any{"remote_stop_on_idle": false})
	if err := ad.Start(context.Background(), model); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if wolCalls.Load() != 0 || sshCalls.Load() != 0 {
		t.Fatalf("expected 0 WoL and 0 SSH calls on fast attach, got wol=%d ssh=%d", wolCalls.Load(), sshCalls.Load())
	}
	if !ad.Health(context.Background(), model) {
		t.Fatalf("expected Health == true")
	}

	res, err := ad.Invoke(context.Background(), model, models.InvokeRequest{
		ModelID: model.ID,
		Payload: map[string]any{"messages": []any{map[string]any{"role": "user", "content": "ping"}}},
	}, nil)
	if err != nil {
		t.Fatalf("Invoke failed: %v", err)
	}
	if got := lastReqModel.Load(); got != "remote-alias" {
		t.Fatalf("expected upstream model alias 'remote-alias', got %v", got)
	}
	if res.Data["id"] != "chatcmpl-1" {
		t.Fatalf("unexpected Invoke response: %+v", res.Data)
	}

	stream, err := ad.StreamInvoke(context.Background(), model, models.InvokeRequest{
		ModelID: model.ID,
		Payload: map[string]any{"messages": []any{map[string]any{"role": "user", "content": "stream"}}},
	})
	if err != nil {
		t.Fatalf("StreamInvoke failed: %v", err)
	}
	var buf bytes.Buffer
	for chunk := range stream.Chunks {
		buf.Write(chunk)
	}
	_ = stream.Close()
	if stream.Err() != nil {
		t.Fatalf("stream error: %v", stream.Err())
	}
	if !strings.Contains(buf.String(), "[DONE]") {
		t.Fatalf("expected SSE [DONE], got %q", buf.String())
	}
}

func TestRemoteLlamaFullColdWakeStartChatAndStop(t *testing.T) {
	var hostAwake atomic.Bool
	var llamaRunning atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			if !llamaRunning.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/chat/completions":
			if !llamaRunning.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-wake","choices":[{"message":{"role":"assistant","content":"awake"}}]}`))
		}
	}))
	defer srv.Close()

	var wolCount, sshStartCount, sshStopCount atomic.Int32
	var mu sync.Mutex
	var lastWoLPacket []byte
	var lastWoLBcast string

	ad := fastRemoteAdapter()
	ad.tcpProbeFn = func(ctx context.Context, addr string, timeout time.Duration) bool {
		return hostAwake.Load()
	}
	ad.sendWoLFn = func(broadcastAddr string, packet []byte) error {
		mu.Lock()
		lastWoLBcast = broadcastAddr
		lastWoLPacket = append([]byte(nil), packet...)
		mu.Unlock()
		wolCount.Add(1)
		// Host wakes up after first magic packet.
		hostAwake.Store(true)
		return nil
	}
	ad.sshRunFn = func(ctx context.Context, args []string) (string, error) {
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "BatchMode=yes") || !strings.Contains(joined, "-- lan-gpu-host") {
			return "", fmt.Errorf("missing hardened ssh args: %v", args)
		}
		if !llamaRunning.Load() {
			sshStartCount.Add(1)
			llamaRunning.Store(true)
			return "TARMAC_PID=4242\n", nil
		}
		sshStopCount.Add(1)
		llamaRunning.Store(false)
		return "TARMAC_STOP_OK\n", nil
	}

	model := newRemoteTestModel(srv.URL, nil)
	if err := ad.Start(context.Background(), model); err != nil {
		t.Fatalf("cold Start failed: %v", err)
	}
	if wolCount.Load() != 1 {
		t.Fatalf("expected 1 WoL packet, got %d", wolCount.Load())
	}
	if sshStartCount.Load() != 1 {
		t.Fatalf("expected 1 SSH start, got %d", sshStartCount.Load())
	}
	mu.Lock()
	if lastWoLBcast != "192.168.10.255:9" || len(lastWoLPacket) != 102 {
		t.Fatalf("unexpected WoL broadcast=%q len=%d", lastWoLBcast, len(lastWoLPacket))
	}
	mu.Unlock()

	res, err := ad.Invoke(context.Background(), model, models.InvokeRequest{
		ModelID: model.ID,
		Payload: map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hello"}}},
	}, nil)
	if err != nil {
		t.Fatalf("Invoke after wake failed: %v", err)
	}
	if res.Data["id"] != "chatcmpl-wake" {
		t.Fatalf("unexpected response: %+v", res.Data)
	}

	// Stop should stop remote llama-server via SSH.
	if err := ad.Stop(context.Background(), model); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if sshStopCount.Load() != 1 {
		t.Fatalf("expected 1 SSH stop, got %d", sshStopCount.Load())
	}
	if ad.Health(context.Background(), model) {
		t.Fatalf("expected Health == false after Stop")
	}
}

func TestRemoteLlamaConcurrentColdStartSingleFlight(t *testing.T) {
	var hostAwake atomic.Bool
	var llamaRunning atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !llamaRunning.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var wolCount, sshCount atomic.Int32
	ad := fastRemoteAdapter()
	ad.tcpProbeFn = func(ctx context.Context, addr string, timeout time.Duration) bool {
		return hostAwake.Load()
	}
	ad.sendWoLFn = func(broadcastAddr string, packet []byte) error {
		wolCount.Add(1)
		time.Sleep(30 * time.Millisecond)
		hostAwake.Store(true)
		return nil
	}
	ad.sshRunFn = func(ctx context.Context, args []string) (string, error) {
		sshCount.Add(1)
		time.Sleep(40 * time.Millisecond)
		llamaRunning.Store(true)
		return "TARMAC_PID=5150\n", nil
	}

	model := newRemoteTestModel(srv.URL, nil)
	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- ad.Start(context.Background(), model)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Start failed: %v", err)
		}
	}
	if wolCount.Load() != 1 {
		t.Fatalf("single-flight violation: expected 1 WoL send, got %d", wolCount.Load())
	}
	if sshCount.Load() != 1 {
		t.Fatalf("single-flight violation: expected 1 SSH start, got %d", sshCount.Load())
	}
}

func TestRemoteLlamaErrorPathsAndOfflineIdempotentStop(t *testing.T) {
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer closedSrv.Close()

	// 1. WoL timeout
	t.Run("WoLTimeout", func(t *testing.T) {
		var wolSends atomic.Int32
		ad := fastRemoteAdapter()
		ad.tcpProbeFn = func(ctx context.Context, addr string, timeout time.Duration) bool { return false }
		ad.sendWoLFn = func(broadcastAddr string, packet []byte) error {
			wolSends.Add(1)
			return nil
		}
		model := newRemoteTestModel(closedSrv.URL, map[string]any{"wol_timeout_sec": 0.08})
		err := ad.Start(context.Background(), model)
		if err == nil || !strings.Contains(err.Error(), "WoL wake timed out") {
			t.Fatalf("expected WoL timeout error, got %v", err)
		}
		if wolSends.Load() < 1 {
			t.Fatalf("expected at least 1 WoL attempt")
		}
	})

	// 2. SSH start failure
	t.Run("SSHStartFailure", func(t *testing.T) {
		ad := fastRemoteAdapter()
		ad.tcpProbeFn = func(ctx context.Context, addr string, timeout time.Duration) bool { return true }
		ad.sshRunFn = func(ctx context.Context, args []string) (string, error) {
			return "permission denied", errors.New("exit status 255")
		}
		model := newRemoteTestModel(closedSrv.URL, nil)
		err := ad.Start(context.Background(), model)
		if err == nil || !strings.Contains(err.Error(), "remote SSH start") {
			t.Fatalf("expected SSH start failure, got %v", err)
		}
		if ad.Health(context.Background(), model) {
			t.Fatalf("failed start must not register server")
		}
	})

	// 3. Context cancellation during WoL wait
	t.Run("ContextCanceled", func(t *testing.T) {
		ad := fastRemoteAdapter()
		ad.tcpProbeFn = func(ctx context.Context, addr string, timeout time.Duration) bool { return false }
		ad.sendWoLFn = func(broadcastAddr string, packet []byte) error { return nil }
		model := newRemoteTestModel(closedSrv.URL, map[string]any{"wol_timeout_sec": 10})
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		err := ad.Start(ctx, model)
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context cancellation error, got %v", err)
		}
	})

	// 4. Unreachable without SSH config
	t.Run("NoSSHConfigured", func(t *testing.T) {
		ad := fastRemoteAdapter()
		model := newRemoteTestModel(closedSrv.URL, map[string]any{
			"wol_mac":      nil,
			"ssh_host":     nil,
			"remote_start": nil,
		})
		err := ad.Start(context.Background(), model)
		if err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("expected clear missing ssh_host error, got %v", err)
		}
	})

	// 5. Stop is fast and idempotent when remote host is already offline/asleep.
	t.Run("StopOfflineIdempotent", func(t *testing.T) {
		var sshCalls atomic.Int32
		ad := fastRemoteAdapter()
		ad.tcpProbeFn = func(ctx context.Context, addr string, timeout time.Duration) bool { return false }
		ad.sshRunFn = func(ctx context.Context, args []string) (string, error) {
			sshCalls.Add(1)
			return "", errors.New("should not be called when offline")
		}
		model := newRemoteTestModel(closedSrv.URL, nil)
		cfg, err := ParseRemoteLlamaConfig(model)
		if err != nil {
			t.Fatalf("ParseRemoteLlamaConfig: %v", err)
		}
		ad.setServer(model.ID, &ChatServer{URL: cfg.BaseURL, Alias: cfg.Alias})
		ad.setRemoteState(model.ID, &remoteLlamaState{Config: *cfg, RemotePID: 9999, StartedByTarmac: true})

		// Close server completely so /health is unreachable too.
		offlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		offlineURL := offlineSrv.URL
		offlineSrv.Close()
		model.EngineConfig["base_url"] = offlineURL
		cfg.BaseURL = offlineURL
		ad.setServer(model.ID, &ChatServer{URL: offlineURL, Alias: cfg.Alias})
		ad.setRemoteState(model.ID, &remoteLlamaState{Config: *cfg, RemotePID: 9999, StartedByTarmac: true})

		if err := ad.Stop(context.Background(), model); err != nil {
			t.Fatalf("Stop on offline remote should be idempotent nil, got %v", err)
		}
		if sshCalls.Load() != 0 {
			t.Fatalf("expected 0 SSH calls when remote host is already offline, got %d", sshCalls.Load())
		}
	})
}

func TestActiveHTTPPortReturnsNilForRemoteLANHost(t *testing.T) {
	ad := fastRemoteAdapter()
	remoteModel := newRemoteTestModel("http://192.168.10.20:18095", nil)
	ad.setServer(remoteModel.ID, &ChatServer{URL: "http://192.168.10.20:18095", Alias: remoteModel.ID})
	if port := ad.ActiveHTTPPort(remoteModel); port != nil {
		t.Fatalf("expected nil ActiveHTTPPort for remote LAN host, got %d", *port)
	}

	localModel := models.ModelSpec{ID: "local-llm", Engine: "llama_cpp"}
	ad.setServer(localModel.ID, &ChatServer{URL: "http://127.0.0.1:19105", Alias: localModel.ID})
	port := ad.ActiveHTTPPort(localModel)
	if port == nil || *port != 19105 {
		t.Fatalf("expected ActiveHTTPPort=19105 for loopback host, got %v", port)
	}
}

func TestStalePIDFileFallbackAndPOSIXParentDirCreation(t *testing.T) {
	// 1. Windows stop script must verify pid_file PID liveness + process name and reset $targetPid = 0 before port fallback.
	winStop, err := BuildWindowsStopCommand(0, `C:\llama\logs\stale.pid`, 18095, "llama-server")
	if err != nil {
		t.Fatalf("BuildWindowsStopCommand failed: %v", err)
	}
	const prefix = "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand "
	decodedUTF16, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(winStop, prefix))
	if err != nil {
		t.Fatalf("failed decoding UTF-16LE base64: %v", err)
	}
	u16 := make([]uint16, len(decodedUTF16)/2)
	for i := range u16 {
		u16[i] = uint16(decodedUTF16[2*i]) | uint16(decodedUTF16[2*i+1])<<8
	}
	psScript := string(utf16.Decode(u16))
	resetIdx := strings.Index(psScript, "$targetPid = 0")
	portIdx := strings.Index(psScript, "Get-NetTCPConnection -LocalPort")
	if resetIdx < 0 || portIdx < 0 || resetIdx > portIdx {
		t.Fatalf("expected stale PID reset before port fallback in Windows stop script:\n%s", psScript)
	}

	// 2. POSIX stop script must validate pid_file PID liveness + process name and reset pid=0 before port fallback,
	//    and clean up stale pid_file cleanly when executed.
	tmpDir := t.TempDir()
	stalePIDFile := filepath.Join(tmpDir, "stale.pid")
	if err := os.WriteFile(stalePIDFile, []byte("999999"), 0o600); err != nil {
		t.Fatalf("write stale pid file: %v", err)
	}
	posixStop, err := BuildPOSIXStopCommand(0, stalePIDFile, 18095, "llama-server")
	if err != nil {
		t.Fatalf("BuildPOSIXStopCommand failed: %v", err)
	}
	posixResetIdx := strings.Index(posixStop, "pid=0")
	posixPortIdx := strings.Index(posixStop, "lsof -t -nP")
	if posixResetIdx < 0 || posixPortIdx < 0 || posixResetIdx > posixPortIdx {
		t.Fatalf("expected stale pid=0 reset before lsof port fallback in POSIX stop script:\n%s", posixStop)
	}
	out, err := exec.Command("/bin/sh", "-c", posixStop).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "TARMAC_STOP_OK") {
		t.Fatalf("POSIX stale pid_file stop script failed: err=%v out=%q", err, string(out))
	}
	if _, err := os.Stat(stalePIDFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale pid_file to be removed, stat err=%v", err)
	}

	// 3. POSIX start command must auto-create parent directories for log_file and pid_file.
	posixStart, err := BuildPOSIXStartCommand(RemoteStartConfig{
		Executable: "/usr/local/bin/llama-server",
		Args:       []string{"--port", "18095"},
		LogFile:    "/var/log/tarmac/nested/srv.log",
		PIDFile:    "/var/run/tarmac/nested/srv.pid",
		OS:         "posix",
	})
	if err != nil {
		t.Fatalf("BuildPOSIXStartCommand failed: %v", err)
	}
	if !strings.Contains(posixStart, "mkdir -p") ||
		!strings.Contains(posixStart, "/var/log/tarmac/nested") ||
		!strings.Contains(posixStart, "/var/run/tarmac/nested") {
		t.Fatalf("expected POSIX start command to mkdir -p log_file and pid_file parents: %s", posixStart)
	}
}
