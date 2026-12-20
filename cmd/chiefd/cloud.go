package main

// Cloud dispatch: tickets executed in cloud_stack workspaces. The heavy
// lifting lives in internal/dispatch (suggest, execute, poll) and
// internal/cloudstack (HTTP + attach); this file wires it to RPCs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/geekychris/chief/internal/attention"
	"github.com/geekychris/chief/internal/cloudstack"
	"github.com/geekychris/chief/internal/cmux"
	"github.com/geekychris/chief/internal/config"
	"github.com/geekychris/chief/internal/dispatch"
	"github.com/geekychris/chief/internal/gitshim"
	"github.com/geekychris/chief/internal/ipc"
	"github.com/geekychris/chief/internal/methods"
	"github.com/geekychris/chief/internal/orchestrator"
	"github.com/geekychris/chief/internal/project"
	"github.com/geekychris/chief/internal/store"
)

// cloudDeps bundles what the cloud handlers need.
type cloudDeps struct {
	st     *store.Store
	mgr    *project.Manager
	cfg    config.CloudStackConfig
	cc     *cmux.Client
	att    *attention.Manager
	runner *dispatch.Runner
	claude *orchestrator.ClaudeShell

	mu     sync.Mutex
	tokens map[string]cachedToken
}

type cachedToken struct {
	token string
	at    time.Time
}

func newCloudDeps(st *store.Store, mgr *project.Manager, cfg config.Config, cc *cmux.Client, att *attention.Manager) *cloudDeps {
	d := &cloudDeps{
		st: st, mgr: mgr, cfg: cfg.CloudStack, cc: cc, att: att,
		claude: &orchestrator.ClaudeShell{Bin: cfg.CloudStack.ClaudeBin},
		tokens: map[string]cachedToken{},
	}
	d.runner = &dispatch.Runner{
		Store: st, Projects: mgr, Clients: d.client, PRLookup: dispatch.GhPRLookup,
		OnTransition: d.onTransition,
	}
	return d
}

// client builds a cloud_stack client, caching resolved tokens for 10
// minutes so the poller doesn't shell `security` on every tick.
func (d *cloudDeps) client(ctx context.Context, endpoint string) (*cloudstack.Client, error) {
	ep, err := d.cfg.Endpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if ep.URL == "" {
		return nil, errors.New("cloud_stack endpoint " + ep.Name + " has no url")
	}
	d.mu.Lock()
	ct, ok := d.tokens[ep.Name]
	d.mu.Unlock()
	if !ok || time.Since(ct.at) > 10*time.Minute {
		tok, err := cloudstack.ResolveToken(ctx, ep)
		if err != nil {
			return nil, err
		}
		ct = cachedToken{token: tok, at: time.Now()}
		d.mu.Lock()
		d.tokens[ep.Name] = ct
		d.mu.Unlock()
	}
	return cloudstack.New(ep.Name, ep.URL, ct.token), nil
}

func (d *cloudDeps) pollInterval() time.Duration {
	if d.cfg.PollSeconds > 0 {
		return time.Duration(d.cfg.PollSeconds) * time.Second
	}
	return 20 * time.Second
}

// onTransition raises an attention flag when a dispatch starts waiting on
// the human (login, workflow gate) or fails.
func (d *cloudDeps) onTransition(disp store.Dispatch, before, after dispatch.Lights) {
	if d.att == nil {
		return
	}
	for _, n := range dispatch.LightOrder {
		was, now := before.Get(n), after.Get(n)
		if was == now {
			continue
		}
		var q string
		urg := store.UrgencyAttention
		switch {
		case now == dispatch.Waiting && n == dispatch.LightLogin:
			q = fmt.Sprintf("Cloud task %s is waiting for a Claude login — run `chief cloud open %s` and complete /login.", disp.TaskID, disp.TaskID)
		case now == dispatch.Waiting:
			q = fmt.Sprintf("Cloud task %s is waiting on you at %s — see `chief gates`.", disp.TaskID, n)
		case now == dispatch.Failed:
			q = fmt.Sprintf("Cloud task %s failed at %s: %s", disp.TaskID, n, disp.Error)
			urg = store.UrgencyUrgent
		case n == dispatch.LightMerged && now == dispatch.Done:
			q = fmt.Sprintf("Cloud task %s merged: %s", disp.TaskID, disp.PRURL)
			urg = store.UrgencyInfo
		default:
			continue
		}
		if _, err := d.att.Raise(context.Background(), attention.RaiseOpts{
			ProjectID: disp.ProjectID, Kind: store.FlagKindQuestion, Urgency: urg, Question: q,
		}); err != nil {
			slog.Debug("cloud flag raise", "err", err)
		}
	}
}

func (d *cloudDeps) register(s *ipc.Server) {
	s.Register("dispatch.suggest", d.handleSuggest)
	s.Register("dispatch.start", d.handleStart)
	s.Register("dispatch.list", d.handleList)
	s.Register("dispatch.cancel", d.handleCancel)
	s.Register("dispatch.refresh", d.handleRefresh)
	s.Register("dispatch.catalog", d.handleCatalog)
	s.Register("cloud.session", d.handleSession)
	s.Register("cloud.sessions", d.handleSessions)
	s.Register("cloud.recipe_options", d.handleRecipeOptions)
	s.Register("cloud.open", d.handleOpen)
	s.Register("cloud.send", d.handleSend)
	s.Register("cloud.setup", d.handleSetup)
	s.Register("cloud.endpoints", d.handleEndpoints)
	s.Register("cloud.credentials", d.handleCredentials)
	s.Register("gates.list", d.handleGatesList)
	s.Register("gates.respond", d.handleGatesRespond)
}

func invalid(msg string) error { return &ipc.RPCError{Code: ipc.ErrCodeInvalidArgs, Message: msg} }

// ---------- dispatch.suggest ----------

func (d *cloudDeps) handleSuggest(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.DispatchSuggestRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.TaskID == "" {
		return nil, invalid("task_id required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	t, err := d.st.GetTask(ctx, req.TaskID)
	if err != nil {
		return nil, err
	}
	proj, err := d.st.GetProject(ctx, t.ProjectID)
	if err != nil {
		return nil, err
	}
	pf, _ := d.mgr.ReadYAML(ctx, t.ProjectID)
	bt, _ := d.mgr.BacklogTask(ctx, t.ID)
	endpoint := req.Endpoint
	if endpoint == "" {
		endpoint = pf.Cloud.Endpoint
	}
	client, err := d.client(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	catalog, err := d.catalogFor(ctx, client, req.Workflow, bt.Workflow)
	if err != nil {
		return nil, err
	}
	estimate := ""
	if md, err := d.st.GetTaskMetadata(ctx, t.ID); err == nil {
		if s, ok := md["estimate_size"].(string); ok {
			estimate = s
		}
	}
	repoURL := pf.Cloud.RepoURL
	if repoURL == "" {
		repoURL = dispatch.LocalRepoURL(proj.Path)
	}
	branch := gitshim.BranchName(t.ID, t.Title)
	in := dispatch.SuggestInput{
		Task: t, ProjectName: proj.Name, RepoURL: repoURL, BaseBranch: pf.Cloud.BaseBranch, Branch: branch,
		EnvTag: bt.Env, WorkflowTag: bt.Workflow, Override: req.Workflow,
		DefaultWorkflow: pf.Cloud.DefaultWorkflow, Estimate: estimate,
		Base: pf.Cloud.Recipe.Base, Packs: pf.Cloud.Recipe.Packs, Bundle: pf.Cloud.Recipe.Bundle,
		Catalog: catalog,
	}
	// SDLC workflows take the stack profile as a parameter; fetch it only when
	// the catalog offers one that declares it.
	for _, e := range catalog {
		if _, ok := e.ParameterSpec["stack"]; ok {
			if p, err := client.StackProfile(ctx, nzs(pf.Cloud.Stack, "generic")); err == nil {
				in.Stack = p
			}
			break
		}
	}
	var claude dispatch.JSONRunner
	if _, err := exec.LookPath(nzs(d.cfg.ClaudeBin, "claude")); err == nil {
		claude = d.claude
	}
	s := dispatch.Suggest(ctx, claude, in)
	plan := dispatch.Plan{
		TaskID: t.ID, Endpoint: client.Name, Mode: s.Mode, Workflow: s.Workflow,
		Version: s.Version, Digest: s.Digest, Parameters: s.Parameters,
		AddPacks: s.Env.AddPacks, Bundle: s.Env.Bundle,
	}
	return methods.DispatchSuggestResponse{
		Task: t, ProjectName: proj.Name, Endpoint: client.Name, Branch: branch,
		Recipe: pf.Cloud.Recipe, Suggestion: s, Plan: plan, CatalogSize: len(catalog),
		Env: dispatch.EffectiveEnv(pf.Cloud.Recipe, plan),
	}, nil
}

// catalogFor fetches the ticket-tagged catalog, widening to the whole
// catalog when nothing is tagged or a requested workflow isn't tagged.
func (d *cloudDeps) catalogFor(ctx context.Context, client *cloudstack.Client, wanted ...string) ([]cloudstack.CatalogEntry, error) {
	tagged, err := client.Catalog(ctx, "ticket")
	if err != nil {
		return nil, err
	}
	need := len(tagged) == 0
	for _, w := range wanted {
		if w == "" || w == dispatch.ModeInteractive {
			continue
		}
		found := false
		for _, e := range tagged {
			if e.Name == w {
				found = true
			}
		}
		if !found {
			need = true
		}
	}
	if !need {
		return tagged, nil
	}
	all, err := client.Catalog(ctx, "")
	if err != nil {
		return tagged, nil
	}
	return all, nil
}

// ---------- dispatch.start / list / cancel / refresh ----------

func (d *cloudDeps) handleStart(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.DispatchStartRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.Plan.TaskID == "" {
		return nil, invalid("plan.task_id required")
	}
	if req.SaveEnv {
		if req.Plan.Env == nil || req.Plan.Env.Recipe().IsZero() {
			return nil, invalid("save_env needs plan.env")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := d.saveRecipe(ctx, req.Plan.TaskID, req.Plan.Env.Recipe())
		cancel()
		if err != nil {
			return nil, err
		}
	}
	disp, err := d.runner.Start(context.Background(), req.Plan)
	if err != nil {
		return nil, err
	}
	return methods.DispatchStartResponse{Dispatch: disp}, nil
}

func (d *cloudDeps) handleList(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.DispatchListRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, invalid(err.Error())
		}
	}
	rows, err := d.boardRows(context.Background(), req)
	if err != nil {
		return nil, err
	}
	return methods.DispatchListResponse{Rows: rows}, nil
}

// boardRows lists every open ticket (pending/active/blocked) plus every
// dispatch (active, or all with req.All), with lights for each.
func (d *cloudDeps) boardRows(ctx context.Context, req methods.DispatchListRequest) ([]methods.BoardRow, error) {
	projs, err := d.st.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	projByID := map[string]store.Project{}
	surface := map[string]string{}
	filterID := ""
	for _, p := range projs {
		projByID[p.ID] = p
		if req.ProjectID != "" && (p.ID == req.ProjectID || p.Name == req.ProjectID || p.Path == req.ProjectID) {
			filterID = p.ID
		}
		if pf, err := d.mgr.ReadYAML(ctx, p.ID); err == nil {
			surface[p.ID] = pf.Cmux.SurfaceID
		}
	}
	if req.ProjectID != "" && filterID == "" {
		return nil, fmt.Errorf("project %q not found", req.ProjectID)
	}
	disps, err := d.st.ListDispatches(ctx, !req.All)
	if err != nil {
		return nil, err
	}
	dispByTask := map[string]store.Dispatch{}
	for _, ds := range disps {
		dispByTask[ds.TaskID] = ds
	}
	var rows []methods.BoardRow
	seen := map[string]bool{}
	tasks, err := d.st.ListTasks(ctx, store.TaskFilter{ProjectID: filterID})
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		ds, dispatched := dispByTask[t.ID]
		open := t.Status == store.TaskPending || t.Status == store.TaskActive || t.Status == store.TaskBlocked
		if !open && !dispatched {
			continue
		}
		row := methods.BoardRow{
			TaskID: t.ID, ProjectID: t.ProjectID, ProjectName: projByID[t.ProjectID].Name,
			Title: t.Title, Status: t.Status, Priority: t.Priority,
		}
		if dispatched {
			dsCopy := ds
			row.Where, row.Dispatch, row.Lights, row.Stage = "cloud", &dsCopy, ds.Lights, ds.Stage
		} else {
			l := dispatch.NewLights()
			row.Where = "backlog"
			if t.Status == store.TaskActive {
				l.Set(dispatch.LightQueued, dispatch.Done)
				l.Set(dispatch.LightImplement, dispatch.Active)
			}
			if surface[t.ProjectID] != "" {
				row.Where = "local"
				row.LocalSurface = surface[t.ProjectID]
			}
			row.Lights, row.Stage = l, l.Stage()
		}
		seen[t.ID] = true
		rows = append(rows, row)
	}
	// Dispatches whose task row is gone (swept to completedlog).
	for _, ds := range disps {
		if seen[ds.TaskID] || (filterID != "" && ds.ProjectID != filterID) {
			continue
		}
		dsCopy := ds
		rows = append(rows, methods.BoardRow{
			TaskID: ds.TaskID, ProjectID: ds.ProjectID, ProjectName: projByID[ds.ProjectID].Name,
			Title: "(archived) " + ds.Branch, Status: store.TaskDone, Where: "cloud",
			Stage: ds.Stage, Lights: ds.Lights, Dispatch: &dsCopy,
		})
	}
	whereRank := map[string]int{"cloud": 0, "local": 1, "backlog": 2}
	sort.SliceStable(rows, func(i, j int) bool {
		if whereRank[rows[i].Where] != whereRank[rows[j].Where] {
			return whereRank[rows[i].Where] < whereRank[rows[j].Where]
		}
		if rows[i].ProjectName != rows[j].ProjectName {
			return rows[i].ProjectName < rows[j].ProjectName
		}
		return rows[i].Priority > rows[j].Priority
	})
	return rows, nil
}

func (d *cloudDeps) handleCancel(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.DispatchCancelRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.TaskID == "" {
		return nil, invalid("task_id required")
	}
	disp, err := d.runner.Cancel(context.Background(), req.TaskID, req.Archive)
	if err != nil {
		return nil, err
	}
	return methods.DispatchCancelResponse{Dispatch: disp}, nil
}

// handleRefresh polls one dispatch now (instead of waiting for the tick).
func (d *cloudDeps) handleRefresh(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudSessionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	disp, err := d.st.GetDispatch(ctx, req.TaskID)
	if err != nil {
		return nil, err
	}
	if disp.WorkspaceID != "" && !d.runner.Inflight(disp.TaskID) {
		if err := d.runner.Refresh(ctx, disp); err != nil {
			return nil, err
		}
	}
	disp, err = d.st.GetDispatch(ctx, req.TaskID)
	return methods.DispatchStartResponse{Dispatch: disp}, err
}

// ---------- cloud.session / open / send ----------

func (d *cloudDeps) dispatchFor(ctx context.Context, taskID string) (store.Dispatch, error) {
	disp, err := d.st.GetDispatch(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return disp, fmt.Errorf("task %s has not been dispatched to the cloud (`chief dispatch %s`)", taskID, taskID)
	}
	if err != nil {
		return disp, err
	}
	if disp.WorkspaceID == "" {
		return disp, fmt.Errorf("task %s has no workspace yet (stage %s)", taskID, disp.Stage)
	}
	return disp, nil
}

// resolveSession returns the session to attach to, creating the plain
// terminal session on first use (and replacing it if it ended). The
// returned view may be zero when the session lookup failed.
func (d *cloudDeps) resolveSession(ctx context.Context, taskID string, term bool) (store.Dispatch, *cloudstack.Client, string, cloudstack.SessionView, error) {
	var none cloudstack.SessionView
	disp, err := d.dispatchFor(ctx, taskID)
	if err != nil {
		return disp, nil, "", none, err
	}
	client, err := d.client(ctx, disp.Endpoint)
	if err != nil {
		return disp, nil, "", none, err
	}
	if !term {
		if disp.ClaudeSessionID == "" {
			return disp, client, "", none, fmt.Errorf("task %s has no Claude session (mode %s); use --term for a shell", taskID, disp.Mode)
		}
		sv, _ := client.GetSession(ctx, disp.ClaudeSessionID)
		return disp, client, disp.ClaudeSessionID, sv, nil
	}
	if disp.TermSessionID != "" {
		if sv, err := client.GetSession(ctx, disp.TermSessionID); err == nil {
			st := sv.State()
			if st != cloudstack.SessionCompleted && st != cloudstack.SessionFailed {
				return disp, client, disp.TermSessionID, sv, nil
			}
		}
	}
	sv, err := client.CreateSession(ctx, disp.WorkspaceID, cloudstack.CreateSessionRequest{
		Name:    fmt.Sprintf("chief-term-%s-%d", taskID, time.Now().Unix()%100000),
		Kind:    cloudstack.SessionKindShell,
		Command: []string{"bash", "-l"},
		Gate:    "immediate",
	})
	if err != nil {
		return disp, client, "", none, err
	}
	disp.TermSessionID = sv.Session.ID
	if err := d.st.UpsertDispatch(ctx, disp); err != nil {
		return disp, client, "", none, err
	}
	return disp, client, sv.Session.ID, sv, nil
}

func (d *cloudDeps) handleSession(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudSessionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.TaskID == "" {
		return nil, invalid("task_id required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if req.SessionID != "" {
		disp, err := d.dispatchFor(ctx, req.TaskID)
		if err != nil {
			return nil, err
		}
		client, err := d.client(ctx, disp.Endpoint)
		if err != nil {
			return nil, err
		}
		sv, err := client.GetSession(ctx, req.SessionID)
		if err != nil {
			return nil, err
		}
		if sv.Session.WorkspaceID != "" && sv.Session.WorkspaceID != disp.WorkspaceID {
			return nil, invalid(fmt.Sprintf("session %s does not belong to task %s's workspace", req.SessionID, req.TaskID))
		}
		return methods.CloudSessionResponse{
			Endpoint: disp.Endpoint, WorkspaceID: disp.WorkspaceID, SessionID: sv.Session.ID,
			State: sv.State(), Name: sv.Session.Name, Kind: sv.Session.Kind,
		}, nil
	}
	disp, _, sid, sv, err := d.resolveSession(ctx, req.TaskID, req.Term)
	if err != nil {
		return nil, err
	}
	return methods.CloudSessionResponse{
		Endpoint: disp.Endpoint, WorkspaceID: disp.WorkspaceID, SessionID: sid,
		State: sv.State(), Name: sv.Session.Name, Kind: sv.Session.Kind,
	}, nil
}

// handleSessions lists every session of a dispatched ticket's workspace,
// tagging the ticket's own Claude and terminal sessions.
func (d *cloudDeps) handleSessions(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudSessionsRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.TaskID == "" {
		return nil, invalid("task_id required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	disp, err := d.dispatchFor(ctx, req.TaskID)
	if err != nil {
		return nil, err
	}
	client, err := d.client(ctx, disp.Endpoint)
	if err != nil {
		return nil, err
	}
	svs, err := client.WorkspaceSessions(ctx, disp.WorkspaceID)
	if err != nil {
		return nil, err
	}
	resp := methods.CloudSessionsResponse{Endpoint: disp.Endpoint, WorkspaceID: disp.WorkspaceID, Sessions: []methods.CloudSessionRow{}}
	for _, sv := range svs {
		row := methods.CloudSessionRow{ID: sv.Session.ID, Name: sv.Session.Name, Kind: sv.Session.Kind, State: sv.State()}
		switch sv.Session.ID {
		case disp.ClaudeSessionID:
			row.Role = "claude"
		case disp.TermSessionID:
			row.Role = "term"
		}
		resp.Sessions = append(resp.Sessions, row)
	}
	return resp, nil
}

// endpointFor picks the endpoint for a catalog/recipe request: explicit
// name, else the task's or project's cloud.endpoint, else the default.
// It also returns the project's saved recipe when one was identified.
func (d *cloudDeps) endpointFor(ctx context.Context, endpoint, taskID, projectRef string) (string, *project.CloudRecipe, error) {
	projectID := ""
	if taskID != "" {
		t, err := d.st.GetTask(ctx, taskID)
		if err != nil {
			return "", nil, err
		}
		projectID = t.ProjectID
	} else if projectRef != "" {
		p, err := d.st.GetProject(ctx, projectRef)
		if err != nil {
			return "", nil, err
		}
		projectID = p.ID
	}
	if projectID == "" {
		return endpoint, nil, nil
	}
	pf, _ := d.mgr.ReadYAML(ctx, projectID)
	rec := pf.Cloud.Recipe
	if endpoint == "" {
		endpoint = pf.Cloud.Endpoint
	}
	return endpoint, &rec, nil
}

// saveRecipe writes rec as the task's project cloud.recipe.
func (d *cloudDeps) saveRecipe(ctx context.Context, taskID string, rec project.CloudRecipe) error {
	t, err := d.st.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	_, err = d.mgr.WriteYAML(ctx, t.ProjectID, func(p *project.ProjectFile) { p.Cloud.Recipe = rec })
	return err
}

// ---------- dispatch.catalog / cloud.recipe_options ----------

func (d *cloudDeps) handleCatalog(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.DispatchCatalogRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, invalid(err.Error())
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	endpoint, _, err := d.endpointFor(ctx, req.Endpoint, req.TaskID, req.Project)
	if err != nil {
		return nil, err
	}
	client, err := d.client(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	entries, err := client.Catalog(ctx, req.Tag)
	if err != nil {
		return nil, err
	}
	return methods.DispatchCatalogResponse{Endpoint: client.Name, Entries: catalogRows(entries)}, nil
}

// catalogRows converts catalog entries to picker rows: the built-in
// interactive-session first, then ticket-tagged workflows, then the rest
// (each group by name).
func catalogRows(entries []cloudstack.CatalogEntry) []methods.CatalogRow {
	rows := []methods.CatalogRow{{
		Name: dispatch.ModeInteractive, Title: "Interactive Claude session", Builtin: true, Interactive: true,
		Summary:   "A Claude Code session in the workspace, primed with the ticket; attach and steer at any time.",
		WhenToUse: "Exploratory, ambiguous or small tickets, or when you want to drive the work yourself.",
	}}
	sorted := append([]cloudstack.CatalogEntry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti, tj := sorted[i].HasTag("ticket"), sorted[j].HasTag("ticket")
		if ti != tj {
			return ti
		}
		return sorted[i].Name < sorted[j].Name
	})
	for _, e := range sorted {
		r := methods.CatalogRow{
			Name: e.Name, Version: e.Version, Parameters: e.Parameters, ParameterSpec: e.ParameterSpec,
		}
		if c := e.Catalog; c != nil {
			r.Title, r.Summary, r.WhenToUse, r.Interactive = c.Title, c.Summary, c.WhenToUse, c.Interactive
			r.Tags, r.ParameterHints, r.WorkspaceParam = c.Tags, c.ParameterHints, c.WorkspaceParam
		}
		rows = append(rows, r)
	}
	return rows
}

func (d *cloudDeps) handleRecipeOptions(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudRecipeOptionsRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, invalid(err.Error())
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	endpoint, rec, err := d.endpointFor(ctx, req.Endpoint, req.TaskID, req.Project)
	if err != nil {
		return nil, err
	}
	client, err := d.client(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	bases, err := client.ListBases(ctx)
	if err != nil {
		return nil, err
	}
	packs, err := client.ListPacks(ctx)
	if err != nil {
		return nil, err
	}
	bundles, err := client.ListBundles(ctx)
	if err != nil {
		return nil, err
	}
	return methods.CloudRecipeOptionsResponse{
		Endpoint: client.Name, Recipe: rec,
		Bases: recipeOptions(bases), Packs: recipeOptions(packs), Bundles: recipeOptions(bundles),
	}, nil
}

// recipeOptions flattens catalog items, decoding the few spec fields a
// picker shows (pack requires, bundle packs + suggested base, base extends).
func recipeOptions(items []cloudstack.CatalogItem) []methods.RecipeOption {
	out := make([]methods.RecipeOption, 0, len(items))
	for _, it := range items {
		o := methods.RecipeOption{Name: it.Metadata.Name, Description: it.Metadata.Description}
		if len(it.Spec) > 0 {
			var spec struct {
				Requires      []string `json:"requires"`
				Packs         []string `json:"packs"`
				SuggestedBase string   `json:"suggestedBase"`
				Extends       string   `json:"extends"`
			}
			if json.Unmarshal(it.Spec, &spec) == nil {
				o.Requires, o.Packs, o.SuggestedBase, o.Extends = spec.Requires, spec.Packs, spec.SuggestedBase, spec.Extends
			}
		}
		out = append(out, o)
	}
	return out
}

// chiefBinary finds the chief CLI for the attach command run inside cmux.
// The one installed next to this chiefd wins, so a daemon and its CLI are
// always the same build.
func chiefBinary() string {
	if self, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(self), "chief")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("chief"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".local", "bin", "chief")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "chief"
}

// AttachCommand is the shell command a cmux surface runs to attach.
// A relocated chiefd (CHIEF_HOME) passes its home on, so the attach talks
// to this daemon rather than the default one.
func attachCommand(bin, endpoint, sessionID string) string {
	cmd := fmt.Sprintf("%s attach --session %s --endpoint %s", shellQuote(bin), shellQuote(sessionID), shellQuote(endpoint))
	if home := os.Getenv("CHIEF_HOME"); home != "" {
		cmd = "CHIEF_HOME=" + shellQuote(home) + " " + cmd
	}
	return cmd
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '/' || r == '-' || r == '_' || r == '.' || r == ':' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (d *cloudDeps) handleOpen(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudOpenRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.TaskID == "" {
		return nil, invalid("task_id required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	disp, _, sid, _, err := d.resolveSession(ctx, req.TaskID, req.Term)
	if err != nil {
		return nil, err
	}
	proj, _ := d.st.GetProject(ctx, disp.ProjectID)
	cmd := attachCommand(chiefBinary(), disp.Endpoint, sid)
	name := fmt.Sprintf("%s #%s (cloud)", proj.Name, disp.TaskID)
	res, err := d.cc.OpenCommand(ctx, disp.CmuxWorkspace, name, proj.Path, cmd)
	if err != nil {
		return nil, err
	}
	if res.WorkspaceRef != "" && res.WorkspaceRef != disp.CmuxWorkspace {
		// Re-read: resolveSession may have stored a new term session id.
		if fresh, err := d.st.GetDispatch(ctx, disp.TaskID); err == nil {
			fresh.CmuxWorkspace = res.WorkspaceRef
			_ = d.st.UpsertDispatch(ctx, fresh)
		}
	}
	_ = d.st.InsertEvent(ctx, disp.ProjectID, "", "cloud.opened", map[string]any{
		"task_id": disp.TaskID, "session": sid, "term": req.Term, "surface": res.SurfaceRef,
	})
	return methods.CloudOpenResponse{
		Command: cmd, SurfaceRef: res.SurfaceRef, WorkspaceRef: res.WorkspaceRef,
		SessionID: sid, NewWorkspace: res.NewWorkspace,
	}, nil
}

func (d *cloudDeps) handleSend(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudSendRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.TaskID == "" || req.Text == "" {
		return nil, invalid("task_id and text required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, client, sid, _, err := d.resolveSession(ctx, req.TaskID, req.Term)
	if err != nil {
		return nil, err
	}
	if err := client.SendAndRun(ctx, sid, req.Text); err != nil {
		return nil, err
	}
	return methods.CloudSendResponse{SessionID: sid}, nil
}

// sendToCloud is task.send's cloud branch: when a task is dispatched with
// a live Claude session, the prompt goes to POST /v1/sessions/{id}/input
// instead of a cmux surface. Returns handled=false when the task is not
// dispatched (the caller falls back to cmux).
func (d *cloudDeps) sendToCloud(ctx context.Context, t store.Task, extra string) (methods.TaskSendResponse, bool, error) {
	disp, err := d.st.GetDispatch(ctx, t.ID)
	if err != nil || !disp.Active() || disp.ClaudeSessionID == "" {
		return methods.TaskSendResponse{}, false, nil
	}
	client, err := d.client(ctx, disp.Endpoint)
	if err != nil {
		return methods.TaskSendResponse{}, true, err
	}
	prompt := extra
	if prompt == "" {
		proj, _ := d.st.GetProject(ctx, t.ProjectID)
		pf, _ := d.mgr.ReadYAML(ctx, t.ProjectID)
		prompt = dispatch.RenderCloudPrompt(t, proj.Name, disp.Branch, pf.Cloud.BaseBranch, "")
	}
	if err := client.SendAndRun(ctx, disp.ClaudeSessionID, prompt); err != nil {
		return methods.TaskSendResponse{}, true, err
	}
	_ = d.st.InsertEvent(ctx, t.ProjectID, "", "task.sent",
		map[string]any{"task_id": t.ID, "cloud_session": disp.ClaudeSessionID, "endpoint": disp.Endpoint})
	return methods.TaskSendResponse{SurfaceRef: "cloud:" + disp.ClaudeSessionID, Prompt: prompt}, true, nil
}

// ---------- cloud.setup / endpoints ----------

func (d *cloudDeps) handleSetup(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudSetupRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.Project == "" {
		return nil, invalid("project required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	proj, err := d.st.GetProject(ctx, req.Project)
	if err != nil {
		return nil, err
	}
	pf, _ := d.mgr.ReadYAML(ctx, proj.ID)
	cc := pf.Cloud
	if req.Endpoint != "" {
		cc.Endpoint = req.Endpoint
	}
	if cc.Endpoint == "" {
		if ep, err := d.cfg.Endpoint(""); err == nil {
			cc.Endpoint = ep.Name
		}
	}
	if req.ProjectID != "" {
		cc.ProjectID = req.ProjectID
	}
	if req.RepoURL != "" {
		cc.RepoURL = req.RepoURL
	}
	if cc.RepoURL == "" {
		cc.RepoURL = dispatch.LocalRepoURL(proj.Path)
	}
	if req.Branch != "" {
		cc.BaseBranch = req.Branch
	}
	if req.DefaultWorkflow != "" {
		cc.DefaultWorkflow = req.DefaultWorkflow
	}
	resp := methods.CloudSetupResponse{Cloud: cc}
	if req.Save {
		if req.Recipe != nil {
			cc.Recipe = *req.Recipe
		}
		if cc.Recipe.IsZero() {
			return nil, invalid("no recipe to save — run setup without save first")
		}
		saved, err := d.mgr.WriteYAML(ctx, proj.ID, func(p *project.ProjectFile) { p.Cloud = cc })
		if err != nil {
			return nil, err
		}
		resp.Cloud, resp.Saved = saved.Cloud, true
		resp.Proposal.Recipe = saved.Cloud.Recipe
		return resp, nil
	}
	if !cc.Recipe.IsZero() {
		resp.Proposal = dispatch.RecipeProposal{Recipe: cc.Recipe, RepoURL: cc.RepoURL, Rationale: "already configured in .chief/project.yaml", Resolved: true}
		return resp, nil
	}
	client, err := d.client(ctx, cc.Endpoint)
	if err != nil {
		return nil, err
	}
	var claude dispatch.JSONRunner
	if _, err := exec.LookPath(nzs(d.cfg.ClaudeBin, "claude")); err == nil {
		claude = d.claude
	}
	p, err := dispatch.ProposeRecipe(ctx, client, claude, proj.Path, cc.RepoURL, nzs(cc.BaseBranch, "main"))
	if err != nil {
		return nil, err
	}
	resp.Proposal = p
	resp.Cloud.Endpoint = client.Name
	return resp, nil
}

func (d *cloudDeps) handleEndpoints(_ ipc.HandlerContext, _ json.RawMessage) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	def := d.cfg.Default
	if def == "" && len(d.cfg.Endpoints) == 1 {
		def = d.cfg.Endpoints[0].Name
	}
	var out []methods.CloudEndpoint
	for _, ep := range d.cfg.Endpoints {
		row := methods.CloudEndpoint{Name: ep.Name, URL: ep.URL, Default: ep.Name == def}
		if _, err := cloudstack.ResolveToken(ctx, ep); err == nil {
			row.HasToken = true
		} else {
			row.Error = err.Error()
		}
		out = append(out, row)
	}
	return methods.CloudEndpointsResponse{Endpoints: out}, nil
}

func (d *cloudDeps) handleCredentials(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.CloudCredentialsRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, invalid(err.Error())
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := d.client(ctx, req.Endpoint)
	if err != nil {
		return nil, err
	}
	return methods.CloudCredentialsResponse{Endpoint: c.Name, URL: c.BaseURL, Token: c.Token}, nil
}

// ---------- gates ----------

func (d *cloudDeps) handleGatesList(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.GatesListRequest
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &req)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	disps, err := d.st.ListDispatches(ctx, true)
	if err != nil {
		return nil, err
	}
	byRun := map[string]store.Dispatch{}
	endpoints := map[string]bool{}
	for _, ds := range disps {
		if ds.RunID != "" {
			byRun[ds.RunID] = ds
			endpoints[ds.Endpoint] = true
		}
	}
	if req.All {
		for _, ep := range d.cfg.Endpoints {
			endpoints[ep.Name] = true
		}
	}
	var resp methods.GatesListResponse
	names := make([]string, 0, len(endpoints))
	for n := range endpoints {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, ep := range names {
		client, err := d.client(ctx, ep)
		if err != nil {
			resp.Errors = append(resp.Errors, ep+": "+err.Error())
			continue
		}
		hts, err := client.HumanTasks(ctx, true)
		if err != nil {
			resp.Errors = append(resp.Errors, ep+": "+err.Error())
			continue
		}
		for _, ht := range hts {
			ds, ok := byRun[ht.RunID]
			if !ok && !req.All {
				continue
			}
			row := methods.GateRow{Endpoint: client.Name, HumanTask: ht}
			if ok {
				row.TaskID = ds.TaskID
				if t, err := d.st.GetTask(ctx, ds.TaskID); err == nil {
					row.Title = t.Title
				}
				if p, err := d.st.GetProject(ctx, ds.ProjectID); err == nil {
					row.ProjectName = p.Name
				}
			}
			resp.Gates = append(resp.Gates, row)
		}
	}
	return resp, nil
}

func (d *cloudDeps) handleGatesRespond(_ ipc.HandlerContext, raw json.RawMessage) (any, error) {
	var req methods.GatesRespondRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid(err.Error())
	}
	if req.ID == "" {
		return nil, invalid("id required")
	}
	approve := false
	switch strings.ToLower(req.Decision) {
	case "approve", "approved", "yes", "y":
		approve = true
	case "reject", "rejected", "no", "n":
	default:
		return nil, invalid("decision must be approve or reject")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	candidates := []string{req.Endpoint}
	if req.Endpoint == "" {
		candidates = nil
		seen := map[string]bool{}
		disps, _ := d.st.ListDispatches(ctx, true)
		for _, ds := range disps {
			if ds.RunID != "" && !seen[ds.Endpoint] {
				seen[ds.Endpoint] = true
				candidates = append(candidates, ds.Endpoint)
			}
		}
		for _, ep := range d.cfg.Endpoints {
			if !seen[ep.Name] {
				candidates = append(candidates, ep.Name)
			}
		}
	}
	var lastErr error
	for _, ep := range candidates {
		client, err := d.client(ctx, ep)
		if err != nil {
			lastErr = err
			continue
		}
		ht, err := client.GetHumanTask(ctx, req.ID)
		if err != nil {
			lastErr = err
			continue
		}
		field := nzs(ht.ApproveField, "approved")
		resp := map[string]any{field: approve}
		if req.Comment != "" {
			resp["comment"] = req.Comment
		}
		out, err := client.RespondHumanTask(ctx, req.ID, ht.ExpectedRevision, resp)
		if err != nil {
			return nil, err
		}
		return methods.GatesRespondResponse{HumanTask: out}, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no cloud_stack endpoint configured")
	}
	return nil, fmt.Errorf("human task %s not found: %w", req.ID, lastErr)
}

func nzs(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
