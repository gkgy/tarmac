package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/gateway"
	"github.com/gkgy/tarmac/internal/mcp"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

func TestMCPStdio18ToolsEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TARMAC_CONFIG_DIR", tmp)
	t.Setenv("TARMAC_RUNTIME_DIR", filepath.Join(tmp, "runtime"))
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "mock-llm", Name: "Mock LLM", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: tmp, EstRamGB: 2, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
	}}
	_ = cat.Validate()
	cfg := config.FreshConfig(tmp)
	cfg.Memory.EnforceLivePressure = false
	cfg.Database.Path = filepath.Join(tmp, "tarmac.sqlite3")

	gw, err := gateway.NewServer(cfg, cat, gateway.Options{
		Adapters: adapters.BuildMockRegistry(cat),
		MemoryProbe: func() models.MemorySnapshot {
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 16, AvailableGB: 48, PressureLevel: "normal"}
		},
		VolumeGuard: memory.NewVolumeGuard(cfg.Storage),
		StartWorker: true,
		HomeDir:     tmp,
	})
	if err != nil {
		t.Fatal(err)
	}
	gw.StartBackground()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		gw.Shutdown(ctx)
	}()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	srv, err := mcp.NewServer(false, ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"tarmac_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"tarmac_list_models","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"tarmac_chat","arguments":{"model":"mock-llm","prompt":"hello"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"tarmac_doctor","arguments":{"check_remote":false}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("want 7 responses (notification has no response), got %d: %s", len(lines), out.String())
	}

	// Verify tools/list returns exactly 18 tools
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Result.Tools) != 18 {
		t.Fatalf("want 18 MCP tools, got %d", len(listResp.Result.Tools))
	}

	// Verify tarmac_chat call succeeded
	var chatResp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[5]), &chatResp); err != nil {
		t.Fatal(err)
	}
	if chatResp.Result.IsError || !strings.Contains(chatResp.Result.Content[0].Text, "mock response from mock-llm") {
		t.Fatalf("unexpected tarmac_chat response: %+v", chatResp)
	}
}
