package scheduler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

type remoteStubAdapter struct {
	mu      sync.Mutex
	started map[string]int
	stopped map[string]int
	healthy map[string]bool
}

func newRemoteStubAdapter() *remoteStubAdapter {
	return &remoteStubAdapter{
		started: map[string]int{},
		stopped: map[string]int{},
		healthy: map[string]bool{},
	}
}

func (a *remoteStubAdapter) Name() string { return "llama_cpp" }
func (a *remoteStubAdapter) SupportedModalities() map[models.Modality]bool {
	return map[models.Modality]bool{models.ModalityLLM: true, models.ModalityVLM: true}
}
func (a *remoteStubAdapter) GetMemoryGB(m models.ModelSpec) float64 { return m.EstRamGB }
func (a *remoteStubAdapter) ActiveHTTPPort(models.ModelSpec) *int   { return nil }

func (a *remoteStubAdapter) Start(_ context.Context, m models.ModelSpec) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started[m.ID]++
	a.healthy[m.ID] = true
	return nil
}

func (a *remoteStubAdapter) Stop(_ context.Context, m models.ModelSpec) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopped[m.ID]++
	a.healthy[m.ID] = false
	return nil
}

func (a *remoteStubAdapter) Health(_ context.Context, m models.ModelSpec) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.healthy[m.ID]
}

func (a *remoteStubAdapter) SetHealthy(id string, v bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.healthy[id] = v
}

func (a *remoteStubAdapter) Counts(id string) (starts, stops int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.started[id], a.stopped[id]
}

func (a *remoteStubAdapter) Invoke(_ context.Context, m models.ModelSpec, _ models.InvokeRequest, _ adapters.ProgressCallback) (models.InvokeResult, error) {
	return models.InvokeResult{Data: map[string]any{"model": m.ID, "ok": true}}, nil
}

func (a *remoteStubAdapter) StreamInvoke(context.Context, models.ModelSpec, models.InvokeRequest) (*adapters.StreamBody, error) {
	return nil, nil
}

func TestSchedulerRemoteCooperativeZeroRAMNoMutualEviction(t *testing.T) {
	tmp := t.TempDir()
	reqSSD := false
	cat := &models.ModelCatalog{
		Models: []models.ModelSpec{
			{
				ID: "local-excl", Name: "Local Exclusive", Modality: models.ModalityLLM, Engine: "llama_cpp",
				Path: tmp, EstRamGB: 33, Tier: models.TierExclusive, IdleTTLSec: 600, RequiresExternalSD: &reqSSD,
			},
			{
				ID: "remote-coop", Name: "Remote Coop", Modality: models.ModalityLLM, Engine: "llama_cpp",
				Path: "/nonexistent/remote", EstRamGB: 0, Tier: models.TierCooperative, IdleTTLSec: 900,
				RequiresExternalSD: &reqSSD,
				EngineConfig: map[string]any{
					"base_url": "http://192.168.10.20:18095",
				},
			},
			{
				ID: "always-on-coop", Name: "Always On Coop", Modality: models.ModalityLLM, Engine: "llama_cpp",
				Path: "/nonexistent/always", EstRamGB: 0, Tier: models.TierCooperative, IdleTTLSec: 0,
				RequiresExternalSD: &reqSSD,
				EngineConfig: map[string]any{
					"base_url": "http://192.168.10.21:18096",
				},
			},
		},
	}
	if err := cat.Validate(); err != nil {
		t.Fatalf("catalog validate failed: %v", err)
	}

	reg := adapters.NewRegistry()
	stub := newRemoteStubAdapter()
	_ = reg.Register(stub)
	vg := memory.NewVolumeGuard(config.StorageConfig{ExternalRoot: tmp, ModelsRoot: tmp, CachesRoot: tmp, OutputsRoot: tmp})
	memCfg := config.MemoryConfig{
		TotalSystemGB: 64, SoftBudgetGB: 40, HardBudgetGB: 50, MicroBudgetGB: 6,
		SystemReserveGB: 14, ReaperIntervalSec: 15, DrainTimeoutSec: 5,
		EnforceLivePressure: true, SwapHardLimitGB: 32,
	}

	var pressure atomic.Value
	pressure.Store("normal")
	probe := func() models.MemorySnapshot {
		return models.MemorySnapshot{
			TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 12, SwapUsedGB: 0,
			PressureLevel: pressure.Load().(string),
		}
	}
	sched := New(memCfg, cat, reg, vg, probe, nil)

	// 1. Load remote cooperative alone -> Mac allocated_gb == 0.
	lRem, err := sched.Acquire(context.Background(), "remote-coop")
	if err != nil {
		t.Fatalf("acquire remote-coop failed: %v", err)
	}
	sched.Release(context.Background(), lRem)
	if got := sched.Status()["allocated_gb"].(float64); got != 0 {
		t.Fatalf("expected allocated_gb == 0 for remote cooperative model, got %v", got)
	}

	// 2. Load Mac exclusive model -> must NOT evict remote-coop!
	lExcl, err := sched.Acquire(context.Background(), "local-excl")
	if err != nil {
		t.Fatalf("acquire local-excl failed: %v", err)
	}
	sched.Release(context.Background(), lExcl)
	if !sched.IsLoaded("remote-coop") || !sched.IsLoaded("local-excl") {
		t.Fatalf("loading local exclusive must not evict zero-RAM remote cooperative slot")
	}
	if got := sched.Status()["allocated_gb"].(float64); got != 33 {
		t.Fatalf("expected allocated_gb == 33, got %v", got)
	}

	// 3. Load second remote cooperative while Mac exclusive is loaded and even under critical Mac pressure -> must NOT evict local-excl!
	pressure.Store("critical")
	lAlways, err := sched.Acquire(context.Background(), "always-on-coop")
	if err != nil {
		t.Fatalf("acquire always-on-coop under local critical pressure failed: %v", err)
	}
	sched.Release(context.Background(), lAlways)
	if !sched.IsLoaded("local-excl") {
		t.Fatalf("loading remote cooperative must not evict local exclusive slot")
	}

	// 4. Remote idle_ttl_sec reaping stops remote-coop but leaves idle_ttl_sec==0 always-on-coop intact.
	sched.stateMu.Lock()
	sched.slots["remote-coop"].LastUsedAt -= 1000
	sched.slots["always-on-coop"].LastUsedAt -= 1000
	sched.stateMu.Unlock()

	evicted := sched.ReapIdleOnce(context.Background())
	if len(evicted) != 1 || evicted[0] != "remote-coop" {
		t.Fatalf("expected only remote-coop to be reaped, got %v", evicted)
	}
	if sched.IsLoaded("remote-coop") {
		t.Fatalf("remote-coop should be unloaded after idle reap")
	}
	if !sched.IsLoaded("always-on-coop") {
		t.Fatalf("always-on-coop (idle_ttl_sec=0) must remain loaded")
	}
	_, stops := stub.Counts("remote-coop")
	if stops != 1 {
		t.Fatalf("expected adapter.Stop called once on idle reap, got %d", stops)
	}

	// 5. Explicit EvictModel triggers adapter.Stop for cooperative remote slot.
	ok, err := sched.EvictModel(context.Background(), "always-on-coop")
	if err != nil || !ok {
		t.Fatalf("EvictModel(always-on-coop) failed: ok=%v err=%v", ok, err)
	}
	_, stopsAlways := stub.Counts("always-on-coop")
	if stopsAlways != 1 {
		t.Fatalf("expected adapter.Stop called once on explicit EvictModel, got %d", stopsAlways)
	}

	// 6. Calling a zero-RAM remote cooperative model in foreground must NOT evict a local BackgroundOwned slot.
	sched.stateMu.Lock()
	sched.slots["local-excl"].BackgroundOwned = true
	sched.stateMu.Unlock()
	lRem2, err := sched.Acquire(context.Background(), "remote-coop")
	if err != nil {
		t.Fatalf("acquire remote-coop alongside background local-excl failed: %v", err)
	}
	sched.Release(context.Background(), lRem2)
	if !sched.IsLoaded("local-excl") {
		t.Fatalf("zero-RAM remote cooperative foreground request must not evict local BackgroundOwned slot")
	}
}

func TestSchedulerRemoteUnhealthySelfHealsOnNextRequest(t *testing.T) {
	tmp := t.TempDir()
	reqSSD := false
	cat := &models.ModelCatalog{
		Models: []models.ModelSpec{
			{
				ID: "remote-selfheal", Name: "Remote Self-Heal", Modality: models.ModalityLLM, Engine: "llama_cpp",
				Path: "/nonexistent/remote", EstRamGB: 0, Tier: models.TierCooperative, IdleTTLSec: 900,
				RequiresExternalSD: &reqSSD,
				EngineConfig: map[string]any{
					"base_url": "http://192.168.10.20:18095",
				},
			},
		},
	}
	reg := adapters.NewRegistry()
	stub := newRemoteStubAdapter()
	_ = reg.Register(stub)
	vg := memory.NewVolumeGuard(config.StorageConfig{ExternalRoot: tmp, ModelsRoot: tmp, CachesRoot: tmp, OutputsRoot: tmp})
	memCfg := config.MemoryConfig{
		TotalSystemGB: 64, SoftBudgetGB: 40, HardBudgetGB: 50, MicroBudgetGB: 6,
		SystemReserveGB: 14, ReaperIntervalSec: 15, DrainTimeoutSec: 5, SwapHardLimitGB: 32,
	}
	sched := New(memCfg, cat, reg, vg, func() models.MemorySnapshot {
		return models.MemorySnapshot{TotalGB: 64, AvailableGB: 40, PressureLevel: "normal"}
	}, nil)

	// Initial invoke -> Start called once.
	if _, err := sched.Invoke(context.Background(), models.InvokeRequest{ModelID: "remote-selfheal", Payload: map[string]any{}}, nil); err != nil {
		t.Fatalf("first Invoke failed: %v", err)
	}
	starts, stops := stub.Counts("remote-selfheal")
	if starts != 1 || stops != 0 {
		t.Fatalf("after first invoke: starts=%d stops=%d, want 1/0", starts, stops)
	}

	// Second invoke while healthy -> reuses slot (no extra Start).
	if _, err := sched.Invoke(context.Background(), models.InvokeRequest{ModelID: "remote-selfheal", Payload: map[string]any{}}, nil); err != nil {
		t.Fatalf("second Invoke failed: %v", err)
	}
	starts, _ = stub.Counts("remote-selfheal")
	if starts != 1 {
		t.Fatalf("healthy slot should be reused without extra Start, got %d", starts)
	}

	// Simulate remote machine going to sleep -> Health() becomes false.
	stub.SetHealthy("remote-selfheal", false)

	// Next invoke detects Health() == false, evicts stale slot, and re-runs Start() to wake & restart!
	if _, err := sched.Invoke(context.Background(), models.InvokeRequest{ModelID: "remote-selfheal", Payload: map[string]any{}}, nil); err != nil {
		t.Fatalf("self-heal Invoke failed: %v", err)
	}
	starts, stops = stub.Counts("remote-selfheal")
	if starts != 2 || stops != 1 {
		t.Fatalf("expected stale slot cleanup (stops=1) and restart (starts=2), got starts=%d stops=%d", starts, stops)
	}
}
