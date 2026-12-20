// Package store is the SQLite persistence layer for chiefd.
//
// The daemon is the only process that opens the database directly; the CLI
// talks to chiefd over the unix socket. WAL mode and foreign keys are set at
// connection open via DSN pragmas.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"crypto/rand"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// currentSchemaVersion is the PRAGMA user_version we expect after migrations.
// Bump this and add a branch in migrate() when the schema changes.
const currentSchemaVersion = 6

// Store wraps *sql.DB and provides typed DAO methods.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens (or creates) the database at dbPath. WAL mode + foreign keys are
// enforced via DSN. On first open the schema is applied.
func Open(dbPath string) (*Store, error) {
	// modernc's SQLite driver accepts pragmas as DSN query params; each
	// _pragma appends a `PRAGMA ...;` executed on connection init.
	dsn := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)",
		filepath.ToSlash(dbPath),
	)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sql.Open: %w", err)
	}
	// Keep the pool small; one writer at a time avoids most contention.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)

	s := &Store{db: db, path: dbPath}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database pool.
func (s *Store) Close() error { return s.db.Close() }

// DB returns the raw *sql.DB. Tests and future ad-hoc queries may need it;
// production code should prefer the DAO methods below.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context) error {
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if v >= currentSchemaVersion {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// v0 → v1: initial schema. schema.sql uses CREATE TABLE IF NOT EXISTS
	// so it's safe to apply on both fresh and pre-existing DBs.
	if v < 1 {
		if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
			return fmt.Errorf("apply v1 schema: %w", err)
		}
	}
	// v1 → v2: add tasks.source_line so the UI can sort by doc order (what
	// the user sees when editing backlog.md), not by created_at.  Doubles
	// as the anchor for reorder operations.
	if v < 2 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN source_line INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("apply v2 (source_line): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS tasks_project_order ON tasks(project_id, source_line)`); err != nil {
			return fmt.Errorf("apply v2 (index): %w", err)
		}
	}

	// v2 → v3: attention flags table. Pre-existing DBs don't have the table
	// yet; schema.sql now creates it (IF NOT EXISTS is safe).
	if v < 3 {
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS flags (
    id            TEXT PRIMARY KEY,
    project_id    TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    session_id    TEXT,
    kind          TEXT NOT NULL DEFAULT 'question',
    urgency       TEXT NOT NULL DEFAULT 'attention',
    question      TEXT NOT NULL DEFAULT '',
    suggested_id  TEXT,
    agg_key       TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL,
    ack_at        TEXT,
    ack_reply     TEXT NOT NULL DEFAULT '',
    resolution    TEXT NOT NULL DEFAULT ''
)`); err != nil {
			return fmt.Errorf("apply v3 (flags): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS flags_open_by_urgency ON flags(ack_at, urgency, created_at)`); err != nil {
			return fmt.Errorf("apply v3 (flags_open_by_urgency): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS flags_project_open ON flags(project_id, ack_at)`); err != nil {
			return fmt.Errorf("apply v3 (flags_project_open): %w", err)
		}
	}

	// v3 → v4: task dependencies (blocks/blocked-by). JSON arrays in
	// two text columns rather than a task_edges table — SQLite handles
	// JSON queries fine at chief's task counts, and the schema stays
	// simpler.
	if v < 4 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN blocks TEXT NOT NULL DEFAULT '[]'`); err != nil {
			return fmt.Errorf("apply v4 (blocks): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN blocked_by TEXT NOT NULL DEFAULT '[]'`); err != nil {
			return fmt.Errorf("apply v4 (blocked_by): %w", err)
		}
	}

	// v4 → v5: snapshots + metadata + time samples. Enables e4ef
	// (rollback safety net), c302 (flag triage metadata), 8fa3 (task
	// estimator metadata), and 3206 (time tracking).
	if v < 5 {
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS backlog_snapshots (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id   TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    ts           TEXT NOT NULL,
    reason       TEXT NOT NULL DEFAULT '',          -- task.add|task.update|task.delete|task.reorder|rescan|manual
    backlog_hash TEXT NOT NULL,
    backlog_body TEXT NOT NULL,
    completed_hash TEXT NOT NULL DEFAULT '',
    completed_body TEXT NOT NULL DEFAULT ''
)`); err != nil {
			return fmt.Errorf("apply v5 (backlog_snapshots): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS snapshots_project_ts ON backlog_snapshots(project_id, ts)`); err != nil {
			return fmt.Errorf("apply v5 (snapshot index): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS task_metadata (
    task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    data    TEXT NOT NULL DEFAULT '{}'              -- JSON object
)`); err != nil {
			return fmt.Errorf("apply v5 (task_metadata): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS flag_metadata (
    flag_id TEXT PRIMARY KEY REFERENCES flags(id) ON DELETE CASCADE,
    data    TEXT NOT NULL DEFAULT '{}'
)`); err != nil {
			return fmt.Errorf("apply v5 (flag_metadata): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS project_time_samples (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id  TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    ts          TEXT NOT NULL,                      -- end of the sample window
    seconds     INTEGER NOT NULL,                   -- duration attributed
    source      TEXT NOT NULL DEFAULT ''            -- cmux|claudetrace|manual
)`); err != nil {
			return fmt.Errorf("apply v5 (project_time_samples): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS time_samples_project_ts ON project_time_samples(project_id, ts)`); err != nil {
			return fmt.Errorf("apply v5 (time index): %w", err)
		}
	}

	// v5 → v6: cloud dispatches. One row per ticket dispatched to a
	// cloud_stack workspace; the poller keeps stage/lights current. No FK
	// to tasks: the task row is deleted/re-sourced when the completion
	// sweep moves it to completedlog.md, and the dispatch must outlive that.
	if v < 6 {
		if _, err := tx.ExecContext(ctx, dispatchesDDL); err != nil {
			return fmt.Errorf("apply v6 (dispatches): %w", err)
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS dispatches_stage ON dispatches(stage, updated_at)`); err != nil {
			return fmt.Errorf("apply v6 (dispatches index): %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", currentSchemaVersion)); err != nil {
		return fmt.Errorf("bump user_version: %w", err)
	}
	return tx.Commit()
}

// ---------- Project DAO ----------

// Project is the persisted row. Types match the JSON returned to the CLI.
type Project struct {
	ID              string     `json:"id"`
	Path            string     `json:"path"`
	Name            string     `json:"name"`
	SpawnMode       string     `json:"spawn_mode"`
	CmuxWorkspaceID *string    `json:"cmux_workspace_id,omitempty"`
	State           string     `json:"state"`
	LastSeen        *time.Time `json:"last_seen,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// ErrNotFound is returned by lookup methods when no row matches.
var ErrNotFound = errors.New("not found")

// CreateProject inserts a new project row. Returns ErrConflict if the path
// or id is already registered.
var ErrConflict = errors.New("conflict")

func (s *Store) CreateProject(ctx context.Context, p Project) error {
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO projects(id, path, name, spawn_mode, cmux_workspace_id, state, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Path, p.Name, p.SpawnMode, p.CmuxWorkspaceID, p.State, p.CreatedAt.Format(time.RFC3339),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: project path or id already exists", ErrConflict)
		}
		return err
	}
	return nil
}

// ListProjects returns every project ordered by name.
func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, path, name, spawn_mode, cmux_workspace_id, state, last_seen, created_at
		FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		p, err := scanProject(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProject looks up by id or by path. Empty selectors return ErrNotFound.
func (s *Store) GetProject(ctx context.Context, idOrPath string) (Project, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, path, name, spawn_mode, cmux_workspace_id, state, last_seen, created_at
		FROM projects WHERE id = ? OR path = ? OR name = ?`,
		idOrPath, idOrPath, idOrPath,
	)
	p, err := scanProject(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	return p, err
}

// DeleteProject removes a project and (via ON DELETE CASCADE) its tasks.
// Idempotent: returns nil even if no row matched.
func (s *Store) DeleteProject(ctx context.Context, idOrPath string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM projects WHERE id = ? OR path = ? OR name = ?`,
		idOrPath, idOrPath, idOrPath,
	)
	return err
}

// scanProject reads columns in the fixed order used by ListProjects/GetProject.
// Pass either *sql.Row.Scan or *sql.Rows.Scan.
func scanProject(scan func(...any) error) (Project, error) {
	var p Project
	var cmuxID sql.NullString
	var lastSeen sql.NullString
	var createdAt string
	if err := scan(&p.ID, &p.Path, &p.Name, &p.SpawnMode, &cmuxID, &p.State, &lastSeen, &createdAt); err != nil {
		return Project{}, err
	}
	if cmuxID.Valid {
		p.CmuxWorkspaceID = &cmuxID.String
	}
	if lastSeen.Valid {
		if t, err := time.Parse(time.RFC3339, lastSeen.String); err == nil {
			p.LastSeen = &t
		}
	}
	if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		p.CreatedAt = t
	}
	return p, nil
}

// ---------- Task DAO ----------

// TaskStatus values persisted in tasks.status.
type TaskStatus string

const (
	TaskPending  TaskStatus = "pending"
	TaskActive   TaskStatus = "active"
	TaskBlocked  TaskStatus = "blocked"
	TaskDeferred TaskStatus = "deferred"
	TaskDone     TaskStatus = "done"
	TaskDropped  TaskStatus = "dropped"
)

// Task is the persisted row.
type Task struct {
	ID                string     `json:"id"`
	ProjectID         string     `json:"project_id"`
	Title             string     `json:"title"`
	Body              string     `json:"body,omitempty"`
	SourceFile        string     `json:"source_file"`
	SourceLineHash    string     `json:"source_line_hash"`
	SourceLine        int        `json:"source_line"` // 1-based line of the checkbox in SourceFile
	Status            TaskStatus `json:"status"`
	Priority          int        `json:"priority"`
	Category          string     `json:"category,omitempty"`
	RequiredResources []string   `json:"required_resources,omitempty"`
	// Blocks: ids of tasks that can't proceed until this one is done.
	// BlockedBy: ids this task depends on. Populated from the
	// [blocks:...] and [blocked-by:...] tags in backlog.md.
	Blocks           []string   `json:"blocks,omitempty"`
	BlockedBy        []string   `json:"blocked_by,omitempty"`
	Due              *string    `json:"due,omitempty"`
	ClaimedAt        *time.Time `json:"claimed_at,omitempty"`
	ClaimedBySession *string    `json:"claimed_by_session,omitempty"`
	ReviveCount      int        `json:"revive_count"`
	CreatedAt        time.Time  `json:"created_at"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
}

// UpsertTasks replaces the current backlog snapshot for a project with the
// provided set — matched by id.  Tasks in `desired` that aren't in the DB
// are INSERTed; matches are UPDATEd; existing rows for the project whose id
// isn't in `desired` are hard-deleted (they were removed from the file).
//
// This is what fswatch → parser → store calls after each file change.
// Runs in a single transaction so partial failures don't corrupt state.
func (s *Store) UpsertTasks(ctx context.Context, projectID string, desired []Task) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	keep := map[string]struct{}{}
	for _, t := range desired {
		keep[t.ID] = struct{}{}
	}

	// Load current ids for the project so we know what to delete.
	existing, err := loadProjectTaskIDs(ctx, tx, projectID)
	if err != nil {
		return err
	}
	for id := range existing {
		if _, ok := keep[id]; !ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE id = ? AND project_id = ?`, id, projectID); err != nil {
				return fmt.Errorf("delete task %s: %w", id, err)
			}
		}
	}

	for _, t := range desired {
		if t.CreatedAt.IsZero() {
			t.CreatedAt = time.Now().UTC()
		}
		resJSON, err := json.Marshal(t.RequiredResources)
		if err != nil {
			return err
		}
		blocksJSON, _ := json.Marshal(t.Blocks)
		blockedByJSON, _ := json.Marshal(t.BlockedBy)
		var completedAt any
		if t.CompletedAt != nil {
			completedAt = t.CompletedAt.Format(time.RFC3339)
		}
		if _, ok := existing[t.ID]; ok {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				   SET title = ?, body = ?, source_file = ?, source_line_hash = ?,
				       source_line = ?, status = ?, priority = ?, category = ?,
				       required_resources = ?, blocks = ?, blocked_by = ?, due = ?, completed_at = ?
				 WHERE id = ? AND project_id = ?`,
				t.Title, t.Body, t.SourceFile, t.SourceLineHash, t.SourceLine,
				string(t.Status), t.Priority, t.Category, string(resJSON),
				string(blocksJSON), string(blockedByJSON),
				t.Due, completedAt, t.ID, projectID,
			); err != nil {
				return fmt.Errorf("update task %s: %w", t.ID, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO tasks(id, project_id, title, body, source_file, source_line_hash,
				                  source_line, status, priority, category, required_resources,
				                  blocks, blocked_by, due,
				                  created_at, completed_at)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				t.ID, projectID, t.Title, t.Body, t.SourceFile, t.SourceLineHash,
				t.SourceLine, string(t.Status), t.Priority, t.Category, string(resJSON),
				string(blocksJSON), string(blockedByJSON),
				t.Due, t.CreatedAt.Format(time.RFC3339), completedAt,
			); err != nil {
				return fmt.Errorf("insert task %s: %w", t.ID, err)
			}
		}
	}
	return tx.Commit()
}

func loadProjectTaskIDs(ctx context.Context, tx *sql.Tx, projectID string) (map[string]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM tasks WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// ListTasks returns tasks matching the filter. Any zero-value filter field is
// unconstrained. Ordered by project name, then priority DESC, then created_at.
type TaskFilter struct {
	ProjectID string
	Status    TaskStatus
}

func (s *Store) ListTasks(ctx context.Context, f TaskFilter) ([]Task, error) {
	q := `
		SELECT t.id, t.project_id, t.title, t.body, t.source_file, t.source_line_hash,
		       t.source_line, t.status, t.priority, t.category, t.required_resources,
		       t.blocks, t.blocked_by, t.due,
		       t.claimed_at, t.claimed_by_session, t.revive_count,
		       t.created_at, t.completed_at
		  FROM tasks t
		  JOIN projects p ON p.id = t.project_id
		 WHERE 1=1`
	var args []any
	if f.ProjectID != "" {
		q += " AND t.project_id = ?"
		args = append(args, f.ProjectID)
	}
	if f.Status != "" {
		q += " AND t.status = ?"
		args = append(args, string(f.Status))
	}
	// Sort: non-done first (pending/active/blocked/deferred), then done;
	// within each group, by project name then doc order (source_line). This
	// keeps completed items visually last while still inline in the table.
	q += ` ORDER BY (t.status = 'done'), p.name, t.source_line ASC, t.created_at ASC`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SearchTasks returns tasks whose title, body, or category matches the
// query (case-insensitive substring). Includes done/dropped by default
// so history is searchable; caller filters via TaskFilter after.
//
// Ranking: title match > category match > body match; ties broken by
// (status='done' last, priority DESC, source_line ASC). Limit 0 = 100.
//
// LIKE (not FTS5) so we don't need an extra virtual-table migration.
// Chief's task counts are in the low hundreds; LIKE with the tasks
// table's existing indexes is fine here.
func (s *Store) SearchTasks(ctx context.Context, query string, limit int) ([]Task, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	like := "%" + strings.ToLower(q) + "%"
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, project_id, title, body, source_file, source_line_hash,
		       source_line, status, priority, category, required_resources,
		       blocks, blocked_by, due,
		       claimed_at, claimed_by_session, revive_count,
		       created_at, completed_at
		  FROM tasks
		 WHERE LOWER(title) LIKE ? OR LOWER(body) LIKE ? OR LOWER(category) LIKE ?
		 ORDER BY
		   CASE WHEN LOWER(title) LIKE ? THEN 0
		        WHEN LOWER(category) LIKE ? THEN 1
		        ELSE 2 END ASC,
		   (status = 'done') ASC,
		   priority DESC,
		   source_line ASC
		 LIMIT ?`,
		like, like, like, like, like, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// KindTimeseriesPoint is one bucket in a per-day (or per-week) count
// of events of a given kind. Used by the analytics dashboard for
// task-velocity + notification-volume charts.
type KindTimeseriesPoint struct {
	Bucket string `json:"bucket"` // YYYY-MM-DD or YYYY-Www label
	Count  int64  `json:"count"`
}

// KindTimeseries aggregates event counts of `kind` into daily buckets
// covering `days` back from now. Days=0 uses 14. Buckets with zero
// count are included so the chart renders a continuous X axis.
func (s *Store) KindTimeseries(ctx context.Context, kind string, days int) ([]KindTimeseriesPoint, error) {
	if days <= 0 {
		days = 14
	}
	since := time.Now().UTC().AddDate(0, 0, -days).Truncate(24 * time.Hour)
	// Pre-populate buckets so gaps show as zeros.
	buckets := make([]KindTimeseriesPoint, days+1)
	for i := 0; i <= days; i++ {
		buckets[i].Bucket = since.AddDate(0, 0, i).Format("2006-01-02")
	}
	index := map[string]int{}
	for i, b := range buckets {
		index[b.Bucket] = i
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT substr(ts, 1, 10) AS day, COUNT(*)
		  FROM events
		 WHERE kind = ? AND ts >= ?
		 GROUP BY day
		 ORDER BY day ASC`,
		kind, since.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var count int64
		if err := rows.Scan(&day, &count); err != nil {
			return nil, err
		}
		if i, ok := index[day]; ok {
			buckets[i].Count = count
		}
	}
	return buckets, rows.Err()
}

// UrgencyBreakdown returns counts of flags currently in the flags
// table grouped by urgency. Powers the "notification volume by
// urgency" chart. Includes acknowledged flags — the chart shows
// historical distribution, not just open.
func (s *Store) UrgencyBreakdown(ctx context.Context, sinceDays int) (map[string]int64, error) {
	since := time.Now().UTC().AddDate(0, 0, -sinceDays)
	rows, err := s.db.QueryContext(ctx, `
		SELECT urgency, COUNT(*)
		  FROM flags
		 WHERE created_at >= ?
		 GROUP BY urgency`,
		since.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var urg string
		var count int64
		if err := rows.Scan(&urg, &count); err != nil {
			return nil, err
		}
		out[urg] = count
	}
	return out, rows.Err()
}

// CategoryBreakdown returns pending task counts grouped by category
// across every project. Powers the "top categories" bar chart.
func (s *Store) CategoryBreakdown(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT category, COUNT(*)
		  FROM tasks
		 WHERE status = 'pending'
		 GROUP BY category`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var cat string
		var count int64
		if err := rows.Scan(&cat, &count); err != nil {
			return nil, err
		}
		if cat == "" {
			cat = "(uncategorised)"
		}
		out[cat] = count
	}
	return out, rows.Err()
}

// StaleTasks returns pending or active tasks that have been in that
// state longer than the configured thresholds. Substitutes the real
// "revive_count" heuristic (which requires the claim flow / MCP layer
// that hasn't shipped) with age-based signals derived from created_at
// and claimed_at.
//
//	pendingCutoff: pending tasks older than this age → outlier
//	activeCutoff:  active tasks whose claim exceeds this age → outlier
//
// A zero cutoff disables that half. Results sorted by (status, oldest first).
func (s *Store) StaleTasks(ctx context.Context, pendingCutoff, activeCutoff time.Time) ([]Task, error) {
	// Two-part query: pending WHERE created_at < pendingCutoff
	//                 OR active WHERE claimed_at < activeCutoff
	// UNION'd. Blocked/deferred/done/dropped are excluded (they're
	// explicitly-parked states, not "stuck in progress").
	q := `
		SELECT id, project_id, title, body, source_file, source_line_hash,
		       source_line, status, priority, category, required_resources,
		       blocks, blocked_by, due,
		       claimed_at, claimed_by_session, revive_count,
		       created_at, completed_at
		  FROM tasks
		 WHERE (status = 'pending' AND created_at < ?)
		    OR (status = 'active'  AND claimed_at < ?)
		 ORDER BY status ASC, created_at ASC`
	pCut := pendingCutoff.UTC().Format(time.RFC3339)
	aCut := activeCutoff.UTC().Format(time.RFC3339)
	// If a cutoff was disabled, pass a sentinel from year 3000 so the
	// clause never matches — simpler than dynamic SQL.
	if pendingCutoff.IsZero() {
		pCut = "3000-01-01T00:00:00Z"
	}
	if activeCutoff.IsZero() {
		aCut = "3000-01-01T00:00:00Z"
	}
	rows, err := s.db.QueryContext(ctx, q, pCut, aCut)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// NextPending returns the top-N pending tasks across ALL projects ranked
// by (priority DESC, source_line ASC, created_at ASC). This powers the
// "which project should I focus on right now" view — the CLI subcommand
// `chief backlog next` and the UI's Next Up modal.
//
// Only status='pending' tasks are returned; active/blocked/deferred/done/
// dropped are excluded. limit ≤ 0 means "no limit" (returns everything).
func (s *Store) NextPending(ctx context.Context, limit int) ([]Task, error) {
	q := `
		SELECT id, project_id, title, body, source_file, source_line_hash,
		       source_line, status, priority, category, required_resources,
		       blocks, blocked_by, due,
		       claimed_at, claimed_by_session, revive_count,
		       created_at, completed_at
		  FROM tasks
		 WHERE status = 'pending'
		 ORDER BY priority DESC, source_line ASC, created_at ASC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetTask returns a single task by id.
func (s *Store) GetTask(ctx context.Context, id string) (Task, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, project_id, title, body, source_file, source_line_hash,
		       source_line, status, priority, category, required_resources,
		       blocks, blocked_by, due,
		       claimed_at, claimed_by_session, revive_count,
		       created_at, completed_at
		  FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrNotFound
	}
	return t, err
}

// TaskIDExists is used by the parser during ID minting to avoid collisions.
func (s *Store) TaskIDExists(ctx context.Context, id string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func scanTask(scan func(...any) error) (Task, error) {
	var t Task
	var resJSON, blocksJSON, blockedByJSON string
	var due, claimedAt, claimedBy, completedAt sql.NullString
	var createdAt string
	var status string
	if err := scan(
		&t.ID, &t.ProjectID, &t.Title, &t.Body, &t.SourceFile, &t.SourceLineHash,
		&t.SourceLine, &status, &t.Priority, &t.Category, &resJSON,
		&blocksJSON, &blockedByJSON, &due,
		&claimedAt, &claimedBy, &t.ReviveCount,
		&createdAt, &completedAt,
	); err != nil {
		return Task{}, err
	}
	t.Status = TaskStatus(status)
	if resJSON != "" {
		_ = json.Unmarshal([]byte(resJSON), &t.RequiredResources)
	}
	if blocksJSON != "" {
		_ = json.Unmarshal([]byte(blocksJSON), &t.Blocks)
	}
	if blockedByJSON != "" {
		_ = json.Unmarshal([]byte(blockedByJSON), &t.BlockedBy)
	}
	if due.Valid {
		v := due.String
		t.Due = &v
	}
	if claimedAt.Valid {
		if v, err := time.Parse(time.RFC3339, claimedAt.String); err == nil {
			t.ClaimedAt = &v
		}
	}
	if claimedBy.Valid {
		v := claimedBy.String
		t.ClaimedBySession = &v
	}
	if v, err := time.Parse(time.RFC3339, createdAt); err == nil {
		t.CreatedAt = v
	}
	if completedAt.Valid {
		if v, err := time.Parse(time.RFC3339, completedAt.String); err == nil {
			t.CompletedAt = &v
		}
	}
	return t, nil
}

// ---------- Events DAO ----------

// InsertEvent appends to the audit log. project_id/session_id are optional.
func (s *Store) InsertEvent(ctx context.Context, projectID, sessionID, kind string, payload any) error {
	var raw []byte
	if payload != nil {
		var err error
		raw, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	} else {
		raw = []byte("{}")
	}
	var pid, sid any
	if projectID != "" {
		pid = projectID
	}
	if sessionID != "" {
		sid = sessionID
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO events(ts, project_id, session_id, kind, payload)
		VALUES(?, ?, ?, ?, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano), pid, sid, kind, string(raw),
	)
	return err
}

// Event is one row in the audit log — the wire form used by the archive
// writer + `chief events` CLI (which lands in follow-on work).
type Event struct {
	ID        int64     `json:"id"`
	Ts        time.Time `json:"ts"`
	ProjectID string    `json:"project_id,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	Kind      string    `json:"kind"`
	Payload   string    `json:"payload"` // raw JSON string; caller parses if needed
}

// EventsOlderThan returns events with ts < cutoff, ordered by ts ASC.
// Bounded by limit to avoid unbounded memory pressure on huge tables;
// callers loop until the returned slice is short.
func (s *Store) EventsOlderThan(ctx context.Context, cutoff time.Time, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ts, project_id, session_id, kind, payload
		  FROM events
		 WHERE ts < ?
		 ORDER BY ts ASC
		 LIMIT ?`,
		cutoff.UTC().Format(time.RFC3339Nano), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var ts string
		var pid, sid sql.NullString
		if err := rows.Scan(&e.ID, &ts, &pid, &sid, &e.Kind, &e.Payload); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			e.Ts = t
		} else if t, err := time.Parse(time.RFC3339, ts); err == nil {
			e.Ts = t
		}
		if pid.Valid {
			e.ProjectID = pid.String
		}
		if sid.Valid {
			e.SessionID = sid.String
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteEventsByIDs removes the given event rows in one transaction.
// The retention worker only calls this after the archive write succeeds,
// so a crash between archive and delete just re-archives (idempotent
// filenames + append semantics make that safe).
func (s *Store) DeleteEventsByIDs(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `DELETE FROM events WHERE id = ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, id := range ids {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			return fmt.Errorf("delete event %d: %w", id, err)
		}
	}
	return tx.Commit()
}

// CountEvents returns the current row count. Cheap enough for the stats
// CLI to include as a top-line number.
func (s *Store) CountEvents(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events`).Scan(&n)
	return n, err
}

// LastEventPerProject returns the max(ts) per project as a map[project_id]time.
// Powers "last activity" on the stats view.
func (s *Store) LastEventPerProject(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT project_id, MAX(ts) FROM events
		 WHERE project_id IS NOT NULL AND project_id != ''
		 GROUP BY project_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var pid, ts string
		if err := rows.Scan(&pid, &ts); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			out[pid] = t
		} else if t, err := time.Parse(time.RFC3339, ts); err == nil {
			out[pid] = t
		}
	}
	return out, rows.Err()
}

// CountEventsByKindSince returns how many events of each kind fired
// since t, for optional per-project scoping. Powers "recent completions"
// and other velocity numbers on the stats view.
func (s *Store) CountEventsByKindSince(ctx context.Context, projectID string, since time.Time) (map[string]int64, error) {
	q := `SELECT kind, COUNT(*) FROM events WHERE ts >= ?`
	args := []any{since.UTC().Format(time.RFC3339Nano)}
	if projectID != "" {
		q += " AND project_id = ?"
		args = append(args, projectID)
	}
	q += " GROUP BY kind"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var kind string
		var n int64
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, err
		}
		out[kind] = n
	}
	return out, rows.Err()
}

// ---------- Flags DAO ----------

// FlagKind values persisted in flags.kind.
type FlagKind string

const (
	FlagKindQuestion FlagKind = "question"  // Claude asked the human something
	FlagKindNextTask FlagKind = "next_task" // Chief suggests the next backlog item
)

// FlagUrgency values persisted in flags.urgency. Matches the three-tier
// notification model used by the notify package.
type FlagUrgency string

const (
	UrgencyInfo      FlagUrgency = "info"      // badge only, no notification
	UrgencyAttention FlagUrgency = "attention" // macOS notification
	UrgencyUrgent    FlagUrgency = "urgent"    // notification + push (later)
)

// FlagResolution captures how a flag was ack'd. Empty until ack_at is set.
type FlagResolution string

const (
	ResolutionAnswered  FlagResolution = "answered"  // human replied via inbox
	ResolutionApproved  FlagResolution = "approved"  // next_task: approve suggestion
	ResolutionSkipped   FlagResolution = "skipped"   // next_task: skip (defer suggested)
	ResolutionSnoozed   FlagResolution = "snoozed"   // next_task: hold off for N minutes
	ResolutionDismissed FlagResolution = "dismissed" // manual dismiss w/o reply
)

// Flag is the persisted row.
type Flag struct {
	ID          string         `json:"id"`
	ProjectID   string         `json:"project_id"`
	SessionID   *string        `json:"session_id,omitempty"`
	Kind        FlagKind       `json:"kind"`
	Urgency     FlagUrgency    `json:"urgency"`
	Question    string         `json:"question"`
	SuggestedID *string        `json:"suggested_id,omitempty"`
	AggKey      string         `json:"agg_key"`
	CreatedAt   time.Time      `json:"created_at"`
	AckAt       *time.Time     `json:"ack_at,omitempty"`
	AckReply    string         `json:"ack_reply,omitempty"`
	Resolution  FlagResolution `json:"resolution,omitempty"`
}

// InsertFlag creates a flag row. Caller supplies the id (typically minted by
// NewFlagID). Returns ErrConflict if the id collides.
func (s *Store) InsertFlag(ctx context.Context, f Flag) error {
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now().UTC()
	}
	if f.Kind == "" {
		f.Kind = FlagKindQuestion
	}
	if f.Urgency == "" {
		f.Urgency = UrgencyAttention
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO flags(id, project_id, session_id, kind, urgency, question,
		                  suggested_id, agg_key, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.ID, f.ProjectID, sqlNull(f.SessionID), string(f.Kind), string(f.Urgency),
		f.Question, sqlNull(f.SuggestedID), f.AggKey,
		f.CreatedAt.Format(time.RFC3339Nano),
	)
	if err != nil && isUniqueViolation(err) {
		return fmt.Errorf("%w: flag id already exists", ErrConflict)
	}
	return err
}

// FlagFilter narrows a ListFlags query.
type FlagFilter struct {
	ProjectID string // empty = all projects
	OpenOnly  bool   // true = ack_at IS NULL
	Kind      FlagKind
	Limit     int // 0 = no limit
}

// ListFlags returns flags matching the filter. Ordered by urgency
// (urgent > attention > info) then age (oldest first), so the top of the
// list is what the user should look at first.
func (s *Store) ListFlags(ctx context.Context, f FlagFilter) ([]Flag, error) {
	q := `
		SELECT id, project_id, session_id, kind, urgency, question,
		       suggested_id, agg_key, created_at, ack_at, ack_reply, resolution
		  FROM flags WHERE 1=1`
	var args []any
	if f.ProjectID != "" {
		q += " AND project_id = ?"
		args = append(args, f.ProjectID)
	}
	if f.OpenOnly {
		q += " AND ack_at IS NULL"
	}
	if f.Kind != "" {
		q += " AND kind = ?"
		args = append(args, string(f.Kind))
	}
	// urgency sort: urgent(0) < attention(1) < info(2). CASE expression so
	// we don't have to store a numeric priority alongside the text label.
	q += ` ORDER BY
		CASE urgency
			WHEN 'urgent'    THEN 0
			WHEN 'attention' THEN 1
			WHEN 'info'      THEN 2
			ELSE 3
		END ASC,
		created_at ASC`
	if f.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", f.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Flag
	for rows.Next() {
		fl, err := scanFlag(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, fl)
	}
	return out, rows.Err()
}

// GetFlag returns one flag by id.
func (s *Store) GetFlag(ctx context.Context, id string) (Flag, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, project_id, session_id, kind, urgency, question,
		       suggested_id, agg_key, created_at, ack_at, ack_reply, resolution
		  FROM flags WHERE id = ?`, id)
	f, err := scanFlag(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Flag{}, ErrNotFound
	}
	return f, err
}

// AckFlag marks a flag resolved with the given reply text + resolution code.
// Idempotent — re-ack'ing overwrites the previous ack (used when the user
// changes their mind, e.g. answers a flag twice).
func (s *Store) AckFlag(ctx context.Context, id, reply string, resolution FlagResolution) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE flags
		   SET ack_at = ?, ack_reply = ?, resolution = ?
		 WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339Nano), reply, string(resolution), id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// CountOpenFlags returns the number of unresolved flags. projectID="" for all.
// The menu-bar badge polls this every few seconds.
func (s *Store) CountOpenFlags(ctx context.Context, projectID string) (int, error) {
	var n int
	var err error
	if projectID == "" {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM flags WHERE ack_at IS NULL`).Scan(&n)
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM flags WHERE ack_at IS NULL AND project_id = ?`, projectID).Scan(&n)
	}
	return n, err
}

// FindOpenFlagByAggKey looks up an unresolved flag with a given agg_key so
// notifications can be coalesced. Returns ErrNotFound if none.
func (s *Store) FindOpenFlagByAggKey(ctx context.Context, projectID, aggKey string) (Flag, error) {
	if aggKey == "" {
		return Flag{}, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, project_id, session_id, kind, urgency, question,
		       suggested_id, agg_key, created_at, ack_at, ack_reply, resolution
		  FROM flags
		 WHERE project_id = ? AND ack_at IS NULL AND agg_key = ?
		 ORDER BY created_at ASC LIMIT 1`, projectID, aggKey)
	f, err := scanFlag(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Flag{}, ErrNotFound
	}
	return f, err
}

// CountOpenFlagsSince counts open flags for a project created after `since`.
// Used by the per-project rate limiter (attention pkg).
func (s *Store) CountOpenFlagsSince(ctx context.Context, projectID string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM flags
		 WHERE project_id = ? AND created_at >= ?`,
		projectID, since.Format(time.RFC3339Nano),
	).Scan(&n)
	return n, err
}

func scanFlag(scan func(...any) error) (Flag, error) {
	var f Flag
	var sess, sug, ackAt sql.NullString
	var createdAt string
	var kind, urg, res string
	if err := scan(
		&f.ID, &f.ProjectID, &sess, &kind, &urg, &f.Question,
		&sug, &f.AggKey, &createdAt, &ackAt, &f.AckReply, &res,
	); err != nil {
		return Flag{}, err
	}
	f.Kind = FlagKind(kind)
	f.Urgency = FlagUrgency(urg)
	f.Resolution = FlagResolution(res)
	if sess.Valid {
		v := sess.String
		f.SessionID = &v
	}
	if sug.Valid {
		v := sug.String
		f.SuggestedID = &v
	}
	if t, err := time.Parse(time.RFC3339Nano, createdAt); err == nil {
		f.CreatedAt = t
	} else if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		f.CreatedAt = t
	}
	if ackAt.Valid {
		if t, err := time.Parse(time.RFC3339Nano, ackAt.String); err == nil {
			f.AckAt = &t
		} else if t, err := time.Parse(time.RFC3339, ackAt.String); err == nil {
			f.AckAt = &t
		}
	}
	return f, nil
}

func sqlNull(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// NewFlagID returns "flag_" + 6 random hex chars.
func NewFlagID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return "flag_" + hex.EncodeToString(b[:])
}

// ---------- ID helpers ----------

// NewProjectID returns "proj_" + 8 random hex chars.
func NewProjectID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "proj_" + hex.EncodeToString(b[:])
}

// NewTaskID returns 4 random hex chars, matching the {id:xxxx} format in the
// backlog file spec. Collision handling is the caller's problem — check with
// TaskIDExists in a retry loop.
func NewTaskID() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// isUniqueViolation returns true for sqlite constraint errors related to
// UNIQUE (used by CreateProject to translate to ErrConflict).
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// modernc.org/sqlite surfaces "UNIQUE constraint failed" in the error string.
	// This is enough for our single-writer use.
	return contains(msg, "UNIQUE constraint failed") || contains(msg, "constraint failed: UNIQUE")
}

// contains is a tiny helper to avoid importing strings for one call site.
func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
