package scheduler_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/scheduler"
	"github.com/gkgy/tarmac/internal/store"
)

func TestSchedulerTierEvictionDrainTimeoutAndSQLite(t *testing.T) {
	tmp := t.TempDir()
	reqSSD := false
	cat := &models.ModelCatalog{Models: []models.ModelSpec{
		{ID: "warm-a", Name: "Warm A", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: tmp, EstRamGB: 20, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
		{ID: "warm-b", Name: "Warm B", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: tmp, EstRamGB: 20, Tier: models.TierWarm, RequiresExternalSD: &reqSSD},
		{ID: "huge-x", Name: "Huge X", Modality: models.ModalityLLM, Engine: "llama_cpp", Path: tmp, EstRamGB: 60, Tier: models.TierExclusive, RequiresExternalSD: &reqSSD},
	}}
	_ = cat.Validate()
	st, err := store.Open(filepath.Join(tmp, "tarmac.sqlite3"), func() models.MemorySnapshot {
		return models.MemorySnapshot{TotalGB: 64, UsedGB: 16, AvailableGB: 48, WiredGB: 8, PressureLevel: "normal"}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	memCfg := config.MemoryConfig{
		TotalSystemGB: 64, SoftBudgetGB: 35, HardBudgetGB: 50, MicroBudgetGB: 4,
		SystemReserveGB: 14, ReaperIntervalSec: 15, DrainTimeoutSec: 0.15,
		ForegroundGraceSec: 0, EnforceLivePressure: false, SwapHardLimitGB: 32,
	}
	vg := memory.NewVolumeGuard(config.StorageConfig{UserStorage: true, ExternalRoot: tmp, MinFreeGB: 0})
	sched := scheduler.New(memCfg, cat, adapters.BuildMockRegistry(cat), vg, func() models.MemorySnapshot {
		return models.MemorySnapshot{TotalGB: 64, UsedGB: 16, AvailableGB: 48, WiredGB: 8, PressureLevel: "normal"}
	}, st)

	// 1. Over hard budget -> MemoryBudgetError with guidance
	_, err = sched.Acquire(context.Background(), "huge-x")
	var mbErr *models.MemoryBudgetError
	if !errors.As(err, &mbErr) || mbErr.Guidance == "" {
		t.Fatalf("expected MemoryBudgetError with guidance, got %v", err)
	}

	// 2. Acquire warm-a and keep lease active -> acquiring warm-b needs eviction -> DrainTimeoutError (Retry-After 15)
	leaseA, err := sched.Acquire(context.Background(), "warm-a")
	if err != nil {
		t.Fatal(err)
	}
	_, err = sched.Acquire(context.Background(), "warm-b")
	var drainErr *models.DrainTimeoutError
	if !errors.As(err, &drainErr) {
		t.Fatalf("expected DrainTimeoutError while warm-a active, got %v", err)
	}
	if ra, ok := models.RetryAfterHeader(err); !ok || ra != "15" {
		t.Fatalf("expected Retry-After=15 for DrainTimeoutError, got %q %v", ra, ok)
	}

	// 3. Release warm-a -> acquiring warm-b evicts warm-a cleanly
	sched.Release(context.Background(), leaseA)
	leaseB, err := sched.Acquire(context.Background(), "warm-b")
	if err != nil {
		t.Fatalf("expected warm-b acquire after release, got %v", err)
	}
	sched.Release(context.Background(), leaseB)
	if sched.IsLoaded("warm-a") || !sched.IsLoaded("warm-b") {
		t.Fatalf("expected warm-a evicted and warm-b loaded")
	}

	// 4. SQLite JobQueue + JobWorker execution
	worker := scheduler.NewJobWorker(st, sched)
	worker.PollEvery = 20 * time.Millisecond
	worker.Start()
	defer worker.Stop()

	job, err := st.SubmitJob(context.Background(), "warm-b", models.ModalityLLM, map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}, 5)
	if err != nil {
		t.Fatal(err)
	}
	worker.Wake()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := st.GetJob(job.ID)
		if cur != nil && cur.Status == models.JobCompleted {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	cur, _ := st.GetJob(job.ID)
	t.Fatalf("expected job to complete, got %+v", cur)
}
