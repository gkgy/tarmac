package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
)

func newRound3Scheduler(t *testing.T, cat *models.ModelCatalog) *Scheduler {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.FreshConfig(tmp)
	cfg.Memory.EnforceLivePressure = false
	cfg.Storage.ExternalRoot = tmp
	cfg.Storage.OutputsRoot = filepath.Join(tmp, "outputs")
	_ = os.MkdirAll(cfg.Storage.OutputsRoot, 0o755)
	reg := adapters.NewRegistry()
	_ = reg.Register(adapters.NewMockAdapter("mock"))
	memProbe := func() models.MemorySnapshot {
		return models.MemorySnapshot{TotalGB: 96, AvailableGB: 64, UsedGB: 32, PressureLevel: "normal"}
	}
	return New(cfg.Memory, cat, reg, memory.NewVolumeGuard(cfg.Storage), memProbe, nil)
}

// P1-1: First splashRestartFn failure rollback must snapshot PID BEFORE calling rollback restart
// so waitSplashIdleApplied observes the PID change immediately instead of hanging 150s.
func TestSplashIdleRollbackUsesPreRestartPID(t *testing.T) {
	tmp := t.TempDir()
	origDir := splashStateDirOverride
	origStatus := splashStatusFn
	origRestart := splashRestartFn
	origPID := splashPIDFn
	origWait := splashWaitTimeout
	origPoll := splashWaitPollInterval
	t.Cleanup(func() {
		splashStateDirOverride = origDir
		splashStatusFn = origStatus
		splashRestartFn = origRestart
		splashPIDFn = origPID
		splashWaitTimeout = origWait
		splashWaitPollInterval = origPoll
	})
	splashStateDirOverride = tmp
	// Keep wait timeout long enough (10s) to prove we did NOT time out; rollback should finish in < 500ms!
	splashWaitTimeout = 10 * time.Second
	splashWaitPollInterval = 25 * time.Millisecond

	var curPID atomic.Int64
	curPID.Store(1001)
	var restartCalls atomic.Int32

	splashPIDFn = func() int {
		return int(curPID.Load())
	}
	splashRestartFn = func() error {
		n := restartCalls.Add(1)
		if n == 1 {
			return errors.New("initial kickstart failed")
		}
		// Rollback restart transitions PID 1001 -> 2002
		curPID.Store(2002)
		return nil
	}
	splashStatusFn = func(string) (map[string]any, error) {
		return map[string]any{
			"ready":              true,
			"tarmac_idle_policy": float64(1),
			"active_requests":    []any{},
			"http":               map[string]any{"requests": map[string]any{"active": float64(0)}},
			"weights":            map[string]any{"restoring": false, "idle_release_seconds": float64(600)},
			"instance":           map[string]any{"pid": float64(curPID.Load())},
		}, nil
	}

	start := time.Now()
	err := ApplySplashIdle("", 15)
	elapsed := time.Since(start)

	var spErr *SplashPolicyError
	if !errors.As(err, &spErr) || spErr.Code != "rolled_back" {
		t.Fatalf("expected SplashPolicyError(rolled_back), got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("rollback hung for %v (expected < 2s)", elapsed)
	}
	if restartCalls.Load() != 2 {
		t.Fatalf("expected 2 restart calls (initial + rollback), got %d", restartCalls.Load())
	}
}

// P1-6: Concurrent UpdateMemoryConfig + MemoryConfig + Status must be race-free.
func TestSchedulerUpdateMemoryConfigConcurrentRace(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "m1", Name: "M1", Modality: models.ModalityLLM, Engine: "mock",
		EstRamGB: 2, Tier: models.TierWarm, Policy: "interactive", Allocation: "on_demand",
		RequiresExternalSD: &reqSSD,
	}}}
	s := newRound3Scheduler(t, cat)

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := range 50 {
				m := s.MemoryConfig()
				m.SoftBudgetGB = 32 + float64((n+j)%8)
				s.UpdateMemoryConfig(m)
				_ = s.Status()
			}
		}(i)
	}
	wg.Wait()
}

// P2-5: admitBackgroundSlot cleanup clears s.bgCancel/s.bgDone under stateMu BEFORE closing done.
func TestAdmitBackgroundSlotCleanupClearsBeforeClose(t *testing.T) {
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{{
		ID: "bg-m", Name: "BG", Modality: models.ModalityLLM, Engine: "mock",
		EstRamGB: 2, Tier: models.TierWarm, Policy: "background", Allocation: "on_demand",
		RequiresExternalSD: &reqSSD,
	}}}
	s := newRound3Scheduler(t, cat)

	mem := models.MemorySnapshot{TotalGB: 96, AvailableGB: 64, UsedGB: 32, PressureLevel: "normal"}
	_, cleanup, err := s.admitBackgroundSlot(context.Background(), "text", "bg-m", mem, false, false, nil)
	if err != nil {
		t.Fatalf("admitBackgroundSlot failed: %v", err)
	}

	s.stateMu.Lock()
	doneCh := s.bgDone
	s.stateMu.Unlock()
	if doneCh == nil {
		t.Fatal("expected s.bgDone to be set")
	}

	go cleanup()
	<-doneCh

	// Immediately after doneCh closes, state fields must already be cleared!
	s.stateMu.Lock()
	stillCancel := s.bgCancel != nil
	stillDone := s.bgDone != nil
	s.stateMu.Unlock()
	if stillCancel || stillDone {
		t.Fatalf("expected bgCancel/bgDone cleared before done closed; got cancel=%v done=%v", stillCancel, stillDone)
	}
}
