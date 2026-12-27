package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gkgy/tarmac/internal/activity"
	"github.com/gkgy/tarmac/internal/memory"
	"github.com/gkgy/tarmac/internal/models"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

var exitCodeRe = regexp.MustCompile(`process exited (-?\d+)`)

type Store struct {
	Path       string
	db         *sql.DB
	mu         sync.Mutex
	claimOwner string
	memProbe   func() models.MemorySnapshot
}

func Open(path string, memProbe func() models.MemorySnapshot) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	escapedPath := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(path)
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", escapedPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if memProbe == nil {
		memProbe = memory.ProbeMemory
	}
	s := &Store{Path: path, db: db, memProbe: memProbe}
	if err := s.init(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) init() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for attempt := range 6 {
		if _, err := s.db.Exec("PRAGMA journal_mode=WAL"); err == nil {
			break
		} else if attempt == 5 {
			return err
		}
		time.Sleep(time.Duration(50*(1<<attempt)) * time.Millisecond)
	}
	var txErr error
	for attempt := range 6 {
		txErr = s.initInTransaction()
		if txErr == nil {
			return nil
		}
		if !strings.Contains(strings.ToLower(txErr.Error()), "locked") && !strings.Contains(strings.ToLower(txErr.Error()), "busy") {
			return txErr
		}
		time.Sleep(time.Duration(50*(1<<attempt)) * time.Millisecond)
	}
	return txErr
}

func (s *Store) initInTransaction() error {
	if _, err := s.db.Exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = s.db.Exec("ROLLBACK")
		}
	}()
	schema := `
		CREATE TABLE IF NOT EXISTS jobs (
			sequence INTEGER PRIMARY KEY,
			id TEXT NOT NULL UNIQUE,
			model_id TEXT NOT NULL,
			modality TEXT NOT NULL,
			payload TEXT NOT NULL,
			priority INTEGER NOT NULL,
			status TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			result TEXT,
			error TEXT,
			progress REAL,
			phase TEXT
		);
		CREATE INDEX IF NOT EXISTS jobs_by_status_priority
		ON jobs (status, priority DESC, sequence);
		CREATE TABLE IF NOT EXISTS inference_incidents (
			id INTEGER PRIMARY KEY,
			occurred TEXT NOT NULL,
			model TEXT NOT NULL,
			engine TEXT NOT NULL,
			phase TEXT NOT NULL,
			reason TEXT NOT NULL,
			upstream_status INTEGER,
			available_gb REAL,
			swap_gb REAL,
			pressure TEXT
		);
		CREATE INDEX IF NOT EXISTS incident_memory_history
		ON inference_incidents(model, upstream_status, occurred);
		CREATE TABLE IF NOT EXISTS inference_actions (
			id INTEGER PRIMARY KEY,
			occurred TEXT NOT NULL,
			model TEXT NOT NULL,
			previous_model TEXT NOT NULL,
			action TEXT NOT NULL
		);
	`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	cols := map[string]bool{}
	rows, err := s.db.Query("PRAGMA table_info(jobs)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			cols[name] = true
		}
	}
	_ = rows.Close()
	for col, def := range map[string]string{
		"activity":    "TEXT",
		"progress":    "REAL",
		"phase":       "TEXT",
		"claim_owner": "TEXT",
	} {
		if !cols[col] {
			if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE jobs ADD COLUMN %s %s", col, def)); err != nil {
				return err
			}
		}
	}

	// Crash recovery: fail running jobs whose claiming process is no longer alive.
	ownerRows, err := s.db.Query("SELECT DISTINCT claim_owner FROM jobs WHERE status='running'")
	if err != nil {
		return err
	}
	var owners []sql.NullString
	for ownerRows.Next() {
		var o sql.NullString
		if err := ownerRows.Scan(&o); err == nil {
			owners = append(owners, o)
		}
	}
	_ = ownerRows.Close()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, o := range owners {
		if o.Valid && o.String != "" {
			pidStr, started, ok := strings.Cut(o.String, "/")
			if ok {
				if pid, err := strconv.Atoi(pidStr); err == nil {
					_, lstart, alive := memory.ProcessIdentity(pid)
					if alive && lstart == started {
						continue
					}
				}
			}
		}
		if o.Valid {
			_, _ = s.db.Exec(
				"UPDATE jobs SET status='failed', phase='failed', error='daemon restarted while running', updated_at=? WHERE status='running' AND claim_owner = ?",
				now, o.String,
			)
		} else {
			_, _ = s.db.Exec(
				"UPDATE jobs SET status='failed', phase='failed', error='daemon restarted while running', updated_at=? WHERE status='running' AND claim_owner IS NULL",
				now,
			)
		}
	}
	if _, err := s.db.Exec("COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func scanJobRow(scanner interface{ Scan(...any) error }) (*models.JobRecord, error) {
	var (
		seq                            int64
		id, modelID, modality, payload string
		priority                       int
		status, createdStr, updatedStr string
		resultStr, errStr, phaseStr    sql.NullString
		progress                       sql.NullFloat64
		activityStr, claimOwner        sql.NullString
	)
	if err := scanner.Scan(&seq, &id, &modelID, &modality, &payload, &priority, &status, &createdStr, &updatedStr,
		&resultStr, &errStr, &progress, &phaseStr, &activityStr, &claimOwner); err != nil {
		return nil, err
	}
	rec := &models.JobRecord{
		Activity: map[string]any{},
		ID:       id,
		ModelID:  modelID,
		Modality: models.Modality(modality),
		Payload:  map[string]any{},
		Priority: priority,
		Status:   models.JobStatus(status),
	}
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	_ = json.Unmarshal([]byte(payload), &rec.Payload)
	if activityStr.Valid && activityStr.String != "" {
		_ = json.Unmarshal([]byte(activityStr.String), &rec.Activity)
	}
	if resultStr.Valid && resultStr.String != "" {
		var res map[string]any
		if json.Unmarshal([]byte(resultStr.String), &res) == nil {
			rec.Result = res
		}
	}
	if errStr.Valid {
		v := errStr.String
		rec.Error = &v
	}
	if progress.Valid {
		v := progress.Float64
		rec.Progress = &v
	}
	if phaseStr.Valid {
		v := phaseStr.String
		rec.Phase = &v
	}
	return rec, nil
}

const jobSelectCols = "sequence, id, model_id, modality, payload, priority, status, created_at, updated_at, result, error, progress, phase, activity, claim_owner"

func parseTime(raw string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999+00:00"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Now().UTC()
}

func (s *Store) SubmitJob(ctx context.Context, modelID string, modality models.Modality, payload map[string]any, priority int) (*models.JobRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	id := uuid.New().String()
	pBytes, _ := json.Marshal(payload)
	actBytes, _ := json.Marshal(activity.Describe(ctx, modality, payload))
	row := s.db.QueryRow(
		`INSERT INTO jobs (id, model_id, modality, payload, priority, status, created_at, updated_at, activity)
		 VALUES (?, ?, ?, ?, ?, 'queued', ?, ?, ?) RETURNING `+jobSelectCols,
		id, modelID, string(modality), string(pBytes), priority, now, now, string(actBytes),
	)
	return scanJobRow(row)
}

func (s *Store) GetJob(jobID string) (*models.JobRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow("SELECT "+jobSelectCols+" FROM jobs WHERE id = ?", jobID)
	rec, err := scanJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

func (s *Store) ListJobs(status *models.JobStatus, limit int) ([]models.JobRecord, error) {
	if limit < 1 {
		return nil, errors.New("Limit must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		rows *sql.Rows
		err  error
	)
	if status == nil {
		rows, err = s.db.Query("SELECT "+jobSelectCols+" FROM jobs ORDER BY sequence DESC LIMIT ?", limit)
	} else {
		rows, err = s.db.Query("SELECT "+jobSelectCols+" FROM jobs WHERE status = ? ORDER BY sequence DESC LIMIT ?", string(*status), limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.JobRecord{}
	for rows.Next() {
		rec, err := scanJobRow(rows)
		if err == nil {
			out = append(out, *rec)
		}
	}
	return out, nil
}

func (s *Store) WaitingActivity() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, model_id, modality, created_at, priority, activity FROM jobs WHERE status = 'queued' ORDER BY priority DESC, sequence`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, modelID, modality, created string
		var priority int
		var metaStr sql.NullString
		if err := rows.Scan(&id, &modelID, &modality, &created, &priority, &metaStr); err != nil {
			continue
		}
		op := activity.Operations[modality]
		if op == "" {
			op = "模型推理"
		}
		row := map[string]any{
			"source": "unknown", "title": "", "workspace": "", "session": "", "operation": op, "modality": modality,
		}
		if metaStr.Valid && metaStr.String != "" {
			var parsed map[string]any
			if json.Unmarshal([]byte(metaStr.String), &parsed) == nil {
				for k, v := range parsed {
					if v == nil {
						continue
					}
					switch k {
					case "source", "title", "workspace", "session", "operation":
						if sVal, ok := v.(string); ok {
							row[k] = sVal
						}
					default:
						row[k] = v
					}
				}
			}
		}
		row["id"] = id
		row["model_id"] = modelID
		row["model_name"] = modelID
		row["modality"] = modality
		row["state"] = "queued"
		row["started_at"] = created
		row["priority"] = priority
		out = append(out, row)
	}
	return out
}

func (s *Store) QueuedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	_ = s.db.QueryRow("SELECT count(*) FROM jobs WHERE status = 'queued'").Scan(&n)
	return n
}

func (s *Store) HasOutstanding(modelID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var dummy int
	var err error
	if modelID != "" {
		err = s.db.QueryRow("SELECT 1 FROM jobs WHERE status IN ('queued','running') AND model_id = ? LIMIT 1", modelID).Scan(&dummy)
	} else {
		err = s.db.QueryRow("SELECT 1 FROM jobs WHERE status IN ('queued','running') LIMIT 1").Scan(&dummy)
	}
	return err == nil
}

func (s *Store) ClaimNext(preferredModality *models.Modality) (*models.JobRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimOwner == "" {
		_, lstart, ok := memory.ProcessIdentity(os.Getpid())
		if !ok {
			lstart = time.Now().UTC().Format(time.RFC3339)
		}
		s.claimOwner = fmt.Sprintf("%d/%s", os.Getpid(), lstart)
	}
	var pref any
	if preferredModality != nil {
		pref = string(*preferredModality)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	row := s.db.QueryRow(
		`UPDATE jobs SET claim_owner = ?, status = 'running', phase = 'starting', updated_at = ?
		 WHERE sequence = (
		   SELECT sequence FROM jobs WHERE status = 'queued'
		   ORDER BY priority DESC, CASE WHEN modality = ? THEN 0 ELSE 1 END, sequence LIMIT 1
		 ) RETURNING `+jobSelectCols,
		s.claimOwner, now, pref,
	)
	rec, err := scanJobRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

func (s *Store) UpdateProgress(jobID string, progress *float64, phase *string) error {
	if progress != nil && (*progress < 0 || *progress > 1) {
		return errors.New("Job progress must be between 0 and 1")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE jobs SET progress = COALESCE(?, progress), phase = COALESCE(?, phase), updated_at = ?
		 WHERE id = ? AND status = 'running'`,
		progress, phase, time.Now().UTC().Format(time.RFC3339Nano), jobID,
	)
	return err
}

func (s *Store) CompleteJob(jobID string, result map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(result)
	_, err := s.db.Exec(
		`UPDATE jobs SET status = 'completed', progress = 1, phase = 'completed', result = ?, updated_at = ?
		 WHERE id = ? AND status = 'running'`,
		string(b), time.Now().UTC().Format(time.RFC3339Nano), jobID,
	)
	return err
}

func (s *Store) FailJob(jobID string, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE jobs SET status = 'failed', phase = 'failed', error = ?, updated_at = ?
		 WHERE id = ? AND status = 'running'`,
		errMsg, time.Now().UTC().Format(time.RFC3339Nano), jobID,
	)
	return err
}

// --- IncidentJournal ---

func (s *Store) RecordIncident(model models.ModelSpec, phase string, err error) {
	if s == nil || s.db == nil || err == nil {
		return
	}
	var upstreamStatus *int
	reason := errorTypeName(err)
	var opErr *models.AdapterOperationError
	var ctxErr *models.ContextLengthExceeded
	if errors.As(err, &opErr) {
		if opErr.UpstreamStatus > 0 {
			st := opErr.UpstreamStatus
			upstreamStatus = &st
		}
		if m := exitCodeRe.FindStringSubmatch(opErr.Msg); len(m) == 2 {
			reason = "EngineProcessExit(" + m[1] + ")"
		}
	} else if errors.As(err, &ctxErr) {
		if ctxErr.UpstreamStatus > 0 {
			st := ctxErr.UpstreamStatus
			upstreamStatus = &st
		}
	}
	if upstreamStatus != nil && *upstreamStatus == 507 {
		reason = "UpstreamInsufficientMemory"
	}
	mem := s.memProbe()
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(
		`INSERT INTO inference_incidents (occurred,model,engine,phase,reason,upstream_status,available_gb,swap_gb,pressure)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339Nano), model.ID, model.Engine, phase, reason,
		upstreamStatus, mem.AvailableGB, mem.SwapUsedGB, mem.PressureLevel,
	)
}

func errorTypeName(err error) string {
	var (
		notFound  *models.ModelNotFoundError
		unavail   *models.AdapterUnavailableError
		volErr    *models.VolumeUnavailableError
		memErr    *models.MemoryBudgetError
		drainErr  *models.DrainTimeoutError
		busyErr   *models.ModelBusyError
		adBusyErr *models.AdapterBusyError
		ctxErr    *models.ContextLengthExceeded
		opErr     *models.AdapterOperationError
	)
	switch {
	case errors.As(err, &notFound):
		return "ModelNotFoundError"
	case errors.As(err, &unavail):
		return "AdapterUnavailableError"
	case errors.As(err, &volErr):
		return "VolumeUnavailableError"
	case errors.As(err, &memErr):
		return "MemoryBudgetError"
	case errors.As(err, &drainErr):
		return "DrainTimeoutError"
	case errors.As(err, &adBusyErr):
		return "AdapterBusyError"
	case errors.As(err, &busyErr):
		return "ModelBusyError"
	case errors.As(err, &ctxErr):
		return "ContextLengthExceeded"
	case errors.As(err, &opErr):
		return "AdapterOperationError"
	default:
		return "RuntimeError"
	}
}

func (s *Store) RecordAction(model, previous models.ModelSpec, action string) {
	if s == nil || s.db == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec(
		`INSERT INTO inference_actions (occurred, model, previous_model, action) VALUES (?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339Nano), model.ID, previous.ID, action,
	)
}

func (s *Store) HadMemoryFailure(modelID string) bool {
	if s == nil || s.db == nil {
		return false
	}
	since := time.Now().UTC().Add(-7 * 24 * time.Hour).Format(time.RFC3339Nano)
	s.mu.Lock()
	defer s.mu.Unlock()
	var dummy int
	return s.db.QueryRow(
		`SELECT 1 FROM inference_incidents WHERE model=? AND upstream_status=507 AND occurred>=? LIMIT 1`,
		modelID, since,
	).Scan(&dummy) == nil
}

func (s *Store) IncidentHistory(limit int) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	recent := []map[string]any{}
	rows, err := s.db.Query(`SELECT id, occurred, model, engine, phase, reason, upstream_status, available_gb, swap_gb, pressure
		FROM inference_incidents ORDER BY occurred DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var occurred, model, engine, phase, reason string
		var upstream sql.NullInt64
		var avail, swap sql.NullFloat64
		var pressure sql.NullString
		if err := rows.Scan(&id, &occurred, &model, &engine, &phase, &reason, &upstream, &avail, &swap, &pressure); err != nil {
			continue
		}
		var upVal, avVal, swVal, prVal any
		if upstream.Valid {
			upVal = int(upstream.Int64)
		}
		if avail.Valid {
			avVal = avail.Float64
		}
		if swap.Valid {
			swVal = swap.Float64
		}
		if pressure.Valid {
			prVal = pressure.String
		}
		recent = append(recent, map[string]any{
			"id": id, "occurred": occurred, "model": model, "engine": engine,
			"phase": phase, "reason": reason, "upstream_status": upVal,
			"available_gb": avVal, "swap_gb": swVal, "pressure": prVal,
		})
	}
	_ = rows.Close()

	groups := []map[string]any{}
	grows, err := s.db.Query(`SELECT model, engine, phase, reason, upstream_status, COUNT(*) AS occurrences, MAX(id) AS latest
		FROM inference_incidents GROUP BY model,engine,phase,reason,upstream_status
		ORDER BY occurrences DESC, latest DESC LIMIT ?`, limit)
	if err == nil {
		for grows.Next() {
			var model, engine, phase, reason string
			var upstream sql.NullInt64
			var occ, latest int64
			if err := grows.Scan(&model, &engine, &phase, &reason, &upstream, &occ, &latest); err != nil {
				continue
			}
			var upVal any
			if upstream.Valid {
				upVal = int(upstream.Int64)
			}
			groups = append(groups, map[string]any{
				"model": model, "engine": engine, "phase": phase, "reason": reason,
				"upstream_status": upVal, "occurrences": occ, "latest": latest,
			})
		}
		_ = grows.Close()
	}

	actions := []map[string]any{}
	arows, err := s.db.Query(`SELECT id, occurred, model, previous_model, action FROM inference_actions ORDER BY id DESC LIMIT ?`, limit)
	if err == nil {
		for arows.Next() {
			var id int64
			var occurred, model, prev, act string
			if err := arows.Scan(&id, &occurred, &model, &prev, &act); err != nil {
				continue
			}
			actions = append(actions, map[string]any{
				"id": id, "occurred": occurred, "model": model, "previous_model": prev, "action": act,
			})
		}
		_ = arows.Close()
	}

	return map[string]any{
		"recent":  recent,
		"bursts":  incidentBursts(recent),
		"groups":  groups,
		"actions": actions,
	}, nil
}

func incidentBursts(recent []map[string]any) [][]map[string]any {
	type bucket struct {
		anchor time.Time
		idx    int
	}
	current := map[string]bucket{}
	bursts := [][]map[string]any{}
	for _, row := range recent {
		key := fmt.Sprintf("%v|%v|%v|%v", row["model"], row["phase"], row["reason"], row["upstream_status"])
		stamp := parseTime(fmt.Sprintf("%v", row["occurred"]))
		b, ok := current[key]
		if !ok || b.anchor.Sub(stamp).Seconds() > 60 {
			bursts = append(bursts, []map[string]any{row})
			current[key] = bucket{anchor: stamp, idx: len(bursts) - 1}
		} else {
			bursts[b.idx] = append(bursts[b.idx], row)
		}
	}
	return bursts
}
