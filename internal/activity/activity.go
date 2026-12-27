package activity

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gkgy/tarmac/internal/models"
	"github.com/google/uuid"
)

var (
	KnownSources = map[string]bool{
		"tarmac-console":      true,
		"background-worker":   true,
		"tarmac-cli":          true,
		"tarmac-mcp":          true,
		"tarmac-desktop":      true,
		"orca-pi":             true,
		"pi":                  true,
		"pi-fast-jev":         true,
		"deepseek-harness":    true,
		"speculative-prefill": true,
	}
	Operations = map[string]string{
		"llm":      "对话生成",
		"vlm":      "对话生成",
		"image":    "图像生成",
		"video":    "视频生成",
		"asr":      "语音转写",
		"tts":      "语音合成",
		"ocr":      "文档 OCR",
		"decision": "上下文瘦身",
	}
	sourceTokenRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)
	sessionTokenRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,96}$`)
)

const (
	maxSSELineBytes      = 2 * 1024 * 1024
	liveMinElapsedSec    = 0.25
	liveMinDeltas        = 2
	calibrateMinDecodeS  = 0.05
	calibrateMinWallS    = 0.01
	defaultSlidingWindow = 2.5
)

type ctxKey struct{}

type Metadata struct {
	Source    string
	Session   string
	Workspace string
	Title     string
	Operation string
	JobID     string
	Priority  *int
}

func WithMetadata(ctx context.Context, meta Metadata) context.Context {
	return context.WithValue(ctx, ctxKey{}, meta)
}

func MetadataFrom(ctx context.Context) Metadata {
	if ctx == nil {
		return Metadata{Source: "local"}
	}
	if m, ok := ctx.Value(ctxKey{}).(Metadata); ok {
		return m
	}
	return Metadata{Source: "local"}
}

func RequestSource(ctx context.Context) string {
	m := MetadataFrom(ctx)
	if m.Source == "" {
		return "local"
	}
	return m.Source
}

func CleanLabel(raw string) string {
	if raw == "" || len(raw) > 1024 {
		return ""
	}
	val, err := url.PathUnescape(raw)
	if err != nil {
		val = raw
	}
	for _, r := range val {
		if unicode.IsControl(r) {
			return ""
		}
	}
	val = strings.TrimSpace(val)
	runes := []rune(val)
	if len(runes) > 80 {
		return string(runes[:80])
	}
	return val
}

func IdentifyHTTP(r *http.Request) Metadata {
	source := strings.TrimSpace(r.Header.Get("X-Tarmac-Source"))
	if r.URL.Path == "/v1/systemone" || r.URL.Path == "/v1/systemone/batch" {
		if !sourceTokenRe.MatchString(source) {
			source = "pi-fast-jev"
		}
	} else if !KnownSources[source] {
		if !sourceTokenRe.MatchString(source) {
			ua := strings.ToLower(r.Header.Get("User-Agent"))
			source = "unknown"
			for _, cand := range []string{"deepseek-harness", "pi"} {
				if strings.HasPrefix(ua, cand+"/") {
					source = cand
					break
				}
			}
		}
	}
	session := r.Header.Get("X-Tarmac-Session")
	if !sessionTokenRe.MatchString(session) {
		session = ""
	}
	op := ""
	switch r.URL.Path {
	case "/api/background-ocr":
		op = "后台 OCR"
	case "/api/background-text":
		op = "后台文本"
	case "/api/prefill":
		op = "KV 预热"
	case "/v1/systemone", "/v1/systemone/batch":
		op = "上下文瘦身"
	}
	if source == "deepseek-harness" && r.Header.Get("X-Tarmac-Purpose") == "session-title" {
		op = "生成会话标题"
	}
	return Metadata{
		Source:    source,
		Session:   session,
		Workspace: CleanLabel(r.Header.Get("X-Tarmac-Workspace")),
		Title:     CleanLabel(r.Header.Get("X-Tarmac-Title")),
		Operation: op,
	}
}

func Describe(ctx context.Context, modality models.Modality, payload map[string]any) map[string]any {
	meta := MetadataFrom(ctx)
	src := meta.Source
	if src == "" || src == "local" {
		src = "unknown"
	}
	op := meta.Operation
	if op == "" {
		op = Operations[string(modality)]
		if op == "" {
			op = "模型推理"
		}
	}
	if op == "对话生成" {
		if msgs, ok := payload["messages"].([]any); ok && len(msgs) > 0 {
			if last, ok := msgs[len(msgs)-1].(map[string]any); ok {
				if role, _ := last["role"].(string); role == "tool" || role == "function" {
					op = "工具续答"
				}
			}
		}
	}
	title := meta.Title
	if (modality == models.ModalityOCR || modality == models.ModalityASR) && title == "" {
		fn, _ := payload["path"].(string)
		if fn == "" {
			fn, _ = payload["filename"].(string)
		}
		if fn != "" {
			title = CleanLabel(filepath.Base(fn))
		}
	}
	out := map[string]any{
		"source":    src,
		"title":     title,
		"session":   meta.Session,
		"workspace": meta.Workspace,
		"operation": op,
	}
	if meta.JobID != "" {
		out["job_id"] = meta.JobID
	}
	if meta.Priority != nil {
		out["priority"] = *meta.Priority
	}
	return out
}

// --- Zero-Intrusion StreamMeter ---

type sample struct {
	ts    float64
	count int
}

type StreamMeter struct {
	mu                    sync.Mutex
	streaming             bool
	windowSec             float64
	clock                 func() float64
	startedAt             *float64
	firstTokenAt          *float64
	deltaCount            int
	samples               []sample
	buf                   []byte
	discardLine           bool
	timingsTPS            *float64
	timingsPredictedN     *int
	timingsPredictedMs    *float64
	timingsPromptMs       *float64
	usageTPS              *float64
	usageCompletionTokens *int
	usageTTFTMs           *float64
	completed             bool
	aborted               bool
	finalSnapshot         map[string]any
}

func NewStreamMeter(streaming bool) *StreamMeter {
	start := time.Now()
	return &StreamMeter{
		streaming: streaming,
		windowSec: defaultSlidingWindow,
		clock: func() float64 {
			return time.Since(start).Seconds()
		},
	}
}

func (m *StreamMeter) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startedAt == nil {
		now := m.clock()
		m.startedAt = &now
	}
}

func (m *StreamMeter) Started() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startedAt != nil
}

func (m *StreamMeter) MarkCompleted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.completed = true
}

func (m *StreamMeter) Abort() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.aborted = true
}

func (m *StreamMeter) FeedBytes(chunk []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(chunk) == 0 || m.aborted {
		return
	}
	if m.startedAt == nil {
		now := m.clock()
		m.startedAt = &now
	}
	start := 0
	for {
		idx := bytes.IndexByte(chunk[start:], '\n')
		if idx < 0 {
			tail := chunk[start:]
			if !m.discardLine {
				if len(m.buf)+len(tail) > maxSSELineBytes {
					m.buf = m.buf[:0]
					m.discardLine = true
				} else {
					m.buf = append(m.buf, tail...)
				}
			}
			return
		}
		seg := chunk[start : start+idx]
		start += idx + 1
		if m.discardLine {
			m.discardLine = false
			continue
		}
		var line []byte
		if len(m.buf) > 0 {
			if len(m.buf)+len(seg) > maxSSELineBytes {
				m.buf = m.buf[:0]
				continue
			}
			m.buf = append(m.buf, seg...)
			line = append([]byte(nil), m.buf...)
			m.buf = m.buf[:0]
		} else {
			if len(seg) > maxSSELineBytes {
				continue
			}
			line = seg
		}
		m.consumeLine(line)
	}
}

func (m *StreamMeter) consumeLine(raw []byte) {
	line := bytes.TrimSpace(raw)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimLeft(line[5:], " \t")
	if !bytes.HasPrefix(payload, []byte("{")) {
		return
	}
	var obj map[string]any
	if err := json.Unmarshal(payload, &obj); err != nil {
		return
	}
	m.observeJSON(obj, true)
}

func finiteFloat(v any, positive bool) *float64 {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	if positive && f <= 0 {
		return nil
	}
	if !positive && f < 0 {
		return nil
	}
	return &f
}

func nonnegInt(v any) *int {
	switch x := v.(type) {
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x >= 0 && float64(int(x)) == x {
			iv := int(x)
			return &iv
		}
	case int:
		if x >= 0 {
			return &x
		}
	}
	return nil
}

func hasOutputDelta(obj map[string]any) bool {
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) == 0 {
		return false
	}
	first, ok := choices[0].(map[string]any)
	if !ok {
		return false
	}
	delta, ok := first["delta"].(map[string]any)
	if !ok || len(delta) == 0 {
		return false
	}
	for _, k := range []string{"content", "reasoning_content", "reasoning"} {
		if s, ok := delta[k].(string); ok && s != "" {
			return true
		}
	}
	if tcs, ok := delta["tool_calls"].([]any); ok {
		for _, item := range tcs {
			if tc, ok := item.(map[string]any); ok {
				if fn, ok := tc["function"].(map[string]any); ok {
					if args, ok := fn["arguments"].(string); ok && args != "" {
						return true
					}
				}
			}
		}
	}
	return false
}

func (m *StreamMeter) observeJSON(obj map[string]any, isStream bool) {
	if timings, ok := obj["timings"].(map[string]any); ok {
		if v := finiteFloat(timings["predicted_per_second"], true); v != nil {
			m.timingsTPS = v
		}
		if v := nonnegInt(timings["predicted_n"]); v != nil {
			m.timingsPredictedN = v
		}
		if v := finiteFloat(timings["predicted_ms"], true); v != nil {
			m.timingsPredictedMs = v
		}
		if v := finiteFloat(timings["prompt_ms"], false); v != nil {
			m.timingsPromptMs = v
		}
	}
	if usage, ok := obj["usage"].(map[string]any); ok {
		if v := nonnegInt(usage["completion_tokens"]); v != nil {
			m.usageCompletionTokens = v
		}
		if v := finiteFloat(usage["generation_tokens_per_second"], true); v != nil {
			m.usageTPS = v
		} else if m.usageTPS == nil && m.usageCompletionTokens != nil && *m.usageCompletionTokens > 0 {
			if dur := finiteFloat(usage["generation_duration"], true); dur != nil {
				tps := float64(*m.usageCompletionTokens) / *dur
				m.usageTPS = &tps
			}
		}
		if ttft := finiteFloat(usage["time_to_first_token"], false); ttft != nil {
			ms := *ttft * 1000.0
			m.usageTTFTMs = &ms
		}
	}
	if isStream && hasOutputDelta(obj) {
		now := m.clock()
		m.deltaCount++
		if m.firstTokenAt == nil {
			m.firstTokenAt = &now
			m.samples = append(m.samples, sample{ts: now, count: 0})
		} else {
			m.samples = append(m.samples, sample{ts: now, count: m.deltaCount - 1})
			m.pruneSamples(now)
		}
	}
}

func (m *StreamMeter) ObserveResponse(data map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startedAt == nil {
		now := m.clock()
		m.startedAt = &now
	}
	m.observeJSON(data, false)
	m.completed = true
}

func (m *StreamMeter) pruneSamples(now float64) {
	cutoff := now - m.windowSec
	for len(m.samples) > 2 && m.samples[1].ts <= cutoff {
		m.samples = m.samples[1:]
	}
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func (m *StreamMeter) ttftMs() any {
	if m.firstTokenAt != nil && m.startedAt != nil {
		return round1(math.Max(0, (*m.firstTokenAt-*m.startedAt)*1000.0))
	}
	if m.timingsPromptMs != nil {
		return round1(*m.timingsPromptMs)
	}
	if m.usageTTFTMs != nil {
		return round1(*m.usageTTFTMs)
	}
	return nil
}

func (m *StreamMeter) fallbackSpan(count int, endTS float64) (float64, bool) {
	if m.firstTokenAt != nil && count >= liveMinDeltas {
		if span := endTS - *m.firstTokenAt; span >= calibrateMinDecodeS {
			return span, true
		}
	}
	if m.startedAt != nil {
		if span := endTS - *m.startedAt; span >= calibrateMinWallS {
			return span, true
		}
	}
	return 0, false
}

func (m *StreamMeter) calibrated(endTS float64) (any, int, bool) {
	if m.timingsTPS != nil {
		tokens := m.deltaCount
		if m.timingsPredictedN != nil && *m.timingsPredictedN > 0 {
			tokens = *m.timingsPredictedN
		}
		if m.usageCompletionTokens != nil && *m.usageCompletionTokens > 0 {
			tokens = *m.usageCompletionTokens
		}
		return round1(*m.timingsTPS), tokens, false
	}
	if m.usageTPS != nil {
		tokens := m.deltaCount
		if m.usageCompletionTokens != nil && *m.usageCompletionTokens > 0 {
			tokens = *m.usageCompletionTokens
		}
		return round1(*m.usageTPS), tokens, false
	}
	if m.timingsPredictedN != nil && *m.timingsPredictedN > 0 && m.timingsPredictedMs != nil && *m.timingsPredictedMs > 0 {
		rate := float64(*m.timingsPredictedN) * 1000.0 / *m.timingsPredictedMs
		if !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate > 0 {
			return round1(rate), *m.timingsPredictedN, false
		}
	}
	if m.usageCompletionTokens != nil && *m.usageCompletionTokens > 0 {
		if span, ok := m.fallbackSpan(*m.usageCompletionTokens, endTS); ok {
			return round1(float64(*m.usageCompletionTokens) / span), *m.usageCompletionTokens, false
		}
		return nil, *m.usageCompletionTokens, false
	}
	if m.streaming && m.deltaCount > 0 && m.firstTokenAt != nil {
		if span, ok := m.fallbackSpan(m.deltaCount, endTS); ok {
			return round1(float64(m.deltaCount) / span), m.deltaCount, true
		}
		return nil, m.deltaCount, true
	}
	tokens := m.deltaCount
	if m.timingsPredictedN != nil && *m.timingsPredictedN > 0 {
		tokens = *m.timingsPredictedN
	}
	if m.usageCompletionTokens != nil && *m.usageCompletionTokens > 0 {
		tokens = *m.usageCompletionTokens
	}
	return nil, tokens, m.streaming
}

func (m *StreamMeter) Snapshot() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finalSnapshot != nil {
		cp := make(map[string]any, len(m.finalSnapshot))
		maps.Copy(cp, m.finalSnapshot)
		return cp
	}
	now := m.clock()
	elapsedMs := 0.0
	if m.startedAt != nil {
		elapsedMs = round1(math.Max(0, (now-*m.startedAt)*1000.0))
	}
	if !m.streaming {
		return map[string]any{
			"phase": "generating", "streaming": false, "elapsed_ms": elapsedMs,
			"tok_per_sec": nil, "output_tokens": 0, "ttft_ms": nil, "estimated": false,
		}
	}
	if m.firstTokenAt == nil {
		return map[string]any{
			"phase": "prefill", "streaming": true, "elapsed_ms": elapsedMs,
			"tok_per_sec": nil, "output_tokens": 0, "ttft_ms": nil, "estimated": true,
		}
	}
	var tps any
	estimated := true
	tokens := m.deltaCount
	if m.timingsPredictedN != nil && *m.timingsPredictedN > 0 {
		tokens = *m.timingsPredictedN
	}
	if m.usageCompletionTokens != nil && *m.usageCompletionTokens > 0 {
		tokens = *m.usageCompletionTokens
	}
	if m.timingsTPS != nil {
		tps = round1(*m.timingsTPS)
		estimated = false
	} else if m.usageTPS != nil {
		tps = round1(*m.usageTPS)
		estimated = false
	} else if now-*m.firstTokenAt >= liveMinElapsedSec && m.deltaCount >= liveMinDeltas && len(m.samples) >= 2 {
		m.pruneSamples(now)
		base := m.samples[0]
		last := m.samples[len(m.samples)-1]
		span := now - base.ts
		wt := last.count - base.count
		if span > 0 && wt > 0 {
			tps = round1(float64(wt) / span)
		}
	}
	return map[string]any{
		"phase": "generating", "streaming": true, "elapsed_ms": elapsedMs,
		"tok_per_sec": tps, "output_tokens": tokens, "ttft_ms": m.ttftMs(), "estimated": estimated,
	}
}

func (m *StreamMeter) Finish(ok bool) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finalSnapshot != nil {
		cp := make(map[string]any, len(m.finalSnapshot))
		maps.Copy(cp, m.finalSnapshot)
		return cp
	}
	if len(m.buf) > 0 && !m.discardLine {
		m.consumeLine(m.buf)
		m.buf = m.buf[:0]
	}
	endTS := m.clock()
	durMs := 0.0
	if m.startedAt != nil {
		durMs = round1(math.Max(0, (endTS-*m.startedAt)*1000.0))
	}
	var tps any
	var tokens int
	var estimated bool
	if ok && !m.aborted {
		tps, tokens, estimated = m.calibrated(endTS)
	} else {
		tokens = m.deltaCount
		if m.timingsPredictedN != nil && *m.timingsPredictedN > 0 {
			tokens = *m.timingsPredictedN
		}
		if m.usageCompletionTokens != nil && *m.usageCompletionTokens > 0 {
			tokens = *m.usageCompletionTokens
		}
		estimated = m.streaming
	}
	phase := "interrupted"
	if ok && !m.aborted {
		phase = "ended"
	}
	m.finalSnapshot = map[string]any{
		"phase": phase, "streaming": m.streaming, "elapsed_ms": durMs, "duration_ms": durMs,
		"tok_per_sec": tps, "output_tokens": tokens, "ttft_ms": m.ttftMs(), "estimated": estimated,
	}
	cp := make(map[string]any, len(m.finalSnapshot))
	maps.Copy(cp, m.finalSnapshot)
	return cp
}

// --- ActivityBoard ---

type recentEntry struct {
	stamp time.Time
	row   map[string]any
}

type TrackHandle struct {
	Key   string
	Row   map[string]any
	Meter *StreamMeter
	board *ActivityBoard
	model models.ModelSpec
	start time.Time
	done  bool
}

func (h *TrackHandle) SetState(state string) {
	h.board.mu.Lock()
	defer h.board.mu.Unlock()
	h.Row["state"] = state
}

func (h *TrackHandle) SetTitle(title string) {
	h.board.mu.Lock()
	defer h.board.mu.Unlock()
	h.Row["title"] = title
}

func (h *TrackHandle) Finish(state string) {
	h.board.mu.Lock()
	defer h.board.mu.Unlock()
	if h.done {
		return
	}
	h.done = true
	delete(h.board.active, h.Key)
	meter := h.board.meters[h.Key]
	delete(h.board.meters, h.Key)
	if state != "" {
		h.Row["state"] = state
	} else if cur, _ := h.Row["state"].(string); cur == "waiting" || cur == "running" {
		h.Row["state"] = "ended"
	}
	durMs := math.Round(time.Since(h.start).Seconds()*100000) / 100
	h.Row["duration_ms"] = durMs
	if meter != nil {
		curState, _ := h.Row["state"].(string)
		meter.mu.Lock()
		ok := curState == "ended" && (!meter.streaming || meter.completed) && !meter.aborted
		meter.mu.Unlock()
		final := meter.Finish(ok)
		h.Row["metrics"] = final
		tps, _ := final["tok_per_sec"].(float64)
		tokens, _ := final["output_tokens"].(int)
		if ok && tps > 0 && tokens > 0 {
			est, _ := final["estimated"].(bool)
			h.board.lastGeneration = map[string]any{
				"model_id":      h.model.ID,
				"model_name":    h.model.Name,
				"tok_per_sec":   tps,
				"output_tokens": tokens,
				"ttft_ms":       final["ttft_ms"],
				"duration_ms":   durMs,
				"estimated":     est,
				"finished_at":   time.Now().UTC().Format(time.RFC3339Nano),
			}
		}
	}
	cp := make(map[string]any, len(h.Row))
	maps.Copy(cp, h.Row)
	h.board.recent = append([]recentEntry{{stamp: time.Now(), row: cp}}, h.board.recent...)
	if len(h.board.recent) > 12 {
		h.board.recent = h.board.recent[:12]
	}
}

type ActivityBoard struct {
	mu             sync.Mutex
	active         map[string]map[string]any
	meters         map[string]*StreamMeter
	recent         []recentEntry
	lastGeneration map[string]any
}

func NewActivityBoard() *ActivityBoard {
	return &ActivityBoard{
		active: map[string]map[string]any{},
		meters: map[string]*StreamMeter{},
	}
}

func (b *ActivityBoard) StartTrack(ctx context.Context, model models.ModelSpec, payload map[string]any, streaming, recordGeneration bool) *TrackHandle {
	info := Describe(ctx, model.Modality, payload)
	key, _ := info["job_id"].(string)
	if key == "" {
		key = strings.ReplaceAll(uuid.New().String(), "-", "")
	}
	row := make(map[string]any, len(info)+6)
	maps.Copy(row, info)
	row["id"] = key
	row["model_id"] = model.ID
	row["model_name"] = model.Name
	row["modality"] = string(model.Modality)
	row["state"] = "waiting"
	row["started_at"] = time.Now().UTC().Format(time.RFC3339Nano)

	var meter *StreamMeter
	if recordGeneration && (model.Modality == models.ModalityLLM || model.Modality == models.ModalityVLM) {
		meter = NewStreamMeter(streaming)
	}

	b.mu.Lock()
	b.active[key] = row
	if meter != nil {
		b.meters[key] = meter
	}
	b.mu.Unlock()

	return &TrackHandle{
		Key:   key,
		Row:   row,
		Meter: meter,
		board: b,
		model: model,
		start: time.Now(),
	}
}

func (b *ActivityBoard) Snapshot(queued []map[string]any) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	finished := make([]map[string]any, 0, len(b.recent))
	known := map[string]bool{}
	for _, entry := range b.recent {
		if now.Sub(entry.stamp) < 90*time.Second {
			cp := make(map[string]any, len(entry.row))
			maps.Copy(cp, entry.row)
			finished = append(finished, cp)
			if id, ok := cp["id"].(string); ok {
				known[id] = true
			}
		}
	}
	activeRows := make([]map[string]any, 0, len(b.active)+len(queued))
	for k, row := range b.active {
		cp := make(map[string]any, len(row)+1)
		maps.Copy(cp, row)
		if meter := b.meters[k]; meter != nil && meter.Started() {
			cp["metrics"] = meter.Snapshot()
		}
		activeRows = append(activeRows, cp)
		known[k] = true
	}
	for _, q := range queued {
		if id, ok := q["id"].(string); ok && !known[id] {
			activeRows = append(activeRows, q)
		}
	}
	var lastGen any
	if b.lastGeneration != nil {
		cp := make(map[string]any, len(b.lastGeneration))
		maps.Copy(cp, b.lastGeneration)
		lastGen = cp
	}
	return map[string]any{
		"active":          activeRows,
		"recent":          finished,
		"last_generation": lastGen,
	}
}
