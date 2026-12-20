package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/geekychris/chief/internal/cloudstack"
	"github.com/geekychris/chief/internal/gitshim"
	"github.com/geekychris/chief/internal/project"
	"github.com/geekychris/chief/internal/store"
)

// ClientFactory returns a client for a named endpoint ("" = default).
type ClientFactory func(ctx context.Context, endpoint string) (*cloudstack.Client, error)

// PRInfo is what PR detection reports for a branch.
type PRInfo struct {
	URL   string `json:"url"`
	State string `json:"state"` // OPEN | CLOSED | MERGED ("" = no PR)
}

// PRLookup finds the PR whose head is branch, run in the local repo dir.
type PRLookup func(ctx context.Context, repoDir, branch string) (PRInfo, error)

// GhPRLookup shells `gh pr list --head <branch> --state all --json url,state`.
func GhPRLookup(ctx context.Context, repoDir, branch string) (PRInfo, error) {
	if _, err := exec.LookPath("gh"); err != nil {
		return PRInfo{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "gh", "pr", "list", "--head", branch, "--state", "all",
		"--json", "url,state", "--limit", "5")
	cmd.Dir = repoDir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return PRInfo{}, fmt.Errorf("gh pr list: %w (%s)", err, strings.TrimSpace(errb.String()))
	}
	var prs []PRInfo
	if err := json.Unmarshal(out.Bytes(), &prs); err != nil {
		return PRInfo{}, err
	}
	return pickPR(prs), nil
}

// pickPR prefers MERGED, then OPEN, then CLOSED.
func pickPR(prs []PRInfo) PRInfo {
	rank := map[string]int{"MERGED": 3, "OPEN": 2, "CLOSED": 1}
	var best PRInfo
	for _, p := range prs {
		if rank[strings.ToUpper(p.State)] > rank[strings.ToUpper(best.State)] {
			best = p
		}
	}
	best.State = strings.ToUpper(best.State)
	return best
}

// Plan is a confirmed dispatch: what to run and in which environment.
type Plan struct {
	TaskID     string         `json:"task_id"`
	Endpoint   string         `json:"endpoint,omitempty"`
	Mode       string         `json:"mode"`
	Workflow   string         `json:"workflow,omitempty"`
	Version    string         `json:"version,omitempty"`
	Digest     string         `json:"digest,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty"`
	AddPacks   []string       `json:"add_packs,omitempty"`
	Bundle     string         `json:"bundle,omitempty"`
	Extra      string         `json:"extra,omitempty"` // extra instruction appended to the prompt
	// Env, when set, is the complete environment for this dispatch and
	// replaces the project's cloud.recipe: Base (empty = the recipe's base),
	// Packs (the full pack list) and Bundle (empty = none). AddPacks and the
	// Bundle field above still layer on top, so a suggestion's extras are
	// not lost when a client edits the environment.
	Env *Env `json:"env,omitempty"`
}

// Env is an explicit dispatch environment (see Plan.Env).
type Env struct {
	Base   string   `json:"base,omitempty"`
	Packs  []string `json:"packs"`
	Bundle string   `json:"bundle,omitempty"`
}

// Recipe converts the env to the project.yaml shape.
func (e Env) Recipe() project.CloudRecipe {
	return project.CloudRecipe{Base: e.Base, Packs: append([]string(nil), e.Packs...), Bundle: e.Bundle}
}

// EffectiveEnv is the environment a plan composes against recipe: the
// plan's explicit Env when set, else the recipe plus the plan's AddPacks
// and Bundle. It is what BuildManifest uses, flattened for display/editing.
func EffectiveEnv(recipe project.CloudRecipe, plan Plan) Env {
	e := Env{Base: recipe.Base, Packs: append([]string{}, recipe.Packs...), Bundle: recipe.Bundle}
	if plan.Env != nil {
		e.Packs = append([]string{}, plan.Env.Packs...)
		e.Bundle = plan.Env.Bundle
		if plan.Env.Base != "" {
			e.Base = plan.Env.Base
		}
	}
	if plan.Bundle != "" {
		e.Bundle = plan.Bundle
	}
	for _, p := range plan.AddPacks {
		e.Packs = appendUnique(e.Packs, p)
	}
	return e
}

// Runner executes and tracks cloud dispatches.
type Runner struct {
	Store    *store.Store
	Projects *project.Manager
	Clients  ClientFactory
	PRLookup PRLookup
	// ReadyTimeout bounds waiting for a workspace to become READY
	// (default 20m — the first build of a recipe image is slow).
	ReadyTimeout time.Duration
	// WaitEvery is the readiness poll cadence (default 5s).
	WaitEvery time.Duration
	// OnTransition, when set, is called whenever a dispatch's lights
	// change (old → new) — chiefd wires attention flags here.
	OnTransition func(d store.Dispatch, before, after Lights)
	// ArchiveOnMerge archives (true) or suspends (false) the workspace
	// when the PR merges.
	ArchiveOnMerge bool

	mu       sync.Mutex
	inflight map[string]bool // task ids whose execute goroutine is running
}

// ErrNotConfigured means the project lacks cloud configuration.
var ErrNotConfigured = errors.New("project has no cloud configuration")

func (r *Runner) readyTimeout() time.Duration {
	if r.ReadyTimeout > 0 {
		return r.ReadyTimeout
	}
	return 20 * time.Minute
}

func (r *Runner) waitEvery() time.Duration {
	if r.WaitEvery > 0 {
		return r.WaitEvery
	}
	return 5 * time.Second
}

func (r *Runner) setInflight(id string, on bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inflight == nil {
		r.inflight = map[string]bool{}
	}
	if on && r.inflight[id] {
		return false
	}
	if on {
		r.inflight[id] = true
	} else {
		delete(r.inflight, id)
	}
	return true
}

// Inflight reports whether a dispatch is still being executed.
func (r *Runner) Inflight(taskID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inflight[taskID]
}

// Start validates the plan, records the dispatch (stage queued) and
// executes it in the background. Returns the recorded row immediately.
func (r *Runner) Start(ctx context.Context, plan Plan) (store.Dispatch, error) {
	t, err := r.Store.GetTask(ctx, plan.TaskID)
	if err != nil {
		return store.Dispatch{}, err
	}
	if t.Status == store.TaskDone || t.Status == store.TaskDropped {
		return store.Dispatch{}, fmt.Errorf("task %s is %s", t.ID, t.Status)
	}
	if existing, err := r.Store.GetDispatch(ctx, t.ID); err == nil && existing.Active() && existing.Error == "" {
		return store.Dispatch{}, fmt.Errorf("task %s is already dispatched (workspace %s, stage %s); `chief dispatch cancel %s` first", t.ID, existing.WorkspaceID, existing.Stage, t.ID)
	}
	pf, err := r.Projects.ReadYAML(ctx, t.ProjectID)
	if err != nil {
		return store.Dispatch{}, err
	}
	cc := pf.Cloud
	if cc.ProjectID == "" || cc.RepoURL == "" {
		return store.Dispatch{}, fmt.Errorf("%w: set cloud.project_id and cloud.repo_url in .chief/project.yaml (or run `chief cloud setup`)", ErrNotConfigured)
	}
	if cc.Recipe.IsZero() && plan.Bundle == "" && (plan.Env == nil || plan.Env.Recipe().IsZero()) {
		return store.Dispatch{}, fmt.Errorf("%w: no cloud.recipe — run `chief cloud setup <project>` first", ErrNotConfigured)
	}
	endpoint := plan.Endpoint
	if endpoint == "" {
		endpoint = cc.Endpoint
	}
	if plan.Mode == "" {
		plan.Mode = ModeInteractive
	}
	if plan.Mode == ModeWorkflow && plan.Workflow == "" {
		return store.Dispatch{}, errors.New("workflow mode needs a workflow name")
	}
	if !r.setInflight(t.ID, true) {
		return store.Dispatch{}, fmt.Errorf("task %s is already being dispatched", t.ID)
	}
	lights := NewLights()
	lights.Set(LightQueued, Active)
	d := store.Dispatch{
		TaskID: t.ID, ProjectID: t.ProjectID, Endpoint: endpoint, CSProjectID: cc.ProjectID,
		Mode: plan.Mode, WorkflowName: plan.Workflow, WorkflowVersion: plan.Version,
		WorkflowDigest: plan.Digest, Parameters: plan.Parameters,
		Branch: gitshim.BranchName(t.ID, t.Title),
		Stage:  LightQueued, Lights: lights,
	}
	if err := r.Store.UpsertDispatch(ctx, d); err != nil {
		r.setInflight(t.ID, false)
		return store.Dispatch{}, err
	}
	_ = r.Store.InsertEvent(ctx, t.ProjectID, "", "dispatch.started", map[string]any{
		"task_id": t.ID, "endpoint": endpoint, "mode": plan.Mode, "workflow": plan.Workflow,
	})
	go func() {
		defer r.setInflight(t.ID, false)
		bg, cancel := context.WithTimeout(context.Background(), r.readyTimeout()+5*time.Minute)
		defer cancel()
		if err := r.execute(bg, d, t, pf, plan); err != nil {
			slog.Warn("dispatch failed", "task", t.ID, "err", err)
		}
	}()
	return d, nil
}

// fail records an error on the dispatch and lights the stage red.
func (r *Runner) fail(ctx context.Context, d *store.Dispatch, light string, err error) error {
	before := Lights(d.Lights).Clone()
	l := Lights(d.Lights)
	l.Set(light, Failed)
	d.Lights = l
	d.Stage = l.Stage()
	d.Error = err.Error()
	_ = r.Store.UpsertDispatch(ctx, *d)
	r.transition(*d, before, l)
	_ = r.Store.InsertEvent(ctx, d.ProjectID, "", "dispatch.failed", map[string]any{
		"task_id": d.TaskID, "stage": light, "error": err.Error(),
	})
	return err
}

func (r *Runner) save(ctx context.Context, d *store.Dispatch, before Lights) {
	l := Lights(d.Lights)
	d.Stage = l.Stage()
	if err := r.Store.UpsertDispatch(ctx, *d); err != nil {
		slog.Warn("dispatch save", "task", d.TaskID, "err", err)
	}
	r.transition(*d, before, l)
}

func (r *Runner) transition(d store.Dispatch, before, after Lights) {
	if r.OnTransition != nil && !before.Equal(after) {
		r.OnTransition(d, before, after)
	}
}

// BuildManifest composes the workspace manifest for a ticket.
func BuildManifest(t store.Task, projectName string, cc project.CloudCfg, plan Plan, endpoint, branch string) cloudstack.Manifest {
	base := cc.Recipe.Base
	caps := append([]string(nil), cc.Recipe.Packs...)
	bundle := cc.Recipe.Bundle
	if plan.Env != nil {
		caps = append([]string(nil), plan.Env.Packs...)
		bundle = plan.Env.Bundle
		if plan.Env.Base != "" {
			base = plan.Env.Base
		}
	}
	if plan.Bundle != "" {
		bundle = plan.Bundle
	}
	if bundle != "" {
		// Bundles ride in capabilities; cloud_stack expands them into packs.
		caps = appendUnique(caps, bundle)
	}
	for _, p := range plan.AddPacks {
		caps = appendUnique(caps, p)
	}
	baseBranch := nz(cc.BaseBranch, "main")
	labels := map[string]string{
		"chief.task":     t.ID,
		"chief.project":  labelValue(projectName),
		"chief.endpoint": labelValue(endpoint),
	}
	return cloudstack.Manifest{
		APIVersion: cloudstack.ManifestAPIVersion,
		Kind:       cloudstack.ManifestKind,
		Metadata: cloudstack.ManifestMeta{
			Name:        WorkspaceName(t.ID, t.Title),
			Description: fmt.Sprintf("chief task %s: %s", t.ID, t.Title),
			Labels:      labels,
		},
		Spec: cloudstack.ManifestSpec{
			Repositories: []cloudstack.ManifestRepository{{
				URL: cc.RepoURL, Ref: baseBranch, Path: "/workspace/" + repoName(cc.RepoURL),
			}},
			Environment: cloudstack.ManifestEnvironment{Base: base, Capabilities: caps},
			Env: map[string]string{
				"CLAUDE_USE_HOST_TOKEN": "1",
				"GITHUB_USE_HOST_TOKEN": "1",
				"CHIEF_TASK_ID":         t.ID,
				"CHIEF_BRANCH":          branch,
				"CHIEF_BASE_BRANCH":     baseBranch,
			},
		},
		Labels: labels,
	}
}

var nonSlugRE = regexp.MustCompile(`[^a-z0-9-]+`)

// WorkspaceName is the cloud_stack slug for a ticket's workspace:
// "chief-<id>-<slug>", lowercase, ≤ 63 chars, matching
// [a-z][a-z0-9-]{1,63}.
func WorkspaceName(taskID, title string) string {
	br := strings.TrimPrefix(gitshim.BranchName(taskID, title), "chief/")
	s := "chief-" + nonSlugRE.ReplaceAllString(strings.ToLower(br), "-")
	s = strings.Trim(s, "-")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}

// AttemptName suffixes a workspace slug with "-<n>", trimming so the result
// still fits the 63-char limit.
func AttemptName(base string, n int) string {
	suffix := fmt.Sprintf("-%d", n)
	if len(base)+len(suffix) > 63 {
		base = strings.TrimRight(base[:63-len(suffix)], "-")
	}
	return base + suffix
}

func labelValue(s string) string {
	if len(s) > 63 {
		return s[:63]
	}
	return s
}

func repoName(u string) string {
	u = strings.TrimSuffix(strings.TrimRight(u, "/"), ".git")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	if u == "" {
		return "repo"
	}
	return u
}

// execute is the background half of Start.
func (r *Runner) execute(ctx context.Context, d store.Dispatch, t store.Task, pf project.ProjectFile, plan Plan) error {
	before := Lights(d.Lights).Clone()
	l := Lights(d.Lights)
	l.Set(LightQueued, Done)
	l.Set(LightEnv, Active)
	d.Lights = l
	r.save(ctx, &d, before)

	client, err := r.Clients(ctx, d.Endpoint)
	if err != nil {
		return r.fail(ctx, &d, LightEnv, err)
	}
	proj, _ := r.Store.GetProject(ctx, t.ProjectID)
	m := BuildManifest(t, proj.Name, pf.Cloud, plan, client.Name, d.Branch)
	res, err := client.CreateWorkspaceFromRecipe(ctx, pf.Cloud.ProjectID, m)
	// A re-dispatch collides with the slug of the ticket's earlier (archived)
	// workspace; slugs are unique per project for good, so take the next free
	// "-2", "-3", … rather than failing.
	base := m.Metadata.Name
	for attempt := 2; err != nil && cloudstack.IsConflict(err) && attempt <= 9; attempt++ {
		m.Metadata.Name = AttemptName(base, attempt)
		res, err = client.CreateWorkspaceFromRecipe(ctx, pf.Cloud.ProjectID, m)
	}
	if err != nil {
		return r.fail(ctx, &d, LightEnv, err)
	}
	before = l.Clone()
	d.WorkspaceID = res.Workspace.ID
	d.RuntimeID = res.Runtime.ID
	l.Set(LightEnv, Done)
	l.Set(LightProvision, Active)
	r.save(ctx, &d, before)

	// Wait for READY.
	deadline := time.Now().Add(r.readyTimeout())
	for {
		ws, err := client.GetWorkspace(ctx, d.WorkspaceID)
		if err == nil {
			if ws.State == cloudstack.WorkspaceReady {
				break
			}
			if ws.State == cloudstack.WorkspaceError || ws.State == cloudstack.WorkspaceDeleted {
				msg := "workspace entered " + ws.State
				if rts, err := client.Runtimes(ctx, d.WorkspaceID); err == nil {
					for _, rt := range rts {
						if rt.ErrorMessage != "" {
							msg += ": " + rt.ErrorMessage
						}
					}
				}
				return r.fail(ctx, &d, LightProvision, errors.New(msg))
			}
		}
		if time.Now().After(deadline) {
			return r.fail(ctx, &d, LightProvision, fmt.Errorf("workspace %s not READY after %s", d.WorkspaceID, r.readyTimeout()))
		}
		select {
		case <-ctx.Done():
			return r.fail(ctx, &d, LightProvision, ctx.Err())
		case <-time.After(r.waitEvery()):
		}
	}
	before = l.Clone()
	l.Set(LightProvision, Done)

	if d.Mode == ModeInteractive {
		prompt := RenderCloudPrompt(t, proj.Name, d.Branch, pf.Cloud.BaseBranch, plan.Extra)
		sv, err := client.CreateSession(ctx, d.WorkspaceID, cloudstack.CreateSessionRequest{
			Name: "chief-claude-" + t.ID, Kind: cloudstack.SessionKindAgent,
			Prompts: []string{prompt}, Gate: "immediate",
		})
		if err != nil {
			return r.fail(ctx, &d, LightLogin, err)
		}
		d.ClaudeSessionID = sv.Session.ID
		applySessionState(l, sv.State())
	} else {
		params := map[string]any{}
		for k, v := range plan.Parameters {
			params[k] = fillWorkspace(v, d.WorkspaceID)
		}
		run, err := client.StartRun(ctx, cloudstack.StartRunRequest{
			Name: plan.Workflow, Version: plan.Version, Parameters: params,
			Labels: map[string]string{"chief.task": t.ID, "chief.endpoint": client.Name},
		})
		if err != nil {
			return r.fail(ctx, &d, LightPlan, err)
		}
		d.RunID = run.ID
		d.Parameters = params
		l.Set(LightLogin, Done) // workflow agents authenticate via host tokens
	}
	d.Error = ""
	r.save(ctx, &d, before)
	_ = r.Store.InsertEvent(ctx, d.ProjectID, "", "dispatch.running", map[string]any{
		"task_id": d.TaskID, "workspace": d.WorkspaceID, "session": d.ClaudeSessionID, "run": d.RunID,
	})
	return nil
}

// applySessionState maps a claude session state onto the login/implement
// lights.
func applySessionState(l Lights, state string) {
	switch state {
	case cloudstack.SessionAwaitingLogin:
		l.Set(LightLogin, Waiting)
		// Nothing is being worked while Claude can't authenticate — a session
		// that looked healthy until its first 401 must not keep "plan" lit.
		for _, n := range []string{LightPlan, LightImplement, LightTest, LightReview, LightPR} {
			if l.Get(n) == Active {
				l.Set(n, Off)
			}
		}
	case cloudstack.SessionAuthFailed:
		l.Set(LightLogin, Failed)
	case cloudstack.SessionFailed:
		if l.Get(LightLogin) != Done {
			l.Set(LightLogin, Failed)
		}
	case cloudstack.SessionPending:
		if l.Get(LightLogin) == Off {
			l.Set(LightLogin, Active)
		}
	case cloudstack.SessionRunning, cloudstack.SessionReady, cloudstack.SessionWaitingInput, cloudstack.SessionCompleted:
		if s := l.Get(LightLogin); s != Done {
			l.Set(LightLogin, Done)
		}
		// Claude is working; until it reports a stage, call it planning.
		working := false
		for _, n := range []string{LightPlan, LightImplement, LightTest, LightReview, LightPR} {
			if l.Get(n) != Off {
				working = true
			}
		}
		if !working {
			l.Set(LightPlan, Active)
		}
	}
}

// ---------- polling ----------

// Run polls every interval until ctx is cancelled.
func (r *Runner) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 20 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.PollOnce(ctx)
		}
	}
}

// PollOnce refreshes every active dispatch that is not mid-execution.
func (r *Runner) PollOnce(ctx context.Context) {
	ds, err := r.Store.ListDispatches(ctx, true)
	if err != nil {
		slog.Warn("dispatch poll: list", "err", err)
		return
	}
	for _, d := range ds {
		if r.Inflight(d.TaskID) || d.WorkspaceID == "" {
			continue
		}
		if err := r.Refresh(ctx, d); err != nil {
			slog.Debug("dispatch refresh", "task", d.TaskID, "err", err)
		}
	}
}

// Refresh updates one dispatch from cloud_stack + GitHub.
func (r *Runner) Refresh(ctx context.Context, d store.Dispatch) error {
	before := Lights(d.Lights).Clone()
	l := Lights(d.Lights).Clone()
	if len(l) == 0 {
		l = NewLights()
	}
	d.Lights = l
	client, err := r.Clients(ctx, d.Endpoint)
	if err != nil {
		return err
	}

	if ws, err := client.GetWorkspace(ctx, d.WorkspaceID); err == nil {
		switch ws.State {
		case cloudstack.WorkspaceError:
			l.Set(LightProvision, Failed)
		case cloudstack.WorkspaceReady:
			if l.Get(LightProvision) != Done {
				l.Set(LightProvision, Done)
			}
		}
	} else if cloudstack.IsNotFound(err) {
		d.Error = "workspace " + d.WorkspaceID + " no longer exists"
	}

	if d.ClaudeSessionID != "" {
		if sv, err := client.GetSession(ctx, d.ClaudeSessionID); err == nil {
			applySessionState(l, sv.State())
		}
		if d.Mode == ModeInteractive {
			if tr, err := client.SessionTranscript(ctx, d.ClaudeSessionID, int64(d.LastEventSeq)); err == nil {
				if st := LastStageMarker(tr.Data); st != "" {
					l.ApplyStageMarker(st)
				}
				if tr.NextOffset > int64(d.LastEventSeq) {
					d.LastEventSeq = int(tr.NextOffset)
				}
			}
		}
	}

	if d.RunID != "" {
		if snap, err := client.GetRun(ctx, d.RunID); err == nil {
			nodes := make([]NodeView, 0, len(snap.Nodes))
			for _, n := range snap.Nodes {
				nodes = append(nodes, NodeView{LogicalID: n.Logical, Kind: n.Kind, State: n.State})
			}
			l.ApplyNodes(nodes)
			// An open human task waits on the light of its node.
			for _, ht := range snap.HumanTasks {
				if ht.State != "open" {
					continue
				}
				for _, n := range snap.Nodes {
					if n.ID == ht.NodeInstanceID {
						if light := LightForNode(n.Logical, n.Kind); light != "" {
							l.Set(light, Waiting)
						}
						if ht.SessionID != "" && d.ClaudeSessionID == "" {
							d.ClaudeSessionID = ht.SessionID
						}
					}
				}
			}
			switch snap.Run.State {
			case cloudstack.RunFailed, cloudstack.RunCancelled:
				if !l.AnyState(Failed) {
					l.Set(l.Stage(), Failed)
				}
				if snap.Run.Error != "" {
					d.Error = snap.Run.Error
				}
			case cloudstack.RunSucceeded:
				l.CompleteBefore(LightPR)
			}
		}
		if _, cursor, err := client.RunEvents(ctx, d.RunID, d.LastEventSeq); err == nil {
			d.LastEventSeq = cursor
		}
	}

	merged := false
	if d.Branch != "" && r.PRLookup != nil {
		if proj, err := r.Store.GetProject(ctx, d.ProjectID); err == nil {
			if pr, err := r.PRLookup(ctx, proj.Path, d.Branch); err == nil && pr.URL != "" {
				if d.PRURL == "" && r.Projects != nil {
					if err := r.Projects.AppendTaskBodyLine(ctx, d.TaskID, "- PR: "+pr.URL); err != nil {
						slog.Debug("dispatch: write PR link", "task", d.TaskID, "err", err)
					}
				}
				d.PRURL, d.PRState = pr.URL, pr.State
				l.CompleteBefore(LightPR)
				switch pr.State {
				case "MERGED":
					l.Set(LightPR, Done)
					l.Set(LightMerged, Done)
					merged = true
				case "CLOSED":
					l.Set(LightPR, Failed)
				default:
					l.Set(LightPR, Done)
					l.Set(LightMerged, Active)
				}
			}
		}
	}

	if merged {
		if r.Projects != nil {
			if err := r.Projects.MarkTaskDone(ctx, d.TaskID); err != nil {
				slog.Warn("dispatch: mark done", "task", d.TaskID, "err", err)
			}
		}
		var lerr error
		if r.ArchiveOnMerge {
			lerr = client.ArchiveWorkspace(ctx, d.WorkspaceID)
		} else {
			lerr = client.SuspendWorkspace(ctx, d.WorkspaceID)
		}
		if lerr != nil {
			slog.Debug("dispatch: workspace lifecycle after merge", "task", d.TaskID, "err", lerr)
		}
		now := time.Now().UTC()
		d.FinishedAt = &now
		_ = r.Store.InsertEvent(ctx, d.ProjectID, "", "dispatch.merged", map[string]any{
			"task_id": d.TaskID, "pr": d.PRURL,
		})
	}
	r.save(ctx, &d, before)
	return nil
}

// Cancel stops tracking a dispatch and suspends (or archives) its workspace.
func (r *Runner) Cancel(ctx context.Context, taskID string, archive bool) (store.Dispatch, error) {
	d, err := r.Store.GetDispatch(ctx, taskID)
	if err != nil {
		return d, err
	}
	if d.WorkspaceID != "" {
		if client, err := r.Clients(ctx, d.Endpoint); err == nil {
			if archive {
				err = client.ArchiveWorkspace(ctx, d.WorkspaceID)
			} else {
				err = client.SuspendWorkspace(ctx, d.WorkspaceID)
			}
			if err != nil && !cloudstack.IsNotFound(err) {
				return d, err
			}
		}
	}
	now := time.Now().UTC()
	d.FinishedAt = &now
	if d.Error == "" {
		d.Error = "cancelled"
	}
	return d, r.Store.UpsertDispatch(ctx, d)
}

// fillWorkspace replaces the workspace placeholder wherever it appears —
// top level ({"workspaceId": …}) or nested ({"workspace": {"reuse": …}}, the
// SDLC workflows' shape).
func fillWorkspace(v any, id string) any {
	switch t := v.(type) {
	case string:
		if t == WorkspacePlaceholder {
			return id
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = fillWorkspace(x, id)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = fillWorkspace(x, id)
		}
		return out
	}
	return v
}
