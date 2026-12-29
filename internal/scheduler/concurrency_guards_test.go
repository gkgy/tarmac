package scheduler

import (
	"context"
	"errors"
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

func newV101TestScheduler(t *testing.T, cat *models.ModelCatalog, memCfg config.MemoryConfig, reg *adapters.Registry, probe func() models.MemorySnapshot) *Scheduler {
	t.Helper()
	tmp := t.TempDir()
	if err := cat.Validate(); err != nil {
		t.Fatalf("catalog validate: %v", err)
	}
	if reg == nil {
		reg = adapters.BuildMockRegistry(cat)
	}
	vg := memory.NewVolumeGuard(config.StorageConfig{
		UserStorage:  true,
		ExternalRoot: tmp,
		ModelsRoot:   filepath.Join(tmp, "Models"),
		CachesRoot:   filepath.Join(tmp, "Caches"),
		OutputsRoot:  filepath.Join(tmp, "outputs"),
		MinFreeGB:    0,
	})
	return New(memCfg, cat, reg, vg, probe, nil)
}

// Fix 1: After evicting an exclusive model, transient high wired_gb while Metal
// asynchronously reclaims pages must settle via bounded polling instead of immediately failing with 503.
func TestV101Fix1WiredSettleAfterEviction(t *testing.T) {
	reqSSD := false
	makeCat := func() *models.ModelCatalog {
		return &models.ModelCatalog{Models: []models.ModelSpec{
			{ID: "excl-a", Name: "Excl A", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: "/tmp/a", EstRamGB: 35, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
			{ID: "excl-b", Name: "Excl B", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: "/tmp/b", EstRamGB: 30, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
		}}
	}
	memCfg := config.MemoryConfig{
		TotalSystemGB: 64, SoftBudgetGB: 40, HardBudgetGB: 50, MicroBudgetGB: 6,
		SystemReserveGB: 14, ReaperIntervalSec: 15, DrainTimeoutSec: 5,
		ForegroundGraceSec: 0, EnforceLivePressure: true, SwapHardLimitGB: 32,
	}

	t.Run("SettlesOn4thProbe", func(t *testing.T) {
		var phase atomic.Int32
		var postEvictProbes atomic.Int32
		probe := func() models.MemorySnapshot {
			if phase.Load() == 0 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			n := postEvictProbes.Add(1)
			if n <= 3 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 45, AvailableGB: 19, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
		}

		sched := newV101TestScheduler(t, makeCat(), memCfg, nil, probe)
		sched.WiredSettleTimeout = 300 * time.Millisecond
		sched.WiredSettleInterval = 10 * time.Millisecond

		leaseA, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a failed: %v", err)
		}
		sched.Release(context.Background(), leaseA)

		phase.Store(1)
		leaseB, err := sched.Acquire(context.Background(), "excl-b")
		if err != nil {
			t.Fatalf("expected excl-b to succeed after wired_gb settled, got err=%v (probes=%d)", err, postEvictProbes.Load())
		}
		sched.Release(context.Background(), leaseB)
		if got := postEvictProbes.Load(); got != 4 {
			t.Fatalf("expected exactly 4 probes while settling, got %d", got)
		}
	})

	t.Run("SustainedHighWiredReturns503", func(t *testing.T) {
		var phase atomic.Int32
		var postEvictProbes atomic.Int32
		probe := func() models.MemorySnapshot {
			if phase.Load() == 0 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			postEvictProbes.Add(1)
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 48, AvailableGB: 16, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "normal"}
		}

		sched := newV101TestScheduler(t, makeCat(), memCfg, nil, probe)
		sched.WiredSettleTimeout = 60 * time.Millisecond
		sched.WiredSettleInterval = 15 * time.Millisecond

		leaseA, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a failed: %v", err)
		}
		sched.Release(context.Background(), leaseA)

		phase.Store(1)
		_, err = sched.Acquire(context.Background(), "excl-b")
		var mbErr *models.MemoryBudgetError
		if !errors.As(err, &mbErr) {
			t.Fatalf("expected MemoryBudgetError on sustained high wired_gb, got %v", err)
		}
		if postEvictProbes.Load() < 2 {
			t.Fatalf("expected polling retries before returning 503, got %d probes", postEvictProbes.Load())
		}
	})

	t.Run("CriticalPressureAbortsPollingImmediately", func(t *testing.T) {
		var phase atomic.Int32
		var postEvictProbes atomic.Int32
		probe := func() models.MemorySnapshot {
			if phase.Load() == 0 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			n := postEvictProbes.Add(1)
			if n == 1 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 45, AvailableGB: 19, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 58, AvailableGB: 6, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "critical"}
		}

		sched := newV101TestScheduler(t, makeCat(), memCfg, nil, probe)
		sched.WiredSettleTimeout = 2 * time.Second
		sched.WiredSettleInterval = 15 * time.Millisecond

		leaseA, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a failed: %v", err)
		}
		sched.Release(context.Background(), leaseA)

		phase.Store(1)
		t0 := time.Now()
		_, err = sched.Acquire(context.Background(), "excl-b")
		elapsed := time.Since(t0)
		var mbErr *models.MemoryBudgetError
		if !errors.As(err, &mbErr) {
			t.Fatalf("expected MemoryBudgetError on critical pressure, got %v", err)
		}
		if elapsed > 300*time.Millisecond || postEvictProbes.Load() != 2 {
			t.Fatalf("expected immediate abort on critical pressure (probes=2, <300ms), got probes=%d elapsed=%v", postEvictProbes.Load(), elapsed)
		}
	})

	t.Run("SwapHardLimitAbortsPollingImmediately", func(t *testing.T) {
		var phase atomic.Int32
		var postEvictProbes atomic.Int32
		probe := func() models.MemorySnapshot {
			if phase.Load() == 0 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			n := postEvictProbes.Add(1)
			if n == 1 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 45, AvailableGB: 19, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 45, AvailableGB: 19, WiredGB: 32.5, SwapUsedGB: 33.0, PressureLevel: "normal"}
		}

		sched := newV101TestScheduler(t, makeCat(), memCfg, nil, probe)
		sched.WiredSettleTimeout = 2 * time.Second
		sched.WiredSettleInterval = 15 * time.Millisecond

		leaseA, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a failed: %v", err)
		}
		sched.Release(context.Background(), leaseA)

		phase.Store(1)
		t0 := time.Now()
		_, err = sched.Acquire(context.Background(), "excl-b")
		elapsed := time.Since(t0)
		var mbErr *models.MemoryBudgetError
		if !errors.As(err, &mbErr) {
			t.Fatalf("expected MemoryBudgetError on swap hard limit, got %v", err)
		}
		if elapsed > 300*time.Millisecond || postEvictProbes.Load() != 2 {
			t.Fatalf("expected immediate abort on swap hard limit (probes=2, <300ms), got probes=%d elapsed=%v", postEvictProbes.Load(), elapsed)
		}
	})

	t.Run("ContextCancelExitsImmediately", func(t *testing.T) {
		var phase atomic.Int32
		probe := func() models.MemorySnapshot {
			if phase.Load() == 0 {
				return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 11.0, SwapUsedGB: 1.0, PressureLevel: "normal"}
			}
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 45, AvailableGB: 19, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "normal"}
		}

		sched := newV101TestScheduler(t, makeCat(), memCfg, nil, probe)
		sched.WiredSettleTimeout = 5 * time.Second
		sched.WiredSettleInterval = 250 * time.Millisecond

		leaseA, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a failed: %v", err)
		}
		sched.Release(context.Background(), leaseA)

		phase.Store(1)
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		t0 := time.Now()
		_, err = sched.Acquire(ctx, "excl-b")
		elapsed := time.Since(t0)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("expected immediate exit on ctx cancellation, elapsed=%v", elapsed)
		}
	})

	t.Run("NoEvictionDoesNotPoll", func(t *testing.T) {
		var probes atomic.Int32
		probe := func() models.MemorySnapshot {
			probes.Add(1)
			return models.MemorySnapshot{TotalGB: 64, UsedGB: 45, AvailableGB: 19, WiredGB: 32.5, SwapUsedGB: 1.0, PressureLevel: "normal"}
		}
		sched := newV101TestScheduler(t, makeCat(), memCfg, nil, probe)
		sched.WiredSettleTimeout = 1 * time.Second
		sched.WiredSettleInterval = 20 * time.Millisecond

		_, err := sched.Acquire(context.Background(), "excl-b")
		var mbErr *models.MemoryBudgetError
		if !errors.As(err, &mbErr) {
			t.Fatalf("expected immediate MemoryBudgetError without eviction, got %v", err)
		}
		if got := probes.Load(); got != 1 {
			t.Fatalf("expected exactly 1 probe when didEvict=false, got %d", got)
		}
	})
}

// Fix 2: During SlotDraining of excl-a (requested by excl-b), transitionMu must not
// head-of-line block unrelated ready slots (micro/cooperative), draining-slot probes (B3),
// or a third exclusive contender (excl-c).
func TestV101Fix2NoHeadOfLineBlockingDuringSlotDraining(t *testing.T) {
	reqSSD := false
	makeCat := func() *models.ModelCatalog {
		return &models.ModelCatalog{Models: []models.ModelSpec{
			{ID: "excl-a", Name: "Excl A", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: "/tmp/a", EstRamGB: 35, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
			{ID: "excl-b", Name: "Excl B", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: "/tmp/b", EstRamGB: 30, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
			{ID: "excl-c", Name: "Excl C", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: "/tmp/c", EstRamGB: 30, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
			{ID: "micro-m", Name: "Micro M", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: "/tmp/m", EstRamGB: 2, Tier: models.TierMicro, RequiresExternalSD: &reqSSD},
			{
				ID: "coop-r", Name: "Coop R", Modality: models.ModalityLLM, Engine: "llama_cpp",
				Path: "/nonexistent/remote", EstRamGB: 0, Tier: models.TierCooperative, RequiresExternalSD: &reqSSD,
				EngineConfig: map[string]any{"base_url": "http://192.168.10.20:18095"},
			},
		}}
	}
	memCfg := config.MemoryConfig{
		TotalSystemGB: 64, SoftBudgetGB: 40, HardBudgetGB: 50, MicroBudgetGB: 6,
		SystemReserveGB: 14, ReaperIntervalSec: 15, DrainTimeoutSec: 0.45,
		ForegroundGraceSec: 0, EnforceLivePressure: false, SwapHardLimitGB: 32,
	}
	probe := func() models.MemorySnapshot {
		return models.MemorySnapshot{TotalGB: 64, UsedGB: 20, AvailableGB: 44, WiredGB: 10, PressureLevel: "normal"}
	}

	t.Run("DrainTimeoutNoHOLBlocking", func(t *testing.T) {
		reg := adapters.NewRegistry()
		_ = reg.Register(newRemoteStubAdapter())
		sched := newV101TestScheduler(t, makeCat(), memCfg, reg, probe)

		// Pre-load micro-m, coop-r, and excl-a (keeping excl-a actively leased as B1).
		lMicro, err := sched.Acquire(context.Background(), "micro-m")
		if err != nil {
			t.Fatalf("preload micro-m: %v", err)
		}
		sched.Release(context.Background(), lMicro)

		lCoop, err := sched.Acquire(context.Background(), "coop-r")
		if err != nil {
			t.Fatalf("preload coop-r: %v", err)
		}
		sched.Release(context.Background(), lCoop)

		leaseB1, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a (B1): %v", err)
		}
		defer sched.Release(context.Background(), leaseB1)

		// Launch B2 (excl-b) to put excl-a into SlotDraining for 450ms.
		b2ErrCh := make(chan error, 1)
		go func() {
			_, err := sched.Acquire(context.Background(), "excl-b")
			b2ErrCh <- err
		}()

		// Wait until excl-a enters SlotDraining.
		deadline := time.Now().Add(2 * time.Second)
		for {
			sched.stateMu.Lock()
			st := sched.slots["excl-a"].State
			sched.stateMu.Unlock()
			if st == models.SlotDraining {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for excl-a to enter SlotDraining")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 1. Unrelated ready micro & cooperative slots must succeed in milliseconds.
		tMicro := time.Now()
		lm2, err := sched.Acquire(context.Background(), "micro-m")
		microDur := time.Since(tMicro)
		if err != nil {
			t.Fatalf("micro-m fast path failed during drain: %v", err)
		}
		sched.Release(context.Background(), lm2)
		if microDur > 150*time.Millisecond {
			t.Fatalf("micro-m was head-of-line blocked during drain for %v", microDur)
		}

		tCoop := time.Now()
		lc2, err := sched.Acquire(context.Background(), "coop-r")
		coopDur := time.Since(tCoop)
		if err != nil {
			t.Fatalf("coop-r fast path failed during drain: %v", err)
		}
		sched.Release(context.Background(), lc2)
		if coopDur > 150*time.Millisecond {
			t.Fatalf("coop-r was head-of-line blocked during drain for %v", coopDur)
		}

		// 2. B3 hitting draining excl-a must fail fast with ModelBusyError (409 Retry-After: 5).
		tB3 := time.Now()
		_, b3Err := sched.Acquire(context.Background(), "excl-a")
		b3Dur := time.Since(tB3)
		var busyB3 *models.ModelBusyError
		if !errors.As(b3Err, &busyB3) {
			t.Fatalf("expected B3 ModelBusyError during drain, got %v (dur=%v)", b3Err, b3Dur)
		}
		if ra, ok := models.RetryAfterHeader(b3Err); !ok || ra != "5" {
			t.Fatalf("expected B3 Retry-After=5, got %q %v", ra, ok)
		}
		if b3Dur > 150*time.Millisecond {
			t.Fatalf("B3 was blocked during drain for %v", b3Dur)
		}

		// 3. Third exclusive contender excl-c must fail fast with ModelBusyError (409 Retry-After: 5).
		tC := time.Now()
		_, cErr := sched.Acquire(context.Background(), "excl-c")
		cDur := time.Since(tC)
		var busyC *models.ModelBusyError
		if !errors.As(cErr, &busyC) {
			t.Fatalf("expected excl-c ModelBusyError during drain, got %v (dur=%v)", cErr, cDur)
		}
		if ra, ok := models.RetryAfterHeader(cErr); !ok || ra != "5" {
			t.Fatalf("expected excl-c Retry-After=5, got %q %v", ra, ok)
		}
		if cDur > 150*time.Millisecond {
			t.Fatalf("excl-c was blocked during drain for %v", cDur)
		}

		// 4. B2 must receive DrainTimeoutError (409 Retry-After: 15), and excl-a must return to SlotReady.
		b2Err := <-b2ErrCh
		var drainErr *models.DrainTimeoutError
		if !errors.As(b2Err, &drainErr) {
			t.Fatalf("expected B2 DrainTimeoutError, got %v", b2Err)
		}
		if ra, ok := models.RetryAfterHeader(b2Err); !ok || ra != "15" {
			t.Fatalf("expected B2 Retry-After=15, got %q %v", ra, ok)
		}
		if got := sched.transitionActive.Load(); got != 0 {
			t.Fatalf("expected transitionActive == 0 after drain timeout, got %d", got)
		}

		// Subsequent request on excl-a must succeed now that SlotReady is restored.
		lAfter, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("expected excl-a to recover to SlotReady after drain timeout, got %v", err)
		}
		sched.Release(context.Background(), lAfter)
	})

	t.Run("DrainCompletesCleanlyOnRelease", func(t *testing.T) {
		reg := adapters.NewRegistry()
		_ = reg.Register(newRemoteStubAdapter())
		sched := newV101TestScheduler(t, makeCat(), memCfg, reg, probe)

		leaseB1, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a: %v", err)
		}

		type res struct {
			lease models.LeaseHandle
			err   error
		}
		b2Ch := make(chan res, 1)
		go func() {
			l, err := sched.Acquire(context.Background(), "excl-b")
			b2Ch <- res{l, err}
		}()

		// Wait until excl-a enters SlotDraining, then release B1 well before timeout.
		deadline := time.Now().Add(2 * time.Second)
		for {
			sched.stateMu.Lock()
			st := sched.slots["excl-a"].State
			sched.stateMu.Unlock()
			if st == models.SlotDraining {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for excl-a to enter SlotDraining")
			}
			time.Sleep(5 * time.Millisecond)
		}
		sched.Release(context.Background(), leaseB1)

		r := <-b2Ch
		if r.err != nil {
			t.Fatalf("expected excl-b to acquire cleanly after B1 released, got %v", r.err)
		}
		sched.Release(context.Background(), r.lease)
		if sched.IsLoaded("excl-a") || !sched.IsLoaded("excl-b") {
			t.Fatalf("expected excl-a evicted and excl-b loaded")
		}
		if got := sched.transitionActive.Load(); got != 0 {
			t.Fatalf("expected transitionActive == 0, got %d", got)
		}
	})

	t.Run("ContextCancelDuringDrainRestoresSlotReady", func(t *testing.T) {
		reg := adapters.NewRegistry()
		_ = reg.Register(newRemoteStubAdapter())
		sched := newV101TestScheduler(t, makeCat(), memCfg, reg, probe)

		leaseB1, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("acquire excl-a: %v", err)
		}
		defer sched.Release(context.Background(), leaseB1)

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		_, err = sched.Acquire(ctx, "excl-b")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded on canceled drain, got %v", err)
		}
		if got := sched.transitionActive.Load(); got != 0 {
			t.Fatalf("expected transitionActive == 0 after canceled drain, got %d", got)
		}
		lAfter, err := sched.Acquire(context.Background(), "excl-a")
		if err != nil {
			t.Fatalf("expected excl-a restored to SlotReady after canceled drain, got %v", err)
		}
		sched.Release(context.Background(), lAfter)
	})
}

// Fix 3: Optional max_concurrent and kv_headroom_gb guards on ready fast path (and cold-start burst).
func TestV101Fix3MaxConcurrentAndKVHeadroomGuards(t *testing.T) {
	reqSSD := false
	mc2 := 2
	kv6 := 6.0
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{
			ID: "guarded-conc-top", Name: "Guarded Conc Top", Modality: models.ModalityLLM, Engine: "llama_cpp",
			Path: "/tmp/gct", EstRamGB: 10, Tier: models.TierWarm, RequiresExternalSD: &reqSSD,
			MaxConcurrent: &mc2,
		},
		{
			ID: "guarded-conc-ec", Name: "Guarded Conc EC", Modality: models.ModalityLLM, Engine: "llama_cpp",
			Path: "/tmp/gce", EstRamGB: 10, Tier: models.TierWarm, RequiresExternalSD: &reqSSD,
			EngineConfig: map[string]any{"max_concurrent": 2},
		},
		{
			ID: "guarded-kv-top", Name: "Guarded KV Top", Modality: models.ModalityLLM, Engine: "llama_cpp",
			Path: "/tmp/gkt", EstRamGB: 10, Tier: models.TierWarm, RequiresExternalSD: &reqSSD,
			KVHeadroomGB: &kv6,
		},
	}}
	memCfg := config.MemoryConfig{
		TotalSystemGB: 64, SoftBudgetGB: 40, HardBudgetGB: 50, MicroBudgetGB: 6,
		SystemReserveGB: 14, ReaperIntervalSec: 15, DrainTimeoutSec: 5,
		ForegroundGraceSec: 0, EnforceLivePressure: false, SwapHardLimitGB: 32,
	}

	var avail atomic.Value
	avail.Store(20.0)
	var press atomic.Value
	press.Store("normal")
	probe := func() models.MemorySnapshot {
		return models.MemorySnapshot{
			TotalGB: 64, UsedGB: 44, AvailableGB: avail.Load().(float64),
			WiredGB: 10, PressureLevel: press.Load().(string),
		}
	}
	sched := newV101TestScheduler(t, cat, memCfg, nil, probe)

	// 1. Cold-start 4-way burst against top-level max_concurrent=2 -> 2 succeed, 2 get 409 Retry-After: 5
	runBurst := func(modelID string) {
		t.Helper()
		var wg sync.WaitGroup
		var mu sync.Mutex
		var leases []models.LeaseHandle
		var busyErrs []error
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				l, err := sched.Acquire(context.Background(), modelID)
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					leases = append(leases, l)
				} else {
					busyErrs = append(busyErrs, err)
				}
			}()
		}
		wg.Wait()
		for _, l := range leases {
			sched.Release(context.Background(), l)
		}
		if len(leases) != 2 || len(busyErrs) != 2 {
			t.Fatalf("%s: expected 2 succeeded and 2 busy errors for max_concurrent=2, got ok=%d err=%d (%v)",
				modelID, len(leases), len(busyErrs), busyErrs)
		}
		for _, err := range busyErrs {
			var busy *models.ModelBusyError
			if !errors.As(err, &busy) {
				t.Fatalf("%s: expected ModelBusyError, got %v", modelID, err)
			}
			if ra, ok := models.RetryAfterHeader(err); !ok || ra != "5" {
				t.Fatalf("%s: expected Retry-After=5, got %q %v", modelID, ra, ok)
			}
		}
	}

	// Cold burst on top-level max_concurrent=2
	runBurst("guarded-conc-top")
	// Warm fast-path burst on top-level max_concurrent=2
	runBurst("guarded-conc-top")
	// Preload + warm fast-path burst on engine_config fallback max_concurrent=2
	lInit, err := sched.Acquire(context.Background(), "guarded-conc-ec")
	if err != nil {
		t.Fatalf("preload guarded-conc-ec: %v", err)
	}
	sched.Release(context.Background(), lInit)
	runBurst("guarded-conc-ec")

	// 2. KV headroom guard: 1st request allowed even when available_gb=4.0;
	// 2nd rejected with 409 Retry-After: 5 when available_gb=4.0;
	// 2nd rejected with 503 MemoryBudgetError when pressure=critical;
	// 2nd allowed when available_gb=8.0 and pressure=normal.
	lKV0, err := sched.Acquire(context.Background(), "guarded-kv-top")
	if err != nil {
		t.Fatalf("preload guarded-kv-top: %v", err)
	}
	sched.Release(context.Background(), lKV0)

	avail.Store(4.0)
	lKV1, err := sched.Acquire(context.Background(), "guarded-kv-top")
	if err != nil {
		t.Fatalf("first concurrent request must not be blocked by kv_headroom_gb: %v", err)
	}
	defer sched.Release(context.Background(), lKV1)

	_, err = sched.Acquire(context.Background(), "guarded-kv-top")
	var busyKV *models.ModelBusyError
	if !errors.As(err, &busyKV) {
		t.Fatalf("expected ModelBusyError when available_gb < kv_headroom_gb on 2nd request, got %v", err)
	}
	if ra, ok := models.RetryAfterHeader(err); !ok || ra != "5" {
		t.Fatalf("expected Retry-After=5, got %q %v", ra, ok)
	}

	press.Store("critical")
	_, err = sched.Acquire(context.Background(), "guarded-kv-top")
	var memErr *models.MemoryBudgetError
	if !errors.As(err, &memErr) {
		t.Fatalf("expected MemoryBudgetError when pressure=critical on 2nd request, got %v", err)
	}

	press.Store("normal")
	avail.Store(8.0)
	lKV2, err := sched.Acquire(context.Background(), "guarded-kv-top")
	if err != nil {
		t.Fatalf("expected 2nd request to succeed when available_gb >= kv_headroom_gb, got %v", err)
	}
	sched.Release(context.Background(), lKV2)
}
