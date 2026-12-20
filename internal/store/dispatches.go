package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// dispatchesDDL is applied by the v6 migration.
const dispatchesDDL = `
CREATE TABLE IF NOT EXISTS dispatches (
    task_id            TEXT PRIMARY KEY,
    project_id         TEXT NOT NULL,
    endpoint           TEXT NOT NULL DEFAULT '',
    cs_project_id      TEXT NOT NULL DEFAULT '',   -- cloud_stack project
    workspace_id       TEXT NOT NULL DEFAULT '',
    runtime_id         TEXT NOT NULL DEFAULT '',
    mode               TEXT NOT NULL DEFAULT '',   -- interactive-session | workflow
    workflow_name      TEXT NOT NULL DEFAULT '',
    workflow_version   TEXT NOT NULL DEFAULT '',
    workflow_digest    TEXT NOT NULL DEFAULT '',
    parameters         TEXT NOT NULL DEFAULT '{}', -- JSON run parameters
    run_id             TEXT NOT NULL DEFAULT '',
    claude_session_id  TEXT NOT NULL DEFAULT '',
    term_session_id    TEXT NOT NULL DEFAULT '',
    cmux_workspace     TEXT NOT NULL DEFAULT '',   -- local cmux workspace hosting attach surfaces
    branch             TEXT NOT NULL DEFAULT '',
    pr_url             TEXT NOT NULL DEFAULT '',
    pr_state           TEXT NOT NULL DEFAULT '',
    stage              TEXT NOT NULL DEFAULT 'queued',
    lights             TEXT NOT NULL DEFAULT '{}', -- JSON {light: state}
    last_event_seq     INTEGER NOT NULL DEFAULT 0,
    error              TEXT NOT NULL DEFAULT '',
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL,
    finished_at        TEXT
)`

// Dispatch is one ticket's cloud execution record.
type Dispatch struct {
	TaskID          string            `json:"task_id"`
	ProjectID       string            `json:"project_id"`
	Endpoint        string            `json:"endpoint"`
	CSProjectID     string            `json:"cs_project_id,omitempty"`
	WorkspaceID     string            `json:"workspace_id,omitempty"`
	RuntimeID       string            `json:"runtime_id,omitempty"`
	Mode            string            `json:"mode"`
	WorkflowName    string            `json:"workflow_name,omitempty"`
	WorkflowVersion string            `json:"workflow_version,omitempty"`
	WorkflowDigest  string            `json:"workflow_digest,omitempty"`
	Parameters      map[string]any    `json:"parameters,omitempty"`
	RunID           string            `json:"run_id,omitempty"`
	ClaudeSessionID string            `json:"claude_session_id,omitempty"`
	TermSessionID   string            `json:"term_session_id,omitempty"`
	CmuxWorkspace   string            `json:"cmux_workspace,omitempty"`
	Branch          string            `json:"branch,omitempty"`
	PRURL           string            `json:"pr_url,omitempty"`
	PRState         string            `json:"pr_state,omitempty"`
	Stage           string            `json:"stage"`
	Lights          map[string]string `json:"lights"`
	LastEventSeq    int               `json:"last_event_seq"`
	Error           string            `json:"error,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
	FinishedAt      *time.Time        `json:"finished_at,omitempty"`
}

// Active reports whether the poller should still track this dispatch.
func (d Dispatch) Active() bool { return d.FinishedAt == nil }

const dispatchCols = `task_id, project_id, endpoint, cs_project_id, workspace_id, runtime_id, mode,
	workflow_name, workflow_version, workflow_digest, parameters, run_id,
	claude_session_id, term_session_id, cmux_workspace, branch, pr_url, pr_state,
	stage, lights, last_event_seq, error, created_at, updated_at, finished_at`

// UpsertDispatch inserts or fully replaces the dispatch for d.TaskID.
// Re-dispatching a ticket replaces its previous record.
func (s *Store) UpsertDispatch(ctx context.Context, d Dispatch) error {
	now := time.Now().UTC()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	d.UpdatedAt = now
	if d.Stage == "" {
		d.Stage = "queued"
	}
	params, _ := json.Marshal(nonNilMap(d.Parameters))
	lights, _ := json.Marshal(nonNilStrMap(d.Lights))
	var finished any
	if d.FinishedAt != nil {
		finished = d.FinishedAt.UTC().Format(time.RFC3339)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO dispatches(`+dispatchCols+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(task_id) DO UPDATE SET
		  project_id=excluded.project_id, endpoint=excluded.endpoint, cs_project_id=excluded.cs_project_id,
		  workspace_id=excluded.workspace_id, runtime_id=excluded.runtime_id, mode=excluded.mode,
		  workflow_name=excluded.workflow_name, workflow_version=excluded.workflow_version,
		  workflow_digest=excluded.workflow_digest, parameters=excluded.parameters, run_id=excluded.run_id,
		  claude_session_id=excluded.claude_session_id, term_session_id=excluded.term_session_id,
		  cmux_workspace=excluded.cmux_workspace, branch=excluded.branch, pr_url=excluded.pr_url,
		  pr_state=excluded.pr_state, stage=excluded.stage, lights=excluded.lights,
		  last_event_seq=excluded.last_event_seq, error=excluded.error,
		  created_at=excluded.created_at, updated_at=excluded.updated_at, finished_at=excluded.finished_at`,
		d.TaskID, d.ProjectID, d.Endpoint, d.CSProjectID, d.WorkspaceID, d.RuntimeID, d.Mode,
		d.WorkflowName, d.WorkflowVersion, d.WorkflowDigest, string(params), d.RunID,
		d.ClaudeSessionID, d.TermSessionID, d.CmuxWorkspace, d.Branch, d.PRURL, d.PRState,
		d.Stage, string(lights), d.LastEventSeq, d.Error,
		d.CreatedAt.UTC().Format(time.RFC3339), d.UpdatedAt.Format(time.RFC3339), finished,
	)
	return err
}

// GetDispatch returns the dispatch for a task, or ErrNotFound.
func (s *Store) GetDispatch(ctx context.Context, taskID string) (Dispatch, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+dispatchCols+` FROM dispatches WHERE task_id = ?`, taskID)
	d, err := scanDispatch(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Dispatch{}, ErrNotFound
	}
	return d, err
}

// ListDispatches returns dispatches newest-first. activeOnly limits to
// rows without finished_at.
func (s *Store) ListDispatches(ctx context.Context, activeOnly bool) ([]Dispatch, error) {
	q := `SELECT ` + dispatchCols + ` FROM dispatches`
	if activeOnly {
		q += ` WHERE finished_at IS NULL`
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dispatch
	for rows.Next() {
		d, err := scanDispatch(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDispatch removes a dispatch row (local bookkeeping only).
func (s *Store) DeleteDispatch(ctx context.Context, taskID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM dispatches WHERE task_id = ?`, taskID)
	return err
}

func scanDispatch(scan func(...any) error) (Dispatch, error) {
	var d Dispatch
	var params, lights, created, updated string
	var finished sql.NullString
	if err := scan(&d.TaskID, &d.ProjectID, &d.Endpoint, &d.CSProjectID, &d.WorkspaceID, &d.RuntimeID, &d.Mode,
		&d.WorkflowName, &d.WorkflowVersion, &d.WorkflowDigest, &params, &d.RunID,
		&d.ClaudeSessionID, &d.TermSessionID, &d.CmuxWorkspace, &d.Branch, &d.PRURL, &d.PRState,
		&d.Stage, &lights, &d.LastEventSeq, &d.Error, &created, &updated, &finished); err != nil {
		return Dispatch{}, err
	}
	_ = json.Unmarshal([]byte(params), &d.Parameters)
	_ = json.Unmarshal([]byte(lights), &d.Lights)
	if d.Lights == nil {
		d.Lights = map[string]string{}
	}
	d.CreatedAt, _ = time.Parse(time.RFC3339, created)
	d.UpdatedAt, _ = time.Parse(time.RFC3339, updated)
	if finished.Valid {
		if t, err := time.Parse(time.RFC3339, finished.String); err == nil {
			d.FinishedAt = &t
		}
	}
	return d, nil
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func nonNilStrMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
