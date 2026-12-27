package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

func TestSplashIdleLockfileBusyAndRollbackP0_4(t *testing.T) {
	tmp := t.TempDir()
	origDir := splashStateDirOverride
	origStatus := splashStatusFn
	origRestart := splashRestartFn
	origPID := splashPIDFn
	origWait := splashWaitTimeout
	origPoll := splashWaitPollInterval
	defer func() {
		splashStateDirOverride = origDir
		splashStatusFn = origStatus
		splashRestartFn = origRestart
		splashPIDFn = origPID
		splashWaitTimeout = origWait
		splashWaitPollInterval = origPoll
	}()

	splashStateDirOverride = tmp
	splashWaitTimeout = 150 * time.Millisecond
	splashWaitPollInterval = 25 * time.Millisecond
	splashPIDFn = func() int { return 1001 }

	_, policyPath, gatePath := splashPolicyPaths()
	if filepath.Base(gatePath) != "tarmac-inference.lock" {
		t.Fatalf("expected tarmac-inference.lock, got %s", gatePath)
	}

	// 1. Holding shared lock on tarmac-inference.lock must block ApplySplashIdle with busy
	gateF, err := os.OpenFile(gatePath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(gateF.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	err = ApplySplashIdle("", 15)
	_ = syscall.Flock(int(gateF.Fd()), syscall.LOCK_UN)
	_ = gateF.Close()
	if pe, ok := err.(*SplashPolicyError); !ok || pe.Code != "busy" {
		t.Fatalf("expected busy when tarmac-inference.lock held, got %v", err)
	}

	// 2. Busy checks: http.requests.active != 0, weights.restoring == true, non-array active_requests
	busyCases := []map[string]any{
		{"ready": true, "tarmac_idle_policy": 1, "active_requests": []any{}, "http": map[string]any{"requests": map[string]any{"active": 1}}, "weights": map[string]any{"restoring": false, "idle_release_seconds": 600}, "instance": map[string]any{"pid": 1001}},
		{"ready": true, "tarmac_idle_policy": 1, "active_requests": []any{}, "http": map[string]any{"requests": map[string]any{"active": 0}}, "weights": map[string]any{"restoring": true, "idle_release_seconds": 600}, "instance": map[string]any{"pid": 1001}},
		{"ready": true, "tarmac_idle_policy": 1, "active_requests": "bad", "http": map[string]any{"requests": map[string]any{"active": 0}}, "weights": map[string]any{"restoring": false, "idle_release_seconds": 600}, "instance": map[string]any{"pid": 1001}},
	}
	for i, st := range busyCases {
		splashStatusFn = func(string) (map[string]any, error) { return st, nil }
		err := ApplySplashIdle("", 20)
		if pe, ok := err.(*SplashPolicyError); !ok || pe.Code != "busy" {
			t.Errorf("busyCase[%d]: expected busy, got %v", i, err)
		}
	}

	// 3. Rollback on post-restart verification failure
	_ = os.WriteFile(policyPath, []byte(`{"minutes":10}`+"\n"), 0o644)
	var restarts atomic.Int32
	splashRestartFn = func() error {
		restarts.Add(1)
		return nil
	}
	// Always report old pid/seconds so new minutes=25 never verifies -> must roll back to 10
	splashStatusFn = func(string) (map[string]any, error) {
		return map[string]any{
			"ready":              true,
			"tarmac_idle_policy": 1,
			"active_requests":    []any{},
			"http":               map[string]any{"requests": map[string]any{"active": 0}},
			"weights":            map[string]any{"restoring": false, "idle_release_seconds": 600},
			"instance":           map[string]any{"pid": 1001},
		}, nil
	}
	err = ApplySplashIdle("", 25)
	if pe, ok := err.(*SplashPolicyError); !ok || pe.Code != "rolled_back" {
		t.Fatalf("expected rolled_back error, got %v", err)
	}
	raw, _ := os.ReadFile(policyPath)
	var doc struct {
		Minutes int `json:"minutes"`
	}
	_ = json.Unmarshal(raw, &doc)
	if doc.Minutes != 10 {
		t.Fatalf("expected tarmac-idle.json rolled back to 10, got %d", doc.Minutes)
	}
}

type slowMockAdapter struct {
	*adapters.MockAdapter
	delay time.Duration
}

func (s *slowMockAdapter) Invoke(ctx context.Context, spec models.ModelSpec, req models.InvokeRequest, progress adapters.ProgressCallback) (models.InvokeResult, error) {
	select {
	case <-time.After(s.delay):
		return s.MockAdapter.Invoke(ctx, spec, req, progress)
	case <-ctx.Done():
		return models.InvokeResult{}, ctx.Err()
	}
}

func TestBackgroundTOCTOUAndStreamBackgroundGuardP0_8(t *testing.T) {
	tmp := t.TempDir()
	ext := filepath.Join(tmp, "ext")
	_ = os.MkdirAll(filepath.Join(ext, "outputs"), 0o755)
	storage := config.StorageConfig{
		UserStorage: true, ExternalRoot: ext, ModelsRoot: filepath.Join(ext, "Models"),
		CachesRoot: filepath.Join(ext, "Caches"), OutputsRoot: filepath.Join(ext, "outputs"), MinFreeGB: 0,
	}
	reqSSD := false
	cat := &models.ModelCatalog{
		Models: []models.ModelSpec{
			{ID: "fg-big", Name: "FG Big", Modality: models.ModalityLLM, Engine: "slow_mock", Path: tmp, EstRamGB: 10, Tier: models.TierWarm, Policy: "interactive", IdleTTLSec: 300, RequiresExternalSD: &reqSSD},
			{ID: "bg-big", Name: "BG Big", Modality: models.ModalityLLM, Engine: "slow_mock", Path: tmp, EstRamGB: 10, Tier: models.TierWarm, Policy: "background", IdleTTLSec: 300, RequiresExternalSD: &reqSSD},
		},
	}
	reg := adapters.NewRegistry()
	_ = reg.Register(&slowMockAdapter{MockAdapter: adapters.NewMockAdapter("slow_mock"), delay: 120 * time.Millisecond})
	memCfg := config.MemoryConfig{
		TotalSystemGB: 32, SoftBudgetGB: 12, HardBudgetGB: 15, MicroBudgetGB: 3, SystemReserveGB: 8,
		ReaperIntervalSec: 15, DrainTimeoutSec: 5, ForegroundGraceSec: 0, EnforceLivePressure: false, SwapHardLimitGB: 32,
	}
	normMem := func() models.MemorySnapshot {
		return models.MemorySnapshot{TotalGB: 32, AvailableGB: 24, UsedGB: 8, PressureLevel: "normal"}
	}
	sched := New(memCfg, cat, reg, memory.NewVolumeGuard(storage), normMem, nil)

	// 1. Concurrent RunBackground calls: strictly 1 succeeds, others deferred!
	var wg sync.WaitGroup
	var okCount, busyCount atomic.Int32
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := sched.RunBackground(context.Background(), "text", models.InvokeRequest{ModelID: "bg-big", Payload: map[string]any{}}, normMem(), false, false, nil)
			if err == nil {
				okCount.Add(1)
			} else {
				busyCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 1 || busyCount.Load() != 4 {
		t.Fatalf("expected 1 ok and 4 deferred concurrent background runs, got ok=%d busy=%d", okCount.Load(), busyCount.Load())
	}

	// 2. Load foreground model fg-big, then attempt StreamInvoke on background model bg-big:
	// must be refused (cannot evict foreground-owned slot!)
	lease, err := sched.Acquire(context.Background(), "fg-big")
	if err != nil {
		t.Fatalf("Acquire fg-big failed: %v", err)
	}
	sched.Release(context.Background(), lease)

	_, err = sched.StreamInvoke(context.Background(), models.InvokeRequest{ModelID: "bg-big", Payload: map[string]any{}})
	if err == nil {
		t.Fatalf("expected StreamInvoke on background model to be rejected when foreground slot is resident")
	}
	if !sched.IsLoaded("fg-big") {
		t.Fatalf("foreground model fg-big was evicted by background StreamInvoke!")
	}

	// 3. transitionActive must make BackgroundReason return "transition" and prefill return "slot_busy"
	sched.lockTransition()
	reason := sched.BackgroundReason(normMem(), false, false, "")
	pfReason := sched.PrefillSkipReason("fg-big", "abc", 60)
	sched.unlockTransition()
	if reason != "transition" {
		t.Fatalf("expected BackgroundReason=transition while transitionMu held, got %q", reason)
	}
	if pfReason != "slot_busy" {
		t.Fatalf("expected PrefillSkipReason=slot_busy while transitionMu held, got %q", pfReason)
	}
}
