package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"

	"github.com/myharness/harness/internal/events"
)

// Store wraps the SQLite WAL event store and its rebuildable projections.
type Store struct {
	db   *sql.DB
	path string
	mu   sync.Mutex // serializes per-store writes cleanly for SQLite WAL
}

// RunSummary is the materialized projection of a single run.
type RunSummary struct {
	RunID             string  `json:"run_id"`
	TaskID            string  `json:"task_id"`
	ParentRunID       string  `json:"parent_run_id,omitempty"`
	Backend           string  `json:"backend"`
	Model             string  `json:"model"`
	Workdir           string  `json:"workdir"`
	Branch            string  `json:"branch"`
	Status            string  `json:"status"`
	Prompt            string  `json:"prompt"`
	ResumeHandle      string  `json:"resume_handle,omitempty"`
	MaxUSD            float64 `json:"max_usd"`
	MaxTokens         int64   `json:"max_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	CacheSavingsUSD   float64 `json:"cache_savings_usd"`
	InputTokens       int64   `json:"input_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	ReasoningTokens   int64   `json:"reasoning_tokens"`
	StartedAtNs       int64   `json:"started_at_ns"`
	EndedAtNs         int64   `json:"ended_at_ns"`
	ErrorMsg          string  `json:"error_msg,omitempty"`
}

// ModelUsageSummary aggregates cost and cache efficiency per model.
type ModelUsageSummary struct {
	Model             string  `json:"model"`
	Runs              int64   `json:"runs"`
	InputTokens       int64   `json:"input_tokens"`
	CachedInputTokens int64   `json:"cached_input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	ReasoningTokens   int64   `json:"reasoning_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	CacheSavingsUSD   float64 `json:"cache_savings_usd"`
}

// Checkpoint represents a persisted recovery point.
type Checkpoint struct {
	RunID          string          `json:"run_id"`
	Seq            int64           `json:"seq"`
	GitSHA         string          `json:"git_sha"`
	BackendSession string          `json:"backend_session"`
	Projection     json.RawMessage `json:"projection"`
}

// RawEvent stores an unmodified backend output line for deterministic re-projection.
type RawEvent struct {
	RunID string `json:"run_id"`
	Seq   int64  `json:"seq"`
	Line  []byte `json:"line"`
}

// Open opens (or creates) a SQLite WAL event store at path.
func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create store dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// Single connection pool avoids SQLITE_BUSY write contention inside the daemon.
	db.SetMaxOpenConns(1)

	s := &Store{db: db, path: path}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite database.
func (s *Store) Close() error {
	return s.db.Close()
}

// Path returns the database file path.
func (s *Store) Path() string {
	return s.path
}

func (s *Store) initSchema() error {
	stmts := []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA synchronous=NORMAL;`,
		`PRAGMA busy_timeout=5000;`,
		`PRAGMA foreign_keys=ON;`,
		`CREATE TABLE IF NOT EXISTS events (
			run_id      TEXT NOT NULL,
			seq         INTEGER NOT NULL,
			ts_ns       INTEGER NOT NULL,
			kind        TEXT NOT NULL,
			causation   TEXT NOT NULL DEFAULT '',
			backend_ref TEXT NOT NULL DEFAULT '',
			prev_hash   TEXT NOT NULL DEFAULT '',
			hash        TEXT NOT NULL DEFAULT '',
			payload     BLOB NOT NULL,
			PRIMARY KEY (run_id, seq)
		) WITHOUT ROWID;`,
		`CREATE TABLE IF NOT EXISTS raw_events (
			run_id TEXT NOT NULL,
			seq    INTEGER NOT NULL,
			line   BLOB NOT NULL,
			PRIMARY KEY (run_id, seq)
		);`,
		`CREATE TABLE IF NOT EXISTS checkpoints (
			run_id          TEXT NOT NULL,
			seq             INTEGER NOT NULL,
			git_sha         TEXT NOT NULL DEFAULT '',
			backend_session TEXT NOT NULL DEFAULT '',
			projection      BLOB NOT NULL,
			PRIMARY KEY (run_id, seq)
		);`,
		`CREATE TABLE IF NOT EXISTS runs (
			run_id              TEXT PRIMARY KEY,
			task_id             TEXT NOT NULL DEFAULT '',
			parent_run_id       TEXT NOT NULL DEFAULT '',
			backend             TEXT NOT NULL DEFAULT '',
			model               TEXT NOT NULL DEFAULT '',
			workdir             TEXT NOT NULL DEFAULT '',
			branch              TEXT NOT NULL DEFAULT '',
			status              TEXT NOT NULL DEFAULT 'running',
			prompt              TEXT NOT NULL DEFAULT '',
			resume_handle       TEXT NOT NULL DEFAULT '',
			max_usd             REAL NOT NULL DEFAULT 0,
			max_tokens          INTEGER NOT NULL DEFAULT 0,
			cost_usd            REAL NOT NULL DEFAULT 0,
			cache_savings_usd   REAL NOT NULL DEFAULT 0,
			input_tokens        INTEGER NOT NULL DEFAULT 0,
			cached_input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens       INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens    INTEGER NOT NULL DEFAULT 0,
			started_at_ns       INTEGER NOT NULL DEFAULT 0,
			ended_at_ns         INTEGER NOT NULL DEFAULT 0,
			error_msg           TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS usage_by_model (
			run_id              TEXT NOT NULL,
			model               TEXT NOT NULL,
			input_tokens        INTEGER NOT NULL DEFAULT 0,
			cached_input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens       INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens    INTEGER NOT NULL DEFAULT 0,
			cost_usd            REAL NOT NULL DEFAULT 0,
			cache_savings_usd   REAL NOT NULL DEFAULT 0,
			PRIMARY KEY (run_id, model)
		);`,
		`CREATE TABLE IF NOT EXISTS files_touched (
			run_id   TEXT NOT NULL,
			path     TEXT NOT NULL,
			last_seq INTEGER NOT NULL,
			PRIMARY KEY (run_id, path)
		);`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("init schema (%s): %w", stmt[:min(40, len(stmt))], err)
		}
	}
	return nil
}

// AppendEvent appends a canonical event (and optional raw backend line) atomically,
// assigning the next per-run sequence number, linking the hash chain, and updating projections.
func (s *Store) AppendEvent(ctx context.Context, ev events.Event, rawLine []byte) (events.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return events.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var lastSeq int64
	var prevHash string
	row := tx.QueryRowContext(ctx,
		`SELECT seq, hash FROM events WHERE run_id = ? ORDER BY seq DESC LIMIT 1`, ev.RunID)
	if err := row.Scan(&lastSeq, &prevHash); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return events.Event{}, fmt.Errorf("query last seq: %w", err)
	}

	ev.Seq = lastSeq + 1
	ev.PrevHash = prevHash
	ev.Hash = ev.ComputeHash(prevHash)

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (run_id, seq, ts_ns, kind, causation, backend_ref, prev_hash, hash, payload)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.RunID, ev.Seq, ev.TsNs, string(ev.Kind), ev.Causation, ev.BackendRef, ev.PrevHash, ev.Hash, []byte(ev.Payload),
	); err != nil {
		return events.Event{}, fmt.Errorf("insert event: %w", err)
	}

	if len(rawLine) > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO raw_events (run_id, seq, line) VALUES (?, ?, ?)`,
			ev.RunID, ev.Seq, rawLine,
		); err != nil {
			return events.Event{}, fmt.Errorf("insert raw_event: %w", err)
		}
	}

	if err := applyProjectionTx(ctx, tx, ev); err != nil {
		return events.Event{}, err
	}

	if err := tx.Commit(); err != nil {
		return events.Event{}, err
	}
	return ev, nil
}

// AppendRawLine persists a raw backend output line without creating a canonical event
// (used when a backend emits a line that maps to 0 canonical events, preserving full replayability).
func (s *Store) AppendRawLine(ctx context.Context, runID string, line []byte) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var maxRaw int64
	_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM raw_events WHERE run_id = ?`, runID).Scan(&maxRaw)
	nextSeq := maxRaw + 1
	_, err := s.db.ExecContext(ctx, `INSERT INTO raw_events (run_id, seq, line) VALUES (?, ?, ?)`, runID, nextSeq, line)
	return nextSeq, err
}

func applyProjectionTx(ctx context.Context, tx *sql.Tx, ev events.Event) error {
	switch ev.Kind {
	case events.KindRunStarted:
		var p events.RunStartedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO runs (run_id, task_id, parent_run_id, backend, model, workdir, branch, status, prompt, max_usd, max_tokens, started_at_ns)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 'running', ?, ?, ?, ?)
			 ON CONFLICT(run_id) DO UPDATE SET
			   status = 'running',
			   model = CASE WHEN excluded.model != '' THEN excluded.model ELSE runs.model END`,
			ev.RunID, p.TaskID, p.ParentRunID, p.Backend, p.Model, p.Workdir, p.Branch, p.Prompt, p.MaxUSD, p.MaxTokens, ev.TsNs,
		)
		return err

	case events.KindMsgDelta, events.KindMsgFinal:
		var p events.MsgPayload
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.SessionID != "" {
			_, err = tx.ExecContext(ctx,
				`UPDATE runs SET resume_handle = ? WHERE run_id = ? AND (resume_handle = '' OR resume_handle != ?)`,
				p.SessionID, ev.RunID, p.SessionID,
			)
			return err
		}

	case events.KindUsage:
		var p events.UsagePayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return err
		}
		model := p.Model
		if model == "" {
			model = "unknown"
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE runs SET
				model = CASE WHEN model = '' THEN ? ELSE model END,
				input_tokens = input_tokens + ?,
				cached_input_tokens = cached_input_tokens + ?,
				output_tokens = output_tokens + ?,
				reasoning_tokens = reasoning_tokens + ?,
				cost_usd = cost_usd + ?,
				cache_savings_usd = cache_savings_usd + ?
			 WHERE run_id = ?`,
			model, p.InputTokens, p.CachedInputTokens, p.OutputTokens, p.ReasoningTokens,
			p.CostUSD, p.CacheSavingsUSD, ev.RunID,
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO usage_by_model (run_id, model, input_tokens, cached_input_tokens, output_tokens, reasoning_tokens, cost_usd, cache_savings_usd)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(run_id, model) DO UPDATE SET
				input_tokens = usage_by_model.input_tokens + excluded.input_tokens,
				cached_input_tokens = usage_by_model.cached_input_tokens + excluded.cached_input_tokens,
				output_tokens = usage_by_model.output_tokens + excluded.output_tokens,
				reasoning_tokens = usage_by_model.reasoning_tokens + excluded.reasoning_tokens,
				cost_usd = usage_by_model.cost_usd + excluded.cost_usd,
				cache_savings_usd = usage_by_model.cache_savings_usd + excluded.cache_savings_usd`,
			ev.RunID, model, p.InputTokens, p.CachedInputTokens, p.OutputTokens, p.ReasoningTokens,
			p.CostUSD, p.CacheSavingsUSD,
		)
		return err

	case events.KindToolResult:
		var p events.ToolResultPayload
		if err := json.Unmarshal(ev.Payload, &p); err == nil {
			for _, f := range p.Files {
				if f == "" {
					continue
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO files_touched (run_id, path, last_seq) VALUES (?, ?, ?)
					 ON CONFLICT(run_id, path) DO UPDATE SET last_seq = excluded.last_seq`,
					ev.RunID, f, ev.Seq,
				); err != nil {
					return err
				}
			}
		}

	case events.KindCheckpoint:
		var p events.CheckpointPayload
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.BackendSession != "" {
			_, err = tx.ExecContext(ctx,
				`UPDATE runs SET resume_handle = ? WHERE run_id = ?`,
				p.BackendSession, ev.RunID,
			)
			return err
		}

	case events.KindRunEnded:
		var p events.RunEndedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE runs SET
				status = ?,
				ended_at_ns = ?,
				error_msg = ?,
				resume_handle = CASE WHEN ? != '' THEN ? ELSE resume_handle END
			 WHERE run_id = ?`,
			p.Status, ev.TsNs, p.Error, p.ResumeHandle, p.ResumeHandle, ev.RunID,
		)
		return err
	}
	return nil
}

// SaveCheckpoint writes a consistent checkpoint snapshot.
func (s *Store) SaveCheckpoint(ctx context.Context, cp Checkpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	proj := cp.Projection
	if len(proj) == 0 {
		proj = json.RawMessage(`{}`)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO checkpoints (run_id, seq, git_sha, backend_session, projection)
		 VALUES (?, ?, ?, ?, ?)`,
		cp.RunID, cp.Seq, cp.GitSHA, cp.BackendSession, []byte(proj),
	)
	return err
}

// LatestCheckpoint returns the newest checkpoint for a run.
func (s *Store) LatestCheckpoint(ctx context.Context, runID string) (*Checkpoint, error) {
	var cp Checkpoint
	var proj []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT run_id, seq, git_sha, backend_session, projection
		 FROM checkpoints WHERE run_id = ? ORDER BY seq DESC LIMIT 1`, runID,
	).Scan(&cp.RunID, &cp.Seq, &cp.GitSHA, &cp.BackendSession, &proj)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cp.Projection = proj
	return &cp, nil
}

// ListEvents returns all events for runID with seq > afterSeq, ordered by seq.
func (s *Store) ListEvents(ctx context.Context, runID string, afterSeq int64) ([]events.Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT run_id, seq, ts_ns, kind, causation, backend_ref, prev_hash, hash, payload
		 FROM events WHERE run_id = ? AND seq > ? ORDER BY seq ASC`, runID, afterSeq,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []events.Event
	for rows.Next() {
		var ev events.Event
		var kind string
		var payload []byte
		if err := rows.Scan(&ev.RunID, &ev.Seq, &ev.TsNs, &kind, &ev.Causation, &ev.BackendRef, &ev.PrevHash, &ev.Hash, &payload); err != nil {
			return nil, err
		}
		ev.Kind = events.Kind(kind)
		ev.Payload = payload
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ListRawEvents returns all raw backend lines recorded for runID.
func (s *Store) ListRawEvents(ctx context.Context, runID string) ([]RawEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT run_id, seq, line FROM raw_events WHERE run_id = ? ORDER BY seq ASC`, runID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RawEvent
	for rows.Next() {
		var re RawEvent
		if err := rows.Scan(&re.RunID, &re.Seq, &re.Line); err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, rows.Err()
}

// ListFilesTouched returns the distinct files recorded as touched by runID, ordered by path.
func (s *Store) ListFilesTouched(ctx context.Context, runID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT path FROM files_touched WHERE run_id = ? ORDER BY path ASC`, runID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

// GetRun returns the projected RunSummary for runID.
func (s *Store) GetRun(ctx context.Context, runID string) (*RunSummary, error) {
	var r RunSummary
	err := s.db.QueryRowContext(ctx,
		`SELECT run_id, task_id, parent_run_id, backend, model, workdir, branch, status, prompt, resume_handle,
		        max_usd, max_tokens, cost_usd, cache_savings_usd,
		        input_tokens, cached_input_tokens, output_tokens, reasoning_tokens,
		        started_at_ns, ended_at_ns, error_msg
		 FROM runs WHERE run_id = ?`, runID,
	).Scan(
		&r.RunID, &r.TaskID, &r.ParentRunID, &r.Backend, &r.Model, &r.Workdir, &r.Branch, &r.Status, &r.Prompt, &r.ResumeHandle,
		&r.MaxUSD, &r.MaxTokens, &r.CostUSD, &r.CacheSavingsUSD,
		&r.InputTokens, &r.CachedInputTokens, &r.OutputTokens, &r.ReasoningTokens,
		&r.StartedAtNs, &r.EndedAtNs, &r.ErrorMsg,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListRuns returns recent runs ordered newest first.
func (s *Store) ListRuns(ctx context.Context, limit int) ([]RunSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT run_id, task_id, parent_run_id, backend, model, workdir, branch, status, prompt, resume_handle,
		        max_usd, max_tokens, cost_usd, cache_savings_usd,
		        input_tokens, cached_input_tokens, output_tokens, reasoning_tokens,
		        started_at_ns, ended_at_ns, error_msg
		 FROM runs ORDER BY started_at_ns DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RunSummary
	for rows.Next() {
		var r RunSummary
		if err := rows.Scan(
			&r.RunID, &r.TaskID, &r.ParentRunID, &r.Backend, &r.Model, &r.Workdir, &r.Branch, &r.Status, &r.Prompt, &r.ResumeHandle,
			&r.MaxUSD, &r.MaxTokens, &r.CostUSD, &r.CacheSavingsUSD,
			&r.InputTokens, &r.CachedInputTokens, &r.OutputTokens, &r.ReasoningTokens,
			&r.StartedAtNs, &r.EndedAtNs, &r.ErrorMsg,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UsageByModel returns aggregated token, cost, and cache-savings metrics grouped by model.
func (s *Store) UsageByModel(ctx context.Context, runID string) ([]ModelUsageSummary, error) {
	query := `SELECT model, COUNT(DISTINCT run_id), SUM(input_tokens), SUM(cached_input_tokens),
	                 SUM(output_tokens), SUM(reasoning_tokens), SUM(cost_usd), SUM(cache_savings_usd)
	          FROM usage_by_model`
	var args []any
	if runID != "" {
		query += ` WHERE run_id = ?`
		args = append(args, runID)
	}
	query += ` GROUP BY model ORDER BY SUM(cost_usd) DESC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ModelUsageSummary
	for rows.Next() {
		var m ModelUsageSummary
		if err := rows.Scan(
			&m.Model, &m.Runs, &m.InputTokens, &m.CachedInputTokens,
			&m.OutputTokens, &m.ReasoningTokens, &m.CostUSD, &m.CacheSavingsUSD,
		); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RebuildRunProjection clears and replays the materialized projections for a single run
// from its append-only events table (pure deterministic replay mode (a)).
func (s *Store) RebuildRunProjection(ctx context.Context, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE run_id = ?`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM usage_by_model WHERE run_id = ?`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM files_touched WHERE run_id = ?`, runID); err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT run_id, seq, ts_ns, kind, causation, backend_ref, prev_hash, hash, payload
		 FROM events WHERE run_id = ? ORDER BY seq ASC`, runID,
	)
	if err != nil {
		return err
	}
	var evs []events.Event
	for rows.Next() {
		var ev events.Event
		var kind string
		var payload []byte
		if err := rows.Scan(&ev.RunID, &ev.Seq, &ev.TsNs, &kind, &ev.Causation, &ev.BackendRef, &ev.PrevHash, &ev.Hash, &payload); err != nil {
			_ = rows.Close()
			return err
		}
		ev.Kind = events.Kind(kind)
		ev.Payload = payload
		evs = append(evs, ev)
	}
	_ = rows.Close()

	for _, ev := range evs {
		if err := applyProjectionTx(ctx, tx, ev); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MarkOrphanedRunsInterrupted marks any runs still in 'running' state as 'interrupted'
// when harnessd restarts after a crash (e.g. kill -9).
func (s *Store) MarkOrphanedRunsInterrupted(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_id FROM runs WHERE status = 'running'`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()

	for _, id := range ids {
		ev, err := events.NewEvent(id, events.KindRunEnded, "", "", events.RunEndedPayload{
			Status: "interrupted",
			Error:  "daemon restarted while run was active; use `harness resume` to continue",
		})
		if err != nil {
			return ids, err
		}
		if _, err := s.AppendEvent(ctx, ev, nil); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// VerifyHashChain checks that every event in runID forms an unbroken SHA-256 chain.
func (s *Store) VerifyHashChain(ctx context.Context, runID string) (bool, error) {
	evs, err := s.ListEvents(ctx, runID, 0)
	if err != nil {
		return false, err
	}
	prev := ""
	for _, ev := range evs {
		if ev.PrevHash != prev {
			return false, nil
		}
		if ev.Hash != ev.ComputeHash(prev) {
			return false, nil
		}
		prev = ev.Hash
	}
	return true, nil
}
