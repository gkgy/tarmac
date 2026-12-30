package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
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
	"syscall"
	"time"

	"github.com/gkgy/tarmac/internal/activity"
	"github.com/gkgy/tarmac/internal/adapters"
	"github.com/gkgy/tarmac/internal/clients"
	"github.com/gkgy/tarmac/internal/config"
	"github.com/gkgy/tarmac/internal/doctor"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/gkgy/tarmac/internal/naming"
	"github.com/gkgy/tarmac/internal/onboard"
	"github.com/gkgy/tarmac/internal/parameters"
	"github.com/gkgy/tarmac/internal/scheduler"
	"github.com/gkgy/tarmac/internal/store"
	"github.com/gkgy/tarmac/internal/toolguard"
	"github.com/gkgy/tarmac/internal/version"
	"github.com/gkgy/tarmac/internal/webui"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

const (
	MaxAudioBytes     = 25 * 1024 * 1024
	MaxImageBytes     = 25 * 1024 * 1024
	MaxSystemOneBytes = 8 * 1024 * 1024
	DefaultSystemOne  = "http://127.0.0.1:18088"
	DefaultLayaLabel  = "local.tarmac.laya-jev"
)

var (
	publicPhaseRe = regexp.MustCompile(`^(?:starting|completed|failed|generating|transcribing|synthesizing|recognizing text|submitting video|downloading video|loading image model|denoising \d+/\d+|submitting ComfyUI workflow|waiting for ComfyUI workflow|ComfyUI outputs verified|mock inference)$`)
	callQuestRe   = regexp.MustCompile(`^(?:call|result)_t\d+$`)
	sourceRe      = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)
	mediaTypes    = map[string]string{
		".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
		".mp4": "video/mp4", ".mov": "video/quicktime", ".wav": "audio/wav", ".mp3": "audio/mpeg", ".m4a": "audio/mp4",
	}
)

type Options struct {
	Adapters       *adapters.Registry
	MemoryProbe    func() models.MemorySnapshot
	VolumeGuard    *memory.VolumeGuard
	StartWorker    bool
	EventsInterval time.Duration
	HomeDir        string
}

type Server struct {
	Config         *config.TarmacConfig
	Catalog        *models.ModelCatalog
	Scheduler      *scheduler.Scheduler
	Store          *store.Store
	Worker         *scheduler.JobWorker
	VolumeGuard    *memory.VolumeGuard
	MemoryProbe    func() models.MemorySnapshot
	EventsInterval time.Duration
	HomeDir        string

	aliasMu     sync.RWMutex
	chatAliases map[string]models.ModelSpec
	kickstartMu sync.Mutex
	mux         *http.ServeMux
	startWorker bool
}

func NewServer(cfg *config.TarmacConfig, catalog *models.ModelCatalog, opts Options) (*Server, error) {
	reg := opts.Adapters
	if reg == nil {
		reg = adapters.BuildDefaultRegistry(cfg.Storage)
	}
	memProbe := opts.MemoryProbe
	if memProbe == nil {
		memProbe = memory.ProbeMemory
	}
	vg := opts.VolumeGuard
	if vg == nil {
		vg = memory.NewVolumeGuard(cfg.Storage)
	}
	st, err := store.Open(cfg.Database.Path, memProbe)
	if err != nil {
		return nil, err
	}
	sched := scheduler.New(cfg.Memory, catalog, reg, vg, memProbe, st)
	worker := scheduler.NewJobWorker(st, sched)
	evInterval := opts.EventsInterval
	if evInterval <= 0 {
		evInterval = 2 * time.Second
	}
	home := opts.HomeDir
	if home == "" {
		home, _ = os.UserHomeDir()
	}

	s := &Server{
		Config:         cfg,
		Catalog:        catalog,
		Scheduler:      sched,
		Store:          st,
		Worker:         worker,
		VolumeGuard:    vg,
		MemoryProbe:    memProbe,
		EventsInterval: evInterval,
		HomeDir:        home,
		chatAliases:    naming.Aliases(catalog, cfg),
		mux:            http.NewServeMux(),
		startWorker:    opts.StartWorker,
	}
	s.registerRoutes()
	return s, nil
}

func (s *Server) StartBackground() {
	memory.SweepOrphans()
	if s.Config.SyncOrcaModels {
		go func() {
			_, _ = clients.ApplyPiConnection(s.HomeDir, s.Catalog, true)
		}()
	}
	s.Scheduler.StartReaper()
	if s.startWorker {
		s.Worker.Start()
	}
}

func (s *Server) Shutdown(ctx context.Context) {
	s.Worker.Stop()
	s.Scheduler.StopReaper()
	_, _ = s.Scheduler.EvictAll(ctx, true)
	_ = s.Store.Close()
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		meta := activity.IdentifyHTTP(r)
		ctx := activity.WithMetadata(r.Context(), meta)
		s.mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) ListenAndServe(ctx context.Context, host string, port int) error {
	if host == "" {
		host = s.Config.Server.Host
	}
	if port == 0 {
		port = s.Config.Server.Port
	}
	s.StartBackground()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		s.Shutdown(shutCtx)
	}()

	srv := &http.Server{
		Addr:              net.JoinHostPort(host, strconv.Itoa(port)),
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		// Bounded graceful shutdown (3s) per LESSONS.md [L-005] so active SSE connections never hang stop.
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) registerRoutes() {
	m := s.mux
	// Health & WebUI
	m.HandleFunc("GET /health", s.handleHealth)
	m.HandleFunc("GET /", s.handleDashboard)
	m.HandleFunc("GET /dashboard", s.handleDashboard)
	m.HandleFunc("GET /api/events", s.handleEvents)
	m.HandleFunc("GET /api/outputs/file", s.handleOutputFile)
	m.HandleFunc("POST /api/outputs/reveal", s.handleOutputReveal)

	// OpenAI & Multi-modal Inference
	m.HandleFunc("GET /v1/models", s.handleV1Models)
	m.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	m.HandleFunc("POST /v1/responses", s.handleV1Responses)
	m.HandleFunc("POST /v1/systemone", func(w http.ResponseWriter, r *http.Request) { s.handleSystemOne(w, r, "/v1/systemone") })
	m.HandleFunc("POST /v1/systemone/batch", func(w http.ResponseWriter, r *http.Request) { s.handleSystemOne(w, r, "/v1/systemone/batch") })
	m.HandleFunc("POST /v1/images/generations", s.handleImages)
	m.HandleFunc("POST /v1/videos/generations", s.handleVideos)
	m.HandleFunc("POST /v1/audio/transcriptions", s.handleTranscriptions)
	m.HandleFunc("POST /v1/audio/speech", s.handleSpeech)
	m.HandleFunc("POST /v1/ocr", s.handleOCR)

	// Control Plane, Observability & Jobs
	m.HandleFunc("GET /api/status", s.handleStatus)
	m.HandleFunc("GET /api/models", s.handleAPIModels)
	m.HandleFunc("POST /api/models/{model_id}/load", s.handleLoadModel)
	m.HandleFunc("POST /api/models/{model_id}/unload", s.handleUnloadModel)
	m.HandleFunc("POST /api/invoke", s.handleInvoke)
	m.HandleFunc("POST /api/jobs", s.handleSubmitJob)
	m.HandleFunc("GET /api/jobs", s.handleListJobs)
	m.HandleFunc("GET /api/jobs/{job_id}", s.handleGetJob)
	m.HandleFunc("GET /api/activity", s.handleActivity)
	m.HandleFunc("GET /api/incidents", s.handleIncidents)
	m.HandleFunc("GET /api/model-recommendations", s.handleModelRecommendations)
	m.HandleFunc("POST /api/memory/evict-all", s.handleEvictAll)
	m.HandleFunc("POST /api/memory/reclaim-external", s.handleReclaimExternal)
	m.HandleFunc("POST /api/prefill", s.handlePrefill)
	m.HandleFunc("GET /api/splash/idle", s.handleGetSplashIdle)
	m.HandleFunc("POST /api/splash/idle", s.handleSetSplashIdle)
	m.HandleFunc("POST /api/background-ocr", func(w http.ResponseWriter, r *http.Request) { s.handleBackground(w, r, "ocr") })
	m.HandleFunc("POST /api/background-text", func(w http.ResponseWriter, r *http.Request) { s.handleBackground(w, r, "text") })

	// Connect, Naming, Onboard & Engine Doctor/Upgrades
	m.HandleFunc("GET /api/connect", s.handleConnectStatus)
	m.HandleFunc("GET /api/naming", s.handleGetNaming)
	m.HandleFunc("POST /api/naming", s.handlePostNaming)
	m.HandleFunc("GET /api/onboard/info", s.handleOnboardInfo)
	m.HandleFunc("POST /api/onboard/scan", s.handleOnboardScan)
	m.HandleFunc("POST /api/onboard/apply", s.handleOnboardApply)
	m.HandleFunc("POST /api/onboard/policy", s.handleOnboardPolicy)
	m.HandleFunc("POST /api/onboard/branding", s.handleOnboardBranding)
	m.HandleFunc("POST /api/onboard/connect", s.handleOnboardConnect)
	m.HandleFunc("POST /api/onboard/clear", s.handleOnboardClear)
	m.HandleFunc("GET /api/engines/doctor", s.handleEngineDoctor)
	m.HandleFunc("GET /api/engines/upgrades", s.handleEngineUpgrades)
	m.HandleFunc("GET /api/engines/upgrades/history", s.handleEngineUpgradeHistory)
	m.HandleFunc("POST /api/engines/upgrades/apply", s.handleEngineUpgradeApply)
}

// --- JSON & Error Helpers ---

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(data)
}

func writeHTTPDetail(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{"detail": detail})
}

func writeDomainError(w http.ResponseWriter, err error) {
	code := 500
	errObj := map[string]any{"message": err.Error(), "type": "RuntimeError"}

	var (
		notFound *models.ModelNotFoundError
		unavail  *models.AdapterUnavailableError
		volErr   *models.VolumeUnavailableError
		memErr   *models.MemoryBudgetError
		drainErr *models.DrainTimeoutError
		busyErr  *models.ModelBusyError
		adBusy   *models.AdapterBusyError
		ctxErr   *models.ContextLengthExceeded
		opErr    *models.AdapterOperationError
	)

	switch {
	case errors.As(err, &notFound):
		code = 404
		errObj["type"] = "ModelNotFoundError"
	case errors.As(err, &ctxErr):
		code = 400
		errObj["type"] = "invalid_request_error"
		errObj["code"] = "context_length_exceeded"
	case errors.As(err, &unavail):
		code = 503
		errObj["type"] = "AdapterUnavailableError"
	case errors.As(err, &volErr):
		code = 503
		errObj["type"] = "VolumeUnavailableError"
	case errors.As(err, &memErr):
		code = 503
		errObj["type"] = "MemoryBudgetError"
		errObj["blockers"] = memErr.Blockers
		errObj["guidance"] = memErr.Guidance
	case errors.As(err, &drainErr):
		code = 409
		errObj["type"] = "DrainTimeoutError"
	case errors.As(err, &adBusy):
		code = 409
		errObj["type"] = "AdapterBusyError"
	case errors.As(err, &busyErr):
		code = 409
		errObj["type"] = "ModelBusyError"
	case errors.As(err, &opErr):
		if opErr.UpstreamStatus == 507 {
			code = 507
			errObj["upstream_status"] = 507
		} else {
			code = 502
		}
		errObj["type"] = "AdapterOperationError"
	}

	if code == 409 {
		if ra, ok := models.RetryAfterHeader(err); ok {
			w.Header().Set("Retry-After", ra)
		}
	}
	writeJSON(w, code, map[string]any{"error": errObj})
}

func isLoopbackHost(host string) bool {
	if host == "" || strings.Contains(host, "@") {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func requireLocalAction(w http.ResponseWriter, r *http.Request) bool {
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || remoteHost == "" {
		remoteHost = r.RemoteAddr
	}
	if strings.Contains(r.Host, "@") || !isLoopbackHost(remoteHost) || !isLoopbackHost(r.Host) {
		writeHTTPDetail(w, 403, "This operation requires a same-origin loopback client")
		return false
	}
	for _, sfs := range r.Header.Values("Sec-Fetch-Site") {
		if sfs != "" && sfs != "same-origin" {
			writeHTTPDetail(w, 403, "This operation requires a same-origin loopback client")
			return false
		}
	}
	expected := "http://" + r.Host
	if r.TLS != nil {
		expected = "https://" + r.Host
	}
	for _, origin := range r.Header.Values("Origin") {
		if origin != "" && origin != expected {
			writeHTTPDetail(w, 403, "This operation requires a same-origin loopback client")
			return false
		}
	}
	return true
}

func (s *Server) resolveModel(name string) (models.ModelSpec, bool, error) {
	s.aliasMu.RLock()
	m, ok := s.chatAliases[name]
	s.aliasMu.RUnlock()
	if ok {
		return m, name != m.ID, nil
	}
	spec, err := s.Scheduler.GetModel(name)
	return spec, false, err
}

func (s *Server) refreshAliases() {
	s.aliasMu.Lock()
	s.chatAliases = naming.Aliases(s.Catalog, s.Config)
	s.aliasMu.Unlock()
}

// --- Core Endpoints ---

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("X-Tarmac-Pid", strconv.Itoa(os.Getpid()))
	writeJSON(w, 200, map[string]any{"status": "ok"})
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/dashboard" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", webui.DashboardCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, webui.DashboardHTML)
}

func (s *Server) handleV1Models(w http.ResponseWriter, _ *http.Request) {
	display := naming.Published(s.Catalog, s.Config)
	data := make([]map[string]any, 0, len(s.Catalog.Models))
	for _, m := range s.Catalog.Models {
		if m.Modality == models.ModalityDecision {
			continue
		}
		row := map[string]any{
			"id":           m.ID,
			"object":       "model",
			"created":      0,
			"owned_by":     "Tarmac",
			"provider":     "Tarmac",
			"name":         display[m.ID],
			"display_name": display[m.ID],
		}
		if cs, ok := m.EngineConfig["context_size"]; ok {
			row["context_length"] = cs
		}
		data = append(data, row)
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

func (s *Server) handleAPIModels(w http.ResponseWriter, r *http.Request) {
	filter := r.URL.Query().Get("modality")
	if filter != "" && !models.ValidModality(models.Modality(filter)) {
		writeHTTPDetail(w, 422, "Invalid modality")
		return
	}
	data := make([]map[string]any, 0, len(s.Catalog.Models))
	for _, m := range s.Catalog.Models {
		if filter != "" && string(m.Modality) != filter {
			continue
		}
		row := m.CloneWithoutEngineConfig()
		row["loaded"] = s.Scheduler.IsLoaded(m.ID)
		row["over_budget"] = m.EstRamGB > s.Config.Memory.HardBudgetGB
		data = append(data, row)
	}
	writeJSON(w, 200, map[string]any{"data": data})
}

func (s *Server) handleModelRecommendations(w http.ResponseWriter, _ *http.Request) {
	mem := s.MemoryProbe()
	data := make([]map[string]any, 0, len(s.Catalog.Models))
	for _, m := range s.Catalog.Models {
		data = append(data, parameters.Recommendation(m, mem.PressureLevel))
	}
	writeJSON(w, 200, map[string]any{"total_gb": mem.TotalGB, "pressure": mem.PressureLevel, "data": data})
}

func (s *Server) handleIncidents(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 500 {
			limit = v
		}
	}
	hist, err := s.Store.IncidentHistory(limit)
	if err != nil {
		writeHTTPDetail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, hist)
}

func (s *Server) handleActivity(w http.ResponseWriter, _ *http.Request) {
	snap := s.Scheduler.Activity.Snapshot(s.Store.WaitingActivity())
	snap["idle"] = s.Scheduler.IdleModelIDs()
	writeJSON(w, 200, snap)
}

func memoryBreakdown(mem models.MemorySnapshot, schedState map[string]any, services []models.ExternalServiceStatus, procs []models.ProcessStatus) map[string]float64 {
	used := math.Max(0, math.Min(mem.UsedGB, mem.TotalGB))
	ext := 0.0
	for _, svc := range services {
		if svc.Residency != "port_conflict" && svc.FootprintGB != nil {
			ext += *svc.FootprintGB
		}
	}
	for _, p := range procs {
		if p.FootprintGB != nil {
			ext += *p.FootprintGB
		}
	}
	if ext > used {
		ext = used
	}
	alloc, _ := schedState["allocated_gb"].(float64)
	slots := math.Min(math.Max(0, used-ext), alloc)
	return map[string]float64{"external_gb": ext, "slots_gb": slots, "system_other_gb": used - ext - slots}
}

func (s *Server) buildStatus(ocrModel, bgModel string) map[string]any {
	var (
		mem      models.MemorySnapshot
		vol      models.VolumeStatus
		qCount   int
		external []models.ExternalServiceStatus
		wg       sync.WaitGroup
	)
	wg.Add(4)
	go func() { defer wg.Done(); mem = s.MemoryProbe() }()
	go func() { defer wg.Done(); vol = s.VolumeGuard.Status() }()
	go func() { defer wg.Done(); qCount = s.Store.QueuedCount() }()
	go func() { defer wg.Done(); external = s.Scheduler.ExternalServices(false) }()
	wg.Wait()

	gpu := false
	if ocrModel != "" {
		gpu = memory.GPUBusy()
	}
	bgState := s.Scheduler.BackgroundReason(mem, qCount > 0, gpu, bgModel)
	schedState := s.Scheduler.Status()
	unmanaged := s.Scheduler.UnmanagedProcesses()
	return map[string]any{
		"version":                 version.Version,
		"current_tasks":           s.Scheduler.Activity.Snapshot(nil)["active"],
		"memory":                  mem,
		"volume":                  vol,
		"memory_breakdown":        memoryBreakdown(mem, schedState, external, unmanaged),
		"scheduler":               schedState,
		"queued_jobs_count":       qCount,
		"background_ocr":          map[string]any{"state": bgState},
		"background":              map[string]any{"state": bgState, "grace_sec": s.Config.Memory.ForegroundGraceSec},
		"external_services":       external,
		"unmanaged_processes":     unmanaged,
		"external_coordination":   s.Config.ExternalCoordination,
		"external_launchctl_stop": s.Config.ExternalLaunchctlStop,
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st := s.buildStatus(r.URL.Query().Get("ocr_model"), r.URL.Query().Get("background_model"))
	writeJSON(w, 200, st)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeHTTPDetail(w, 500, "Streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	send := func() bool {
		st := s.buildStatus("", "")
		// Redact volume message and shrink slot models to IDs only.
		b, _ := json.Marshal(st)
		var stateMap map[string]any
		_ = json.Unmarshal(b, &stateMap)
		if vol, ok := stateMap["volume"].(map[string]any); ok {
			delete(vol, "message")
		}
		if sc, ok := stateMap["scheduler"].(map[string]any); ok {
			if slots, ok := sc["loaded_slots"].([]any); ok {
				for _, item := range slots {
					if sl, ok := item.(map[string]any); ok {
						if mm, ok := sl["model"].(map[string]any); ok {
							sl["model"] = map[string]any{"id": mm["id"]}
						}
					}
				}
			}
		}
		recent, _ := s.Store.ListJobs(nil, 50)
		jobSums := make([]map[string]any, 0, len(recent))
		for _, job := range recent {
			ph := string(job.Status)
			if job.Phase != nil && publicPhaseRe.MatchString(*job.Phase) {
				ph = *job.Phase
			}
			var errStr any
			if job.Status == models.JobFailed {
				errStr = "Engine job failed"
			}
			jobSums = append(jobSums, map[string]any{
				"id": job.ID, "model_id": job.ModelID, "modality": job.Modality,
				"status": job.Status, "created_at": job.CreatedAt, "updated_at": job.UpdatedAt,
				"progress": job.Progress, "phase": ph, "error": errStr, "output_paths": extractJobOutputPaths(job.Result, s.Config.Storage.OutputsRoot),
			})
		}
		payload, _ := json.Marshal(map[string]any{"status": stateMap, "jobs": jobSums})
		if _, err := fmt.Fprintf(w, "event: status\ndata: %s\n\n", payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !send() {
		return
	}
	ticker := time.NewTicker(s.EventsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if !send() {
				return
			}
		}
	}
}

// --- Chat Completions (Streaming + Non-Streaming + AutoRouter + ToolLoopGuard) ---

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON body")
		return
	}
	modelName, _ := body["model"].(string)
	msgs, ok := body["messages"].([]any)
	if strings.TrimSpace(modelName) == "" || !ok || len(msgs) == 0 {
		writeHTTPDetail(w, 422, "model and non-empty messages are required")
		return
	}
	model, isAlias, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Modality != models.ModalityLLM && model.Modality != models.ModalityVLM {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", model.ID))
		return
	}
	payload := make(map[string]any, len(body))
	for k, v := range body {
		if k != "model" && v != nil {
			payload[k] = v
		}
	}
	call := models.InvokeRequest{ModelID: model.ID, Payload: payload}
	if isAlias {
		call.ChatAlias = modelName
	}

	extraHeaders := map[string]string{}
	if model.Engine == "auto_route" {
		decision, err := scheduler.ResolveAutoRoute(r.Context(), model, msgs, s.Scheduler, payload["tools"], payload["tool_choice"])
		if err != nil {
			writeDomainError(w, err)
			return
		}
		target, err := s.Scheduler.GetModel(decision.TargetModelID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if target.Engine == "auto_route" {
			writeDomainError(w, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: auto_route target %s cannot be another auto_route model", model.ID, target.ID)})
			return
		}
		if target.Modality != models.ModalityLLM && target.Modality != models.ModalityVLM {
			writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", target.ID))
			return
		}
		call.ModelID = target.ID
		call.ChatAlias = ""
		model = target
		extraHeaders["X-Tarmac-Routed-Model"] = decision.TargetModelID
		extraHeaders["X-Tarmac-Route-Reason"] = decision.Reason
	}

	// Stale Orca/Pi 1-token output budget auto-recovery (v0.7.7 parity).
	if sample, recoveredErr := s.maybeRecoverStaleContextBudget(r, model, msgs, &call, body); recoveredErr != nil {
		for k, v := range extraHeaders {
			w.Header().Set(k, v)
		}
		writeDomainError(w, recoveredErr)
		return
	} else if sample != nil {
		for k, v := range extraHeaders {
			w.Header().Set(k, v)
		}
		writeJSON(w, 200, sample)
		return
	}

	// Non-mutating two-tier tool-loop circuit breaker.
	guarded, guardHdrs := toolguard.Apply(call.Payload, s.Config.ToolLoopGuardEnabled())
	if len(guardHdrs) > 0 {
		call.Payload = guarded
		maps.Copy(extraHeaders, guardHdrs)
	}

	stream, _ := body["stream"].(bool)
	if stream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeHTTPDetail(w, 500, "Streaming unsupported")
			return
		}
		sess, err := s.Scheduler.StreamInvoke(r.Context(), call)
		if err != nil {
			for k, v := range extraHeaders {
				w.Header().Set(k, v)
			}
			writeDomainError(w, err)
			return
		}
		completed := false
		defer func() {
			sess.Close(completed)
		}()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		for k, v := range extraHeaders {
			w.Header().Set(k, v)
		}
		w.WriteHeader(200)
		flusher.Flush()

		wroteAny := false
		tailNL := 0
		updateTailNL := func(b []byte) {
			for _, c := range b {
				if c == '\r' {
					continue
				}
				if c == '\n' {
					if tailNL < 2 {
						tailNL++
					}
				} else {
					tailNL = 0
				}
			}
		}

		for {
			select {
			case <-r.Context().Done():
				return
			case chunk, open := <-sess.Body.Chunks:
				if !open {
					if streamErr := sess.Body.Err(); streamErr != nil {
						if s.Store != nil {
							s.Store.RecordIncident(model, "stream", streamErr)
						}
						if r.Context().Err() == nil {
							if wroteAny && tailNL < 2 {
								_, _ = w.Write([]byte(strings.Repeat("\n", 2-tailNL)))
							}
							errMsg := adapters.SanitizeStartupLog(streamErr.Error())
							if errMsg == "" {
								errMsg = "Upstream stream interrupted"
							}
							if b, mErr := json.Marshal(map[string]any{
								"error": map[string]any{
									"message": errMsg,
									"type":    "server_error",
									"code":    "upstream_stream_error",
								},
							}); mErr == nil {
								_, _ = w.Write([]byte("data: "))
								_, _ = w.Write(b)
								_, _ = w.Write([]byte("\n\n"))
								flusher.Flush()
							}
						}
						return
					}
					completed = true
					return
				}
				if sess.Meter != nil {
					sess.Meter.FeedBytes(chunk)
				}
				if _, wErr := w.Write(chunk); wErr != nil {
					return
				}
				if len(chunk) > 0 {
					wroteAny = true
					updateTailNL(chunk)
				}
				flusher.Flush()
			}
		}
	}

	res, err := s.Scheduler.Invoke(r.Context(), call, nil)
	if err != nil {
		for k, v := range extraHeaders {
			w.Header().Set(k, v)
		}
		writeDomainError(w, err)
		return
	}
	for k, v := range extraHeaders {
		w.Header().Set(k, v)
	}
	if _, hasChoices := res.Data["choices"]; hasChoices {
		writeJSON(w, 200, res.Data)
		return
	}
	out := map[string]any{
		"id":      "chatcmpl-" + strings.ReplaceAll(uuid.New().String(), "-", ""),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelName,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": res.Data["text"]},
			"finish_reason": "stop",
		}},
	}
	if usage, ok := res.Data["usage"]; ok {
		out["usage"] = usage
	}
	writeJSON(w, 200, out)
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func extractJobOutputPaths(res map[string]any, outputsRoot string) []string {
	out := []string{}
	if res == nil || strings.TrimSpace(outputsRoot) == "" {
		return out
	}
	cleanRoot, rootErr := memory.ResolvePathWithParents(models.ExpandUser(outputsRoot))
	if rootErr != nil {
		return out
	}
	seen := map[string]bool{}
	add := func(raw string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return
		}
		if strings.HasPrefix(p, "file://") {
			if u, err := url.Parse(p); err == nil {
				p = u.Path
			} else {
				return
			}
		} else if strings.HasPrefix(p, "/api/outputs/file") {
			if u, err := url.Parse(p); err == nil {
				p = strings.TrimSpace(u.Query().Get("path"))
			} else {
				return
			}
		}
		if !filepath.IsAbs(p) || hasDotDotSegment(p) {
			return
		}
		resolved, resErr := memory.ResolvePathWithParents(p)
		if resErr != nil {
			return
		}
		rel, err := filepath.Rel(cleanRoot, resolved)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		if !seen[resolved] {
			seen[resolved] = true
			out = append(out, resolved)
		}
	}
	addFromObj := func(m map[string]any) {
		for _, k := range []string{"path", "output_path", "url"} {
			if p, ok := m[k].(string); ok {
				add(p)
			}
		}
	}
	addFromObj(res)
	if paths, ok := res["paths"].([]any); ok {
		for _, item := range paths {
			if p, ok := item.(string); ok {
				add(p)
			}
		}
	} else if paths, ok := res["paths"].([]string); ok {
		for _, p := range paths {
			add(p)
		}
	}
	for _, listKey := range []string{"data", "artifacts"} {
		if items, ok := res[listKey].([]any); ok {
			for _, item := range items {
				switch v := item.(type) {
				case string:
					add(v)
				case map[string]any:
					addFromObj(v)
				}
			}
		}
	}
	return out
}

func (s *Server) maybeRecoverStaleContextBudget(r *http.Request, model models.ModelSpec, msgs []any, call *models.InvokeRequest, reqBody map[string]any) (map[string]any, error) {
	legacy, _ := parameters.PositiveInt(model.EngineConfig["legacy_pi_context"])
	clampFloor, _ := parameters.PositiveInt(model.EngineConfig["orca_pi_clamp_min_input"])
	legacyClient := legacy > 0 && r.Header.Get("X-Tarmac-Catalog") == ""
	if !legacyClient && clampFloor <= 0 {
		return nil, nil
	}
	var budgetKeys []string
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if v, ok := call.Payload[k]; ok && v != nil {
			budgetKeys = append(budgetKeys, k)
		}
	}
	if len(budgetKeys) == 0 {
		return nil, nil
	}
	for _, k := range budgetKeys {
		n, ok := parameters.PositiveInt(call.Payload[k])
		if !ok || n != 1 {
			return nil, nil
		}
	}
	if !strings.HasPrefix(r.Header.Get("User-Agent"), "pi/") {
		return nil, nil
	}
	if tools, ok := call.Payload["tools"].([]any); !ok || len(tools) == 0 {
		return nil, nil
	}
	hasOrcaSys := false
	for _, rawM := range msgs {
		if m, ok := rawM.(map[string]any); ok && m["role"] == "system" {
			if c, ok := m["content"].(string); ok && strings.Contains(c, "a bot that runs in Orca") {
				hasOrcaSys = true
				break
			}
		}
	}
	if !hasOrcaSys {
		return nil, nil
	}
	probePayload := make(map[string]any, len(call.Payload)+1)
	maps.Copy(probePayload, call.Payload)
	probePayload["stream"] = false
	delete(probePayload, "stream_options")
	probeCall := *call
	probeCall.Payload = probePayload
	res, err := s.Scheduler.Invoke(r.Context(), probeCall, nil)
	if err != nil {
		return nil, err
	}
	sample := res.Data
	used := 0
	if usage, ok := sample["usage"].(map[string]any); ok {
		if u, ok := parameters.PositiveInt(usage["prompt_tokens"]); ok {
			used = u
		}
	}
	truncated := false
	if choices, ok := sample["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			truncated = c0["finish_reason"] == "length"
		}
	}
	if (legacyClient && used >= legacy) || (clampFloor > 0 && used >= clampFloor && truncated) {
		mem := s.MemoryProbe()
		rec := parameters.Recommendation(model, mem.PressureLevel)
		recDef, _ := rec["defaults"].(map[string]any)
		defMax, _ := parameters.PositiveInt(recDef["max_tokens"])
		if defMax <= 0 {
			defMax = 4096
		}
		window, _ := parameters.PositiveInt(model.EngineConfig["context_size"])
		if clampFloor > 0 {
			if wc, ok := parameters.PositiveInt(model.EngineConfig["working_context"]); ok && (window == 0 || wc < window) {
				window = wc
			}
		}
		room := window - used
		if room < 2 {
			return nil, &models.ContextLengthExceeded{
				Msg:            fmt.Sprintf("%s: input exceeds the context window for a reply (%d input tokens).", model.ID, used),
				UpstreamStatus: 400,
			}
		}
		capTokens := min(defMax, room)
		for _, k := range budgetKeys {
			call.Payload[k] = capTokens
		}
		if s.Store != nil {
			s.Store.RecordAction(model, model, "recover_stale_orca_context_budget")
		}
		return nil, nil
	}
	if stream, _ := reqBody["stream"].(bool); !stream {
		return sample, nil
	}
	return nil, nil
}

func convertResponsesInputToMessages(body map[string]any) []any {
	var messages []any
	if inst, ok := body["instructions"].(string); ok && strings.TrimSpace(inst) != "" {
		messages = append(messages, map[string]any{"role": "system", "content": inst})
	}
	convertContent := func(raw any) any {
		arr, ok := raw.([]any)
		if !ok {
			return raw
		}
		parts := make([]any, 0, len(arr))
		for _, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				parts = append(parts, item)
				continue
			}
			switch m["type"] {
			case "input_text", "output_text", "text":
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, map[string]any{"type": "text", "text": txt})
				}
			case "input_image":
				if imgURL, ok := m["image_url"].(string); ok && imgURL != "" {
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": imgURL}})
				} else if imgObj, ok := m["image_url"].(map[string]any); ok {
					parts = append(parts, map[string]any{"type": "image_url", "image_url": imgObj})
				}
			default:
				parts = append(parts, m)
			}
		}
		if len(parts) == 1 {
			if p0, ok := parts[0].(map[string]any); ok && p0["type"] == "text" {
				return p0["text"]
			}
		}
		return parts
	}
	switch inp := body["input"].(type) {
	case string:
		if strings.TrimSpace(inp) != "" {
			messages = append(messages, map[string]any{"role": "user", "content": inp})
		}
	case []any:
		for _, item := range inp {
			switch it := item.(type) {
			case string:
				messages = append(messages, map[string]any{"role": "user", "content": it})
			case map[string]any:
				itemType, _ := it["type"].(string)
				switch itemType {
				case "function_call":
					callID, _ := it["call_id"].(string)
					if callID == "" {
						callID, _ = it["id"].(string)
					}
					name, _ := it["name"].(string)
					args, _ := it["arguments"].(string)
					tc := map[string]any{
						"id":   callID,
						"type": "function",
						"function": map[string]any{
							"name":      name,
							"arguments": args,
						},
					}
					if len(messages) > 0 {
						if last, ok := messages[len(messages)-1].(map[string]any); ok && last["role"] == "assistant" && last["content"] == nil {
							if tcs, ok := last["tool_calls"].([]any); ok {
								last["tool_calls"] = append(tcs, tc)
								break
							}
						}
					}
					messages = append(messages, map[string]any{
						"role":       "assistant",
						"content":    nil,
						"tool_calls": []any{tc},
					})
				case "function_call_output":
					callID, _ := it["call_id"].(string)
					outStr := ""
					switch ov := it["output"].(type) {
					case string:
						outStr = ov
					default:
						b, _ := json.Marshal(ov)
						outStr = string(b)
					}
					messages = append(messages, map[string]any{
						"role":         "tool",
						"tool_call_id": callID,
						"content":      outStr,
					})
				default:
					if role, ok := it["role"].(string); ok && role != "" {
						if role == "developer" {
							role = "system"
						}
						msg := map[string]any{"role": role, "content": convertContent(it["content"])}
						if tcs, ok := it["tool_calls"]; ok {
							msg["tool_calls"] = tcs
						}
						if tcid, ok := it["tool_call_id"]; ok {
							msg["tool_call_id"] = tcid
						}
						messages = append(messages, msg)
					} else if txt, ok := it["text"].(string); ok {
						messages = append(messages, map[string]any{"role": "user", "content": txt})
					}
				}
			}
		}
	}
	return messages
}

func convertResponsesToolsToChat(raw any) []any {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	out := make([]any, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if _, hasFn := m["function"]; hasFn {
			out = append(out, m)
			continue
		}
		if m["type"] == "function" {
			fn := map[string]any{"name": m["name"]}
			if desc, ok := m["description"]; ok {
				fn["description"] = desc
			}
			if params, ok := m["parameters"]; ok {
				fn["parameters"] = params
			}
			if strict, ok := m["strict"]; ok {
				fn["strict"] = strict
			}
			out = append(out, map[string]any{"type": "function", "function": fn})
		} else {
			out = append(out, m)
		}
	}
	return out
}

func mapChatUsageToResponses(raw any) map[string]any {
	u, ok := raw.(map[string]any)
	if !ok || u == nil {
		return nil
	}
	inTok := u["input_tokens"]
	if inTok == nil {
		inTok = u["prompt_tokens"]
	}
	outTok := u["output_tokens"]
	if outTok == nil {
		outTok = u["completion_tokens"]
	}
	totTok := u["total_tokens"]
	if totTok == nil {
		iVal, okI := parameters.PositiveInt(inTok)
		oVal, okO := parameters.PositiveInt(outTok)
		if okI || okO {
			totTok = iVal + oVal
		}
	}
	return map[string]any{
		"input_tokens":  inTok,
		"output_tokens": outTok,
		"total_tokens":  totTok,
	}
}

func writeResponsesSSE(w http.ResponseWriter, flusher http.Flusher, event string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func convertResponsesToolChoiceToChat(raw any) any {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return raw
	}
	if m["type"] == "function" {
		if _, hasFn := m["function"]; !hasFn {
			if name, ok := m["name"].(string); ok && strings.TrimSpace(name) != "" {
				return map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
				}
			}
		}
	}
	return raw
}

// handleV1Responses provides OpenAI Responses API compatibility (streaming & non-streaming, tools, AutoRouter, ToolLoopGuard).
func (s *Server) handleV1Responses(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON body")
		return
	}
	modelName, _ := body["model"].(string)
	if strings.TrimSpace(modelName) == "" {
		writeHTTPDetail(w, 422, "model is required")
		return
	}
	messages := convertResponsesInputToMessages(body)
	if len(messages) == 0 {
		writeHTTPDetail(w, 422, "input is required")
		return
	}
	model, isAlias, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Modality != models.ModalityLLM && model.Modality != models.ModalityVLM {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", model.ID))
		return
	}

	payload := map[string]any{"messages": messages}
	if maxOut, ok := body["max_output_tokens"]; ok && maxOut != nil {
		payload["max_tokens"] = maxOut
	}
	for _, k := range []string{"temperature", "top_p", "parallel_tool_calls"} {
		if v, ok := body[k]; ok && v != nil {
			payload[k] = v
		}
	}
	if tc, ok := body["tool_choice"]; ok && tc != nil {
		payload["tool_choice"] = convertResponsesToolChoiceToChat(tc)
	}
	if chatTools := convertResponsesToolsToChat(body["tools"]); len(chatTools) > 0 {
		payload["tools"] = chatTools
	}
	call := models.InvokeRequest{ModelID: model.ID, Payload: payload}
	if isAlias {
		call.ChatAlias = modelName
	}

	extraHeaders := map[string]string{}
	if model.Engine == "auto_route" {
		decision, err := scheduler.ResolveAutoRoute(r.Context(), model, messages, s.Scheduler, payload["tools"], payload["tool_choice"])
		if err != nil {
			writeDomainError(w, err)
			return
		}
		target, err := s.Scheduler.GetModel(decision.TargetModelID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		if target.Engine == "auto_route" {
			writeDomainError(w, &models.AdapterOperationError{Msg: fmt.Sprintf("%s: auto_route target %s cannot be another auto_route model", model.ID, target.ID)})
			return
		}
		if target.Modality != models.ModalityLLM && target.Modality != models.ModalityVLM {
			writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", target.ID))
			return
		}
		call.ModelID = target.ID
		call.ChatAlias = ""
		model = target
		extraHeaders["X-Tarmac-Routed-Model"] = decision.TargetModelID
		extraHeaders["X-Tarmac-Route-Reason"] = decision.Reason
	}

	guarded, guardHdrs := toolguard.Apply(call.Payload, s.Config.ToolLoopGuardEnabled())
	if len(guardHdrs) > 0 {
		call.Payload = guarded
		maps.Copy(extraHeaders, guardHdrs)
	}

	respID := "resp_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	createdAt := time.Now().Unix()

	if stream, _ := body["stream"].(bool); stream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeHTTPDetail(w, 500, "Streaming unsupported")
			return
		}
		sess, err := s.Scheduler.StreamInvoke(r.Context(), call)
		if err != nil {
			for k, v := range extraHeaders {
				w.Header().Set(k, v)
			}
			writeDomainError(w, err)
			return
		}
		completed := false
		defer func() {
			sess.Close(completed)
		}()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		for k, v := range extraHeaders {
			w.Header().Set(k, v)
		}
		w.WriteHeader(200)
		flusher.Flush()

		baseResp := map[string]any{
			"id": respID, "object": "response", "created_at": createdAt, "status": "in_progress", "model": modelName, "output": []any{},
		}
		if writeResponsesSSE(w, flusher, "response.created", map[string]any{"type": "response.created", "response": baseResp}) != nil {
			return
		}
		if writeResponsesSSE(w, flusher, "response.in_progress", map[string]any{"type": "response.in_progress", "response": baseResp}) != nil {
			return
		}

		msgItemID := "msg_" + strings.ReplaceAll(uuid.New().String(), "-", "")
		msgOpened := false
		msgOutIdx := -1
		nextOutputIdx := 0
		var fullText strings.Builder
		type tcAcc struct {
			itemID string
			callID string
			name   string
			args   strings.Builder
			outIdx int
		}
		toolAccs := map[int]*tcAcc{}
		var toolOrder []int
		var usageMap map[string]any
		var lineBuf bytes.Buffer

		processLine := func(line []byte) error {
			trimmed := bytes.TrimSpace(line)
			if !bytes.HasPrefix(trimmed, []byte("data:")) {
				return nil
			}
			rawPayload := bytes.TrimSpace(trimmed[5:])
			if len(rawPayload) == 0 || bytes.Equal(rawPayload, []byte("[DONE]")) {
				return nil
			}
			var chunkObj map[string]any
			if json.Unmarshal(rawPayload, &chunkObj) != nil {
				return nil
			}
			if u := mapChatUsageToResponses(chunkObj["usage"]); u != nil {
				usageMap = u
			}
			choices, _ := chunkObj["choices"].([]any)
			if len(choices) == 0 {
				return nil
			}
			c0, _ := choices[0].(map[string]any)
			delta, _ := c0["delta"].(map[string]any)
			if content, ok := delta["content"].(string); ok && content != "" {
				if !msgOpened {
					msgOpened = true
					msgOutIdx = nextOutputIdx
					nextOutputIdx++
					if err := writeResponsesSSE(w, flusher, "response.output_item.added", map[string]any{
						"type": "response.output_item.added", "output_index": msgOutIdx,
						"item": map[string]any{"id": msgItemID, "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}},
					}); err != nil {
						return err
					}
					if err := writeResponsesSSE(w, flusher, "response.content_part.added", map[string]any{
						"type": "response.content_part.added", "item_id": msgItemID, "output_index": msgOutIdx, "content_index": 0,
						"part": map[string]any{"type": "output_text", "text": ""},
					}); err != nil {
						return err
					}
				}
				fullText.WriteString(content)
				if err := writeResponsesSSE(w, flusher, "response.output_text.delta", map[string]any{
					"type": "response.output_text.delta", "item_id": msgItemID, "output_index": msgOutIdx, "content_index": 0, "delta": content,
				}); err != nil {
					return err
				}
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, tcRaw := range tcs {
					tc, ok := tcRaw.(map[string]any)
					if !ok {
						continue
					}
					idx := 0
					if idxF, ok := tc["index"].(float64); ok {
						idx = int(idxF)
					}
					acc := toolAccs[idx]
					if acc == nil {
						callID, _ := tc["id"].(string)
						if callID == "" {
							callID = "call_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:16]
						}
						fn, _ := tc["function"].(map[string]any)
						fnName, _ := fn["name"].(string)
						outIdx := nextOutputIdx
						nextOutputIdx++
						acc = &tcAcc{
							itemID: "fc_" + strings.ReplaceAll(uuid.New().String(), "-", ""),
							callID: callID,
							name:   fnName,
							outIdx: outIdx,
						}
						toolAccs[idx] = acc
						toolOrder = append(toolOrder, idx)
						if err := writeResponsesSSE(w, flusher, "response.output_item.added", map[string]any{
							"type": "response.output_item.added", "output_index": acc.outIdx,
							"item": map[string]any{
								"id": acc.itemID, "type": "function_call", "call_id": acc.callID,
								"name": acc.name, "arguments": "", "status": "in_progress",
							},
						}); err != nil {
							return err
						}
					}
					if fn, ok := tc["function"].(map[string]any); ok {
						if n, ok := fn["name"].(string); ok && n != "" && acc.name == "" {
							acc.name = n
						}
						if argDelta, ok := fn["arguments"].(string); ok && argDelta != "" {
							acc.args.WriteString(argDelta)
							if err := writeResponsesSSE(w, flusher, "response.function_call_arguments.delta", map[string]any{
								"type": "response.function_call_arguments.delta", "item_id": acc.itemID, "output_index": acc.outIdx, "delta": argDelta,
							}); err != nil {
								return err
							}
						}
					}
				}
			}
			return nil
		}

		for {
			select {
			case <-r.Context().Done():
				return
			case chunk, open := <-sess.Body.Chunks:
				if !open {
					if lineBuf.Len() > 0 {
						_ = processLine(lineBuf.Bytes())
					}
					if streamErr := sess.Body.Err(); streamErr != nil {
						if s.Store != nil {
							s.Store.RecordIncident(model, "stream", streamErr)
						}
						if r.Context().Err() == nil {
							errMsg := adapters.SanitizeStartupLog(streamErr.Error())
							if errMsg == "" {
								errMsg = "Upstream stream interrupted"
							}
							_ = writeResponsesSSE(w, flusher, "response.failed", map[string]any{
								"type": "response.failed",
								"response": map[string]any{
									"id": respID, "object": "response", "created_at": createdAt, "status": "failed",
									"model": modelName, "error": map[string]any{"message": errMsg},
								},
							})
						}
						return
					}
					type indexedOutput struct {
						idx  int
						item map[string]any
					}
					indexed := make([]indexedOutput, 0, len(toolOrder)+1)
					if msgOpened {
						txt := fullText.String()
						_ = writeResponsesSSE(w, flusher, "response.output_text.done", map[string]any{
							"type": "response.output_text.done", "item_id": msgItemID, "output_index": msgOutIdx, "content_index": 0, "text": txt,
						})
						_ = writeResponsesSSE(w, flusher, "response.content_part.done", map[string]any{
							"type": "response.content_part.done", "item_id": msgItemID, "output_index": msgOutIdx, "content_index": 0,
							"part": map[string]any{"type": "output_text", "text": txt},
						})
						msgItem := map[string]any{
							"id": msgItemID, "type": "message", "role": "assistant", "status": "completed",
							"content": []map[string]any{{"type": "output_text", "text": txt}},
						}
						_ = writeResponsesSSE(w, flusher, "response.output_item.done", map[string]any{
							"type": "response.output_item.done", "output_index": msgOutIdx, "item": msgItem,
						})
						indexed = append(indexed, indexedOutput{idx: msgOutIdx, item: msgItem})
					}
					for _, idx := range toolOrder {
						acc := toolAccs[idx]
						argsStr := acc.args.String()
						_ = writeResponsesSSE(w, flusher, "response.function_call_arguments.done", map[string]any{
							"type": "response.function_call_arguments.done", "item_id": acc.itemID, "output_index": acc.outIdx, "arguments": argsStr,
						})
						fcItem := map[string]any{
							"id": acc.itemID, "type": "function_call", "call_id": acc.callID,
							"name": acc.name, "arguments": argsStr, "status": "completed",
						}
						_ = writeResponsesSSE(w, flusher, "response.output_item.done", map[string]any{
							"type": "response.output_item.done", "output_index": acc.outIdx, "item": fcItem,
						})
						indexed = append(indexed, indexedOutput{idx: acc.outIdx, item: fcItem})
					}
					sort.Slice(indexed, func(i, j int) bool { return indexed[i].idx < indexed[j].idx })
					outputs := make([]map[string]any, 0, len(indexed))
					for _, entry := range indexed {
						outputs = append(outputs, entry.item)
					}
					finalResp := map[string]any{
						"id": respID, "object": "response", "created_at": createdAt, "status": "completed",
						"model": modelName, "output_text": fullText.String(), "output": outputs, "usage": usageMap,
					}
					_ = writeResponsesSSE(w, flusher, "response.completed", map[string]any{
						"type": "response.completed", "response": finalResp,
					})
					completed = true
					return
				}
				if sess.Meter != nil {
					sess.Meter.FeedBytes(chunk)
				}
				lineBuf.Write(chunk)
				for {
					data := lineBuf.Bytes()
					nl := bytes.IndexByte(data, '\n')
					if nl < 0 {
						break
					}
					line := append([]byte(nil), data[:nl]...)
					lineBuf.Next(nl + 1)
					if processLine(line) != nil {
						return
					}
				}
			}
		}
	}

	res, err := s.Scheduler.Invoke(r.Context(), call, nil)
	if err != nil {
		for k, v := range extraHeaders {
			w.Header().Set(k, v)
		}
		writeDomainError(w, err)
		return
	}
	for k, v := range extraHeaders {
		w.Header().Set(k, v)
	}

	text := ""
	var toolCalls []any
	if choices, ok := res.Data["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				text, _ = msg["content"].(string)
				toolCalls, _ = msg["tool_calls"].([]any)
			}
		}
	} else if t, ok := res.Data["text"].(string); ok {
		text = t
	}

	outputs := []map[string]any{}
	if text != "" || len(toolCalls) == 0 {
		outputs = append(outputs, map[string]any{
			"id":     "msg_" + strings.ReplaceAll(uuid.New().String(), "-", ""),
			"type":   "message",
			"role":   "assistant",
			"status": "completed",
			"content": []map[string]any{{
				"type": "output_text",
				"text": text,
			}},
		})
	}
	for _, rawTC := range toolCalls {
		tc, ok := rawTC.(map[string]any)
		if !ok {
			continue
		}
		callID, _ := tc["id"].(string)
		if callID == "" {
			callID = "call_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:16]
		}
		fn, _ := tc["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		outputs = append(outputs, map[string]any{
			"id":        "fc_" + strings.ReplaceAll(uuid.New().String(), "-", ""),
			"type":      "function_call",
			"call_id":   callID,
			"name":      name,
			"arguments": args,
			"status":    "completed",
		})
	}
	writeJSON(w, 200, map[string]any{
		"id":          respID,
		"object":      "response",
		"created_at":  createdAt,
		"status":      "completed",
		"model":       modelName,
		"output_text": text,
		"output":      outputs,
		"usage":       mapChatUsageToResponses(res.Data["usage"]),
	})
}

// --- Laya-MLX System-One Proxy ---

var systemOneKickstartFn = func(ctx context.Context, label string) error {
	return exec.CommandContext(ctx, "/bin/launchctl", "kickstart", fmt.Sprintf("gui/%d/%s", os.Getuid(), label)).Run()
}

func validOptionalURLPort(u *url.URL) bool {
	if u == nil {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	pStr := u.Port()
	if pStr == "" {
		return true
	}
	p, err := strconv.Atoi(pStr)
	return err == nil && p >= 1 && p <= 65535
}

func (s *Server) resolveSystemOneTarget() (models.ModelSpec, string, string) {
	for _, m := range s.Catalog.Models {
		if m.Engine == "laya_mlx" || m.Modality == models.ModalityDecision {
			baseURL := DefaultSystemOne
			if raw, ok := m.EngineConfig["base_url"].(string); ok && strings.TrimSpace(raw) != "" {
				if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Scheme == "http" && scheduler.AllowedLocalOrLANHost(u.Hostname()) && validOptionalURLPort(u) && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/") {
					baseURL = strings.TrimRight(strings.TrimSpace(raw), "/")
				}
			}
			label := DefaultLayaLabel
			if l, ok := m.EngineConfig["launchd_label"].(string); ok && strings.TrimSpace(l) != "" {
				label = strings.TrimSpace(l)
			}
			return m, baseURL, label
		}
	}
	reqSSD := false
	return models.ModelSpec{
		ID: "laya-mlx-systemone", Name: "Laya System-One 决策核 · MLX FP16 · Laya",
		Modality: models.ModalityDecision, Engine: "laya_mlx", Path: "~/.local/share/laya-jev/models",
		EstRamGB: 0.95, Tier: models.TierMicro, IdleTTLSec: 600, Policy: "pinned_coop",
		Allocation: "pinned_coop", RequiresExternalSD: &reqSSD,
	}, DefaultSystemOne, DefaultLayaLabel
}

func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request, path string) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxSystemOneBytes+1))
	if err != nil {
		writeHTTPDetail(w, 400, "Failed to read request body")
		return
	}
	if len(raw) > MaxSystemOneBytes {
		writeHTTPDetail(w, 413, "System-One request body exceeds size limit")
		return
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		writeHTTPDetail(w, 400, "Expected valid JSON object for System-One request")
		return
	}
	model, baseURL, launchLabel := s.resolveSystemOneTarget()
	op, defaultTitle := "System-One 决策", "systemone"
	if strings.HasSuffix(path, "/batch") {
		op = "System-One 批量决策"
		defaultTitle = "batch"
		if reqs, ok := parsed["requests"].([]any); ok && len(reqs) > 0 {
			defaultTitle = fmt.Sprintf("batch · %d 项", len(reqs))
		}
	} else if qs, ok := parsed["questions"].(map[string]any); ok && len(qs) > 0 {
		allComp := true
		for k := range qs {
			if !callQuestRe.MatchString(k) {
				allComp = false
				break
			}
		}
		if allComp {
			op = "上下文瘦身"
			defaultTitle = fmt.Sprintf("fast-jev · %d 项决策", len(qs))
		} else {
			defaultTitle = fmt.Sprintf("systemone · %d 项决策", len(qs))
		}
	}

	meta := activity.MetadataFrom(r.Context())
	customTitle := meta.Title != ""
	if meta.Source == "" || meta.Source == "unknown" || meta.Source == "local" {
		meta.Source = "pi-fast-jev"
	}
	meta.Operation = op
	if !customTitle {
		meta.Title = defaultTitle
	}
	ctx := activity.WithMetadata(r.Context(), meta)
	track := s.Scheduler.Activity.StartTrack(ctx, model, map[string]any{}, false, false)
	track.SetState("running")
	started := time.Now()

	client := memory.LoopbackClient(60 * time.Second)
	doPost := func() (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, "POST", baseURL+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		return client.Do(req)
	}
	resp, err := doPost()
	if err != nil {
		u, _ := url.Parse(baseURL)
		if u != nil && isLoopbackHost(u.Hostname()) && launchLabel != "" {
			s.kickstartMu.Lock()
			isHealthy := func() bool {
				hReq, _ := http.NewRequestWithContext(ctx, "GET", baseURL+"/health", nil)
				hr, hErr := memory.LoopbackClient(1 * time.Second).Do(hReq)
				if hErr != nil {
					return false
				}
				_ = hr.Body.Close()
				return hr.StatusCode >= 200 && hr.StatusCode < 300
			}
			if !isHealthy() {
				kCtx, kCancel := context.WithTimeout(ctx, 5*time.Second)
				kErr := systemOneKickstartFn(kCtx, launchLabel)
				kCancel()
				if kErr != nil {
					s.kickstartMu.Unlock()
					track.Finish("failed")
					writeDomainError(w, &models.AdapterUnavailableError{Msg: fmt.Sprintf("Laya-MLX System-One kickstart failed for %s", launchLabel)})
					return
				}
				deadline := time.Now().Add(6 * time.Second)
			pollLoop:
				for time.Now().Before(deadline) {
					if ctx.Err() != nil {
						break pollLoop
					}
					if isHealthy() {
						break pollLoop
					}
					select {
					case <-ctx.Done():
						break pollLoop
					case <-time.After(200 * time.Millisecond):
					}
				}
			}
			s.kickstartMu.Unlock()
			if ctx.Err() != nil {
				track.Finish("failed")
				writeDomainError(w, &models.AdapterUnavailableError{Msg: fmt.Sprintf("Laya-MLX System-One request cancelled for %s", baseURL)})
				return
			}
			resp, err = doPost()
		}
	}
	if err != nil {
		track.Finish("failed")
		writeDomainError(w, &models.AdapterUnavailableError{Msg: fmt.Sprintf("Laya-MLX System-One service at %s is unavailable", baseURL)})
		return
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(resp.Body)
	durMs := time.Since(started).Seconds() * 1000.0
	if !customTitle {
		if durMs < 10 {
			track.SetTitle(fmt.Sprintf("%s · %.1fms", defaultTitle, durMs))
		} else {
			track.SetTitle(fmt.Sprintf("%s · %dms", defaultTitle, int(math.Round(durMs))))
		}
	}
	if resp.StatusCode >= 500 {
		track.Finish("failed")
	} else {
		track.Finish("ended")
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.Header().Set("X-Tarmac-Duration-Ms", fmt.Sprintf("%.2f", durMs))
	w.Header().Set("X-Tarmac-Source", meta.Source)
	for _, k := range []string{"Server-Timing", "X-Inference-Time-Ms"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBytes)
}

// --- Media & Generic Endpoints ---

func writeAudioResponse(w http.ResponseWriter, data map[string]any) {
	p, _ := data["path"].(string)
	escaped := url.PathEscape(p)
	escaped = strings.ReplaceAll(escaped, "%2F", "/")
	mt, _ := data["media_type"].(string)
	if mt == "" {
		mt = "audio/wav"
	}
	raw, _ := data["audio"].([]byte)
	w.Header().Set("Content-Type", mt)
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.Header().Set("X-Tarmac-Output-Path", escaped)
	w.Header().Set("X-Legion-Output-Path", escaped)
	w.WriteHeader(200)
	_, _ = w.Write(raw)
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	modelName, _ := body["model"].(string)
	prompt, _ := body["prompt"].(string)
	if modelName == "" || prompt == "" {
		writeHTTPDetail(w, 422, "model and prompt are required")
		return
	}
	model, _, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Modality != models.ModalityImage {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", model.ID))
		return
	}
	delete(body, "model")
	res, err := s.Scheduler.Invoke(r.Context(), models.InvokeRequest{ModelID: model.ID, Payload: body}, nil)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	out := map[string]any{"created": time.Now().Unix()}
	maps.Copy(out, res.Data)
	writeJSON(w, 200, out)
}

func (s *Server) handleVideos(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	modelName, _ := body["model"].(string)
	prompt, _ := body["prompt"].(string)
	if modelName == "" || prompt == "" {
		writeHTTPDetail(w, 422, "model and prompt are required")
		return
	}
	model, _, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Modality != models.ModalityVideo {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", model.ID))
		return
	}
	asyncMode := true
	if v, ok := body["async_mode"].(bool); ok {
		asyncMode = v
	}
	delete(body, "model")
	delete(body, "async_mode")
	if asyncMode {
		done := s.Scheduler.EnterForeground(model.ID, "enqueue")
		job, err := s.Store.SubmitJob(r.Context(), model.ID, model.Modality, body, 0)
		s.Worker.Wake()
		done()
		if err != nil {
			writeHTTPDetail(w, 500, err.Error())
			return
		}
		writeJSON(w, 202, job)
		return
	}
	res, err := s.Scheduler.Invoke(r.Context(), models.InvokeRequest{ModelID: model.ID, Payload: body}, nil)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, res.Data)
}

func (s *Server) handleSpeech(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	modelName, _ := body["model"].(string)
	input, _ := body["input"].(string)
	if modelName == "" || input == "" {
		writeHTTPDetail(w, 422, "model and input are required")
		return
	}
	model, _, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Modality != models.ModalityTTS {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", model.ID))
		return
	}
	delete(body, "model")
	res, err := s.Scheduler.Invoke(r.Context(), models.InvokeRequest{ModelID: model.ID, Payload: body}, nil)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeAudioResponse(w, res.Data)
}

func parseMediaRequest(r *http.Request, media string, limit int64) (string, map[string]any, int, string) {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]))
	encKey := media + "_base64"
	values := map[string]any{}
	switch ct {
	case "multipart/form-data":
		r.Body = http.MaxBytesReader(nil, r.Body, limit+64*1024)
		if err := r.ParseMultipartForm(limit); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) || strings.Contains(strings.ToLower(err.Error()), "too large") {
				return "", nil, 413, "Media request exceeds the size limit"
			}
			return "", nil, 400, "Malformed multipart/form-data request"
		}
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
		for k, v := range r.MultipartForm.Value {
			if k == media || k == "file" {
				return "", nil, 422, fmt.Sprintf("Field %q must be uploaded as a file, not text", k)
			}
			if k == encKey || k == "audio_base64" || k == "image_base64" {
				return "", nil, 400, fmt.Sprintf("Field %q is not allowed in multipart/form-data uploads", k)
			}
			if len(v) > 0 {
				values[k] = v[0]
			}
		}
		for k := range r.MultipartForm.File {
			if k != "file" {
				return "", nil, 422, fmt.Sprintf("Unexpected file field %q; upload media under field \"file\"", k)
			}
		}
		if files := r.MultipartForm.File["file"]; len(files) > 0 {
			f, err := files[0].Open()
			if err != nil {
				return "", nil, 400, "Could not open uploaded file"
			}
			defer f.Close()
			data, err := io.ReadAll(io.LimitReader(f, limit+1))
			if err != nil || int64(len(data)) > limit {
				return "", nil, 413, media + " exceeds the size limit"
			}
			values[media] = data
			values["filename"] = files[0].Filename
		}
	case "application/json":
		raw, err := io.ReadAll(io.LimitReader(r.Body, (limit*4/3)+8192+1))
		if err != nil || int64(len(raw)) > (limit*4/3)+8192 {
			return "", nil, 413, "Media request exceeds the size limit"
		}
		if err := json.Unmarshal(raw, &values); err != nil {
			return "", nil, 422, "Expected a JSON object with a model ID"
		}
		if _, hasRaw := values[media]; hasRaw {
			return "", nil, 422, "Use " + encKey + " for JSON media"
		}
		_, hasPathKey := values["path"]
		_, hasEncKey := values[encKey]
		if hasPathKey && hasEncKey {
			return "", nil, 400, fmt.Sprintf("Provide either path or %s, not both", encKey)
		}
		if hasPathKey && values["path"] != nil {
			if _, ok := values["path"].(string); !ok {
				return "", nil, 400, "path must be a string"
			}
		}
		if hasEncKey {
			b64, ok := values[encKey].(string)
			if !ok {
				return "", nil, 400, "Invalid " + encKey
			}
			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return "", nil, 422, "Invalid " + encKey
			}
			if int64(len(decoded)) > limit {
				return "", nil, 413, media + " exceeds the size limit"
			}
			delete(values, encKey)
			values[media] = decoded
		}
	default:
		return "", nil, 415, "Use multipart/form-data or application/json"
	}
	modelID, _ := values["model"].(string)
	if strings.TrimSpace(modelID) == "" {
		return "", nil, 422, "A model ID is required"
	}
	delete(values, "model")
	hasMedia := values[media] != nil
	pathVal, hasPath := values["path"].(string)
	if hasMedia == (hasPath && strings.TrimSpace(pathVal) != "") {
		return "", nil, 422, fmt.Sprintf("Provide exactly one of file, path, or %s", encKey)
	}
	return modelID, values, 0, ""
}

func (s *Server) handleTranscriptions(w http.ResponseWriter, r *http.Request) {
	modelName, vals, code, msg := parseMediaRequest(r, "audio", MaxAudioBytes)
	if code != 0 {
		writeHTTPDetail(w, code, msg)
		return
	}
	model, _, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Modality != models.ModalityASR {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", model.ID))
		return
	}
	res, err := s.Scheduler.Invoke(r.Context(), models.InvokeRequest{ModelID: model.ID, Payload: vals}, nil)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, res.Data)
}

func (s *Server) handleOCR(w http.ResponseWriter, r *http.Request) {
	modelName, vals, code, msg := parseMediaRequest(r, "image", MaxImageBytes)
	if code != 0 {
		writeHTTPDetail(w, code, msg)
		return
	}
	model, _, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Modality != models.ModalityOCR {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support this endpoint", model.ID))
		return
	}
	if rawPrompt, ok := vals["prompt"]; ok && rawPrompt != nil {
		pStr, isStr := rawPrompt.(string)
		if !isStr || strings.TrimSpace(pStr) == "" {
			writeHTTPDetail(w, 400, "prompt must be a non-empty string")
			return
		}
	}
	res, err := s.Scheduler.Invoke(r.Context(), models.InvokeRequest{ModelID: model.ID, Payload: vals}, nil)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, res.Data)
}

func (s *Server) handleInvoke(w http.ResponseWriter, r *http.Request) {
	var req models.InvokeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	model, err := s.Scheduler.GetModel(req.ModelID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Engine == "auto_route" {
		writeHTTPDetail(w, 400, fmt.Sprintf("Virtual auto_route model %s is only supported by /v1/chat/completions", model.ID))
		return
	}
	res, err := s.Scheduler.Invoke(r.Context(), req, nil)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if _, ok := res.Data["audio"].([]byte); ok {
		writeAudioResponse(w, res.Data)
		return
	}
	writeJSON(w, 200, res.Data)
}

func (s *Server) handleBackground(w http.ResponseWriter, r *http.Request, kind string) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	if st, _ := body["stream"].(bool); st {
		writeHTTPDetail(w, 400, "Background inference returns one complete result")
		return
	}
	modelName, _ := body["model"].(string)
	model, _, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Engine == "auto_route" {
		writeHTTPDetail(w, 400, fmt.Sprintf("Virtual auto_route model %s is only supported by /v1/chat/completions", model.ID))
		return
	}
	if kind == "text" {
		if model.Modality != models.ModalityLLM && model.Modality != models.ModalityVLM {
			writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support background text inference", model.ID))
			return
		}
		if msgs, ok := body["messages"].([]any); !ok || len(msgs) == 0 {
			writeHTTPDetail(w, 422, "messages must be a non-empty list")
			return
		}
	} else {
		if model.Modality != models.ModalityOCR && model.Modality != models.ModalityVLM {
			writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support background OCR", model.ID))
			return
		}
		if model.Modality == models.ModalityVLM {
			if msgs, ok := body["messages"].([]any); !ok || len(msgs) == 0 {
				writeHTTPDetail(w, 422, "messages must be a non-empty list for VLM background OCR")
				return
			}
		} else {
			pathRaw, hasPathKey := body["path"]
			b64Raw, hasB64Key := body["image_base64"]
			var pStr, b64Str string
			if hasPathKey && pathRaw != nil {
				sVal, ok := pathRaw.(string)
				if !ok {
					writeHTTPDetail(w, 400, "path must be a string")
					return
				}
				pStr = sVal
			}
			if hasB64Key && b64Raw != nil {
				sVal, ok := b64Raw.(string)
				if !ok {
					writeHTTPDetail(w, 400, "image_base64 must be a string")
					return
				}
				b64Str = sVal
			}
			if hasPathKey && hasB64Key {
				writeHTTPDetail(w, 400, "Provide either path or image_base64, not both")
				return
			}
			if strings.TrimSpace(pStr) == "" && strings.TrimSpace(b64Str) == "" {
				writeHTTPDetail(w, 422, "path or image_base64 is required for background OCR")
				return
			}
			if hasB64Key {
				trimmed := strings.TrimSpace(b64Str)
				if strings.HasPrefix(strings.ToLower(trimmed), "data:") {
					if idx := strings.Index(strings.ToLower(trimmed), ";base64,"); idx >= 0 {
						trimmed = trimmed[idx+len(";base64,"):]
					}
				}
				if int64(len(trimmed)) > (MaxImageBytes*4/3)+64 {
					writeHTTPDetail(w, 413, "image exceeds the size limit")
					return
				}
				decoded, decErr := base64.StdEncoding.DecodeString(trimmed)
				if decErr != nil || len(decoded) == 0 {
					writeHTTPDetail(w, 400, "Invalid image_base64")
					return
				}
				if int64(len(decoded)) > MaxImageBytes {
					writeHTTPDetail(w, 413, "image exceeds the size limit")
					return
				}
				delete(body, "image_base64")
				body["image"] = decoded
			}
		}
	}
	delete(body, "model")
	epoch := s.Scheduler.ForegroundEpoch()
	mem := s.MemoryProbe()
	queued := s.Store.HasOutstanding("")
	gpu := memory.GPUBusy()
	res, err := s.Scheduler.RunBackground(r.Context(), kind, models.InvokeRequest{ModelID: model.ID, Payload: body}, mem, queued, gpu, &epoch)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, res.Data)
}

// --- Model Load/Unload, Evict, Jobs, Prefill, Splash Idle, Reclaim ---

func (s *Server) handleLoadModel(w http.ResponseWriter, r *http.Request) {
	modelID := r.PathValue("model_id")
	model, err := s.Scheduler.GetModel(modelID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Engine == "auto_route" {
		writeHTTPDetail(w, 400, fmt.Sprintf("Virtual auto_route model %s is only supported by /v1/chat/completions", model.ID))
		return
	}
	lease, err := s.Scheduler.Acquire(r.Context(), modelID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	s.Scheduler.Release(r.Context(), lease)
	writeJSON(w, 200, map[string]any{"model_id": modelID, "state": "ready"})
}

func (s *Server) handleUnloadModel(w http.ResponseWriter, r *http.Request) {
	modelID := r.PathValue("model_id")
	unloaded, err := s.Scheduler.EvictModel(r.Context(), modelID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"model_id": modelID, "unloaded": unloaded})
}

func (s *Server) handleEvictAll(w http.ResponseWriter, r *http.Request) {
	incMicro := strings.EqualFold(r.URL.Query().Get("include_micro"), "true")
	evicted, err := s.Scheduler.EvictAll(r.Context(), incMicro)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"evicted": evicted})
}

func (s *Server) handleSubmitJob(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ModelID  string           `json:"model_id"`
		Modality *models.Modality `json:"modality"`
		Payload  map[string]any   `json:"payload"`
		Priority int              `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	model, err := s.Scheduler.GetModel(body.ModelID)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Engine == "auto_route" {
		writeHTTPDetail(w, 400, fmt.Sprintf("Virtual auto_route model %s is only supported by /v1/chat/completions", model.ID))
		return
	}
	if body.Modality != nil && *body.Modality != model.Modality {
		writeHTTPDetail(w, 422, fmt.Sprintf("Job modality must be %s", model.Modality))
		return
	}
	if body.Payload == nil {
		body.Payload = map[string]any{}
	}
	done := s.Scheduler.EnterForeground(model.ID, "enqueue")
	job, err := s.Store.SubmitJob(r.Context(), model.ID, model.Modality, body.Payload, body.Priority)
	s.Worker.Wake()
	done()
	if err != nil {
		writeHTTPDetail(w, 500, err.Error())
		return
	}
	writeJSON(w, 201, job)
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 1000 {
			limit = v
		}
	}
	var st *models.JobStatus
	if rawSt := r.URL.Query().Get("status"); rawSt != "" {
		v := models.JobStatus(rawSt)
		st = &v
	}
	list, err := s.Store.ListJobs(st, limit)
	if err != nil {
		writeHTTPDetail(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, list)
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	job, err := s.Store.GetJob(r.PathValue("job_id"))
	if err != nil {
		writeHTTPDetail(w, 500, err.Error())
		return
	}
	if job == nil {
		writeHTTPDetail(w, 404, "Job not found")
		return
	}
	writeJSON(w, 200, job)
}

func (s *Server) handlePrefill(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	modelName, _ := body["model"].(string)
	msgs, ok := body["messages"].([]any)
	if strings.TrimSpace(modelName) == "" || !ok || len(msgs) == 0 {
		writeHTTPDetail(w, 422, "model and non-empty messages are required")
		return
	}
	ttl := 60.0
	if rawTTL, ok := body["ttl_sec"].(float64); ok {
		if math.IsNaN(rawTTL) || math.IsInf(rawTTL, 0) || rawTTL < 0 || rawTTL > 86400 {
			writeHTTPDetail(w, 422, "ttl_sec must be between 0 and 86400")
			return
		}
		ttl = rawTTL
	}
	model, isAlias, err := s.resolveModel(modelName)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	if model.Engine == "auto_route" {
		writeHTTPDetail(w, 400, fmt.Sprintf("Virtual auto_route model %s is only supported by /v1/chat/completions", model.ID))
		return
	}
	if model.Modality != models.ModalityLLM && model.Modality != models.ModalityVLM {
		writeHTTPDetail(w, 400, fmt.Sprintf("Model %s does not support speculative prefill", model.ID))
		return
	}
	if skip := s.Scheduler.PrefillSkipReason(model.ID, "", ttl); skip != "" {
		writeJSON(w, 202, scheduler.PrefillOutcome{Status: "skipped", Reason: skip, Model: model.ID})
		return
	}
	if s.Store.HasOutstanding(model.ID) {
		writeJSON(w, 202, scheduler.PrefillOutcome{Status: "skipped", Reason: "slot_busy", Model: model.ID})
		return
	}
	rawPayload := map[string]any{}
	for k, v := range body {
		if k != "model" && k != "ttl_sec" && k != "source" && v != nil {
			rawPayload[k] = v
		}
	}
	prepared := scheduler.PreparePrefillPayload(model, rawPayload)
	digest := scheduler.PrefixHash(model.ID, msgs, prepared)
	src := "speculative-prefill"
	if sVal, ok := body["source"].(string); ok && sourceRe.MatchString(sVal) {
		src = sVal
	} else if cur := activity.RequestSource(r.Context()); cur != "unknown" && cur != "local" && sourceRe.MatchString(cur) {
		src = cur
	}
	meta := activity.MetadataFrom(r.Context())
	meta.Source = src
	meta.Operation = "KV 预热"
	ctx := activity.WithMetadata(r.Context(), meta)
	call := models.InvokeRequest{ModelID: model.ID, Payload: prepared}
	if isAlias {
		call.ChatAlias = modelName
	}
	outcome, err := s.Scheduler.SpeculativePrefill(ctx, call, digest, ttl, src)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	code := 202
	if outcome.Status == "warmed" {
		code = 200
	}
	writeJSON(w, code, outcome)
}

func (s *Server) splashKeyFile() (string, bool) {
	for _, m := range s.Catalog.Models {
		if att := memory.ModelAttachment(m); att != nil && att.Name == "Splash" && att.Port == 8000 {
			if kf, ok := m.EngineConfig["api_key_file"].(string); ok && kf != "" {
				return models.ExpandUser(kf), true
			}
			return models.ExpandUser("~/.omlx/settings.json"), true
		}
	}
	return "", false
}

func (s *Server) handleGetSplashIdle(w http.ResponseWriter, _ *http.Request) {
	kf, ok := s.splashKeyFile()
	if !ok {
		writeHTTPDetail(w, 404, "No attached Splash Local service")
		return
	}
	writeJSON(w, 200, scheduler.DescribeSplashIdle(kf))
}

func (s *Server) handleSetSplashIdle(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		Minutes *int    `json:"minutes"`
		ModelID *string `json:"model_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	if body.ModelID != nil {
		m, err := s.Scheduler.GetModel(*body.ModelID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		managed, _ := m.EngineConfig["managed"].(bool)
		if m.Engine != "splash" || !managed || body.Minutes != nil {
			writeHTTPDetail(w, 422, "Specify a managed Splash model ID for idle release")
			return
		}
		unloaded, err := s.Scheduler.EvictModel(r.Context(), m.ID)
		if err != nil {
			writeDomainError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"model_id": m.ID, "unloaded": unloaded})
		return
	}
	if body.Minutes == nil || *body.Minutes < 1 || *body.Minutes > 1440 {
		writeHTTPDetail(w, 422, "Specify idle minutes (1..1440) or a managed model ID")
		return
	}
	kf, ok := s.splashKeyFile()
	if !ok {
		writeHTTPDetail(w, 404, "No attached Splash Local service")
		return
	}
	if err := scheduler.ApplySplashIdle(kf, *body.Minutes); err != nil {
		var pe *scheduler.SplashPolicyError
		if errors.As(err, &pe) && pe.Code == "busy" {
			w.Header().Set("Retry-After", strconv.Itoa(models.DefaultBusyRetryAfterSec))
			writeHTTPDetail(w, 409, "busy")
			return
		}
		writeHTTPDetail(w, 503, err.Error())
		return
	}
	writeJSON(w, 200, scheduler.DescribeSplashIdle(kf))
}

func (s *Server) handleReclaimExternal(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		Confirm   bool `json:"confirm"`
		AllowStop bool `json:"allow_stop"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	if !s.Config.ExternalCoordination || (body.AllowStop && !s.Config.ExternalLaunchctlStop) {
		writeHTTPDetail(w, 403, "Requested external coordination is disabled")
		return
	}
	if !body.Confirm {
		writeHTTPDetail(w, 400, "Explicit confirmation required")
		return
	}
	writeJSON(w, 200, s.Scheduler.ReclaimExternal(body.AllowStop))
}

// --- Outputs Preview & Finder Reveal ---

func (s *Server) resolveOutputPath(rawPath string) (string, os.FileInfo, int, string) {
	vol := s.VolumeGuard.Status()
	if !vol.Healthy {
		return "", nil, 503, vol.Message
	}
	root := filepath.Clean(models.ExpandUser(s.Config.Storage.OutputsRoot))
	extRoot := filepath.Clean(models.ExpandUser(s.Config.Storage.ExternalRoot))
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if r, err := filepath.EvalSymlinks(extRoot); err == nil {
		extRoot = r
	}
	cand := root
	if rawPath != "" {
		if !filepath.IsAbs(rawPath) || hasDotDotSegment(rawPath) {
			return "", nil, 403, "Output path must be absolute and cannot contain '..'"
		}
		cand = rawPath
	}
	resolved, err := filepath.EvalSymlinks(cand)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, 404, "Output path does not exist"
		}
		return "", nil, 403, "Output path cannot be accessed"
	}
	relRoot, err1 := filepath.Rel(extRoot, root)
	relTarget, err2 := filepath.Rel(root, resolved)
	if err1 != nil || err2 != nil || relRoot == "." || strings.HasPrefix(relRoot, "..") || strings.HasPrefix(relTarget, "..") {
		return "", nil, 403, "Path is outside the configured SSD output directory"
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, 404, "Output path does not exist"
	}
	return resolved, info, 0, ""
}

func (s *Server) handleOutputFile(w http.ResponseWriter, r *http.Request) {
	target, info, code, msg := s.resolveOutputPath(r.URL.Query().Get("path"))
	if code != 0 {
		writeHTTPDetail(w, code, msg)
		return
	}
	mt, ok := mediaTypes[strings.ToLower(filepath.Ext(target))]
	if !info.Mode().IsRegular() || !ok {
		writeHTTPDetail(w, 403, "Preview requires a regular image, video, or audio file")
		return
	}
	w.Header().Set("Content-Type", mt)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, target)
}

func (s *Server) handleOutputReveal(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		Path *string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	p := ""
	if body.Path != nil {
		p = *body.Path
	}
	target, info, code, msg := s.resolveOutputPath(p)
	if code != 0 {
		writeHTTPDetail(w, code, msg)
		return
	}
	args := []string{target}
	if info.Mode().IsRegular() {
		args = []string{"-R", target}
	} else if !info.IsDir() {
		writeHTTPDetail(w, 403, "Finder reveal requires a file or directory")
		return
	}
	if err := exec.Command("/usr/bin/open", args...).Run(); err != nil {
		writeHTTPDetail(w, 502, fmt.Sprintf("Could not open Finder for %s", target))
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": target})
}

// --- Connect, Naming, Onboard & Doctor/Upgrades ---

func (s *Server) handleConnectStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, clients.InspectPi(s.HomeDir))
}

func withCatalogLock(dir string, fn func() error) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".catalog.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func (s *Server) handleGetNaming(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	res, err := naming.Configure(s.Catalog, s.Config, config.ConfigDirectory(), s.HomeDir, naming.ConfigureRequest{DryRun: true})
	if err != nil {
		writeHTTPDetail(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handlePostNaming(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body naming.ConfigureRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	if body.CustomAlias != nil && (body.ModelID == nil || *body.ModelID == "") {
		writeHTTPDetail(w, 422, "custom_alias requires model_id")
		return
	}
	var res map[string]any
	err := withCatalogLock(config.ConfigDirectory(), func() error {
		var e error
		res, e = naming.Configure(s.Catalog, s.Config, config.ConfigDirectory(), s.HomeDir, body)
		return e
	})
	if err != nil {
		writeHTTPDetail(w, 409, err.Error())
		return
	}
	if !body.DryRun {
		s.refreshAliases()
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleOnboardInfo(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	previews := map[string]string{}
	for _, st := range naming.BrandStyles {
		n := naming.Names(s.Catalog, st, "full", nil)
		keys := make([]string, 0, len(n))
		for k := range n {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			previews[st] = n[keys[0]]
		} else {
			previews[st] = ""
		}
	}
	writeJSON(w, 200, map[string]any{
		"sources":         onboard.Sources,
		"clients":         clients.DetectedClients(s.HomeDir),
		"tools":           clients.AgentTools,
		"mcp":             "stdio",
		"mcp_connections": clients.MCPConnections(),
		"branding_style":  s.Config.BrandingStyle,
		"previews":        previews,
		"welcome":         len(s.Catalog.Models) == 0,
		"command":         "tarmac mcp",
		"memory":          s.Config.Memory,
	})
}

func (s *Server) handleOnboardScan(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		Sources    []string `json:"sources"`
		ExtraPaths []string `json:"extra_paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	res, err := onboard.Discover(body.Sources, body.ExtraPaths, s.HomeDir, nil, true, &s.Config.Memory)
	if err != nil {
		writeHTTPDetail(w, 422, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleOnboardApply(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		Sources    []string `json:"sources"`
		ExtraPaths []string `json:"extra_paths"`
		IDs        []string `json:"ids"`
		Mode       string   `json:"mode"`
		DryRun     bool     `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	if body.Mode == "" {
		body.Mode = "merge"
	}
	if body.Mode != "merge" && body.Mode != "replace" {
		writeHTTPDetail(w, 422, "mode must be merge or replace")
		return
	}
	disc, err := onboard.Discover(body.Sources, body.ExtraPaths, s.HomeDir, nil, true, &s.Config.Memory)
	if err != nil {
		writeHTTPDetail(w, 422, err.Error())
		return
	}
	cands, _ := disc["candidates"].([]map[string]any)
	candMap := map[string]map[string]any{}
	for _, c := range cands {
		candMap[fmt.Sprintf("%v", c["id"])] = c
	}
	selected := map[string]bool{}
	if len(body.IDs) == 0 {
		for id := range candMap {
			selected[id] = true
		}
	} else {
		for _, id := range body.IDs {
			if _, ok := candMap[id]; !ok {
				writeHTTPDetail(w, 422, "Missing scan candidate: "+id)
				return
			}
			selected[id] = true
		}
	}
	if body.Mode == "replace" && !body.DryRun && s.Store.HasOutstanding("") {
		writeHTTPDetail(w, 409, "Wait for queued and running jobs before replacing the catalog")
		return
	}

	dir := config.ConfigDirectory()
	var added, skipped []string
	var finalCount int
	err = withCatalogLock(dir, func() error {
		catPath := filepath.Join(dir, "models.yaml")
		if body.Mode == "replace" && !body.DryRun {
			for loadedID := range s.Scheduler.LoadedModelIDs() {
				if !selected[loadedID] {
					return fmt.Errorf("Unload active model %s before replacing the catalog", loadedID)
				}
			}
		}
		var rows []models.ModelSpec
		if body.Mode == "merge" {
			rows = append([]models.ModelSpec(nil), s.Catalog.Models...)
		}
		knownIDs := map[string]bool{}
		knownPaths := map[string]bool{}
		normPath := func(p string) string {
			exp := models.ExpandUser(p)
			if res, err := filepath.EvalSymlinks(exp); err == nil {
				return res
			}
			if abs, err := filepath.Abs(exp); err == nil {
				return abs
			}
			return filepath.Clean(exp)
		}
		for _, m := range rows {
			knownIDs[m.ID] = true
			if m.Path != "" {
				knownPaths[m.Engine+"\x00"+normPath(m.Path)] = true
			}
		}
		for _, c := range cands {
			id := fmt.Sprintf("%v", c["id"])
			if !selected[id] {
				continue
			}
			pStr, _ := c["path"].(string)
			engStr := fmt.Sprintf("%v", c["engine"])
			pathKey := engStr + "\x00" + normPath(pStr)
			if knownIDs[id] || (pStr != "" && knownPaths[pathKey]) {
				skipped = append(skipped, id)
				continue
			}
			est, _ := c["est_ram_gb"].(float64)
			pol, _ := c["policy"].(string)
			alloc, _ := c["allocation"].(string)
			tier := models.TierWarm
			if pol == "pinned_coop" {
				tier = models.TierMicro
			} else if est > s.Config.Memory.SoftBudgetGB {
				tier = models.TierExclusive
			}
			reqSSD := strings.HasPrefix(pStr, "/Volumes/")
			ttl := 300.0
			if alloc != "on_demand" {
				ttl = 0
			}
			srcStr, _ := c["source"].(string)
			var quantPtr *string
			if q, ok := c["quantization"].(string); ok && q != "" {
				quantPtr = &q
			}
			ecSrc, _ := c["engine_config"].(map[string]any)
			ec := make(map[string]any, len(ecSrc)+1)
			for k, v := range ecSrc {
				ec[k] = v
			}
			if engStr == "splash" {
				if _, exists := ec["max_cache_disk"]; !exists {
					ec["max_cache_disk"] = "0"
				}
			}
			spec := models.ModelSpec{
				ID: id, Name: fmt.Sprintf("%v", c["name"]), Modality: models.Modality(fmt.Sprintf("%v", c["modality"])),
				Engine: engStr, Path: pStr, EstRamGB: est, Tier: tier, IdleTTLSec: ttl,
				Policy: pol, Allocation: alloc, Quantization: quantPtr, Source: &srcStr,
				RequiresExternalSD: &reqSSD, EngineConfig: ec,
			}
			spec.Normalize()
			rows = append(rows, spec)
			knownIDs[id] = true
			if pStr != "" {
				knownPaths[pathKey] = true
			}
			added = append(added, id)
		}
		updated := &models.ModelCatalog{Models: rows}
		if err := updated.Validate(); err != nil {
			return err
		}
		finalCount = len(rows)
		if !body.DryRun {
			b, err := yaml.Marshal(updated)
			if err != nil {
				return err
			}
			if err := naming.AtomicWrite(catPath, b, 0o644); err != nil {
				return err
			}
			cfgPath := filepath.Join(dir, "tarmac.yaml")
			if _, statErr := os.Stat(cfgPath); os.IsNotExist(statErr) {
				if cb, err := yaml.Marshal(s.Config); err == nil {
					if err := naming.AtomicWrite(cfgPath, cb, 0o644); err != nil {
						return err
					}
				}
			}
			s.Catalog.Models = updated.Models
			s.Scheduler.ReplaceCatalog(updated)
			s.refreshAliases()
		}
		return nil
	})
	if err != nil {
		writeHTTPDetail(w, 409, err.Error())
		return
	}
	if added == nil {
		added = []string{}
	}
	if skipped == nil {
		skipped = []string{}
	}
	writeJSON(w, 200, map[string]any{"added": added, "skipped": skipped, "count": finalCount, "dry_run": body.DryRun})
}

func (s *Server) handleOnboardPolicy(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		ModelID      *string  `json:"model_id"`
		Policy       *string  `json:"policy"`
		SoftBudgetGB *float64 `json:"soft_budget_gb"`
		HardBudgetGB *float64 `json:"hard_budget_gb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	hasModel := body.ModelID != nil && *body.ModelID != ""
	hasPol := body.Policy != nil && *body.Policy != ""
	hasBudget := body.SoftBudgetGB != nil || body.HardBudgetGB != nil
	if hasModel != hasPol || hasBudget == hasPol {
		writeHTTPDetail(w, 422, "Choose one model policy or a global budget change")
		return
	}
	if hasPol {
		switch *body.Policy {
		case "pinned_coop", "interactive", "background":
		default:
			writeHTTPDetail(w, 422, "policy must be one of pinned_coop, interactive, background")
			return
		}
	}
	dir := config.ConfigDirectory()
	var respStatus int
	var respBody any
	var respDetail string
	lockErr := withCatalogLock(dir, func() error {
		if hasBudget {
			mem := s.Scheduler.MemoryConfig()
			if body.SoftBudgetGB != nil {
				mem.SoftBudgetGB = *body.SoftBudgetGB
			}
			if body.HardBudgetGB != nil {
				mem.HardBudgetGB = *body.HardBudgetGB
				maxRes := math.Round(math.Max(0, mem.TotalSystemGB-mem.HardBudgetGB)*100) / 100
				if mem.SystemReserveGB > maxRes {
					mem.SystemReserveGB = maxRes
				}
			}
			if err := mem.Validate(); err != nil {
				respStatus = 422
				respDetail = err.Error()
				return nil
			}
			if alloc, _ := s.Scheduler.Status()["allocated_gb"].(float64); alloc > mem.HardBudgetGB {
				respStatus = 409
				respDetail = "Loaded models exceed requested hard limit"
				return nil
			}
			cfgCopy := *s.Config
			cfgCopy.Memory = mem
			cfgPath := filepath.Join(dir, "tarmac.yaml")
			b, err := yaml.Marshal(&cfgCopy)
			if err != nil {
				return err
			}
			if err := naming.AtomicWrite(cfgPath, b, 0o644); err != nil {
				return err
			}
			s.Config.Memory = mem
			s.Scheduler.UpdateMemoryConfig(mem)
			respStatus = 200
			respBody = map[string]any{"memory": mem}
			return nil
		}
		if s.Scheduler.IsLoaded(*body.ModelID) {
			respStatus = 409
			respDetail = "Unload this model before changing its policy"
			return nil
		}
		memCfg := s.Scheduler.MemoryConfig()
		modelsCopy := append([]models.ModelSpec(nil), s.Catalog.Models...)
		found := false
		for i := range modelsCopy {
			if modelsCopy[i].ID == *body.ModelID {
				if *body.Policy == "pinned_coop" && modelsCopy[i].EstRamGB > memCfg.MicroBudgetGB {
					respStatus = 422
					respDetail = "Model exceeds cooperative budget"
					return nil
				}
				prevPolicy := modelsCopy[i].Policy
				modelsCopy[i].Policy = *body.Policy
				if *body.Policy == "pinned_coop" {
					modelsCopy[i].Tier = models.TierMicro
					modelsCopy[i].IdleTTLSec = 0
				} else {
					if modelsCopy[i].EstRamGB == 0 && modelsCopy[i].IsRemoteLlamaCpp() {
						modelsCopy[i].Tier = models.TierCooperative
					} else if modelsCopy[i].EstRamGB > memCfg.SoftBudgetGB {
						modelsCopy[i].Tier = models.TierExclusive
					} else {
						modelsCopy[i].Tier = models.TierWarm
					}
					if prevPolicy == "pinned_coop" && modelsCopy[i].IdleTTLSec == 0 {
						modelsCopy[i].IdleTTLSec = 300
					}
				}
				found = true
				break
			}
		}
		if !found {
			respStatus = 404
			respDetail = "Unknown model"
			return nil
		}
		updatedCat := &models.ModelCatalog{Models: modelsCopy}
		b, err := yaml.Marshal(updatedCat)
		if err != nil {
			return err
		}
		if err := naming.AtomicWrite(filepath.Join(dir, "models.yaml"), b, 0o644); err != nil {
			return err
		}
		s.Catalog.Models = modelsCopy
		s.Scheduler.ReplaceCatalog(updatedCat)
		respStatus = 200
		respBody = map[string]any{"model_id": *body.ModelID, "policy": *body.Policy}
		return nil
	})
	if lockErr != nil {
		writeHTTPDetail(w, 500, lockErr.Error())
		return
	}
	if respDetail != "" {
		writeHTTPDetail(w, respStatus, respDetail)
		return
	}
	writeJSON(w, respStatus, respBody)
}

func (s *Server) handleOnboardBranding(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		Style string `json:"style"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	badge := body.Style
	if badge == "prefix" {
		badge = "prefix_full"
	}
	res, err := naming.Configure(s.Catalog, s.Config, config.ConfigDirectory(), s.HomeDir, naming.ConfigureRequest{BadgeStyle: &badge})
	if err != nil {
		writeHTTPDetail(w, 409, err.Error())
		return
	}
	s.refreshAliases()
	res["branding_style"] = body.Style
	writeJSON(w, 200, res)
}

func (s *Server) handleOnboardConnect(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	var body struct {
		Target string `json:"target"`
		Apply  bool   `json:"apply"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	res, err := clients.ConnectAgent(body.Target, s.Catalog, body.Apply, s.HomeDir)
	if err != nil {
		writeHTTPDetail(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) handleOnboardClear(w http.ResponseWriter, r *http.Request) {
	if !requireLocalAction(w, r) {
		return
	}
	evicted, err := s.Scheduler.EvictAll(r.Context(), false)
	if err != nil {
		writeDomainError(w, err)
		return
	}
	services := s.Scheduler.ExternalServices(true)
	var manual []models.ExternalServiceStatus
	for _, svc := range services {
		if svc.Name == "Splash" && svc.Category == "cooperative" && svc.PID != nil && svc.Residency == "loaded" {
			manual = append(manual, svc)
		}
	}
	extActions := []map[string]any{}
	if len(manual) > 0 {
		_, keys := memory.ProbeTargets(s.Catalog.Models)
		extActions = memory.ReclaimServices(manual, keys, false)
	}
	writeJSON(w, 200, map[string]any{"evicted": evicted, "external": extActions})
}

func (s *Server) handleEngineDoctor(w http.ResponseWriter, r *http.Request) {
	checkRemote := strings.EqualFold(r.URL.Query().Get("check_remote"), "true")
	writeJSON(w, 200, doctor.RunDoctor(s.Config, s.Catalog, checkRemote))
}

func (s *Server) handleEngineUpgrades(w http.ResponseWriter, r *http.Request) {
	eng := r.URL.Query().Get("engine")
	checkRemote := strings.EqualFold(r.URL.Query().Get("check_remote"), "true")
	plans, err := doctor.PlanUpgrades(s.Config, s.Catalog, eng, checkRemote)
	if err != nil {
		writeHTTPDetail(w, 404, "Unknown engine")
		return
	}
	writeJSON(w, 200, map[string]any{"plans": plans})
}

func (s *Server) handleEngineUpgradeHistory(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	recs, err := doctor.RecentUpgradeHistory(s.Config)
	if err != nil {
		writeHTTPDetail(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"records": recs})
}

func (s *Server) handleEngineUpgradeApply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Engine string `json:"engine"`
		DryRun *bool  `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHTTPDetail(w, 422, "Invalid JSON")
		return
	}
	knownEngine := false
	for _, e := range doctor.Engines {
		if e == body.Engine {
			knownEngine = true
			break
		}
	}
	if !knownEngine {
		writeHTTPDetail(w, 404, "Unknown engine")
		return
	}
	dryRun := true
	if body.DryRun != nil {
		dryRun = *body.DryRun
	}
	if !dryRun && !requireLocalAction(w, r) {
		return
	}
	checkRemote := strings.EqualFold(r.URL.Query().Get("check_remote"), "true")
	res, err := doctor.ApplyUpgrade(r.Context(), body.Engine, s.Config, s.Catalog, dryRun, s.Scheduler, checkRemote)
	if err != nil {
		var ue *doctor.UpgradeError
		if errors.As(err, &ue) {
			if ue.Outcome != "" {
				writeJSON(w, 409, map[string]any{"detail": ue.Msg, "outcome": ue.Outcome})
				return
			}
			writeHTTPDetail(w, 409, ue.Msg)
			return
		}
		writeDomainError(w, err)
		return
	}
	writeJSON(w, 200, res)
}
