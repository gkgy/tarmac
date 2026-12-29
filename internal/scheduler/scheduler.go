package scheduler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/activity"
	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/parameters"
	"github.com/gkgy/tarmac/internal/store"
	"github.com/google/uuid"
)

type bgCtxKey struct{}

func withBackgroundTask(ctx context.Context) context.Context {
	return context.WithValue(ctx, bgCtxKey{}, true)
}

func isBackgroundTask(ctx context.Context) bool {
	v, _ := ctx.Value(bgCtxKey{}).(bool)
	return v
}

type loadedSlot struct {
	Model           models.ModelSpec
	State           models.SlotState
	AllocatedGB     float64
	ActiveRequests  int
	BackgroundOwned bool
	LoadedAt        *float64
	LastUsedAt      float64
	DrainCh         chan struct{}
}

type prefillEntry struct {
	cancel        context.CancelFunc
	done          chan struct{}
	source        string
	preemptReason string
	mu            sync.Mutex
}

type PrefillOutcome struct {
	Status       string   `json:"status"`
	Model        string   `json:"model"`
	Reason       string   `json:"reason,omitempty"`
	PrefixHash   string   `json:"prefix_hash,omitempty"`
	TTLSec       *float64 `json:"ttl_sec,omitempty"`
	DurationMs   *float64 `json:"duration_ms,omitempty"`
	PromptTokens *int     `json:"prompt_tokens,omitempty"`
}

type Scheduler struct {
	Config              config.MemoryConfig
	Models              map[string]models.ModelSpec
	Adapters            *adapters.Registry
	VolumeGuard         *memory.VolumeGuard
	MemoryProbe         func() models.MemorySnapshot
	Store               *store.Store
	Activity            *activity.ActivityBoard
	WiredSettleTimeout  time.Duration
	WiredSettleInterval time.Duration

	transitionMu       sync.Mutex
	transitionActive   atomic.Int32
	stateMu            sync.Mutex
	slots              map[string]*loadedSlot
	leases             map[string]string
	readmit            map[string]bool
	maintenanceEngines map[string]bool
	prefillTasks       map[string]*prefillEntry
	prefillWarm        map[string]map[string]float64

	bgCancel        context.CancelFunc
	bgDone          chan struct{}
	bgKind          string
	bgModel         string
	bgSource        string
	foregroundEpoch int64
	quietUntil      float64
	admitting       int

	probeMu         sync.Mutex
	extCacheExp     float64
	extCachePorts   map[int]struct{}
	extCacheService []models.ExternalServiceStatus
	unmanagedProcs  []models.ProcessStatus

	clockStart time.Time
	reaperStop chan struct{}
	reaperDone chan struct{}
}

func New(cfg config.MemoryConfig, catalog *models.ModelCatalog, reg *adapters.Registry, vg *memory.VolumeGuard, memProbe func() models.MemorySnapshot, st *store.Store) *Scheduler {
	if memProbe == nil {
		memProbe = memory.ProbeMemory
	}
	modelMap := make(map[string]models.ModelSpec, len(catalog.Models))
	for _, m := range catalog.Models {
		modelMap[m.ID] = m
	}
	return &Scheduler{
		Config:             cfg,
		Models:             modelMap,
		Adapters:           reg,
		VolumeGuard:        vg,
		MemoryProbe:        memProbe,
		Store:              st,
		Activity:           activity.NewActivityBoard(),
		slots:              map[string]*loadedSlot{},
		leases:             map[string]string{},
		readmit:            map[string]bool{},
		maintenanceEngines: map[string]bool{},
		prefillTasks:       map[string]*prefillEntry{},
		prefillWarm:        map[string]map[string]float64{},
		quietUntil:         -1e18,
		clockStart:         time.Now(),
	}
}

const (
	defaultWiredSettleTimeout  = 2500 * time.Millisecond
	defaultWiredSettleInterval = 200 * time.Millisecond
)

var errDrainTimeout = errors.New("drain timeout")

func (s *Scheduler) wiredSettleTimeout() time.Duration {
	if s.WiredSettleTimeout > 0 {
		return s.WiredSettleTimeout
	}
	return defaultWiredSettleTimeout
}

func (s *Scheduler) wiredSettleInterval() time.Duration {
	if s.WiredSettleInterval > 0 {
		return s.WiredSettleInterval
	}
	return defaultWiredSettleInterval
}

func (s *Scheduler) lockTransition() {
	s.transitionMu.Lock()
	s.transitionActive.Add(1)
}

func (s *Scheduler) unlockTransition() {
	s.transitionActive.Add(-1)
	s.transitionMu.Unlock()
}

// waitDrainUnlocked temporarily releases transitionMu while waiting for an active
// slot to drain, and unconditionally re-acquires transitionMu before returning.
// Caller must hold transitionMu via lockTransition; transitionActive remains > 0
// so background/prefill admission still sees an active transition.
func (s *Scheduler) waitDrainUnlocked(ctx context.Context, drainCh <-chan struct{}, timeout time.Duration) error {
	s.transitionMu.Unlock()
	defer s.transitionMu.Lock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-drainCh:
		return nil
	case <-timer.C:
		return errDrainTimeout
	case <-ctx.Done():
		return ctx.Err()
	}
}

func cleanLogToken(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "unknown"
	}
	return strings.Map(func(r rune) rune {
		if r <= ' ' || r == 127 {
			return '_'
		}
		return r
	}, v)
}

func logPriorityEvent(action string, pairs ...string) {
	var sb strings.Builder
	sb.WriteString(time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	sb.WriteString(" priority ")
	sb.WriteString(action)
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			continue
		}
		sb.WriteByte(' ')
		sb.WriteString(pairs[i])
		sb.WriteByte('=')
		sb.WriteString(cleanLogToken(pairs[i+1]))
	}
	sb.WriteByte('\n')
	_, _ = os.Stderr.WriteString(sb.String())
}

func (s *Scheduler) now() float64 {
	return time.Since(s.clockStart).Seconds()
}

func (s *Scheduler) ForegroundEpoch() int64 {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.foregroundEpoch
}

func (s *Scheduler) GetModel(modelID string) (models.ModelSpec, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	m, ok := s.Models[modelID]
	if !ok {
		return models.ModelSpec{}, &models.ModelNotFoundError{Msg: fmt.Sprintf("Unknown model: %s", modelID)}
	}
	return m, nil
}

func (s *Scheduler) ReplaceCatalog(catalog *models.ModelCatalog) {
	s.stateMu.Lock()
	m := make(map[string]models.ModelSpec, len(catalog.Models))
	for _, spec := range catalog.Models {
		m[spec.ID] = spec
	}
	s.Models = m
	s.stateMu.Unlock()
	s.probeMu.Lock()
	s.extCacheExp = 0
	s.probeMu.Unlock()
}

func (s *Scheduler) IsLoaded(modelID string) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	_, ok := s.slots[modelID]
	return ok
}

func (s *Scheduler) LoadedModelIDs() map[string]bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	out := map[string]bool{}
	for id, slot := range s.slots {
		if slot.State == models.SlotLoading || slot.State == models.SlotReady {
			out[id] = true
		}
	}
	return out
}

func (s *Scheduler) IdleModelIDs() []string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	out := []string{}
	for _, slot := range s.slots {
		if slot.State == models.SlotReady && slot.ActiveRequests == 0 {
			out = append(out, slot.Model.ID)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Scheduler) PreferredModality() *models.Modality {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	var best *loadedSlot
	for _, slot := range s.slots {
		if slot.State != models.SlotReady {
			continue
		}
		if best == nil {
			best = slot
			continue
		}
		bNonMicro := best.Model.Tier != models.TierMicro
		sNonMicro := slot.Model.Tier != models.TierMicro
		if (sNonMicro && !bNonMicro) || (sNonMicro == bNonMicro && slot.LastUsedAt > best.LastUsedAt) {
			best = slot
		}
	}
	if best == nil {
		return nil
	}
	m := best.Model.Modality
	return &m
}

func (s *Scheduler) UnmanagedProcesses() []models.ProcessStatus {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.unmanagedProcs == nil {
		return []models.ProcessStatus{}
	}
	return append([]models.ProcessStatus(nil), s.unmanagedProcs...)
}

func (s *Scheduler) ActiveHTTPPorts() map[int]struct{} {
	s.stateMu.Lock()
	specs := make([]models.ModelSpec, 0, len(s.slots))
	for _, slot := range s.slots {
		specs = append(specs, slot.Model)
	}
	s.stateMu.Unlock()
	ports := map[int]struct{}{}
	for _, m := range specs {
		if ad, err := s.Adapters.Get(m.Engine); err == nil {
			if p := ad.ActiveHTTPPort(m); p != nil {
				ports[*p] = struct{}{}
			}
		}
	}
	return ports
}

func portsEqual(a, b map[int]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func (s *Scheduler) ExternalServices(fresh bool) []models.ExternalServiceStatus {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	active := s.ActiveHTTPPorts()
	if !fresh && s.extCacheExp > 0 && s.now() < s.extCacheExp && portsEqual(s.extCachePorts, active) {
		return append([]models.ExternalServiceStatus(nil), s.extCacheService...)
	}
	s.stateMu.Lock()
	specs := make([]models.ModelSpec, 0, len(s.Models))
	for _, m := range s.Models {
		specs = append(specs, m)
	}
	s.stateMu.Unlock()

	observed, snap := memory.ProbeExternalEngines(active, nil, specs)
	curPorts := s.ActiveHTTPPorts()
	filtered := []models.ExternalServiceStatus{}
	for _, svc := range observed {
		if svc.Listening {
			if _, ok := curPorts[svc.Port]; !ok {
				filtered = append(filtered, svc)
			}
		}
	}
	s.unmanagedProcs = snap.Unmanaged
	s.extCacheExp = s.now() + 2.5
	s.extCachePorts = active
	s.extCacheService = filtered
	return append([]models.ExternalServiceStatus(nil), filtered...)
}

func (s *Scheduler) ReclaimExternal(allowStop bool) map[string]any {
	s.lockTransition()
	defer s.unlockTransition()
	services := s.ExternalServices(true)
	s.stateMu.Lock()
	specs := make([]models.ModelSpec, 0, len(s.Models))
	for _, m := range s.Models {
		specs = append(specs, m)
	}
	s.stateMu.Unlock()
	_, keys := memory.ProbeTargets(specs)
	before := s.MemoryProbe()
	actions := memory.ReclaimServices(services, keys, allowStop)
	s.probeMu.Lock()
	s.extCacheExp = 0
	s.probeMu.Unlock()
	after := s.MemoryProbe()
	return map[string]any{"before": before, "after": after, "actions": actions}
}

func (s *Scheduler) Status() map[string]any {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	allocated := 0.0
	slots := make([]models.LoadedSlotInfo, 0, len(s.slots))
	for _, slot := range s.slots {
		allocated += slot.AllocatedGB
		slots = append(slots, models.LoadedSlotInfo{
			Model:           slot.Model.CloneWithoutEngineConfig(),
			State:           slot.State,
			AllocatedGB:     slot.AllocatedGB,
			ActiveRequests:  slot.ActiveRequests,
			BackgroundOwned: slot.BackgroundOwned,
			LoadedAt:        slot.LoadedAt,
			LastUsedAt:      slot.LastUsedAt,
		})
	}
	return map[string]any{
		"soft_budget_gb":  s.Config.SoftBudgetGB,
		"hard_budget_gb":  s.Config.HardBudgetGB,
		"micro_budget_gb": s.Config.MicroBudgetGB,
		"allocated_gb":    allocated,
		"loaded_slots":    slots,
	}
}

func (s *Scheduler) EnterForeground(modelID, reason string) func() {
	return s.EnterForegroundWithSource(modelID, reason, "unknown")
}

func (s *Scheduler) EnterForegroundWithSource(modelID, reason, toSource string) func() {
	s.stateMu.Lock()
	s.foregroundEpoch++
	s.admitting++
	bgCancel := s.bgCancel
	bgDone := s.bgDone
	bgModel := s.bgModel
	bgSource := s.bgSource
	s.stateMu.Unlock()

	if bgCancel != nil {
		logPriorityEvent("yield",
			"model", bgModel,
			"source", bgSource,
			"to_source", toSource,
			"to_model", modelID,
			"reason", reason,
		)
		bgCancel()
		if bgDone != nil {
			<-bgDone
		}
	}
	s.CancelAllPrefills("interactive_request")

	return func() {
		s.stateMu.Lock()
		s.admitting--
		s.quietUntil = s.now() + s.Config.ForegroundGraceSec
		s.stateMu.Unlock()
	}
}

func (s *Scheduler) readyLeaseLocked(ctx context.Context, modelID string) *models.LeaseHandle {
	slot, ok := s.slots[modelID]
	if !ok || slot.State != models.SlotReady || s.readmit[modelID] {
		return nil
	}
	if !isBackgroundTask(ctx) {
		slot.BackgroundOwned = false
	}
	id := uuid.New().String()
	s.leases[id] = modelID
	slot.ActiveRequests++
	slot.LastUsedAt = s.now()
	return &models.LeaseHandle{ID: id, ModelID: modelID, Source: activity.RequestSource(ctx)}
}

func (s *Scheduler) checkMaxConcurrentLocked(model models.ModelSpec, slot *loadedSlot) error {
	if mc := model.EffectiveMaxConcurrent(); mc > 0 && slot.ActiveRequests >= mc {
		return &models.ModelBusyError{
			Msg: fmt.Sprintf("%s reached max_concurrent limit (%d active)", model.ID, slot.ActiveRequests),
		}
	}
	return nil
}

func (s *Scheduler) checkKVHeadroom(model models.ModelSpec) error {
	headroom := model.EffectiveKVHeadroomGB()
	if headroom <= 0 {
		return nil
	}
	snap := s.MemoryProbe()
	if snap.PressureLevel == "critical" {
		return models.NewMemoryBudgetError(fmt.Sprintf(
			"%s concurrent admission rejected: live memory pressure is critical (available=%.1f GiB, kv_headroom_gb=%.1f GiB)",
			model.ID, snap.AvailableGB, headroom,
		))
	}
	if snap.AvailableGB < headroom {
		return &models.ModelBusyError{
			Msg: fmt.Sprintf("%s deferred: available memory %.1f GiB is below kv_headroom_gb %.1f GiB", model.ID, snap.AvailableGB, headroom),
		}
	}
	return nil
}

// tryAcquireReady attempts to grant a lease (or fast-reject a draining/over-cap slot)
// without acquiring transitionMu. Returns (lease, handled, err).
// When handled is false, caller must proceed to the transitionMu slow path.
func (s *Scheduler) tryAcquireReady(ctx context.Context, model models.ModelSpec, background, zeroLocalRAM bool) (*models.LeaseHandle, bool, error) {
	s.stateMu.Lock()
	curModel, ok := s.Models[model.ID]
	if !ok || curModel.Engine != model.Engine {
		s.stateMu.Unlock()
		return nil, true, &models.ModelBusyError{Msg: "Catalog changed during admission; retry"}
	}
	if s.maintenanceEngines[model.Engine] {
		s.stateMu.Unlock()
		return nil, true, &models.ModelBusyError{Msg: fmt.Sprintf("Engine maintenance in progress: %s", model.Engine)}
	}
	slot := s.slots[model.ID]
	if slot == nil {
		s.stateMu.Unlock()
		return nil, false, nil
	}
	if slot.State == models.SlotDraining {
		s.stateMu.Unlock()
		return nil, true, &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", model.ID)}
	}
	if slot.State != models.SlotReady || s.readmit[model.ID] {
		s.stateMu.Unlock()
		return nil, false, nil
	}
	if !background && !zeroLocalRAM {
		for _, other := range s.slots {
			if other.BackgroundOwned && other.Model.ID != model.ID {
				s.stateMu.Unlock()
				return nil, false, nil
			}
		}
	}
	if err := s.checkMaxConcurrentLocked(curModel, slot); err != nil {
		s.stateMu.Unlock()
		return nil, true, err
	}
	needRemoteHealth := curModel.IsRemoteLlamaCpp() || curModel.Tier == models.TierCooperative
	needKVCheck := curModel.EffectiveKVHeadroomGB() > 0 && slot.ActiveRequests >= 1
	if !needRemoteHealth && !needKVCheck {
		lease := s.readyLeaseLocked(ctx, model.ID)
		s.stateMu.Unlock()
		if lease != nil {
			return lease, true, nil
		}
		return nil, false, nil
	}
	s.stateMu.Unlock()

	if needRemoteHealth {
		ad, adErr := s.Adapters.Get(curModel.Engine)
		if adErr != nil {
			return nil, false, nil
		}
		hCtx, hCancel := context.WithTimeout(ctx, 2*time.Second)
		alive := ad.Health(hCtx, curModel)
		hCancel()
		if !alive {
			return nil, false, nil
		}
	}
	if needKVCheck {
		if err := s.checkKVHeadroom(curModel); err != nil {
			return nil, true, err
		}
	}

	s.stateMu.Lock()
	curModel, ok = s.Models[model.ID]
	if !ok || curModel.Engine != model.Engine {
		s.stateMu.Unlock()
		return nil, true, &models.ModelBusyError{Msg: "Catalog changed during admission; retry"}
	}
	if s.maintenanceEngines[model.Engine] {
		s.stateMu.Unlock()
		return nil, true, &models.ModelBusyError{Msg: fmt.Sprintf("Engine maintenance in progress: %s", model.Engine)}
	}
	slot = s.slots[model.ID]
	if slot == nil {
		s.stateMu.Unlock()
		return nil, false, nil
	}
	if slot.State == models.SlotDraining {
		s.stateMu.Unlock()
		return nil, true, &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", model.ID)}
	}
	if slot.State != models.SlotReady || s.readmit[model.ID] {
		s.stateMu.Unlock()
		return nil, false, nil
	}
	if !background && !zeroLocalRAM {
		for _, other := range s.slots {
			if other.BackgroundOwned && other.Model.ID != model.ID {
				s.stateMu.Unlock()
				return nil, false, nil
			}
		}
	}
	if err := s.checkMaxConcurrentLocked(curModel, slot); err != nil {
		s.stateMu.Unlock()
		return nil, true, err
	}
	if !needKVCheck && curModel.EffectiveKVHeadroomGB() > 0 && slot.ActiveRequests >= 1 {
		s.stateMu.Unlock()
		if err := s.checkKVHeadroom(curModel); err != nil {
			return nil, true, err
		}
		s.stateMu.Lock()
		curModel, ok = s.Models[model.ID]
		if !ok || curModel.Engine != model.Engine {
			s.stateMu.Unlock()
			return nil, true, &models.ModelBusyError{Msg: "Catalog changed during admission; retry"}
		}
		if s.maintenanceEngines[model.Engine] {
			s.stateMu.Unlock()
			return nil, true, &models.ModelBusyError{Msg: fmt.Sprintf("Engine maintenance in progress: %s", model.Engine)}
		}
		slot = s.slots[model.ID]
		if slot == nil {
			s.stateMu.Unlock()
			return nil, false, nil
		}
		if slot.State == models.SlotDraining {
			s.stateMu.Unlock()
			return nil, true, &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", model.ID)}
		}
		if slot.State != models.SlotReady || s.readmit[model.ID] {
			s.stateMu.Unlock()
			return nil, false, nil
		}
		if err := s.checkMaxConcurrentLocked(curModel, slot); err != nil {
			s.stateMu.Unlock()
			return nil, true, err
		}
	}
	lease := s.readyLeaseLocked(ctx, model.ID)
	s.stateMu.Unlock()
	if lease != nil {
		return lease, true, nil
	}
	return nil, false, nil
}

// tryAdmitReadyInTransition enforces max_concurrent and kv_headroom_gb guards
// when reusing an already-ready slot while transitionMu is held.
func (s *Scheduler) tryAdmitReadyInTransition(ctx context.Context, model models.ModelSpec) (*models.LeaseHandle, error) {
	s.stateMu.Lock()
	curModel, ok := s.Models[model.ID]
	if !ok {
		curModel = model
	}
	slot, exists := s.slots[model.ID]
	if !exists || slot.State != models.SlotReady || s.readmit[model.ID] {
		if exists && slot.State == models.SlotDraining {
			s.stateMu.Unlock()
			return nil, &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", model.ID)}
		}
		s.stateMu.Unlock()
		return nil, nil
	}
	if err := s.checkMaxConcurrentLocked(curModel, slot); err != nil {
		s.stateMu.Unlock()
		return nil, err
	}
	needKVCheck := curModel.EffectiveKVHeadroomGB() > 0 && slot.ActiveRequests >= 1
	if !needKVCheck {
		lease := s.readyLeaseLocked(ctx, model.ID)
		s.stateMu.Unlock()
		return lease, nil
	}
	s.stateMu.Unlock()

	if err := s.checkKVHeadroom(curModel); err != nil {
		return nil, err
	}

	s.stateMu.Lock()
	curModel, ok = s.Models[model.ID]
	if !ok {
		curModel = model
	}
	slot, exists = s.slots[model.ID]
	if !exists || slot.State != models.SlotReady || s.readmit[model.ID] {
		if exists && slot.State == models.SlotDraining {
			s.stateMu.Unlock()
			return nil, &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", model.ID)}
		}
		s.stateMu.Unlock()
		return nil, nil
	}
	if err := s.checkMaxConcurrentLocked(curModel, slot); err != nil {
		s.stateMu.Unlock()
		return nil, err
	}
	lease := s.readyLeaseLocked(ctx, model.ID)
	s.stateMu.Unlock()
	return lease, nil
}

func (s *Scheduler) requireVolume(model models.ModelSpec) error {
	if !model.RequiresExternalSSD() {
		return nil
	}
	if model.Source != nil && strings.HasPrefix(model.Path, "/Volumes/") {
		if _, err := os.Stat(model.ExpandedPath()); err != nil {
			return &models.VolumeUnavailableError{Msg: fmt.Sprintf("Model volume or file unavailable: %s", model.Path)}
		}
	}
	st := s.VolumeGuard.Status()
	if !st.Healthy {
		return &models.VolumeUnavailableError{Msg: st.Message}
	}
	return nil
}

func (s *Scheduler) planEvictionsLocked(model models.ModelSpec, allocation float64) ([]*loadedSlot, error) {
	cfg := s.Config
	var limit float64
	switch model.Tier {
	case models.TierMicro:
		limit = cfg.MicroBudgetGB
	case models.TierWarm:
		limit = cfg.SoftBudgetGB
	case models.TierCooperative:
		limit = cfg.HardBudgetGB
	default:
		limit = cfg.HardBudgetGB
	}
	if math.IsNaN(allocation) || math.IsInf(allocation, 0) || allocation < 0 || allocation > limit {
		return nil, models.NewMemoryBudgetError(fmt.Sprintf("Allocation for %s exceeds its %g GiB tier limit", model.ID, limit))
	}
	if allocation == 0 {
		if !model.AllowsZeroLocalRAM() {
			return nil, models.NewMemoryBudgetError(fmt.Sprintf("Allocation for %s must be positive", model.ID))
		}
		// Remote / cooperative zero-local-RAM slot never consumes local memory and never evicts local models.
		return nil, nil
	}
	tierRank := map[models.ResidencyTier]int{
		models.TierExclusive:   0,
		models.TierWarm:        1,
		models.TierCooperative: 2,
		models.TierMicro:       3,
	}
	slots := make([]*loadedSlot, 0, len(s.slots))
	microSum := 0.0
	total := allocation
	for _, slot := range s.slots {
		total += slot.AllocatedGB
		if slot.Model.Tier == models.TierMicro {
			microSum += slot.AllocatedGB
		}
		// Never evict a zero-local-RAM cooperative slot for local memory pressure.
		if slot.Model.Tier == models.TierCooperative && slot.AllocatedGB <= 0 {
			continue
		}
		slots = append(slots, slot)
	}
	sort.Slice(slots, func(i, j int) bool {
		ri, rj := tierRank[slots[i].Model.Tier], tierRank[slots[j].Model.Tier]
		if ri != rj {
			return ri < rj
		}
		return slots[i].LastUsedAt < slots[j].LastUsedAt
	})
	if model.Tier == models.TierMicro {
		if microSum+allocation > cfg.MicroBudgetGB || total > cfg.HardBudgetGB {
			return nil, models.NewMemoryBudgetError(fmt.Sprintf("Insufficient memory for micro model %s", model.ID))
		}
		return nil, nil
	}
	var victims []*loadedSlot
	for _, slot := range slots {
		if slot.Model.Tier == models.TierMicro {
			break
		}
		if slot.AllocatedGB <= 0 {
			continue
		}
		if model.Tier == models.TierWarm && total <= cfg.SoftBudgetGB {
			break
		}
		if model.Tier == models.TierCooperative && total <= cfg.HardBudgetGB {
			break
		}
		victims = append(victims, slot)
		total -= slot.AllocatedGB
	}
	for _, slot := range slots {
		if total <= cfg.HardBudgetGB {
			break
		}
		if slot.Model.Tier == models.TierMicro && slot.Model.Policy != "pinned_coop" {
			victims = append(victims, slot)
			total -= slot.AllocatedGB
		}
	}
	if total > cfg.HardBudgetGB {
		return nil, models.NewMemoryBudgetError(fmt.Sprintf("Pinned services leave insufficient budget for %s", model.ID))
	}
	if model.Tier == models.TierWarm && total > cfg.SoftBudgetGB {
		return nil, models.NewMemoryBudgetError(fmt.Sprintf("Insufficient soft-budget memory for warm model %s", model.ID))
	}
	return victims, nil
}

func (s *Scheduler) Acquire(ctx context.Context, modelID string) (models.LeaseHandle, error) {
	model, err := s.GetModel(modelID)
	if err != nil {
		return models.LeaseHandle{}, err
	}
	if model.Engine == "auto_route" {
		return models.LeaseHandle{}, &models.AdapterUnavailableError{
			Msg: fmt.Sprintf("Virtual auto_route model %s is only supported by /v1/chat/completions", model.ID),
		}
	}
	bg := isBackgroundTask(ctx)
	zeroLocalRAM := model.EstRamGB == 0 && model.AllowsZeroLocalRAM()
	if !bg && !zeroLocalRAM {
		done := s.EnterForegroundWithSource(modelID, "admission", activity.RequestSource(ctx))
		defer done()
	}
	lease, err := s.acquireInternal(ctx, model, bg)
	if err != nil {
		s.recordError(model, "admission", err)
		return models.LeaseHandle{}, err
	}
	class := "foreground"
	if bg {
		s.stateMu.Lock()
		if s.bgKind != "" {
			class = s.bgKind
		} else {
			class = "text"
		}
		s.stateMu.Unlock()
	}
	logPriorityEvent("admit", "model", model.ID, "source", lease.Source, "class", class)
	return lease, nil
}

func (s *Scheduler) recordError(model models.ModelSpec, phase string, err error) {
	if s.Store != nil {
		s.Store.RecordIncident(model, phase, err)
	}
	var opErr *models.AdapterOperationError
	if errors.As(err, &opErr) && opErr.UpstreamStatus == 507 {
		s.stateMu.Lock()
		if _, ok := s.slots[model.ID]; ok {
			s.readmit[model.ID] = true
		}
		s.stateMu.Unlock()
	}
}

func (s *Scheduler) MemoryConfig() config.MemoryConfig {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.Config
}

func (s *Scheduler) UpdateMemoryConfig(mem config.MemoryConfig) {
	s.stateMu.Lock()
	s.Config = mem
	s.stateMu.Unlock()
}

func (s *Scheduler) acquireInternal(ctx context.Context, model models.ModelSpec, background bool) (models.LeaseHandle, error) {
	memCfg := s.MemoryConfig()
	if model.EstRamGB > memCfg.HardBudgetGB {
		return models.LeaseHandle{}, models.NewMemoryBudgetError(fmt.Sprintf("%s exceeds the %g GiB hard budget", model.ID, memCfg.HardBudgetGB))
	}
	if err := s.requireVolume(model); err != nil {
		return models.LeaseHandle{}, err
	}

	zeroLocalRAM := model.EstRamGB == 0 && model.AllowsZeroLocalRAM()
	if lease, handled, err := s.tryAcquireReady(ctx, model, background, zeroLocalRAM); handled {
		if err != nil {
			return models.LeaseHandle{}, err
		}
		return *lease, nil
	}

	s.lockTransition()
	defer s.unlockTransition()

	s.stateMu.Lock()
	curModel, ok := s.Models[model.ID]
	if !ok || curModel.Engine != model.Engine {
		s.stateMu.Unlock()
		return models.LeaseHandle{}, &models.ModelBusyError{Msg: "Catalog changed during admission; retry"}
	}
	if s.maintenanceEngines[model.Engine] {
		s.stateMu.Unlock()
		return models.LeaseHandle{}, &models.ModelBusyError{Msg: fmt.Sprintf("Engine maintenance in progress: %s", model.Engine)}
	}
	model = curModel
	s.stateMu.Unlock()

	if err := s.requireVolume(model); err != nil {
		return models.LeaseHandle{}, err
	}
	zeroLocalRAM = model.EstRamGB == 0 && model.AllowsZeroLocalRAM()
	if !zeroLocalRAM {
		reason := "interactive_request"
		if background {
			reason = "background_request"
		}
		s.CancelAllPrefills(reason)
	}

	didEvict := false

	s.stateMu.Lock()
	var handoffs []*loadedSlot
	if !background && !zeroLocalRAM {
		for _, slot := range s.slots {
			if slot.BackgroundOwned && slot.Model.ID != model.ID {
				handoffs = append(handoffs, slot)
			}
		}
	}
	needReadmit := s.readmit[model.ID]
	existingSlot := s.slots[model.ID]
	if existingSlot != nil && existingSlot.State == models.SlotDraining {
		s.stateMu.Unlock()
		return models.LeaseHandle{}, &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", model.ID)}
	}
	checkRemoteHealth := existingSlot != nil && existingSlot.State == models.SlotReady && !needReadmit &&
		(model.IsRemoteLlamaCpp() || model.Tier == models.TierCooperative)
	s.stateMu.Unlock()

	if len(handoffs) == 0 && !checkRemoteHealth {
		lease, err := s.tryAdmitReadyInTransition(ctx, model)
		if err != nil {
			return models.LeaseHandle{}, err
		}
		if lease != nil {
			return *lease, nil
		}
	}

	if checkRemoteHealth {
		if ad, adErr := s.Adapters.Get(model.Engine); adErr == nil {
			hCtx, hCancel := context.WithTimeout(ctx, 2*time.Second)
			alive := ad.Health(hCtx, model)
			hCancel()
			if alive {
				if len(handoffs) == 0 {
					lease, err := s.tryAdmitReadyInTransition(ctx, model)
					if err != nil {
						return models.LeaseHandle{}, err
					}
					if lease != nil {
						return *lease, nil
					}
				}
			} else {
				// Remote endpoint went offline / slept; evict stale slot so Start() wakes & restarts it.
				if err := s.evictSlotLocked(ctx, existingSlot); err != nil {
					return models.LeaseHandle{}, err
				}
				didEvict = true
				existingSlot = nil
				logPriorityEvent("release", "model", model.ID, "previous", model.ID, "reason", "unhealthy_slot_reheal")
			}
		}
	}

	if needReadmit && existingSlot != nil {
		if background && !existingSlot.BackgroundOwned {
			return models.LeaseHandle{}, &models.ModelBusyError{Msg: "Background inference deferred: foreground_resident"}
		}
		if err := s.evictSlotLocked(ctx, existingSlot); err != nil {
			return models.LeaseHandle{}, err
		}
		didEvict = true
		if s.Store != nil {
			s.Store.RecordAction(model, model, "readmit_after_507")
		}
	}

	adapter, err := s.Adapters.Get(model.Engine)
	if err != nil {
		return models.LeaseHandle{}, err
	}
	if !adapter.SupportedModalities()[model.Modality] {
		return models.LeaseHandle{}, &models.AdapterUnavailableError{Msg: fmt.Sprintf("%s does not support %s", model.Engine, model.Modality)}
	}
	allocation := adapter.GetMemoryGB(model)
	target := memory.ModelAttachment(model)
	var services []models.ExternalServiceStatus
	if (model.Tier != models.TierMicro && allocation > 0) || target != nil {
		services = s.ExternalServices(target != nil)
	}
	incremental := allocation
	if target != nil {
		activePorts := s.ActiveHTTPPorts()
		foundPort := false
		for _, svc := range services {
			if svc.Port != target.Port {
				continue
			}
			foundPort = true
			if svc.Residency == "port_conflict" || svc.Name != target.Name {
				summary := ""
				if svc.CmdlineSummary != nil {
					summary = *svc.CmdlineSummary
				}
				pid := 0
				if svc.PID != nil {
					pid = *svc.PID
				}
				return models.LeaseHandle{}, &models.AdapterOperationError{
					Msg: fmt.Sprintf("%s: port %d belongs to %s (PID %d)", model.ID, svc.Port, summary, pid),
				}
			}
			if svc.PID == nil {
				return models.LeaseHandle{}, &models.AdapterOperationError{
					Msg: fmt.Sprintf("%s: cannot verify listener on port %d", model.ID, svc.Port),
				}
			}
			if svc.Residency == "loaded" {
				for _, lm := range svc.LoadedModels {
					if lm == target.Alias {
						incremental = 0
						break
					}
				}
			}
		}
		if target.Name == "Splash" && !foundPort {
			if _, ok := activePorts[target.Port]; !ok {
				return models.LeaseHandle{}, &models.AdapterOperationError{
					Msg: fmt.Sprintf("%s: attached Splash unavailable on port %d", model.ID, target.Port),
				}
			}
		}
	}

	for _, slot := range handoffs {
		if err := s.evictSlotLocked(ctx, slot); err != nil {
			return models.LeaseHandle{}, err
		}
		didEvict = true
		logPriorityEvent("release", "model", model.ID, "previous", slot.Model.ID, "reason", "background_handoff")
	}

	if lease, err := s.tryAdmitReadyInTransition(ctx, model); err != nil {
		return models.LeaseHandle{}, err
	} else if lease != nil {
		return *lease, nil
	}

	s.stateMu.Lock()
	victims, budgetErr := s.planEvictionsLocked(model, allocation)
	if budgetErr != nil {
		s.stateMu.Unlock()
		var mb *models.MemoryBudgetError
		if errors.As(budgetErr, &mb) {
			if model.Tier == models.TierMicro {
				services = s.ExternalServices(false)
			}
			mb.AddBlockers(services, s.UnmanagedProcesses())
		}
		return models.LeaseHandle{}, budgetErr
	}
	for _, v := range victims {
		if v.State == models.SlotDraining || v.State == models.SlotUnloading {
			s.stateMu.Unlock()
			return models.LeaseHandle{}, &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", v.Model.ID)}
		}
	}
	victimSet := map[*loadedSlot]bool{}
	for _, v := range victims {
		victimSet[v] = true
	}
	remaining := 0.0
	for _, sl := range s.slots {
		if !victimSet[sl] {
			remaining += sl.AllocatedGB
		}
	}
	s.stateMu.Unlock()

	occupied := 0.0
	for _, svc := range services {
		if svc.Category == "cooperative" && svc.Residency != "idle" && svc.FootprintGB != nil {
			if target == nil || svc.Port != target.Port {
				occupied += *svc.FootprintGB
			}
		}
	}
	memCfg = s.MemoryConfig()
	if allocation > 0 && occupied > 0 && remaining+allocation+occupied > memCfg.HardBudgetGB {
		mb := models.NewMemoryBudgetError(fmt.Sprintf("Cooperative sessions reserve %.1f GiB", occupied))
		mb.AddBlockers(services, s.UnmanagedProcesses())
		return models.LeaseHandle{}, mb
	}
	if background {
		for _, v := range victims {
			if !v.BackgroundOwned {
				return models.LeaseHandle{}, &models.ModelBusyError{Msg: "Background inference deferred: foreground_resident"}
			}
		}
	}
	for _, v := range victims {
		if err := s.evictSlotLocked(ctx, v); err != nil {
			return models.LeaseHandle{}, err
		}
		didEvict = true
		logPriorityEvent("release", "model", model.ID, "previous", v.Model.ID, "reason", "budget_eviction")
	}

	if didEvict {
		// Re-check invariants after evictions (transitionMu may have been released during drain).
		s.stateMu.Lock()
		if _, ok := s.Models[model.ID]; !ok || s.maintenanceEngines[model.Engine] {
			s.stateMu.Unlock()
			return models.LeaseHandle{}, &models.ModelBusyError{Msg: fmt.Sprintf("Model or engine state changed during eviction: %s", model.ID)}
		}
		extraVictims, reErr := s.planEvictionsLocked(model, allocation)
		s.stateMu.Unlock()
		if reErr != nil {
			var mb *models.MemoryBudgetError
			if errors.As(reErr, &mb) {
				mb.AddBlockers(services, s.UnmanagedProcesses())
			}
			return models.LeaseHandle{}, reErr
		}
		if len(extraVictims) > 0 {
			return models.LeaseHandle{}, &models.ModelBusyError{Msg: fmt.Sprintf("Memory residency changed while draining for %s; retry shortly", model.ID)}
		}
	}

	if model.Tier != models.TierMicro && incremental > 0 {
		releasedIdle, err := s.coordinateIdleWeightsLocked(model, allocation, background)
		if err != nil {
			return models.LeaseHandle{}, err
		}
		if releasedIdle {
			didEvict = true
		}
		evictedHist, err := s.applyMemoryHistoryLocked(ctx, model, incremental, background)
		if err != nil {
			return models.LeaseHandle{}, err
		}
		if evictedHist {
			didEvict = true
		}
	}
	memCfg = s.MemoryConfig()
	if memCfg.EnforceLivePressure && model.Tier != models.TierMicro && allocation > 0 {
		snap := s.MemoryProbe()
		wiredLimit := snap.TotalGB * 0.92
		if didEvict &&
			snap.PressureLevel != "critical" &&
			snap.SwapUsedGB < memCfg.SwapHardLimitGB &&
			snap.WiredGB+incremental > wiredLimit {
			timeout := s.wiredSettleTimeout()
			interval := s.wiredSettleInterval()
			deadline := time.Now().Add(timeout)
			for snap.PressureLevel != "critical" &&
				snap.SwapUsedGB < memCfg.SwapHardLimitGB &&
				snap.WiredGB+incremental > wiredLimit {
				if err := ctx.Err(); err != nil {
					return models.LeaseHandle{}, err
				}
				rem := time.Until(deadline)
				if rem <= 0 {
					break
				}
				wait := interval
				if rem < wait {
					wait = rem
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return models.LeaseHandle{}, ctx.Err()
				case <-timer.C:
				}
				memCfg = s.MemoryConfig()
				snap = s.MemoryProbe()
				wiredLimit = snap.TotalGB * 0.92
			}
		}
		if snap.PressureLevel == "critical" || snap.WiredGB+incremental > wiredLimit || snap.SwapUsedGB >= memCfg.SwapHardLimitGB {
			mb := models.NewMemoryBudgetError(fmt.Sprintf(
				"%s requires %.1f additional GiB; pressure=%s, wired=%.1f GiB (limit %.1f), swap=%.1f GiB (limit %.1f)",
				model.ID, incremental, snap.PressureLevel, snap.WiredGB, wiredLimit, snap.SwapUsedGB, memCfg.SwapHardLimitGB,
			))
			mb.AddBlockers(services, s.UnmanagedProcesses())
			return models.LeaseHandle{}, mb
		}
	}
	if err := s.requireVolume(model); err != nil {
		return models.LeaseHandle{}, err
	}

	// Load slot
	now := s.now()
	slot := &loadedSlot{
		Model:           model,
		State:           models.SlotLoading,
		AllocatedGB:     allocation,
		BackgroundOwned: background,
		LastUsedAt:      now,
		DrainCh:         make(chan struct{}),
	}
	close(slot.DrainCh)
	s.stateMu.Lock()
	s.slots[model.ID] = slot
	s.stateMu.Unlock()

	if err := adapter.Start(ctx, model); err != nil {
		s.stateMu.Lock()
		delete(s.slots, model.ID)
		s.stateMu.Unlock()
		return models.LeaseHandle{}, err
	}
	loadedAt := s.now()
	s.stateMu.Lock()
	slot.LoadedAt = &loadedAt
	slot.LastUsedAt = loadedAt
	slot.State = models.SlotReady
	lease := s.readyLeaseLocked(ctx, model.ID)
	s.stateMu.Unlock()
	return *lease, nil
}

func (s *Scheduler) coordinateIdleWeightsLocked(model models.ModelSpec, allocation float64, background bool) (bool, error) {
	s.stateMu.Lock()
	remaining := 0.0
	for _, sl := range s.slots {
		remaining += sl.AllocatedGB
	}
	others := make([]models.ModelSpec, 0, len(s.Models))
	for _, m := range s.Models {
		if coord, _ := m.EngineConfig["coordinate_idle_weights"].(bool); coord && m.ID != model.ID {
			if _, loaded := s.slots[m.ID]; !loaded {
				others = append(others, m)
			}
		}
	}
	allModels := make([]models.ModelSpec, 0, len(s.Models))
	for _, m := range s.Models {
		allModels = append(allModels, m)
	}
	s.stateMu.Unlock()

	releasedAny := false
	softBudgetGB := s.MemoryConfig().SoftBudgetGB
	modelAtt := memory.ModelAttachment(model)
	for _, other := range others {
		target := memory.ModelAttachment(other)
		if target == nil || target.Name != "Splash" {
			continue
		}
		if modelAtt != nil && *modelAtt == *target {
			continue
		}
		if model.Tier != models.TierExclusive && remaining+allocation+other.EstRamGB <= softBudgetGB {
			continue
		}
		services := s.ExternalServices(true)
		var svc *models.ExternalServiceStatus
		for i := range services {
			if services[i].Name == target.Name && services[i].Port == target.Port {
				svc = &services[i]
				break
			}
		}
		if svc == nil || svc.Residency == "idle" {
			continue
		}
		if background {
			return releasedAny, &models.ModelBusyError{Msg: "Background inference deferred: external_resident"}
		}
		foundModel := false
		for _, lm := range svc.LoadedModels {
			if lm == target.Alias {
				foundModel = true
				break
			}
		}
		if svc.Residency != "loaded" || !foundModel || svc.PID == nil {
			return releasedAny, models.NewMemoryBudgetError(fmt.Sprintf("Cannot confirm weight residency of %s on port %d", other.ID, target.Port))
		}
		_, keys := memory.ProbeTargets(allModels)
		actions := memory.ReclaimServices([]models.ExternalServiceStatus{*svc}, keys, false)
		s.probeMu.Lock()
		s.extCacheExp = 0
		s.probeMu.Unlock()
		for _, a := range actions {
			if code, ok := a["http_status"].(int); ok && (code == 409 || code == 503) {
				return releasedAny, &models.ModelBusyError{Msg: fmt.Sprintf("%s is busy releasing weights for %s", other.ID, model.ID)}
			}
		}
		if len(actions) == 0 || actions[0]["status"] != "requested" {
			return releasedAny, models.NewMemoryBudgetError(fmt.Sprintf("Could not confirm weight release for %s", other.ID))
		}
		releasedAny = true
		if s.Store != nil {
			s.Store.RecordAction(model, other, "release_idle_weights")
		}
		logPriorityEvent("release", "model", model.ID, "previous", other.ID, "reason", "release_idle_weights")
	}
	return releasedAny, nil
}

func (s *Scheduler) applyMemoryHistoryLocked(ctx context.Context, model models.ModelSpec, incremental float64, background bool) (bool, error) {
	if s.Store == nil || !s.Store.HadMemoryFailure(model.ID) {
		return false, nil
	}
	s.stateMu.Lock()
	var idle []*loadedSlot
	for _, sl := range s.slots {
		if sl.State == models.SlotReady && sl.Model.Tier != models.TierMicro && sl.AllocatedGB > 0 && s.slotIsIdleOrPrefillOnlyLocked(sl) {
			idle = append(idle, sl)
		}
	}
	s.stateMu.Unlock()
	sort.Slice(idle, func(i, j int) bool { return idle[i].LastUsedAt < idle[j].LastUsedAt })
	evictedAny := false
	for _, sl := range idle {
		mem := s.MemoryProbe()
		if mem.AvailableGB >= incremental {
			return evictedAny, nil
		}
		if background && !sl.BackgroundOwned {
			return evictedAny, &models.ModelBusyError{Msg: "Background inference deferred: foreground_resident"}
		}
		if err := s.evictSlotLocked(ctx, sl); err != nil {
			return evictedAny, err
		}
		evictedAny = true
		s.Store.RecordAction(model, sl.Model, "evict_for_memory_history")
	}
	return evictedAny, nil
}

func (s *Scheduler) Release(ctx context.Context, lease models.LeaseHandle) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.leases[lease.ID] != lease.ModelID {
		return
	}
	delete(s.leases, lease.ID)
	slot, ok := s.slots[lease.ModelID]
	if !ok {
		return
	}
	slot.ActiveRequests--
	slot.LastUsedAt = s.now()
	if !isBackgroundTask(ctx) {
		s.quietUntil = s.now() + s.Config.ForegroundGraceSec
	}
	if slot.ActiveRequests <= 0 {
		slot.ActiveRequests = 0
		select {
		case <-slot.DrainCh:
		default:
			close(slot.DrainCh)
		}
	}
	logPriorityEvent("lease_end", "model", lease.ModelID, "source", lease.Source)
}

func (s *Scheduler) evictSlotLocked(ctx context.Context, slot *loadedSlot) error {
	s.stateMu.Lock()
	cur, exists := s.slots[slot.Model.ID]
	if !exists {
		s.stateMu.Unlock()
		return nil
	}
	if cur != slot {
		s.stateMu.Unlock()
		return &models.ModelBusyError{Msg: fmt.Sprintf("%s changed state during eviction; retry shortly", slot.Model.ID)}
	}
	if slot.State == models.SlotDraining || slot.State == models.SlotUnloading {
		s.stateMu.Unlock()
		return &models.ModelBusyError{Msg: fmt.Sprintf("%s is draining for another model; retry shortly", slot.Model.ID)}
	}
	slot.State = models.SlotDraining
	active := slot.ActiveRequests
	if active > 0 {
		select {
		case <-slot.DrainCh:
			slot.DrainCh = make(chan struct{})
		default:
		}
	}
	drainCh := slot.DrainCh
	s.stateMu.Unlock()

	s.CancelPrefill(slot.Model.ID, "slot_unloading")

	s.stateMu.Lock()
	active = slot.ActiveRequests
	drainCh = slot.DrainCh
	s.stateMu.Unlock()

	if active > 0 {
		drainTimeoutSec := s.MemoryConfig().DrainTimeoutSec
		waitErr := s.waitDrainUnlocked(ctx, drainCh, time.Duration(drainTimeoutSec*float64(time.Second)))
		if waitErr != nil {
			s.stateMu.Lock()
			if s.slots[slot.Model.ID] == slot && slot.State == models.SlotDraining {
				slot.State = models.SlotReady
			}
			s.stateMu.Unlock()
			if errors.Is(waitErr, errDrainTimeout) {
				return &models.DrainTimeoutError{Msg: fmt.Sprintf("Timed out draining %s", slot.Model.ID)}
			}
			return waitErr
		}
	}

	s.stateMu.Lock()
	if s.slots[slot.Model.ID] != slot {
		s.stateMu.Unlock()
		return nil
	}
	if slot.ActiveRequests > 0 {
		slot.State = models.SlotReady
		s.stateMu.Unlock()
		return &models.ModelBusyError{Msg: fmt.Sprintf("%s became busy during eviction; retry shortly", slot.Model.ID)}
	}
	slot.State = models.SlotUnloading
	s.stateMu.Unlock()

	ad, err := s.Adapters.Get(slot.Model.Engine)
	if err == nil {
		if stopErr := ad.Stop(context.Background(), slot.Model); stopErr != nil {
			s.stateMu.Lock()
			if s.slots[slot.Model.ID] == slot {
				slot.State = models.SlotReady
			}
			s.stateMu.Unlock()
			return &models.AdapterOperationError{Msg: fmt.Sprintf("Failed to stop %s: %v", slot.Model.ID, stopErr)}
		}
	}
	s.stateMu.Lock()
	if s.slots[slot.Model.ID] == slot {
		delete(s.slots, slot.Model.ID)
	}
	delete(s.readmit, slot.Model.ID)
	delete(s.prefillWarm, slot.Model.ID)
	s.stateMu.Unlock()
	return nil
}

func (s *Scheduler) EvictModel(ctx context.Context, modelID string) (bool, error) {
	if _, err := s.GetModel(modelID); err != nil {
		return false, err
	}
	s.lockTransition()
	defer s.unlockTransition()
	s.stateMu.Lock()
	slot := s.slots[modelID]
	s.stateMu.Unlock()
	if slot == nil {
		return false, nil
	}
	if err := s.evictSlotLocked(ctx, slot); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Scheduler) EvictAll(ctx context.Context, includeMicro bool) ([]string, error) {
	s.lockTransition()
	defer s.unlockTransition()
	s.stateMu.Lock()
	list := make([]*loadedSlot, 0, len(s.slots))
	for _, sl := range s.slots {
		if includeMicro || sl.Model.Tier != models.TierMicro {
			list = append(list, sl)
		}
	}
	s.stateMu.Unlock()
	evicted := []string{}
	for _, sl := range list {
		if err := s.evictSlotLocked(ctx, sl); err != nil {
			return evicted, err
		}
		evicted = append(evicted, sl.Model.ID)
	}
	return evicted, nil
}

func (s *Scheduler) EnterMaintenance(ctx context.Context, engines []string) (func(), error) {
	s.lockTransition()
	defer s.unlockTransition()
	s.stateMu.Lock()
	for _, e := range engines {
		if s.maintenanceEngines[e] {
			s.stateMu.Unlock()
			return nil, &models.ModelBusyError{Msg: "Engine maintenance already in progress"}
		}
	}
	engSet := map[string]bool{}
	for _, e := range engines {
		s.maintenanceEngines[e] = true
		engSet[e] = true
	}
	var affected []*loadedSlot
	for _, sl := range s.slots {
		if engSet[sl.Model.Engine] {
			affected = append(affected, sl)
		}
	}
	s.stateMu.Unlock()

	for _, sl := range affected {
		if err := s.evictSlotLocked(ctx, sl); err != nil {
			s.stateMu.Lock()
			for _, e := range engines {
				delete(s.maintenanceEngines, e)
			}
			s.stateMu.Unlock()
			return nil, err
		}
	}
	return func() {
		s.stateMu.Lock()
		for _, e := range engines {
			delete(s.maintenanceEngines, e)
		}
		s.stateMu.Unlock()
	}, nil
}

func (s *Scheduler) ReapIdleOnce(ctx context.Context) []string {
	s.lockTransition()
	defer s.unlockTransition()
	now := s.now()
	s.stateMu.Lock()
	var due []*loadedSlot
	for _, sl := range s.slots {
		if sl.State == models.SlotReady && s.slotIsIdleOrPrefillOnlyLocked(sl) && sl.Model.IdleTTLSec > 0 && now-sl.LastUsedAt >= sl.Model.IdleTTLSec {
			due = append(due, sl)
		}
	}
	s.stateMu.Unlock()
	var evicted []string
	for _, sl := range due {
		if err := s.evictSlotLocked(ctx, sl); err == nil {
			evicted = append(evicted, sl.Model.ID)
		}
	}
	return evicted
}

func (s *Scheduler) StartReaper() {
	s.stateMu.Lock()
	if s.reaperStop != nil {
		s.stateMu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	s.reaperStop = stopCh
	s.reaperDone = doneCh
	interval := time.Duration(math.Max(1, s.Config.ReaperIntervalSec) * float64(time.Second))
	s.stateMu.Unlock()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				s.ReapIdleOnce(context.Background())
			}
		}
	}()
}

func (s *Scheduler) StopReaper() {
	s.stateMu.Lock()
	stopCh := s.reaperStop
	doneCh := s.reaperDone
	s.reaperStop = nil
	s.reaperDone = nil
	s.stateMu.Unlock()
	if stopCh != nil {
		close(stopCh)
		<-doneCh
	}
}

func (s *Scheduler) applyParameters(model models.ModelSpec, req models.InvokeRequest) models.InvokeRequest {
	defaults := parameters.RequestDefaults(model.EngineConfig)
	if len(defaults) == 0 {
		return req
	}
	if _, hasWC := parameters.PositiveInt(model.EngineConfig["working_context"]); hasWC && req.Payload["max_tokens"] == nil && req.Payload["max_completion_tokens"] == nil {
		mem := s.MemoryProbe()
		if recDef, ok := parameters.Recommendation(model, mem.PressureLevel)["defaults"].(map[string]any); ok {
			defaults = recDef
		}
	}
	return parameters.ApplyDefaults(req, defaults)
}

func (s *Scheduler) Invoke(ctx context.Context, req models.InvokeRequest, progress adapters.ProgressCallback) (models.InvokeResult, error) {
	model, err := s.GetModel(req.ModelID)
	if err != nil {
		return models.InvokeResult{}, err
	}
	if model.Policy == "background" && !isBackgroundTask(ctx) {
		return s.RunBackground(ctx, "text", req, s.MemoryProbe(), false, false, nil)
	}
	track := s.Activity.StartTrack(ctx, model, req.Payload, false, true)
	lease, err := s.Acquire(ctx, model.ID)
	if err != nil {
		track.Finish("failed")
		return models.InvokeResult{}, err
	}
	defer s.Release(ctx, lease)
	track.SetState("running")
	if track.Meter != nil {
		track.Meter.Start()
	}

	ad, err := s.Adapters.Get(model.Engine)
	if err != nil {
		track.Finish("failed")
		return models.InvokeResult{}, err
	}
	req = s.applyParameters(model, req)
	res, err := ad.Invoke(ctx, model, req, progress)
	if err != nil {
		s.recordError(model, "inference", err)
		if errors.Is(err, context.Canceled) {
			track.Finish("interrupted")
		} else {
			track.Finish("failed")
		}
		return models.InvokeResult{}, err
	}
	if track.Meter != nil {
		track.Meter.ObserveResponse(res.Data)
	}
	track.Finish("ended")
	return res, nil
}

type StreamSession struct {
	Body  *adapters.StreamBody
	Meter *activity.StreamMeter
	Close func(ok bool)
}

func (s *Scheduler) StreamInvoke(ctx context.Context, req models.InvokeRequest) (*StreamSession, error) {
	model, err := s.GetModel(req.ModelID)
	if err != nil {
		return nil, err
	}
	var bgCleanup func()
	if model.Policy == "background" && !isBackgroundTask(ctx) {
		mem := s.MemoryProbe()
		queued := s.Store != nil && s.Store.HasOutstanding("")
		gpuBusy := memory.GPUBusy()
		bgCtx, cleanup, err := s.admitBackgroundSlot(ctx, "text", req.ModelID, mem, queued, gpuBusy, nil)
		if err != nil {
			return nil, err
		}
		ctx = bgCtx
		bgCleanup = cleanup
	}
	track := s.Activity.StartTrack(ctx, model, req.Payload, true, true)
	lease, err := s.Acquire(ctx, model.ID)
	if err != nil {
		if bgCleanup != nil {
			bgCleanup()
		}
		track.Finish("failed")
		return nil, err
	}
	track.SetState("running")
	if track.Meter != nil {
		track.Meter.Start()
	}
	ad, err := s.Adapters.Get(model.Engine)
	if err != nil {
		s.Release(ctx, lease)
		if bgCleanup != nil {
			bgCleanup()
		}
		track.Finish("failed")
		return nil, err
	}
	req = s.applyParameters(model, req)
	body, err := ad.StreamInvoke(ctx, model, req)
	if err != nil {
		s.recordError(model, "stream_open", err)
		s.Release(ctx, lease)
		if bgCleanup != nil {
			bgCleanup()
		}
		track.Finish("failed")
		return nil, err
	}
	var once sync.Once
	return &StreamSession{
		Body:  body,
		Meter: track.Meter,
		Close: func(ok bool) {
			once.Do(func() {
				_ = body.Close()
				if track.Meter != nil {
					if ok {
						track.Meter.MarkCompleted()
					} else {
						track.Meter.Abort()
					}
				}
				s.Release(ctx, lease)
				if bgCleanup != nil {
					bgCleanup()
				}
				if ok {
					track.Finish("ended")
				} else {
					track.Finish("interrupted")
				}
			})
		},
	}, nil
}

// --- Background Admission ---

func (s *Scheduler) backgroundReasonLocked(mem models.MemorySnapshot, queued, gpuBusy bool, modelID string) string {
	if s.admitting > 0 {
		return "inference"
	}
	if s.bgCancel != nil {
		return s.bgKind
	}
	if len(s.leases) > 0 {
		return "inference"
	}
	if len(s.prefillTasks) > 0 {
		return "prefill"
	}
	if queued {
		return "queue"
	}
	if s.now() < s.quietUntil {
		return "foreground_grace"
	}
	if len(s.maintenanceEngines) > 0 || s.transitionActive.Load() > 0 {
		return "transition"
	}
	if mem.PressureLevel != "normal" && mem.PressureLevel != "warn" {
		return "memory"
	}
	if modelID != "" {
		if m, ok := s.Models[modelID]; ok {
			if _, loaded := s.slots[modelID]; !loaded {
				if ad, err := s.Adapters.Get(m.Engine); err == nil {
					if victims, err := s.planEvictionsLocked(m, ad.GetMemoryGB(m)); err == nil {
						for _, v := range victims {
							if !v.BackgroundOwned {
								return "foreground_resident"
							}
						}
					}
				}
			}
		}
	}
	if gpuBusy {
		return "gpu"
	}
	return "idle"
}

func (s *Scheduler) BackgroundReason(mem models.MemorySnapshot, queued, gpuBusy bool, modelID string) string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.backgroundReasonLocked(mem, queued, gpuBusy, modelID)
}

func (s *Scheduler) admitBackgroundSlot(ctx context.Context, kind, modelID string, mem models.MemorySnapshot, queued, gpuBusy bool, epoch *int64) (context.Context, func(), error) {
	s.stateMu.Lock()
	reason := s.backgroundReasonLocked(mem, queued, gpuBusy, modelID)
	if epoch != nil && s.foregroundEpoch != *epoch {
		reason = "foreground_arrival"
	}
	if reason != "idle" {
		s.stateMu.Unlock()
		return nil, nil, &models.ModelBusyError{Msg: "Background inference deferred: " + reason}
	}
	bgCtx, cancel := context.WithCancel(withBackgroundTask(ctx))
	done := make(chan struct{})
	s.bgCancel = cancel
	s.bgDone = done
	s.bgKind = kind
	s.bgModel = modelID
	s.bgSource = activity.RequestSource(ctx)
	s.stateMu.Unlock()

	var cleanOnce sync.Once
	cleanup := func() {
		cleanOnce.Do(func() {
			s.stateMu.Lock()
			if s.bgDone == done {
				s.bgCancel = nil
				s.bgDone = nil
				s.bgKind = ""
				s.bgModel = ""
				s.bgSource = ""
			}
			s.stateMu.Unlock()
			cancel()
			close(done)
		})
	}
	return bgCtx, cleanup, nil
}

func (s *Scheduler) RunBackground(ctx context.Context, kind string, req models.InvokeRequest, mem models.MemorySnapshot, queued, gpuBusy bool, epoch *int64) (models.InvokeResult, error) {
	bgCtx, cleanup, err := s.admitBackgroundSlot(ctx, kind, req.ModelID, mem, queued, gpuBusy, epoch)
	if err != nil {
		return models.InvokeResult{}, err
	}
	defer cleanup()

	res, err := s.Invoke(bgCtx, req, nil)
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			return models.InvokeResult{}, &models.ModelBusyError{Msg: "Background inference deferred: inference"}
		}
		return models.InvokeResult{}, err
	}
	return res, nil
}

// --- Speculative Prefill (All 5 Safety Guards + Preemption) ---

var (
	prefillStripKeys  = map[string]bool{"max_completion_tokens": true, "stream_options": true}
	prefillBudgetKeys = map[string]bool{"max_tokens": true, "max_completion_tokens": true, "stream": true, "stream_options": true}
	nonPrefixKeys     = map[string]bool{
		"model": true, "messages": true, "ttl_sec": true, "source": true,
		"max_tokens": true, "max_completion_tokens": true, "stream": true, "stream_options": true,
		"n": true, "stop": true, "seed": true, "temperature": true, "top_p": true, "top_k": true,
		"min_p": true, "presence_penalty": true, "frequency_penalty": true, "repetition_penalty": true,
		"logit_bias": true, "logprobs": true, "top_logprobs": true, "user": true,
	}
)

func PreparePrefillPayload(model models.ModelSpec, raw map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range raw {
		if !prefillStripKeys[k] {
			out[k] = v
		}
	}
	for k, v := range parameters.RequestDefaults(model.EngineConfig) {
		if !prefillBudgetKeys[k] && out[k] == nil {
			out[k] = v
		}
	}
	out["max_tokens"] = 1
	out["stream"] = false
	return out
}

func PrefixHash(modelID string, messages any, extra map[string]any) string {
	msgBytes, _ := json.Marshal(messages)
	material := modelID + "\x00" + string(msgBytes)
	if len(extra) > 0 {
		filtered := map[string]any{}
		for k, v := range extra {
			if !nonPrefixKeys[k] && v != nil {
				filtered[k] = v
			}
		}
		if len(filtered) > 0 {
			extraBytes, _ := json.Marshal(filtered)
			material += "\x00" + string(extraBytes)
		}
	}
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])
}

func (s *Scheduler) slotIsIdleOrPrefillOnlyLocked(slot *loadedSlot) bool {
	if slot.ActiveRequests == 0 {
		return true
	}
	_, hasPF := s.prefillTasks[slot.Model.ID]
	return slot.ActiveRequests == 1 && hasPF
}

func (s *Scheduler) CancelPrefill(modelID, reason string) bool {
	s.stateMu.Lock()
	entry := s.prefillTasks[modelID]
	s.stateMu.Unlock()
	if entry == nil {
		return false
	}
	entry.mu.Lock()
	if entry.preemptReason == "" {
		entry.preemptReason = reason
	}
	entry.mu.Unlock()
	entry.cancel()
	<-entry.done
	return true
}

func (s *Scheduler) CancelAllPrefills(reason string) {
	s.stateMu.Lock()
	ids := make([]string, 0, len(s.prefillTasks))
	for id := range s.prefillTasks {
		ids = append(ids, id)
	}
	s.stateMu.Unlock()
	for _, id := range ids {
		s.CancelPrefill(id, reason)
	}
}

func (s *Scheduler) PrefillSkipReason(modelID, prefixDigest string, ttlSec float64) string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.prefillSkipReasonLocked(modelID, prefixDigest, ttlSec)
}

func (s *Scheduler) prefillSkipReasonLocked(modelID, prefixDigest string, ttlSec float64) string {
	slot, ok := s.slots[modelID]
	if !ok || slot.State != models.SlotReady || s.readmit[modelID] {
		return "model_not_loaded"
	}
	if slot.ActiveRequests > 0 || s.admitting > 0 || len(s.leases) > 0 || s.bgCancel != nil ||
		s.maintenanceEngines[slot.Model.Engine] || s.prefillTasks[modelID] != nil ||
		s.transitionActive.Load() > 0 {
		return "slot_busy"
	}
	if prefixDigest != "" && ttlSec > 0 {
		if bucket, ok := s.prefillWarm[modelID]; ok {
			if warmedAt, ok := bucket[prefixDigest]; ok && s.now()-warmedAt < ttlSec {
				return "already_warm"
			}
		}
	}
	return ""
}

const maxPrefillWarmEntriesPerModel = 256

func (s *Scheduler) SpeculativePrefill(ctx context.Context, req models.InvokeRequest, prefixDigest string, ttlSec float64, source string) (PrefillOutcome, error) {
	model, err := s.GetModel(req.ModelID)
	if err != nil {
		return PrefillOutcome{}, err
	}
	s.stateMu.Lock()
	if reason := s.prefillSkipReasonLocked(model.ID, prefixDigest, ttlSec); reason != "" {
		s.stateMu.Unlock()
		out := PrefillOutcome{Status: "skipped", Reason: reason, Model: model.ID}
		if reason == "already_warm" {
			out.PrefixHash = prefixDigest
		}
		return out, nil
	}
	slot := s.slots[model.ID]
	ad, err := s.Adapters.Get(model.Engine)
	if err != nil {
		s.stateMu.Unlock()
		return PrefillOutcome{}, err
	}
	pfCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	entry := &prefillEntry{cancel: cancel, done: doneCh, source: source}
	s.prefillTasks[model.ID] = entry
	slot.ActiveRequests++
	select {
	case <-slot.DrainCh:
		slot.DrainCh = make(chan struct{})
	default:
	}
	s.stateMu.Unlock()

	defer func() {
		s.stateMu.Lock()
		slot.ActiveRequests--
		if slot.ActiveRequests <= 0 {
			slot.ActiveRequests = 0
			select {
			case <-slot.DrainCh:
			default:
				close(slot.DrainCh)
			}
		}
		if s.prefillTasks[model.ID] == entry {
			delete(s.prefillTasks, model.ID)
		}
		s.stateMu.Unlock()
		cancel()
		close(doneCh)
	}()

	started := s.now()
	payload := PreparePrefillPayload(model, req.Payload)
	pfReq := models.InvokeRequest{ModelID: model.ID, ChatAlias: req.ChatAlias, Payload: payload}
	track := s.Activity.StartTrack(ctx, model, payload, false, false)
	track.SetState("running")

	res, invokeErr := ad.Invoke(pfCtx, model, pfReq, nil)

	entry.mu.Lock()
	preemptReason := entry.preemptReason
	entry.mu.Unlock()

	if invokeErr != nil {
		track.Finish("interrupted")
		if preemptReason != "" {
			return PrefillOutcome{Status: "preempted", Reason: preemptReason, Model: model.ID, PrefixHash: prefixDigest}, nil
		}
		var busy *models.AdapterBusyError
		if errors.As(invokeErr, &busy) {
			return PrefillOutcome{Status: "skipped", Reason: "slot_busy", Model: model.ID}, nil
		}
		return PrefillOutcome{}, invokeErr
	}
	track.Finish("ended")

	s.stateMu.Lock()
	if _, loaded := s.slots[model.ID]; loaded {
		if s.prefillWarm[model.ID] == nil {
			s.prefillWarm[model.ID] = map[string]float64{}
		}
		bucket := s.prefillWarm[model.ID]
		if _, exists := bucket[prefixDigest]; !exists && len(bucket) >= maxPrefillWarmEntriesPerModel {
			oldestKey := ""
			oldestTS := math.Inf(1)
			for k, ts := range bucket {
				if ts < oldestTS {
					oldestTS = ts
					oldestKey = k
				}
			}
			if oldestKey != "" {
				delete(bucket, oldestKey)
			}
		}
		bucket[prefixDigest] = s.now()
	}
	s.stateMu.Unlock()

	durMs := math.Round(math.Max(0, (s.now()-started)*1000.0)*10) / 10
	out := PrefillOutcome{
		Status:     "warmed",
		Model:      model.ID,
		PrefixHash: prefixDigest,
		TTLSec:     &ttlSec,
		DurationMs: &durMs,
	}
	if usage, ok := res.Data["usage"].(map[string]any); ok {
		if pt, ok := parameters.PositiveInt(usage["prompt_tokens"]); ok {
			out.PromptTokens = &pt
		}
	} else if timings, ok := res.Data["timings"].(map[string]any); ok {
		if pt, ok := parameters.PositiveInt(timings["prompt_n"]); ok {
			out.PromptTokens = &pt
		}
	}
	return out, nil
}

// --- AutoRouter (Laya-MLX System-One + 0ms tools_target + Sticky + Fallback) ---

var (
	routeKeyRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	asciiCodeRe = regexp.MustCompile(`(?i)(?:` + "```" + `|\b(?:python|javascript|typescript|rust|golang|java|cpp|bash|shell|zsh|sql|regex|json|yaml|dockerfile|kubernetes|pytest|unittest|git|curl|fastapi|pydantic|asyncio|numpy|pandas|traceback|exception|stacktrace|syntaxerror|typeerror|valueerror|keyerror|attributeerror|segfault|nullpointer|errno|bug|debug|refactor|function|def|import|const|return|select)\b|c\+\+|error:)`)
	zhCodeRe    = regexp.MustCompile(`(?:代码|编程|函数|脚本|报错|异常|堆栈|调试|重构|单测|单元测试|正则|算法|源码|编译|语法错误)`)
	zhCharRe    = regexp.MustCompile(`[\p{Han}]`)
)

type RouteDecision struct {
	TargetModelID string
	RouteKey      string
	Reason        string
	Confidence    *float64
	Source        string
}

func HasActiveTools(tools any, toolChoice any) bool {
	list, ok := tools.([]any)
	if !ok || len(list) == 0 {
		return false
	}
	if tc, ok := toolChoice.(string); ok && strings.EqualFold(strings.TrimSpace(tc), "none") {
		return false
	}
	return true
}

func ExtractLastUserText(messages []any) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m, ok := messages[i].(map[string]any)
		if !ok || m["role"] != "user" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			if t := strings.TrimSpace(c); t != "" {
				return t
			}
		case []any:
			var parts []string
			for _, item := range c {
				switch it := item.(type) {
				case string:
					if t := strings.TrimSpace(it); t != "" {
						parts = append(parts, t)
					}
				case map[string]any:
					if t, ok := it["text"].(string); ok && strings.TrimSpace(t) != "" {
						parts = append(parts, strings.TrimSpace(t))
					}
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
	}
	return ""
}

func AllowedLocalOrLANHost(host string) bool {
	return adapters.AllowedLocalOrLANHost(host)
}

func ValidateAutoRouteConfig(model models.ModelSpec, modelsByID map[string]models.ModelSpec) []string {
	var notes []string
	rawTargets, ok := model.EngineConfig["targets"].(map[string]any)
	if !ok || len(rawTargets) == 0 {
		return []string{"Auto-route model has no configured targets."}
	}
	checkRef := func(label string, val any) {
		tid, ok := val.(string)
		tid = strings.TrimSpace(tid)
		if !ok || tid == "" {
			notes = append(notes, fmt.Sprintf("Auto-route %s entry is invalid.", label))
			return
		}
		if tid == model.ID {
			notes = append(notes, fmt.Sprintf("Auto-route %s cannot be another auto_route model: %s.", label, tid))
			return
		}
		if modelsByID == nil {
			return
		}
		spec, exists := modelsByID[tid]
		if !exists {
			notes = append(notes, fmt.Sprintf("Auto-route %s unavailable: %s.", label, tid))
		} else if spec.Engine == "auto_route" {
			notes = append(notes, fmt.Sprintf("Auto-route %s cannot be another auto_route model: %s.", label, tid))
		} else if spec.Modality != models.ModalityLLM && spec.Modality != models.ModalityVLM {
			notes = append(notes, fmt.Sprintf("Auto-route %s must be a chat model: %s.", label, tid))
		}
	}
	for k, v := range rawTargets {
		if !routeKeyRe.MatchString(k) {
			notes = append(notes, "Auto-route target entry is invalid.")
			continue
		}
		checkRef("target", v)
	}
	if def, ok := model.EngineConfig["default_target"]; ok && def != nil {
		checkRef("default_target", def)
	}
	if tt, ok := model.EngineConfig["tools_target"]; ok && tt != nil {
		checkRef("tools_target", tt)
	}
	return notes
}

func ResolveAutoRoute(ctx context.Context, model models.ModelSpec, messages []any, sched *Scheduler, tools any, toolChoice any) (RouteDecision, error) {
	sched.stateMu.Lock()
	allModels := make(map[string]models.ModelSpec, len(sched.Models))
	maps.Copy(allModels, sched.Models)
	sched.stateMu.Unlock()

	if errs := ValidateAutoRouteConfig(model, allModels); len(errs) > 0 {
		return RouteDecision{}, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: %s", model.ID, strings.Join(errs, "; "))}
	}
	rawTargets := model.EngineConfig["targets"].(map[string]any)
	targets := make(map[string]string, len(rawTargets))
	var firstTarget string
	keys := make([]string, 0, len(rawTargets))
	for k := range rawTargets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		tid := strings.TrimSpace(fmt.Sprintf("%v", rawTargets[k]))
		targets[k] = tid
		if firstTarget == "" {
			firstTarget = tid
		}
	}
	defaultTarget := firstTarget
	if dt, ok := model.EngineConfig["default_target"].(string); ok && strings.TrimSpace(dt) != "" {
		defaultTarget = strings.TrimSpace(dt)
	}
	defaultKey := "default"
	for _, k := range keys {
		if targets[k] == defaultTarget {
			defaultKey = k
			break
		}
	}
	if tt, ok := model.EngineConfig["tools_target"].(string); ok && strings.TrimSpace(tt) != "" && HasActiveTools(tools, toolChoice) {
		return RouteDecision{TargetModelID: strings.TrimSpace(tt), RouteKey: "agent", Reason: "tools:agent", Source: "tools"}, nil
	}

	loadedTarget := func() (string, string, bool) {
		loaded := sched.LoadedModelIDs()
		for _, k := range keys {
			if loaded[targets[k]] {
				return k, targets[k], true
			}
		}
		return "", "", false
	}

	text := ExtractLastUserText(messages)
	if text == "" {
		if k, tid, ok := loadedTarget(); ok {
			return RouteDecision{TargetModelID: tid, RouteKey: k, Reason: "sticky:" + k, Source: "sticky"}, nil
		}
		return RouteDecision{TargetModelID: defaultTarget, RouteKey: defaultKey, Reason: "default:" + defaultKey, Source: "default"}, nil
	}

	fallback := func() RouteDecision {
		if codeID, ok := targets["code"]; ok && (asciiCodeRe.MatchString(text) || zhCodeRe.MatchString(text)) {
			return RouteDecision{TargetModelID: codeID, RouteKey: "code", Reason: "fallback:code", Source: "fallback"}
		}
		if zhID, ok := targets["zh"]; ok && zhCharRe.MatchString(text) {
			return RouteDecision{TargetModelID: zhID, RouteKey: "zh", Reason: "fallback:zh", Source: "fallback"}
		}
		if k, tid, ok := loadedTarget(); ok {
			return RouteDecision{TargetModelID: tid, RouteKey: k, Reason: "sticky:" + k, Source: "sticky"}
		}
		return RouteDecision{TargetModelID: defaultTarget, RouteKey: defaultKey, Reason: "fallback:" + defaultKey, Source: "fallback"}
	}

	clsID := "laya-mlx-systemone"
	if v, ok := model.EngineConfig["classifier_model"].(string); ok && v != "" {
		clsID = v
	}
	clsSpec, ok := allModels[clsID]
	if !ok {
		return fallback(), nil
	}
	baseURL, _ := clsSpec.EngineConfig["base_url"].(string)
	u, uErr := url.Parse(strings.TrimSpace(baseURL))
	if uErr != nil || (u.Scheme != "http" && u.Scheme != "https") || !AllowedLocalOrLANHost(u.Hostname()) ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fallback(), nil
	}
	if p := u.Port(); p != "" {
		if pv, err := strconv.Atoi(p); err != nil || pv <= 0 {
			return fallback(), nil
		}
	}
	finiteYAMLFloat := func(raw any, low, high, def float64) float64 {
		var num float64
		switch v := raw.(type) {
		case int:
			num = float64(v)
		case int64:
			num = float64(v)
		case float64:
			num = v
		case float32:
			num = float64(v)
		default:
			return def
		}
		if math.IsNaN(num) || math.IsInf(num, 0) || num < low || num > high {
			return def
		}
		return num
	}
	timeoutSec := finiteYAMLFloat(model.EngineConfig["classifier_timeout_s"], 0.05, 30, 1.0)
	switchMinConf := finiteYAMLFloat(model.EngineConfig["switch_min_confidence"], 0, 1, 0.45)
	runes := []rune(text)
	if len(runes) > 1500 {
		text = string(runes[:1500])
	}
	criteria := map[string]string{}
	defaultCriteria := map[string]string{
		"code": "编程、代码编写/调试/重构、报错排查、SQL/Shell/JSON/YAML脚本、算法与工程实现",
		"zh":   "中文写作、润色、总结、翻译、通用问答、逻辑分析、日常对话",
	}
	customCrit, _ := model.EngineConfig["criteria"].(map[string]any)
	for _, k := range keys {
		if v, ok := customCrit[k].(string); ok && strings.TrimSpace(v) != "" {
			criteria[k] = strings.TrimSpace(v)
		} else if d, ok := defaultCriteria[k]; ok {
			criteria[k] = d
		} else {
			criteria[k] = k
		}
	}
	instructions := "判断用户请求更适合代码专精模型还是中文通用写作模型"
	if inst, ok := model.EngineConfig["instructions"].(string); ok && strings.TrimSpace(inst) != "" {
		instructions = strings.TrimSpace(inst)
	}
	lang := "zh"
	if l, ok := model.EngineConfig["lang"].(string); ok && strings.TrimSpace(l) != "" {
		lang = strings.TrimSpace(l)
	}
	reqBody := map[string]any{
		"state": map[string]any{"user_request": text},
		"questions": map[string]any{
			"route": map[string]any{
				"type":         "choice",
				"instructions": instructions,
				"criteria":     criteria,
			},
		},
		"lang": lang,
	}
	bodyBytes, _ := json.Marshal(reqBody)
	httpReq, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(strings.TrimSpace(baseURL), "/")+"/v1/systemone", bytes.NewReader(bodyBytes))
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := memory.LoopbackClient(time.Duration(timeoutSec * float64(time.Second))).Do(httpReq)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return fallback(), nil
	}
	defer resp.Body.Close()
	var parsed map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&parsed); err != nil {
		return fallback(), nil
	}
	answers, _ := parsed["answers"].(map[string]any)
	routeObj, _ := answers["route"].(map[string]any)
	choice, _ := routeObj["choice"].(string)
	chosenID, ok := targets[choice]
	if !ok {
		return fallback(), nil
	}
	var confPtr *float64
	if rawConf, exists := routeObj["confidence"]; exists && rawConf != nil {
		if c, ok := rawConf.(float64); ok && !math.IsNaN(c) && !math.IsInf(c, 0) {
			clamped := math.Max(0, math.Min(1, c))
			confPtr = &clamped
		}
	} else if probs, ok := routeObj["probabilities"].(map[string]any); ok {
		if rawP, exists := probs[choice]; exists && rawP != nil {
			if c, ok := rawP.(float64); ok && !math.IsNaN(c) && !math.IsInf(c, 0) {
				clamped := math.Max(0, math.Min(1, c))
				confPtr = &clamped
			}
		}
	}

	loaded := sched.LoadedModelIDs()
	if !loaded[chosenID] && confPtr != nil {
		if lk, lid, ok := loadedTarget(); ok && lid != chosenID && *confPtr < switchMinConf {
			return RouteDecision{TargetModelID: lid, RouteKey: lk, Reason: "sticky:" + lk, Confidence: confPtr, Source: "sticky"}, nil
		}
	}
	reason := "jev:" + choice
	if confPtr != nil {
		reason = fmt.Sprintf("jev:%s:%.2f", choice, *confPtr)
	}
	return RouteDecision{
		TargetModelID: chosenID,
		RouteKey:      choice,
		Reason:        reason,
		Confidence:    confPtr,
		Source:        "jev",
	}, nil
}

// --- JobWorker ---

type JobWorker struct {
	Store     *store.Store
	Scheduler *Scheduler
	PollEvery time.Duration

	wakeCh  chan struct{}
	stopCh  chan struct{}
	doneCh  chan struct{}
	mu      sync.Mutex
	running bool
	jobCanc context.CancelFunc
}

func NewJobWorker(st *store.Store, sched *Scheduler) *JobWorker {
	return &JobWorker{
		Store:     st,
		Scheduler: sched,
		PollEvery: 1 * time.Second,
		wakeCh:    make(chan struct{}, 1),
	}
}

func (w *JobWorker) Start() {
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return
	}
	w.running = true
	w.stopCh = make(chan struct{})
	w.doneCh = make(chan struct{})
	w.mu.Unlock()
	go w.loop()
}

func (w *JobWorker) Wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *JobWorker) Stop() {
	w.mu.Lock()
	if !w.running {
		w.mu.Unlock()
		return
	}
	w.running = false
	close(w.stopCh)
	if w.jobCanc != nil {
		w.jobCanc()
	}
	done := w.doneCh
	w.mu.Unlock()
	<-done
}

func (w *JobWorker) loop() {
	defer close(w.doneCh)
	for {
		select {
		case <-w.stopCh:
			return
		default:
		}
		job, err := w.Store.ClaimNext(w.Scheduler.PreferredModality())
		if err == nil && job != nil {
			w.execute(*job)
			continue
		}
		select {
		case <-w.stopCh:
			return
		case <-w.wakeCh:
		case <-time.After(w.PollEvery):
		}
	}
}

func (w *JobWorker) execute(job models.JobRecord) {
	ctx, cancel := context.WithCancel(context.Background())
	prio := job.Priority
	meta := activity.Metadata{
		Source:    fmt.Sprintf("%v", job.Activity["source"]),
		Title:     fmt.Sprintf("%v", job.Activity["title"]),
		Session:   fmt.Sprintf("%v", job.Activity["session"]),
		Workspace: fmt.Sprintf("%v", job.Activity["workspace"]),
		JobID:     job.ID,
		Priority:  &prio,
	}
	if meta.Source == "" || meta.Source == "<nil>" {
		meta.Source = "unknown"
	}
	if meta.Title == "<nil>" {
		meta.Title = ""
	}
	if meta.Session == "<nil>" {
		meta.Session = ""
	}
	if meta.Workspace == "<nil>" {
		meta.Workspace = ""
	}
	ctx = activity.WithMetadata(ctx, meta)

	w.mu.Lock()
	w.jobCanc = cancel
	w.mu.Unlock()
	defer func() {
		cancel()
		w.mu.Lock()
		w.jobCanc = nil
		w.mu.Unlock()
	}()

	res, err := w.Scheduler.Invoke(ctx, models.InvokeRequest{ModelID: job.ModelID, Payload: job.Payload}, func(p *float64, ph *string) {
		_ = w.Store.UpdateProgress(job.ID, p, ph)
	})
	if err != nil {
		_ = w.Store.FailJob(job.ID, err.Error())
		return
	}
	data := map[string]any{}
	maps.Copy(data, res.Data)
	if rawAudio, ok := data["audio"].([]byte); ok {
		delete(data, "audio")
		if p, _ := data["path"].(string); p == "" {
			data["audio_base64"] = base64.StdEncoding.EncodeToString(rawAudio)
		}
	}
	_ = w.Store.CompleteJob(job.ID, data)
}

// --- Splash Local Idle Policy Control ---

type SplashPolicyError struct {
	Code string
}

func (e *SplashPolicyError) Error() string { return e.Code }

var (
	splashStateDirOverride string
	splashStatusFn         = defaultSplashStatus
	splashRestartFn        = defaultSplashRestart
	splashPIDFn            = defaultSplashLaunchdPID
	splashWaitTimeout      = 150 * time.Second
	splashWaitPollInterval = 1 * time.Second
)

func splashPolicyPaths() (stateDir, policyPath, gatePath string) {
	if splashStateDirOverride != "" {
		stateDir = splashStateDirOverride
	} else {
		home, _ := os.UserHomeDir()
		stateDir = filepath.Join(home, "Library", "Application Support", "Splash Local")
	}
	return stateDir, filepath.Join(stateDir, "tarmac-idle.json"), filepath.Join(stateDir, "tarmac-inference.lock")
}

func splashSavedMinutes() int {
	_, policyPath, _ := splashPolicyPaths()
	raw, err := os.ReadFile(policyPath)
	if err != nil {
		return 10
	}
	var doc struct {
		Minutes int `json:"minutes"`
	}
	if json.Unmarshal(raw, &doc) == nil && doc.Minutes >= 1 && doc.Minutes <= 1440 {
		return doc.Minutes
	}
	return 10
}

func defaultSplashLaunchdPID() int {
	job := fmt.Sprintf("gui/%d/local.splash.qwen-uncensored", os.Getuid())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/launchctl", "print", job).Output()
	if err != nil {
		return 0
	}
	m := regexp.MustCompile(`(?m)^\s*pid = (\d+)\s*$`).FindStringSubmatch(string(out))
	if len(m) == 2 {
		v, _ := strconv.Atoi(m[1])
		return v
	}
	return 0
}

func defaultSplashRestart() error {
	job := fmt.Sprintf("gui/%d/local.splash.qwen-uncensored", os.Getuid())
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "/bin/launchctl", "kickstart", "-k", job).Run()
}

func defaultSplashStatus(keyFile string) (map[string]any, error) {
	pid := splashPIDFn()
	owners := memory.Listeners([]int{8000})[8000]
	if len(owners) == 0 && pid == 0 {
		return map[string]any{}, nil
	}
	if pid == 0 || len(owners) != 1 {
		return nil, &SplashPolicyError{Code: "listener"}
	}
	if _, ok := owners[pid]; !ok {
		return nil, &SplashPolicyError{Code: "listener"}
	}
	req, _ := http.NewRequest("GET", "http://127.0.0.1:8000/status", nil)
	for k, v := range memory.AuthHeaders(keyFile) {
		req.Header.Set(k, v)
	}
	resp, err := memory.LoopbackClient(3 * time.Second).Do(req)
	if err != nil || resp.StatusCode >= 300 {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, &SplashPolicyError{Code: "unavailable"}
	}
	defer resp.Body.Close()
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, &SplashPolicyError{Code: "unavailable"}
	}
	inst, _ := data["instance"].(map[string]any)
	instPID, okPID := splashInt(inst["pid"])
	tr, _ := data["transport"].(map[string]any)
	stale, _ := tr["status_stale"].(bool)
	if !okPID || instPID != pid || stale {
		return nil, &SplashPolicyError{Code: "unavailable"}
	}
	return data, nil
}

func splashInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if float64(int(x)) == x {
			return int(x), true
		}
	}
	return 0, false
}

func splashIsBusy(data map[string]any) bool {
	ar, okAR := data["active_requests"].([]any)
	if !okAR || len(ar) != 0 {
		return true
	}
	httpObj, okH := data["http"].(map[string]any)
	if !okH {
		return true
	}
	reqsObj, okR := httpObj["requests"].(map[string]any)
	if !okR {
		return true
	}
	active, okAct := splashInt(reqsObj["active"])
	if !okAct || active != 0 {
		return true
	}
	weights, okW := data["weights"].(map[string]any)
	if !okW {
		return true
	}
	restoring, okRest := weights["restoring"].(bool)
	if !okRest || restoring {
		return true
	}
	return false
}

func waitSplashIdleApplied(keyFile string, minutes, previousPID int) error {
	deadline := time.Now().Add(splashWaitTimeout)
	for time.Now().Before(deadline) {
		data, err := splashStatusFn(keyFile)
		if err == nil && len(data) > 0 {
			ready, _ := data["ready"].(bool)
			inst, _ := data["instance"].(map[string]any)
			pid, okPID := splashInt(inst["pid"])
			pol, okPol := splashInt(data["tarmac_idle_policy"])
			weights, _ := data["weights"].(map[string]any)
			eff, okEff := splashInt(weights["idle_release_seconds"])
			if ready && okPID && pid != previousPID && okPol && pol == 1 && okEff && eff == minutes*60 {
				return nil
			}
		}
		time.Sleep(splashWaitPollInterval)
	}
	return &SplashPolicyError{Code: "startup"}
}

func DescribeSplashIdle(keyFile string) map[string]any {
	saved := splashSavedMinutes()
	data, err := splashStatusFn(keyFile)
	if err != nil {
		return map[string]any{"state": "unknown", "minutes": saved}
	}
	if len(data) == 0 {
		return map[string]any{"state": "offline", "minutes": saved}
	}
	weights, _ := data["weights"].(map[string]any)
	inst, _ := data["instance"].(map[string]any)
	state := "unknown"
	if rest, _ := weights["restoring"].(bool); rest {
		state = "restoring"
	} else if rel, ok := weights["released"].(bool); ok {
		if ready, _ := data["ready"].(bool); ready {
			if rel {
				state = "released"
			} else {
				state = "loaded"
			}
		}
	}
	pol, _ := splashInt(data["tarmac_idle_policy"])
	return map[string]any{
		"state":             state,
		"minutes":           saved,
		"effective_seconds": weights["idle_release_seconds"],
		"model":             inst["model"],
		"restores":          weights["restores"],
		"connected":         pol == 1,
	}
}

func ApplySplashIdle(keyFile string, minutes int) error {
	stateDir, policyPath, gatePath := splashPolicyPaths()
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	upLock, err := os.OpenFile(filepath.Join(stateDir, "update.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer upLock.Close()
	gateLock, err := os.OpenFile(gatePath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer gateLock.Close()
	if err := syscall.Flock(int(upLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return &SplashPolicyError{Code: "busy"}
	}
	defer syscall.Flock(int(upLock.Fd()), syscall.LOCK_UN)
	if err := syscall.Flock(int(gateLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return &SplashPolicyError{Code: "busy"}
	}
	defer syscall.Flock(int(gateLock.Fd()), syscall.LOCK_UN)

	data, err := splashStatusFn(keyFile)
	if err != nil {
		return err
	}
	old := splashSavedMinutes()
	save := func(v int) error {
		b, _ := json.Marshal(map[string]int{"minutes": v})
		tmp := policyPath + ".tmp"
		if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, policyPath)
	}
	if len(data) == 0 {
		return save(minutes)
	}
	pol, _ := splashInt(data["tarmac_idle_policy"])
	ready, _ := data["ready"].(bool)
	if !ready || pol != 1 {
		return &SplashPolicyError{Code: "unavailable"}
	}
	weights, _ := data["weights"].(map[string]any)
	if eff, ok := splashInt(weights["idle_release_seconds"]); ok && eff == minutes*60 {
		return save(minutes)
	}
	if splashIsBusy(data) {
		return &SplashPolicyError{Code: "busy"}
	}
	if err := save(minutes); err != nil {
		return err
	}
	inst, _ := data["instance"].(map[string]any)
	prevPID, _ := splashInt(inst["pid"])
	if err := splashRestartFn(); err != nil {
		_ = save(old)
		curPID := splashPIDFn()
		_ = splashRestartFn()
		_ = waitSplashIdleApplied(keyFile, old, curPID)
		return &SplashPolicyError{Code: "rolled_back"}
	}
	if err := waitSplashIdleApplied(keyFile, minutes, prevPID); err != nil {
		_ = save(old)
		curPID := splashPIDFn()
		_ = splashRestartFn()
		_ = waitSplashIdleApplied(keyFile, old, curPID)
		return &SplashPolicyError{Code: "rolled_back"}
	}
	return nil
}
