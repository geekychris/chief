// Package project handles the per-project runtime dir (.chief/) and the
// register/list/remove lifecycle. `.chief/project.yaml` is the on-disk anchor
// linking a repo dir to its Chief project id, spawn mode, and cmux surface.
//
// SQLite mirrors the yaml so `chief project list` is a single query;
// yaml is canonical for the id and settings so a repo can be moved between
// machines and re-registered without losing identity.
package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/geekychris/chief/internal/attention"
	"github.com/geekychris/chief/internal/backlog"
	"github.com/geekychris/chief/internal/gitshim"
	"github.com/geekychris/chief/internal/store"
	"gopkg.in/yaml.v3"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ProjectFile is the on-disk .chief/project.yaml schema.
type ProjectFile struct {
	ID         string        `yaml:"id"`
	Name       string        `yaml:"name"`
	SpawnMode  string        `yaml:"spawn_mode"` // attach|headless|spawn-interactive
	Cmux       CmuxBind      `yaml:"cmux"`
	Idle       IdleCfg       `yaml:"idle,omitempty"`
	DND        DNDCfg        `yaml:"dnd,omitempty"`
	Messaging  MessagingCfg  `yaml:"messaging,omitempty"`
	AutoBranch AutoBranchCfg `yaml:"autobranch,omitempty"`
	PRGate     PRGateCfg     `yaml:"pr_gate,omitempty"`
	// Stuck (d2d9) tunes the stuck-task suggester on a per-project basis.
	Stuck StuckCfg `yaml:"stuck,omitempty"`
	// DependsOn (a452) lists project names/ids this project depends on
	// for its release order. Consumed by `chief deps-graph`; not enforced
	// by any workflow gate (yet).
	DependsOn []string `yaml:"depends_on,omitempty"`
	// KillIdle (1b72) tunes the idle-Claude killer per project.
	KillIdle KillIdleCfg `yaml:"kill_idle,omitempty"`
	// Cloud configures dispatching this project's tickets to a cloud_stack
	// workspace (one fresh workspace per ticket).
	Cloud CloudCfg `yaml:"cloud,omitempty"`
}

// CloudCfg is the per-project cloud dispatch configuration.
//
//	cloud:
//	  endpoint: home            # name from config.yaml cloudstack.endpoints
//	  project_id: prj_01H…      # cloud_stack project the workspaces live in
//	  repo_url: https://github.com/me/repo
//	  base_branch: main         # optional, default main
//	  default_workflow: interactive-session
//	  recipe:
//	    base: ubuntu-agent
//	    packs: [claude-code, go, git-tools]
//	    bundle: ""
type CloudCfg struct {
	Endpoint        string      `yaml:"endpoint,omitempty"`
	ProjectID       string      `yaml:"project_id,omitempty"`
	Recipe          CloudRecipe `yaml:"recipe,omitempty"`
	DefaultWorkflow string      `yaml:"default_workflow,omitempty"`
	RepoURL         string      `yaml:"repo_url,omitempty"`
	BaseBranch      string      `yaml:"base_branch,omitempty"`
	// Stack names the cloud_stack stack profile (react-plugin,
	// spring-boot-postgres, go-service, …) the SDLC workflows specialise
	// their steps with. Empty → "generic".
	Stack string `yaml:"stack,omitempty"`
}

// CloudRecipe is the environment a ticket's workspace is composed from.
type CloudRecipe struct {
	Base   string   `yaml:"base,omitempty"`
	Packs  []string `yaml:"packs,omitempty"`
	Bundle string   `yaml:"bundle,omitempty"`
}

// IsZero reports whether no recipe has been configured yet.
func (r CloudRecipe) IsZero() bool { return r.Base == "" && len(r.Packs) == 0 && r.Bundle == "" }

// StuckCfg controls the stuck-task suggester per project.
type StuckCfg struct {
	// ActiveHours: mark a task stuck if it's been in 'active' longer than
	// this. 0 → global default (24h).
	ActiveHours int `yaml:"active_hours,omitempty"`
	// SentHours: mark a task stuck if the most recent task.sent event for
	// it is older than this and the task hasn't completed. 0 → global
	// default (48h).
	SentHours int  `yaml:"sent_hours,omitempty"`
	Disable   bool `yaml:"disable,omitempty"`
}

// KillIdleCfg (1b72) gates the idle-Claude killer per project.
// The killer targets cmux surfaces where IsClaude=true and the surface's
// title hasn't changed for AfterHours. Default is prompt-only (raises an
// urgent flag); AutoClose=true makes chief invoke `cmux close-surface`
// without asking.
type KillIdleCfg struct {
	// AfterHours: threshold before a Claude surface is considered idle
	// for kill purposes. 0 → global default (4h). Different from
	// IdleCfg.TimeoutMinutes which is for the "possibly idle" info flag.
	AfterHours int  `yaml:"after_hours,omitempty"`
	AutoClose  bool `yaml:"auto_close,omitempty"`
	Disable    bool `yaml:"disable,omitempty"`
}

// MessagingCfg is a per-project override of the global messaging
// routing rules. Same shape as RoutingConfig in internal/config; set
// disable=true to opt this project out of ALL side channels.
type MessagingCfg struct {
	Default    []string            `yaml:"default,omitempty"`
	PerUrgency map[string][]string `yaml:"per_urgency,omitempty"`
	Disable    bool                `yaml:"disable,omitempty"`
}

// AutoBranchCfg gates the "on task.send, git switch -c chief/<id>-<slug>"
// behaviour per project. Default: disabled globally (opt-in via
// autobranch.enable in .chief/project.yaml).
type AutoBranchCfg struct {
	Enable bool `yaml:"enable,omitempty"`
}

// PRGateCfg controls whether the completion sweep checks `gh pr list`
// before archiving [x] to completedlog.md. Modes:
//   - "" or "off": don't check
//   - "warn":     sweep anyway, raise info flag if no PR references chief/<id>
//   - "block":    refuse to sweep; leave [x] in backlog.md + raise urgent flag
type PRGateCfg struct {
	Mode string `yaml:"mode,omitempty"`
}

// IdleCfg tunes the idle-session sweeper on a per-project basis. Zero
// values fall back to global defaults (internal/orchestrator constants).
type IdleCfg struct {
	// TimeoutMinutes: mark the surface possibly-idle when the cmux
	// surface title hasn't changed for this many minutes. 0 → default.
	TimeoutMinutes int `yaml:"timeout_minutes,omitempty"`
	// Disable turns off the sweeper for this project entirely.
	Disable bool `yaml:"disable,omitempty"`
}

// DNDCfg is the per-project DND override. Same shape as the global
// DNDConfig in internal/config. Any set field overrides global; unset
// fields inherit. Set Disable=true to opt this project out of any DND
// (notifications always fire).
type DNDCfg struct {
	Start    string `yaml:"start,omitempty"`
	End      string `yaml:"end,omitempty"`
	Weekdays []int  `yaml:"weekdays,omitempty"`
	Disable  bool   `yaml:"disable,omitempty"`
}

// CmuxBind records the cmux workspace/surface this project is associated with.
// Populated at spawn-interactive time or when the SessionStart hook heartbeats
// with CMUX_WORKSPACE_ID/CMUX_SURFACE_ID env.
type CmuxBind struct {
	WorkspaceID string `yaml:"workspace_id"`
	SurfaceID   string `yaml:"surface_id"`
}

// EchoSuppressor is the subset of fswatch.Watcher the Manager needs so it can
// tell the watcher "the next event on this path is caused by me — swallow it."
// nil is fine; suppression just becomes a no-op (Rescan then works standalone).
type EchoSuppressor interface {
	SuppressNext(path, sha256Hex string)
}

// Manager wraps the store with .chief/project.yaml orchestration.
type Manager struct {
	Store   *store.Store
	Watcher EchoSuppressor
	// Attention is optional. When wired, Rescan raises a "next task"
	// suggestion flag whenever a task transitions from pending/active
	// into done. Leaving it nil disables the suggestion notification
	// (existing tests + tools that don't want side channels stay pure).
	Attention *attention.Manager
	// PreMutationSnapshot is a best-effort callback invoked BEFORE any
	// mutation to a project's backlog.md/completedlog.md. Wired at
	// chiefd boot to the store's backlog-snapshot table (e4ef). The
	// reason string ("task.add", "task.update", "task.delete",
	// "task.reorder", "rescan") lets `chief undo` show a meaningful
	// audit trail. Errors are swallowed so a snapshot failure never
	// blocks a real mutation.
	PreMutationSnapshot func(projectID, reason string)
	// PostTaskAddHook is invoked (async) after a new task is created —
	// wired to the Estimator (8fa3) so newly-added tasks get an S/M/L
	// size + priority suggestion in task_metadata.
	PostTaskAddHook func(taskID string)
}

// New returns a Manager bound to the given store. The watcher is optional;
// wire it in from chiefd once fswatch is running.
func New(s *store.Store) *Manager { return &Manager{Store: s} }

// RegisterOpts controls Register behavior.
type RegisterOpts struct {
	Path      string // required, absolute
	Name      string // defaults to filepath.Base(Path)
	SpawnMode string // defaults to "attach"
}

// Register creates .chief/project.yaml (if missing), inserts into SQLite,
// and does a first backlog scan. Idempotent: re-registering an already-known
// path returns the existing project.
func (m *Manager) Register(ctx context.Context, opts RegisterOpts) (store.Project, error) {
	if opts.Path == "" {
		return store.Project{}, errors.New("Path required")
	}
	absPath, err := filepath.Abs(opts.Path)
	if err != nil {
		return store.Project{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return store.Project{}, fmt.Errorf("stat %s: %w", absPath, err)
	}
	if !info.IsDir() {
		return store.Project{}, fmt.Errorf("%s is not a directory", absPath)
	}

	// Idempotent: if already registered by path or by an existing .chief/project.yaml, reuse.
	if existing, err := m.Store.GetProject(ctx, absPath); err == nil {
		return existing, nil
	}

	name := opts.Name
	if name == "" {
		name = filepath.Base(absPath)
	}
	spawnMode := opts.SpawnMode
	if spawnMode == "" {
		spawnMode = "attach"
	}

	chiefDir := filepath.Join(absPath, ".chief")
	yamlPath := filepath.Join(chiefDir, "project.yaml")

	var pf ProjectFile
	if _, err := os.Stat(yamlPath); err == nil {
		// Yaml exists (probably from a prior registration on another machine);
		// reuse its id.
		if err := readYAML(yamlPath, &pf); err != nil {
			return store.Project{}, fmt.Errorf("read existing project.yaml: %w", err)
		}
	}
	if pf.ID == "" {
		pf.ID = store.NewProjectID()
	}
	if pf.Name == "" {
		pf.Name = name
	}
	if pf.SpawnMode == "" {
		pf.SpawnMode = spawnMode
	}

	if err := os.MkdirAll(filepath.Join(chiefDir, "inbox"), 0o755); err != nil {
		return store.Project{}, fmt.Errorf("mkdir .chief: %w", err)
	}
	if err := writeYAML(yamlPath, pf); err != nil {
		return store.Project{}, fmt.Errorf("write project.yaml: %w", err)
	}

	proj := store.Project{
		ID:        pf.ID,
		Path:      absPath,
		Name:      pf.Name,
		SpawnMode: pf.SpawnMode,
		State:     "idle",
	}
	if err := m.Store.CreateProject(ctx, proj); err != nil {
		return store.Project{}, err
	}

	// First scan: populate tasks from backlog.md if present.
	if _, err := m.Rescan(ctx, proj.ID); err != nil {
		slog.Warn("initial rescan failed", "project", proj.ID, "err", err)
	}

	_ = m.Store.InsertEvent(ctx, proj.ID, "", "project.registered", map[string]any{"path": absPath})
	return proj, nil
}

// ReadYAML returns the parsed .chief/project.yaml for a registered project.
// Loads from disk each call — cheap enough (single small file) and always current.
func (m *Manager) ReadYAML(ctx context.Context, projectID string) (ProjectFile, error) {
	proj, err := m.Store.GetProject(ctx, projectID)
	if err != nil {
		return ProjectFile{}, err
	}
	var pf ProjectFile
	if err := readYAML(filepath.Join(proj.Path, ".chief", "project.yaml"), &pf); err != nil {
		return ProjectFile{}, err
	}
	return pf, nil
}

// WriteYAML mutates .chief/project.yaml via a callback. The callback receives
// the currently-persisted file and returns the version to write. Atomic: we
// write a temp file then rename.
func (m *Manager) WriteYAML(ctx context.Context, projectID string, mutate func(*ProjectFile)) (ProjectFile, error) {
	proj, err := m.Store.GetProject(ctx, projectID)
	if err != nil {
		return ProjectFile{}, err
	}
	path := filepath.Join(proj.Path, ".chief", "project.yaml")
	var pf ProjectFile
	_ = readYAML(path, &pf)
	mutate(&pf)
	if err := writeYAML(path, pf); err != nil {
		return ProjectFile{}, err
	}
	return pf, nil
}

// AddTaskOpts collects the user-supplied fields for AddTask.
type AddTaskOpts struct {
	Title             string
	Body              string
	Category          string
	Priority          int
	RequiredResources []string
	Due               string
}

// AddTask appends a new task line to the project's backlog.md, mints an id,
// writes back (with echo suppression), and re-syncs the store. Returns the
// minted id and the resulting store row.
func (m *Manager) AddTask(ctx context.Context, projectID string, opts AddTaskOpts) (store.Task, error) {
	if opts.Title == "" {
		return store.Task{}, errors.New("title required")
	}
	proj, err := m.Store.GetProject(ctx, projectID)
	if err != nil {
		return store.Task{}, err
	}
	backlogPath := filepath.Join(proj.Path, "backlog.md")
	m.snapshotBefore(proj.ID, "task.add")

	original, err := os.ReadFile(backlogPath)
	if err != nil {
		if os.IsNotExist(err) {
			original = []byte{}
		} else {
			return store.Task{}, err
		}
	}

	// Mint id with collision-check against SQLite.
	var id string
	for i := 0; i < 32; i++ {
		cand := store.NewTaskID()
		exists, err := m.Store.TaskIDExists(ctx, cand)
		if err != nil {
			return store.Task{}, err
		}
		if !exists {
			id = cand
			break
		}
	}
	if id == "" {
		return store.Task{}, errors.New("could not mint unique task id after 32 attempts")
	}

	newContent, err := backlog.AppendToFile(string(original), backlog.NewTaskInput{
		ID: id, Title: opts.Title, Body: opts.Body,
		Priority: opts.Priority, Category: opts.Category,
		RequiredResources: opts.RequiredResources, Due: opts.Due,
	})
	if err != nil {
		return store.Task{}, err
	}

	outBytes := []byte(newContent)
	if m.Watcher != nil {
		m.Watcher.SuppressNext(backlogPath, sha256Hex(outBytes))
	}
	if err := os.WriteFile(backlogPath, outBytes, 0o644); err != nil {
		return store.Task{}, fmt.Errorf("write backlog.md: %w", err)
	}

	// Re-sync store from disk so the row Chief inserts matches the parser's
	// interpretation exactly (line-hash, category resolution, etc.). Then
	// look up and return the freshly-created row.
	if _, err := m.Rescan(ctx, proj.ID); err != nil {
		return store.Task{}, err
	}
	t, err := m.Store.GetTask(ctx, id)
	if err != nil {
		return store.Task{}, err
	}
	_ = m.Store.InsertEvent(ctx, proj.ID, "", "task.added",
		map[string]any{"id": id, "title": opts.Title, "priority": opts.Priority})
	if m.PostTaskAddHook != nil {
		tid := id
		go m.PostTaskAddHook(tid)
	}
	return t, nil
}

// snapshotBefore is a no-op if PreMutationSnapshot is unwired; otherwise
// it calls the hook so the caller can capture a rollback point.
// Non-blocking / never returns an error — snapshot failures MUST NOT
// stop real mutations.
func (m *Manager) snapshotBefore(projectID, reason string) {
	if m.PreMutationSnapshot == nil {
		return
	}
	defer func() { _ = recover() }() // paranoia
	m.PreMutationSnapshot(projectID, reason)
}

// firstTaskSent returns the earliest task.sent event timestamp for a
// specific task, or zero-time if none exist. Used by the completion
// sweep to attribute a started_at when store.Task.ClaimedAt is nil
// (chief may know a task was handed to Claude even if no claim
// happened via the MCP path).
func (m *Manager) firstTaskSent(ctx context.Context, projectID, taskID string) time.Time {
	if m.Store == nil {
		return time.Time{}
	}
	row := m.Store.DB().QueryRowContext(ctx, `
		SELECT MIN(ts) FROM events
		 WHERE project_id = ? AND kind = 'task.sent'
		   AND payload LIKE ?`, projectID, `%"task_id":"`+taskID+`"%`)
	var tsStr string
	if err := row.Scan(&tsStr); err != nil || tsStr == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, tsStr)
	return t
}

// humanDuration formats a Duration compactly for completion-line meta:
// "45m", "3h", "1d 4h", "5d". Zero+negative return "".
func humanDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		h := int(d.Hours())
		mins := int(d.Minutes()) - h*60
		if mins == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh %dm", h, mins)
	}
	days := int(d.Hours()) / 24
	remH := int(d.Hours()) - days*24
	if remH == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd %dh", days, remH)
}

// UpdateTaskOpts is what UpdateTask consumes; nil Body pointer means "don't
// touch body", *"" means "clear body", *"foo" means "replace body with foo".
type UpdateTaskOpts struct {
	Title             string
	Priority          int
	Category          string
	RequiredResources []string
	Due               string
	Body              *string
}

// UpdateTask rewrites a task's checkbox line in backlog.md (title, priority,
// category, resources, due) and optionally its body. Preserves the original
// checkbox character. Triggers a rescan afterwards so the store reflects.
func (m *Manager) UpdateTask(ctx context.Context, taskID string, opts UpdateTaskOpts) (store.Task, error) {
	if strings.TrimSpace(opts.Title) == "" {
		return store.Task{}, errors.New("title required")
	}
	t, err := m.Store.GetTask(ctx, taskID)
	if err != nil {
		return store.Task{}, err
	}
	proj, err := m.Store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return store.Task{}, err
	}
	// UpdateTask only applies to backlog.md items. Done items live in
	// completedlog.md and are historical; edits there should be manual.
	if t.SourceFile != "backlog.md" {
		return store.Task{}, fmt.Errorf("task %s lives in %s; only backlog.md items are editable", taskID, t.SourceFile)
	}
	backlogPath := filepath.Join(proj.Path, "backlog.md")
	m.snapshotBefore(proj.ID, "task.update")
	content, err := os.ReadFile(backlogPath)
	if err != nil {
		return store.Task{}, fmt.Errorf("read %s: %w", backlogPath, err)
	}
	tasks := backlog.ParseFile(string(content))
	newContent, err := backlog.UpdateTask(string(content), tasks, backlog.UpdateTaskInput{
		ID: taskID, Title: opts.Title, Priority: opts.Priority,
		Category: opts.Category, RequiredResources: opts.RequiredResources,
		Due: opts.Due, Body: opts.Body,
	})
	if err != nil {
		return store.Task{}, err
	}
	if err := m.writeSuppressed(backlogPath, []byte(newContent)); err != nil {
		return store.Task{}, err
	}
	if _, err := m.Rescan(ctx, proj.ID); err != nil {
		return store.Task{}, err
	}
	_ = m.Store.InsertEvent(ctx, proj.ID, "", "task.updated",
		map[string]any{"id": taskID, "title": opts.Title})
	return m.Store.GetTask(ctx, taskID)
}

// DeleteTask soft-deletes a task: archives it to dropped.md (newest-first,
// with a timestamped `- [!]` entry) and removes it from backlog.md. The
// subsequent Rescan sees the task in dropped.md with status "dropped".
// Idempotent: if the task is already in dropped.md the archive step is a
// no-op (HasTaskID dedupe).
//
// Only backlog.md items are directly deletable — completed items in
// completedlog.md and previously-dropped items stay as history.
func (m *Manager) DeleteTask(ctx context.Context, taskID string) error {
	return m.DeleteTaskWithReason(ctx, taskID, "")
}

// DeleteTaskWithReason is DeleteTask with an optional short reason recorded
// in the dropped.md entry.
func (m *Manager) DeleteTaskWithReason(ctx context.Context, taskID, reason string) error {
	t, err := m.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t.SourceFile != "backlog.md" {
		return fmt.Errorf("task %s lives in %s; only backlog.md items can be dropped", taskID, t.SourceFile)
	}
	proj, err := m.Store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return err
	}
	backlogPath := filepath.Join(proj.Path, "backlog.md")
	droppedPath := filepath.Join(proj.Path, "dropped.md")
	m.snapshotBefore(proj.ID, "task.delete")

	backlogContent, err := os.ReadFile(backlogPath)
	if err != nil {
		return err
	}
	tasks := backlog.ParseFile(string(backlogContent))

	// Step 1: append the task to dropped.md (newest-first). Dedupe by id.
	droppedContent, err := readOrEmpty(droppedPath)
	if err != nil {
		return err
	}
	newDropped := backlog.PrependDropped(droppedContent, backlog.DroppedInput{
		ID: t.ID, Title: t.Title, Priority: t.Priority, Category: t.Category,
		DroppedAt: time.Now().UTC().Format("2006-01-02 15:04:05"),
		Reason:    reason,
	})
	if newDropped != droppedContent {
		if err := m.writeSuppressed(droppedPath, []byte(newDropped)); err != nil {
			return err
		}
	}

	// Step 2: strip the task from backlog.md.
	newBacklog := backlog.RemoveTasksByIDs(string(backlogContent), tasks, map[string]bool{taskID: true})
	if string(newBacklog) != string(backlogContent) {
		if err := m.writeSuppressed(backlogPath, []byte(newBacklog)); err != nil {
			return err
		}
	}

	// Step 3: Rescan to reconcile the DB (drop the row from backlog.md;
	// re-add from dropped.md with status="dropped").
	if _, err := m.Rescan(ctx, proj.ID); err != nil {
		return err
	}
	_ = m.Store.InsertEvent(ctx, proj.ID, "", "task.dropped",
		map[string]any{"id": taskID, "title": t.Title, "reason": reason})
	return nil
}

// MoveTask swaps the given task's block with its adjacent same-section
// sibling. Direction is "up" or "down". Silent no-op when the task is at
// the edge of its section (blocked by an H1/H2/H3 header).
func (m *Manager) MoveTask(ctx context.Context, taskID, direction string) (store.Task, error) {
	if direction != "up" && direction != "down" {
		return store.Task{}, fmt.Errorf("direction must be up or down (got %q)", direction)
	}
	t, err := m.Store.GetTask(ctx, taskID)
	if err != nil {
		return store.Task{}, err
	}
	if t.SourceFile != "backlog.md" {
		return store.Task{}, fmt.Errorf("task %s lives in %s; only backlog.md items are reorderable", taskID, t.SourceFile)
	}
	proj, err := m.Store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return store.Task{}, err
	}
	backlogPath := filepath.Join(proj.Path, "backlog.md")
	m.snapshotBefore(proj.ID, "task.reorder")
	content, err := os.ReadFile(backlogPath)
	if err != nil {
		return store.Task{}, err
	}
	tasks := backlog.ParseFile(string(content))
	newContent, err := backlog.MoveTask(string(content), tasks, taskID, direction)
	if err != nil {
		return store.Task{}, err
	}
	if string(newContent) == string(content) {
		return t, nil // no-op (edge of section)
	}
	if err := m.writeSuppressed(backlogPath, []byte(newContent)); err != nil {
		return store.Task{}, err
	}
	if _, err := m.Rescan(ctx, proj.ID); err != nil {
		return store.Task{}, err
	}
	_ = m.Store.InsertEvent(ctx, proj.ID, "", "task.moved",
		map[string]any{"id": taskID, "direction": direction})
	return m.Store.GetTask(ctx, taskID)
}

// Remove deletes the project row (cascading tasks). Leaves .chief/ on disk
// so registration state is preserved; the caller can also delete the dir.
func (m *Manager) Remove(ctx context.Context, idOrPath string) error {
	proj, err := m.Store.GetProject(ctx, idOrPath)
	if err != nil {
		return err
	}
	if err := m.Store.DeleteProject(ctx, proj.ID); err != nil {
		return err
	}
	_ = m.Store.InsertEvent(ctx, "", "", "project.removed", map[string]any{"id": proj.ID, "path": proj.Path})
	return nil
}

// Rescan re-parses backlog.md AND completedlog.md for a project, sweeps any
// `[x]` items from backlog.md into completedlog.md (dedupe by id), mints ids
// for new tasks, and upserts everything to SQLite.
//
// This is called by fswatch on file settle and by explicit CLI requests. All
// writes are echo-suppressed so we don't loop on our own edits.
func (m *Manager) Rescan(ctx context.Context, projectID string) ([]backlog.Task, error) {
	proj, err := m.Store.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	// Capture the pre-rescan state so external edits (fswatch → Rescan)
	// AND completedlog.md sweeps produced by rescan are recoverable via
	// `chief undo`. InsertBacklogSnapshot dedups by content hash, so
	// consecutive rescans with no on-disk change don't grow the table.
	m.snapshotBefore(projectID, "rescan")
	backlogPath := filepath.Join(proj.Path, "backlog.md")
	completedPath := filepath.Join(proj.Path, "completedlog.md")
	droppedPath := filepath.Join(proj.Path, "dropped.md")

	backlogContent, err := readOrEmpty(backlogPath)
	if err != nil {
		return nil, err
	}
	completedContent, err := readOrEmpty(completedPath)
	if err != nil {
		return nil, err
	}
	droppedContent, err := readOrEmpty(droppedPath)
	if err != nil {
		return nil, err
	}

	backlogTasks := backlog.ParseFile(backlogContent)

	// ---- ID minting (backlog only; completedlog entries already have ids) ----
	mint := func() (string, error) {
		for i := 0; i < 32; i++ {
			id := store.NewTaskID()
			exists, err := m.Store.TaskIDExists(ctx, id)
			if err != nil {
				return "", err
			}
			if !exists {
				return id, nil
			}
		}
		return "", errors.New("could not mint unique task id after 32 attempts")
	}
	backlogTasks, idEdits, err := backlog.AssignIDs(backlogTasks, mint)
	if err != nil {
		return nil, err
	}
	if len(idEdits) > 0 {
		out := backlog.Rewrite(backlogContent, idEdits)
		if err := m.writeSuppressed(backlogPath, []byte(out)); err != nil {
			return nil, fmt.Errorf("write ids back to %s: %w", backlogPath, err)
		}
		backlogContent = out
		// Re-parse with ids assigned so LineNums stay accurate for the sweep.
		backlogTasks = backlog.ParseFile(backlogContent)
	}

	// Capture pre-rescan status by id so we can tell "genuine completion"
	// (pending/active → done) from "already-done rows we saw last time" on
	// boot. This gates the next-task suggestion in the Attention hook below.
	priorStatus := map[string]store.TaskStatus{}
	if existing, err := m.Store.ListTasks(ctx, store.TaskFilter{ProjectID: proj.ID}); err == nil {
		for _, t := range existing {
			priorStatus[t.ID] = t.Status
		}
	}

	// ---- Sweep [x] items from backlog.md into completedlog.md ----
	// PR gate (6fff): if pr_gate.mode == "warn" or "block", check
	// gh pr list for open PRs referencing chief/<id> before archiving.
	// warn = archive anyway, raise info flag if no PR found.
	// block = don't archive; leave [x] in backlog + raise urgent flag.
	pf, _ := m.ReadYAML(ctx, proj.ID)
	prGateMode := strings.ToLower(strings.TrimSpace(pf.PRGate.Mode))
	doneIDs := map[string]bool{}
	sweptTasks := []backlog.Task{}
	for _, t := range backlogTasks {
		if t.Status != backlog.StatusDone {
			continue
		}
		if prGateMode == "warn" || prGateMode == "block" {
			hasPR, checked, _ := gitshim.HasOpenPRForTask(ctx, proj.Path, t.ID)
			if checked && !hasPR {
				if m.Attention != nil {
					urg := store.UrgencyInfo
					if prGateMode == "block" {
						urg = store.UrgencyUrgent
					}
					_, _ = m.Attention.Raise(ctx, attention.RaiseOpts{
						ProjectID: proj.ID,
						Kind:      store.FlagKindQuestion,
						Urgency:   urg,
						Question: fmt.Sprintf(
							"Task '%s' [id:%s] marked done but no open PR references chief/%s. Open one via `gh pr create --title 'chief/%s: ...'` or unset [x].",
							t.Title, t.ID, t.ID, t.ID,
						),
					})
				}
				if prGateMode == "block" {
					// Skip archiving; leave [x] in backlog.md so the
					// user notices + fixes.
					continue
				}
			}
		}
		doneIDs[t.ID] = true
		sweptTasks = append(sweptTasks, t)
	}
	if len(doneIDs) > 0 {
		// Append (newest-first) to completedlog.md, dedupe by id.
		// Preserve task order in the batch by iterating in reverse so the
		// earlier-listed item ends up on top after successive prepends.
		newCompleted := completedContent
		for i := len(sweptTasks) - 1; i >= 0; i-- {
			t := sweptTasks[i]
			doneAt := t.CompletedAt
			if doneAt == "" {
				// Local time (34e5) so the doneAt in the file agrees with
				// the added/started meta line below — both use local. The
				// pre-34e5 code used UTC here which produced wrong
				// durations when subtracted from local started_at.
				doneAt = time.Now().Local().Format("2006-01-02 15:04:05")
			}
			// 34e5: attach added/started/duration + full body to the
			// completedlog entry. added_at comes from the store row's
			// created_at; started_at is claimed_at OR the earliest
			// task.sent event; duration is doneAt-startedAt when both
			// known. All best-effort — a task the store never saw (very
			// short-lived tasks that get created + marked [x] in the
			// same rescan) skips the meta line and reduces to the
			// legacy one-line form.
			var createdAt, startedAt, duration string
			if storeTask, err := m.Store.GetTask(ctx, t.ID); err == nil {
				if !storeTask.CreatedAt.IsZero() {
					createdAt = storeTask.CreatedAt.Local().Format("2006-01-02 15:04:05")
				}
				if storeTask.ClaimedAt != nil && !storeTask.ClaimedAt.IsZero() {
					startedAt = storeTask.ClaimedAt.Local().Format("2006-01-02 15:04:05")
				}
			}
			if startedAt == "" {
				if firstSent := m.firstTaskSent(ctx, proj.ID, t.ID); !firstSent.IsZero() {
					startedAt = firstSent.Local().Format("2006-01-02 15:04:05")
				}
			}
			if startedAt != "" {
				if start, err := time.ParseInLocation("2006-01-02 15:04:05", startedAt, time.Local); err == nil {
					if done, err := time.ParseInLocation("2006-01-02 15:04:05", doneAt, time.Local); err == nil {
						if d := done.Sub(start); d > 0 {
							duration = humanDuration(d)
						}
					}
				}
			}
			newCompleted = backlog.PrependCompletion(newCompleted, backlog.CompletionInput{
				ID: t.ID, Title: t.Title, Priority: t.Priority,
				Category: t.Category, DoneAt: doneAt,
				Body:      t.Body,
				CreatedAt: createdAt,
				StartedAt: startedAt,
				Duration:  duration,
			})
		}
		if newCompleted != completedContent {
			if err := m.writeSuppressed(completedPath, []byte(newCompleted)); err != nil {
				return nil, fmt.Errorf("write %s: %w", completedPath, err)
			}
			completedContent = newCompleted
		}
		// Remove swept lines from backlog.md.
		newBacklog := backlog.RemoveTasksByIDs(backlogContent, backlogTasks, doneIDs)
		if newBacklog != backlogContent {
			if err := m.writeSuppressed(backlogPath, []byte(newBacklog)); err != nil {
				return nil, fmt.Errorf("write %s: %w", backlogPath, err)
			}
			backlogContent = newBacklog
			backlogTasks = backlog.ParseFile(backlogContent)
		}
	}

	// ---- Parse completedlog.md + dropped.md; merge into store view ----
	completedTasks := backlog.ParseFile(completedContent)
	droppedTasks := backlog.ParseFile(droppedContent)

	storeTasks := make([]store.Task, 0, len(backlogTasks)+len(completedTasks)+len(droppedTasks))
	for _, t := range backlogTasks {
		storeTasks = append(storeTasks, toStoreTask(t, proj.ID, "backlog.md"))
	}
	// Dedupe: backlog wins over completedlog wins over dropped. If the user
	// pulled a task back from dropped.md into backlog.md (or from
	// completedlog.md), the active row is authoritative.
	seen := map[string]bool{}
	for _, t := range storeTasks {
		seen[t.ID] = true
	}
	for _, t := range completedTasks {
		if seen[t.ID] {
			continue
		}
		storeTasks = append(storeTasks, toStoreTask(t, proj.ID, "completedlog.md"))
		seen[t.ID] = true
	}
	for _, t := range droppedTasks {
		if seen[t.ID] {
			continue
		}
		// Force status=dropped so downstream queries can filter cleanly even
		// if someone hand-edited the checkbox marker.
		st := toStoreTask(t, proj.ID, "dropped.md")
		st.Status = store.TaskDropped
		storeTasks = append(storeTasks, st)
		seen[t.ID] = true
	}
	// Derive blocked status from [blocked-by:xxxx] tags. A pending task
	// whose ANY blocker is not yet 'done' gets flipped to 'blocked'.
	// Done + dropped stay as-is (blocked→done is a legit terminal state
	// and dropped is out of scope). The lookup is over the union of
	// backlog + completedlog + dropped (via `seen`), so cross-file
	// dependencies work (e.g., a pending task blocked by a completed one).
	statusByID := map[string]store.TaskStatus{}
	for _, t := range storeTasks {
		statusByID[t.ID] = t.Status
	}
	for i := range storeTasks {
		if storeTasks[i].Status != store.TaskPending {
			continue
		}
		for _, dep := range storeTasks[i].BlockedBy {
			if statusByID[dep] != store.TaskDone {
				storeTasks[i].Status = store.TaskBlocked
				break
			}
		}
	}

	if err := m.Store.UpsertTasks(ctx, proj.ID, storeTasks); err != nil {
		return nil, err
	}

	// Structured event so downstream stats (task velocity, activity) can
	// count sweeps + completions. Only emit when something interesting
	// changed to avoid spamming events on empty rescans.
	if len(doneIDs) > 0 || len(idEdits) > 0 {
		_ = m.Store.InsertEvent(ctx, proj.ID, "", "rescan.completed", map[string]any{
			"tasks_total": len(storeTasks),
			"tasks_swept": len(doneIDs),
			"ids_minted":  len(idEdits),
		})
	}

	// Next-task suggestion. Fires when a task genuinely transitioned from
	// pending/active into done (not on boot for pre-existing done rows).
	// Only one flag per rescan even if several tasks completed — the
	// attention manager's aggregation coalesces duplicates anyway, but
	// picking the highest-priority "just done" as the anchor gives the
	// notification a specific completion title.
	if m.Attention != nil && len(doneIDs) > 0 {
		var anchor *backlog.Task
		for i := range sweptTasks {
			t := &sweptTasks[i]
			prev := priorStatus[t.ID]
			if prev != "" && prev != store.TaskDone {
				if anchor == nil || t.Priority > anchor.Priority {
					anchor = t
				}
			}
		}
		if anchor != nil {
			// Pick the top pending task (already sorted by source_line in ListTasks).
			pending, err := m.Store.ListTasks(ctx, store.TaskFilter{
				ProjectID: proj.ID, Status: store.TaskPending,
			})
			if err == nil && len(pending) > 0 {
				next := pickNextSuggestion(pending)
				body := fmt.Sprintf("Just finished '%s'. Suggested next: '%s' (id:%s).",
					anchor.Title, next.Title, next.ID)
				_, _ = m.Attention.Raise(ctx, attention.RaiseOpts{
					ProjectID:   proj.ID,
					Kind:        store.FlagKindNextTask,
					Urgency:     store.UrgencyAttention,
					Question:    body,
					SuggestedID: next.ID,
				})
			}
		}
	}

	// Return combined for callers that care about count.
	all := append([]backlog.Task{}, backlogTasks...)
	all = append(all, completedTasks...)
	all = append(all, droppedTasks...)
	return all, nil
}

// pickNextSuggestion returns the top-priority pending task from a list
// already ordered by priority DESC, source_line ASC (as ListTasks does).
// Kept as a separate function so unit tests can pin down the tie-break.
func pickNextSuggestion(pending []store.Task) store.Task {
	best := pending[0]
	for _, t := range pending[1:] {
		if t.Priority > best.Priority {
			best = t
		}
	}
	return best
}

// readOrEmpty reads a file, treating missing files as an empty string. Any
// other read error is surfaced.
func readOrEmpty(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return string(b), nil
}

// writeSuppressed writes a file after registering its expected content hash
// with the fswatch watcher, so the resulting fsnotify event is dropped.
func (m *Manager) writeSuppressed(path string, data []byte) error {
	if m.Watcher != nil {
		m.Watcher.SuppressNext(path, sha256Hex(data))
	}
	return os.WriteFile(path, data, 0o644)
}

// BacklogTask returns the parsed backlog.md entry for taskID — the store
// row omits parser-only fields such as the [env:]/[workflow:] tags.
func (m *Manager) BacklogTask(ctx context.Context, taskID string) (backlog.Task, error) {
	t, err := m.Store.GetTask(ctx, taskID)
	if err != nil {
		return backlog.Task{}, err
	}
	proj, err := m.Store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return backlog.Task{}, err
	}
	src := t.SourceFile
	if src == "" {
		src = "backlog.md"
	}
	content, err := readOrEmpty(filepath.Join(proj.Path, src))
	if err != nil {
		return backlog.Task{}, err
	}
	for _, bt := range backlog.ParseFile(content) {
		if bt.ID == taskID {
			return bt, nil
		}
	}
	return backlog.Task{}, fmt.Errorf("task %s not found in %s", taskID, src)
}

// AppendTaskBodyLine appends one indented line to a backlog.md task's
// body without re-rendering its checkbox line (idempotent). Used by cloud
// dispatch to write back the PR link.
func (m *Manager) AppendTaskBodyLine(ctx context.Context, taskID, line string) error {
	t, err := m.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t.SourceFile != "backlog.md" {
		return fmt.Errorf("task %s lives in %s; only backlog.md items are editable", taskID, t.SourceFile)
	}
	proj, err := m.Store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return err
	}
	path := filepath.Join(proj.Path, "backlog.md")
	content, err := readOrEmpty(path)
	if err != nil {
		return err
	}
	out, err := backlog.AppendBodyLine(content, backlog.ParseFile(content), taskID, line)
	if err != nil {
		return err
	}
	if out == content {
		return nil
	}
	m.snapshotBefore(proj.ID, "task.update")
	if err := m.writeSuppressed(path, []byte(out)); err != nil {
		return err
	}
	_, err = m.Rescan(ctx, proj.ID)
	return err
}

// MarkTaskDone flips a backlog.md task's checkbox to [x] (stamping the
// done date) and rescans, which runs the normal completedlog.md sweep.
// No-op for tasks that are already done or not in backlog.md.
func (m *Manager) MarkTaskDone(ctx context.Context, taskID string) error {
	t, err := m.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t.SourceFile != "backlog.md" || t.Status == store.TaskDone {
		return nil
	}
	proj, err := m.Store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return err
	}
	path := filepath.Join(proj.Path, "backlog.md")
	content, err := readOrEmpty(path)
	if err != nil {
		return err
	}
	var target *backlog.Task
	tasks := backlog.ParseFile(content)
	for i := range tasks {
		if tasks[i].ID == taskID {
			target = &tasks[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("task %s not found in backlog.md", taskID)
	}
	edit, err := backlog.MarkDone(target.RawLine, time.Now().Format("2006-01-02"))
	if err != nil {
		return err
	}
	edit.LineNum = target.LineNum
	m.snapshotBefore(proj.ID, "task.update")
	if err := m.writeSuppressed(path, []byte(backlog.Rewrite(content, []backlog.LineEdit{edit}))); err != nil {
		return err
	}
	_, err = m.Rescan(ctx, proj.ID)
	return err
}

func toStoreTask(t backlog.Task, projectID, sourceFile string) store.Task {
	s := store.Task{
		ID:                t.ID,
		ProjectID:         projectID,
		Title:             t.Title,
		Body:              t.Body,
		SourceFile:        sourceFile,
		SourceLineHash:    backlog.LineHash(t.RawLine),
		SourceLine:        t.LineNum,
		Status:            store.TaskStatus(t.Status),
		Priority:          t.Priority,
		Category:          t.Category,
		RequiredResources: t.RequiredResources,
		Blocks:            t.Blocks,
		BlockedBy:         t.BlockedBy,
	}
	if t.Due != "" {
		d := t.Due
		s.Due = &d
	}
	if t.CompletedAt != "" {
		if v, err := time.Parse("2006-01-02", t.CompletedAt); err == nil {
			s.CompletedAt = &v
		} else if v, err := time.Parse("2006-01-02 15:04:05", t.CompletedAt); err == nil {
			s.CompletedAt = &v
		} else if v, err := time.Parse("2006-01-02 15:04", t.CompletedAt); err == nil {
			// Legacy minute-precision entries — kept for backward
			// compat with completedlog.md files written pre-1c88.
			s.CompletedAt = &v
		}
	}
	return s
}

func readYAML(path string, out any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(b, out)
}

func writeYAML(path string, in any) error {
	b, err := yaml.Marshal(in)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
