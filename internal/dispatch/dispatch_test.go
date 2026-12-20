package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/geekychris/chief/internal/cloudstack"
	"github.com/geekychris/chief/internal/project"
	"github.com/geekychris/chief/internal/store"
)

// ---------- lights ----------

func TestApplyNodesAggregation(t *testing.T) {
	l := NewLights()
	l.ApplyNodes([]NodeView{
		{LogicalID: "plan", Kind: "agent", State: "succeeded"},
		{LogicalID: "implement", Kind: "agent", State: "succeeded"},
		{LogicalID: "implement-repair", Kind: "agent", State: "running"},
		{LogicalID: "run-tests", Kind: "action", State: "pending"},
		{LogicalID: "approve", Kind: "human", State: "waiting"},
		{LogicalID: "decide", Kind: "route", State: "succeeded"},
		{LogicalID: "open-pr", Kind: "action", State: "skipped"},
	})
	want := map[string]string{LightPlan: Done, LightImplement: Active, LightTest: Off, LightReview: Waiting, LightPR: Off}
	for k, v := range want {
		if l.Get(k) != v {
			t.Errorf("%s = %s want %s", k, l.Get(k), v)
		}
	}
	if l.Stage() != LightReview {
		t.Errorf("stage = %s", l.Stage())
	}
	l.ApplyNodes([]NodeView{{LogicalID: "run-tests", Kind: "action", State: "failed"}})
	if l.Get(LightTest) != Failed {
		t.Errorf("test light = %s", l.Get(LightTest))
	}
}

func TestLightForNode(t *testing.T) {
	cases := map[[2]string]string{
		{"plan", "agent"}:            LightPlan,
		{"review", "human"}:          LightReview,
		{"open-pr", "action"}:        LightPR,
		{"unit-tests", "action"}:     LightTest,
		{"do-it", "agent"}:           LightImplement,
		{"gate", "human"}:            LightReview,
		{"ask", "human"}:             LightReview,
		{"branch", "route"}:          "",
		{"publish-release", "agent"}: LightPR,
	}
	for in, want := range cases {
		if got := LightForNode(in[0], in[1]); got != want {
			t.Errorf("LightForNode(%v) = %q want %q", in, got, want)
		}
	}
}

func TestStageMarkers(t *testing.T) {
	prompt := RenderCloudPrompt(store.Task{ID: "ab12", Title: "x"}, "p", "chief/ab12-x", "main", "")
	if LastStageMarker([]byte(prompt)) != "" {
		t.Fatal("prompt text must not contain a parseable marker")
	}
	out := []byte("blah\r\n\x1b[1mCHIEF_STAGE:\x1b[0m plan\r\n...CHIEF_STAGE: implement\r\nmore")
	if got := LastStageMarker(out); got != "implement" {
		t.Fatalf("marker = %q", got)
	}
	l := NewLights()
	l.Set(LightLogin, Waiting)
	l.ApplyStageMarker("plan")
	l.ApplyStageMarker("test")
	if l.Get(LightPlan) != Done || l.Get(LightTest) != Active || l.Get(LightImplement) != Off || l.Get(LightLogin) != Done {
		t.Fatalf("lights %v", l)
	}
}

func TestRenderLights(t *testing.T) {
	l := NewLights()
	l.Set(LightQueued, Done)
	l.Set(LightEnv, Active)
	l.Set(LightLogin, Waiting)
	l.Set(LightProvision, Failed)
	plain := RenderLights(l, false)
	if plain != "● ●A ●F ●W ○ ○ ○ ○ ○ ○" {
		t.Fatalf("plain = %q", plain)
	}
	col := RenderLights(l, true)
	if !strings.Contains(col, ansiGreen+"●") || !strings.Contains(col, ansiAmber+"●") || !strings.Contains(col, ansiGrey+"○") {
		t.Fatalf("color = %q", col)
	}
}

// ---------- suggest ----------

type fakeClaude struct {
	reply  string
	err    error
	prompt string
}

func (f *fakeClaude) RunJSON(_ context.Context, prompt string, into any) error {
	f.prompt = prompt
	if f.err != nil {
		return f.err
	}
	return json.Unmarshal([]byte(f.reply), into)
}

func testCatalog() []cloudstack.CatalogEntry {
	return []cloudstack.CatalogEntry{{
		Name: "ticket-plan-implement", Version: "3", Digest: "sha256:abc",
		Catalog: &cloudstack.CatalogMeta{
			Title: "Plan → implement → PR", WhenToUse: "well-specified tickets", Interactive: true,
			Tags: []string{"ticket"}, WorkspaceParam: "workspaceId",
			RequiredCapabilities: []string{"claude-code"},
			ParameterHints:       map[string]string{"risk": "low unless it touches auth"},
		},
		Parameters: []string{"workspaceId", "ticketId", "title", "body", "branch", "risk"},
		ParameterSpec: map[string]cloudstack.Field{
			"risk": {Type: "string", Enum: []string{"low", "high"}},
			"body": {Type: "string", Optional: true},
		},
	}}
}

func TestSuggestWithClaude(t *testing.T) {
	fc := &fakeClaude{reply: `{"mode":"workflow","workflow":"ticket-plan-implement","version":"1","parameters":{"risk":"high","title":"WRONG"},"env":{"add_packs":["go"]},"rationale":"well specified"}`}
	in := SuggestInput{
		Task:   store.Task{ID: "ab12", Title: "Add login", Body: "details", Category: "Auth"},
		Branch: "chief/ab12-add-login", Packs: []string{"claude-code"}, EnvTag: "+node",
		Catalog: testCatalog(), Estimate: "M",
	}
	s := Suggest(context.Background(), fc, in)
	if s.Mode != ModeWorkflow || s.Workflow != "ticket-plan-implement" || s.Version != "3" || s.Digest != "sha256:abc" {
		t.Fatalf("suggestion = %+v", s)
	}
	if len(s.Problems) != 0 {
		t.Fatalf("problems = %v", s.Problems)
	}
	p := s.Parameters
	if p["workspaceId"] != WorkspacePlaceholder || p["ticketId"] != "ab12" || p["title"] != "Add login" || p["branch"] != "chief/ab12-add-login" || p["risk"] != "high" {
		t.Fatalf("params = %v", p)
	}
	if strings.Join(s.Env.AddPacks, ",") != "go,node" {
		t.Fatalf("env = %+v", s.Env)
	}
	for _, want := range []string{"Add login", "Auth", "estimate: M", "well-specified tickets", "low unless it touches auth", ModeInteractive, `"enum":["low","high"]`} {
		if !strings.Contains(fc.prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestSuggestValidationProblems(t *testing.T) {
	fc := &fakeClaude{reply: `{"mode":"workflow","workflow":"ticket-plan-implement","parameters":{"risk":"medium"}}`}
	s := Suggest(context.Background(), fc, SuggestInput{Task: store.Task{ID: "ab12", Title: "t"}, Catalog: testCatalog()})
	if len(s.Problems) != 1 || !strings.Contains(s.Problems[0], "must be one of") {
		t.Fatalf("problems = %v", s.Problems)
	}
}

func TestSuggestFallbacks(t *testing.T) {
	in := SuggestInput{Task: store.Task{ID: "ab12", Title: "t"}, Catalog: testCatalog()}
	// Tag interactive wins without calling claude.
	fc := &fakeClaude{reply: `{}`}
	in.WorkflowTag = ModeInteractive
	s := Suggest(context.Background(), fc, in)
	if s.Mode != ModeInteractive || fc.prompt != "" || s.Source != "tag" {
		t.Fatalf("tag: %+v prompt=%q", s, fc.prompt)
	}
	// Claude failure → project default.
	in.WorkflowTag = ""
	in.DefaultWorkflow = "ticket-plan-implement"
	s = Suggest(context.Background(), &fakeClaude{err: errors.New("boom")}, in)
	if s.Mode != ModeWorkflow || s.Workflow != "ticket-plan-implement" || !strings.Contains(s.Rationale, "boom") {
		t.Fatalf("fallback: %+v", s)
	}
	// Override beats model choice.
	in.Override = "ticket-plan-implement"
	s = Suggest(context.Background(), &fakeClaude{reply: `{"mode":"interactive-session"}`}, in)
	if s.Mode != ModeWorkflow || s.Workflow != "ticket-plan-implement" {
		t.Fatalf("override: %+v", s)
	}
	// No claude, no default → interactive.
	s = Suggest(context.Background(), nil, SuggestInput{Task: store.Task{ID: "x", Title: "t"}})
	if s.Mode != ModeInteractive {
		t.Fatalf("nil claude: %+v", s)
	}
}

// ---------- runner against a fake cloud_stack ----------

type fakeCS struct {
	mu           sync.Mutex
	manifest     map[string]any
	sessionReq   map[string]any
	runReq       map[string]any
	wsState      string
	sessState    string
	transcript   string
	nodes        string
	suspended    bool
	workspaceGET int
}

func (f *fakeCS) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := r.URL.Path
		switch {
		case r.Method == "POST" && strings.HasSuffix(p, "/workspaces:from-recipe"):
			_ = json.NewDecoder(r.Body).Decode(&f.manifest)
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"workspace":{"id":"ws_1","state":"PROVISIONING"},"runtime":{"id":"rt_1","state":"PENDING"}}`)
		case r.Method == "GET" && p == "/v1/workspaces/ws_1":
			f.workspaceGET++
			st := f.wsState
			if f.workspaceGET >= 2 && st == "" {
				st = "READY"
			}
			if st == "" {
				st = "PROVISIONING"
			}
			_, _ = io.WriteString(w, `{"id":"ws_1","state":"`+st+`"}`)
		case r.Method == "POST" && p == "/v1/workspaces/ws_1/sessions":
			_ = json.NewDecoder(r.Body).Decode(&f.sessionReq)
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"session":{"id":"ses_1","name":"chief-claude-ab12","kind":"agent","state":"awaiting_login"}}`)
		case r.Method == "GET" && p == "/v1/sessions/ses_1":
			_, _ = io.WriteString(w, `{"session":{"id":"ses_1","state":"`+f.sessState+`"},"live":{"state":"running"}}`)
		case r.Method == "GET" && p == "/v1/sessions/ses_1/transcript":
			b, _ := json.Marshal(map[string]any{"data": []byte(f.transcript), "nextOffset": len(f.transcript)})
			_, _ = w.Write(b)
		case r.Method == "POST" && p == "/v1/workflow-runs":
			_ = json.NewDecoder(r.Body).Decode(&f.runReq)
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"id":"run_1","state":"created"}`)
		case r.Method == "GET" && p == "/v1/workflow-runs/run_1":
			_, _ = io.WriteString(w, `{"run":{"id":"run_1","state":"waiting"},"nodes":`+f.nodes+`,
				"humanTasks":[{"id":"ht_1","nodeInstanceId":"n3","state":"open","expectedRevision":1}]}`)
		case r.Method == "GET" && p == "/v1/workflow-runs/run_1/events":
			_, _ = io.WriteString(w, `{"events":[{"sequence":7,"type":"node.succeeded"}],"cursor":7}`)
		case r.Method == "POST" && p == "/v1/workspaces/ws_1:suspend":
			f.suspended = true
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("fake cloud_stack: unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	})
}

func newRunnerFixture(t *testing.T, backlogMD string, fake *fakeCS) (*Runner, *project.Manager, string, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := os.WriteFile(filepath.Join(dir, "backlog.md"), []byte(backlogMD), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := project.New(st)
	proj, err := mgr.Register(context.Background(), project.RegisterOpts{Path: dir, Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = mgr.WriteYAML(context.Background(), proj.ID, func(pf *project.ProjectFile) {
		pf.Cloud = project.CloudCfg{
			Endpoint: "home", ProjectID: "prj_1", RepoURL: "https://github.com/me/demo.git",
			Recipe: project.CloudRecipe{Base: "ubuntu-agent", Packs: []string{"claude-code"}, Bundle: "go-dev"},
		}
	})
	srv := httptest.NewServer(fake.handler(t))
	t.Cleanup(srv.Close)
	r := &Runner{
		Store: st, Projects: mgr,
		Clients: func(context.Context, string) (*cloudstack.Client, error) {
			return cloudstack.New("home", srv.URL, "tok"), nil
		},
		WaitEvery: 5 * time.Millisecond, ReadyTimeout: 5 * time.Second,
	}
	return r, mgr, dir, srv
}

func waitIdle(t *testing.T, r *Runner, id string) store.Dispatch {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for r.Inflight(id) {
		if time.Now().After(deadline) {
			t.Fatal("execute did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	d, err := r.Store.GetDispatch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRunnerInteractiveFlowThroughMerge(t *testing.T) {
	fake := &fakeCS{sessState: "awaiting_login"}
	r, _, dir, _ := newRunnerFixture(t, "## Backlog\n- [ ] {id:ab12} Add login [env:+node]\n  details\n", fake)
	ctx := context.Background()
	if _, err := r.Start(ctx, Plan{TaskID: "ab12", Mode: ModeInteractive, AddPacks: []string{"node"}}); err != nil {
		t.Fatal(err)
	}
	d := waitIdle(t, r, "ab12")
	if d.Error != "" || d.WorkspaceID != "ws_1" || d.ClaudeSessionID != "ses_1" || d.Branch != "chief/ab12-add-login" {
		t.Fatalf("dispatch = %+v", d)
	}
	L := Lights(d.Lights)
	if L.Get(LightQueued) != Done || L.Get(LightEnv) != Done || L.Get(LightProvision) != Done || L.Get(LightLogin) != Waiting {
		t.Fatalf("lights after start = %v", d.Lights)
	}
	// Manifest shape.
	fake.mu.Lock()
	meta := fake.manifest["metadata"].(map[string]any)
	spec := fake.manifest["spec"].(map[string]any)
	env := spec["env"].(map[string]any)
	caps := spec["environment"].(map[string]any)["capabilities"].([]any)
	repo := spec["repositories"].([]any)[0].(map[string]any)
	prompts := fake.sessionReq["prompts"].([]any)
	fake.mu.Unlock()
	if meta["labels"].(map[string]any)["chief.task"] != "ab12" || meta["name"] != "chief-ab12-add-login" {
		t.Fatalf("metadata %v", meta)
	}
	if env["CLAUDE_USE_HOST_TOKEN"] != "1" || env["GITHUB_USE_HOST_TOKEN"] != "1" || env["CHIEF_BRANCH"] != "chief/ab12-add-login" {
		t.Fatalf("env %v", env)
	}
	if len(caps) != 3 || caps[1] != "go-dev" || caps[2] != "node" || repo["ref"] != "main" || repo["path"] != "/workspace/demo" {
		t.Fatalf("caps %v repo %v", caps, repo)
	}
	if fake.sessionReq["kind"] != "agent" || !strings.Contains(prompts[0].(string), "gh pr create") {
		t.Fatalf("session req %v", fake.sessionReq)
	}

	// Login completes, Claude reports implement.
	fake.mu.Lock()
	fake.sessState = "running"
	fake.transcript = "CHIEF_STAGE: plan\r\nCHIEF_STAGE: implement\r\n"
	fake.mu.Unlock()
	var transitions int
	r.OnTransition = func(store.Dispatch, Lights, Lights) { transitions++ }
	r.PollOnce(ctx)
	d, _ = r.Store.GetDispatch(ctx, "ab12")
	L = Lights(d.Lights)
	if L.Get(LightLogin) != Done || L.Get(LightPlan) != Done || L.Get(LightImplement) != Active || d.Stage != LightImplement || transitions != 1 {
		t.Fatalf("after poll lights=%v stage=%s transitions=%d", d.Lights, d.Stage, transitions)
	}
	if d.LastEventSeq == 0 {
		t.Fatal("transcript cursor not advanced")
	}

	// PR opens, then merges.
	prState := "OPEN"
	r.PRLookup = func(_ context.Context, repoDir, branch string) (PRInfo, error) {
		if branch != "chief/ab12-add-login" {
			t.Errorf("branch %s", branch)
		}
		return PRInfo{URL: "https://github.com/me/demo/pull/9", State: prState}, nil
	}
	r.PollOnce(ctx)
	d, _ = r.Store.GetDispatch(ctx, "ab12")
	L = Lights(d.Lights)
	if L.Get(LightPR) != Done || L.Get(LightMerged) != Active || L.Get(LightImplement) != Done || d.PRURL == "" {
		t.Fatalf("after PR lights=%v", d.Lights)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "backlog.md"))
	if !strings.Contains(string(b), "  - PR: https://github.com/me/demo/pull/9") {
		t.Fatalf("PR link not written back:\n%s", b)
	}
	prState = "MERGED"
	r.PollOnce(ctx)
	d, _ = r.Store.GetDispatch(ctx, "ab12")
	if d.Active() || Lights(d.Lights).Get(LightMerged) != Done || !fake.suspended {
		t.Fatalf("after merge %+v suspended=%v", d, fake.suspended)
	}
	tk, _ := r.Store.GetTask(ctx, "ab12")
	if tk.Status != store.TaskDone {
		t.Fatalf("task status %s", tk.Status)
	}
}

func TestRunnerWorkflowFlow(t *testing.T) {
	fake := &fakeCS{nodes: `[{"id":"n1","logicalId":"plan","kind":"agent","state":"succeeded"},
		{"id":"n2","logicalId":"implement","kind":"agent","state":"succeeded"},
		{"id":"n3","logicalId":"review","kind":"human","state":"waiting"}]`}
	r, _, _, _ := newRunnerFixture(t, "## Backlog\n- [ ] {id:cd34} Refactor parser\n", fake)
	ctx := context.Background()
	_, err := r.Start(ctx, Plan{
		TaskID: "cd34", Mode: ModeWorkflow, Workflow: "ticket-plan-implement", Version: "3",
		Parameters: map[string]any{"workspaceId": WorkspacePlaceholder, "title": "Refactor parser"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := waitIdle(t, r, "cd34")
	if d.RunID != "run_1" || d.Error != "" {
		t.Fatalf("dispatch %+v", d)
	}
	fake.mu.Lock()
	params := fake.runReq["parameters"].(map[string]any)
	labels := fake.runReq["labels"].(map[string]any)
	fake.mu.Unlock()
	if params["workspaceId"] != "ws_1" || fake.runReq["name"] != "ticket-plan-implement" || labels["chief.task"] != "cd34" {
		t.Fatalf("run req %v", fake.runReq)
	}
	r.PollOnce(ctx)
	d, _ = r.Store.GetDispatch(ctx, "cd34")
	L := Lights(d.Lights)
	if L.Get(LightPlan) != Done || L.Get(LightImplement) != Done || L.Get(LightReview) != Waiting || d.LastEventSeq != 7 || d.Stage != LightReview {
		t.Fatalf("lights %v seq %d", d.Lights, d.LastEventSeq)
	}
	// Re-dispatch of an active one is refused.
	if _, err := r.Start(ctx, Plan{TaskID: "cd34", Mode: ModeInteractive}); err == nil {
		t.Fatal("expected already-dispatched error")
	}
}

func TestRunnerProvisionFailure(t *testing.T) {
	fake := &fakeCS{wsState: "ERROR"}
	// Runtimes endpoint is optional for the error message; the fake 404s it
	// via the default branch, so register a tolerant handler.
	r, _, _, _ := newRunnerFixture(t, "## Backlog\n- [ ] {id:ef56} Boom\n", fake)
	r.Clients = wrapRuntimes(r.Clients)
	if _, err := r.Start(context.Background(), Plan{TaskID: "ef56"}); err != nil {
		t.Fatal(err)
	}
	d := waitIdle(t, r, "ef56")
	if Lights(d.Lights).Get(LightProvision) != Failed || !strings.Contains(d.Error, "ERROR") {
		t.Fatalf("dispatch %+v", d)
	}
	// Failed dispatch can be retried.
	fake.mu.Lock()
	fake.wsState = ""
	fake.workspaceGET = 0
	fake.mu.Unlock()
	if _, err := r.Start(context.Background(), Plan{TaskID: "ef56"}); err != nil {
		t.Fatalf("retry refused: %v", err)
	}
	waitIdle(t, r, "ef56")
}

// wrapRuntimes routes /runtimes to a tiny server so the provision-failure
// path can read runtime error messages.
func wrapRuntimes(inner ClientFactory) ClientFactory {
	return func(ctx context.Context, ep string) (*cloudstack.Client, error) {
		c, err := inner(ctx, ep)
		if err != nil {
			return nil, err
		}
		base := c.BaseURL
		c.HTTP = &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/runtimes") {
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"items":[{"id":"rt_1","state":"ERROR","errorMessage":"image build failed"}]}`))}, nil
			}
			_ = base
			return http.DefaultTransport.RoundTrip(req)
		})}
		return c, nil
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWorkspaceNameAndRepoHelpers(t *testing.T) {
	if n := WorkspaceName("ab12", "Fix THE thing!! now"); n != "chief-ab12-fix-the-thing-now" {
		t.Fatalf("name %q", n)
	}
	if n := WorkspaceName("ab12", strings.Repeat("long title ", 20)); len(n) > 63 {
		t.Fatalf("too long %d", len(n))
	}
	if GitHubSlug("git@github.com:me/demo.git") != "me/demo" || GitHubSlug("https://github.com/me/demo") != "me/demo" || GitHubSlug("https://gitlab.com/x/y") != "" {
		t.Fatal("GitHubSlug")
	}
	if pickPR([]PRInfo{{URL: "a", State: "closed"}, {URL: "b", State: "MERGED"}, {URL: "c", State: "OPEN"}}).URL != "b" {
		t.Fatal("pickPR")
	}
}

func TestAttemptName(t *testing.T) {
	if n := AttemptName("chief-ab12-fix", 2); n != "chief-ab12-fix-2" {
		t.Errorf("got %q", n)
	}
	long := WorkspaceName("ab12", strings.Repeat("long title ", 20))
	if n := AttemptName(long, 3); len(n) > 63 || !strings.HasSuffix(n, "-3") {
		t.Errorf("got %q (len %d)", n, len(n))
	}
}

// A session with a stale token runs for a moment, then hits a 401: the work
// light lit during that moment must go dark while it waits for a login.
func TestApplySessionState_LoginWaitClearsWorkLights(t *testing.T) {
	l := NewLights()
	applySessionState(l, cloudstack.SessionRunning)
	if l.Get(LightPlan) != Active {
		t.Fatalf("running session: plan = %q, want active", l.Get(LightPlan))
	}
	applySessionState(l, cloudstack.SessionAwaitingLogin)
	if l.Get(LightLogin) != Waiting || l.Get(LightPlan) != Off {
		t.Fatalf("after 401: login=%q plan=%q, want waiting/off", l.Get(LightLogin), l.Get(LightPlan))
	}
	applySessionState(l, cloudstack.SessionRunning)
	if l.Get(LightLogin) != Done || l.Get(LightPlan) != Active {
		t.Fatalf("after login: login=%q plan=%q, want done/active", l.Get(LightLogin), l.Get(LightPlan))
	}
}

func TestPlanEnvOverridesRecipe(t *testing.T) {
	cc := project.CloudCfg{RepoURL: "https://github.com/me/demo.git",
		Recipe: project.CloudRecipe{Base: "ubuntu-agent", Packs: []string{"claude-code", "go"}, Bundle: "go-dev"}}
	tk := store.Task{ID: "ab12", Title: "Do it"}

	// No env: recipe + bundle + extras, as before.
	m := BuildManifest(tk, "demo", cc, Plan{AddPacks: []string{"node"}}, "home", "b")
	if m.Spec.Environment.Base != "ubuntu-agent" || strings.Join(m.Spec.Environment.Capabilities, ",") != "claude-code,go,go-dev,node" {
		t.Fatalf("default env %+v", m.Spec.Environment)
	}
	// Explicit env replaces base, packs and bundle; extras still layer on.
	plan := Plan{Env: &Env{Base: "debian-agent", Packs: []string{"claude-code", "rust"}}, AddPacks: []string{"node"}}
	m = BuildManifest(tk, "demo", cc, plan, "home", "b")
	if m.Spec.Environment.Base != "debian-agent" || strings.Join(m.Spec.Environment.Capabilities, ",") != "claude-code,rust,node" {
		t.Fatalf("override env %+v", m.Spec.Environment)
	}
	// Empty base in the override keeps the recipe's base.
	plan.Env.Base = ""
	if m = BuildManifest(tk, "demo", cc, plan, "home", "b"); m.Spec.Environment.Base != "ubuntu-agent" {
		t.Fatalf("base fallback %+v", m.Spec.Environment)
	}
	e := EffectiveEnv(cc.Recipe, Plan{AddPacks: []string{"node", "go"}, Bundle: "web"})
	if e.Base != "ubuntu-agent" || strings.Join(e.Packs, ",") != "claude-code,go,node" || e.Bundle != "web" {
		t.Fatalf("effective %+v", e)
	}
	if !(Env{}).Recipe().IsZero() || (Env{Packs: []string{"x"}}).Recipe().IsZero() {
		t.Fatal("Recipe conversion")
	}
}

// The SDLC workflows take structured parameters; chief fills them from the
// ticket and reuses the workspace it provisioned.
func TestAutoFill_SDLCParameters(t *testing.T) {
	entry := cloudstack.CatalogEntry{Name: "sdlc-change", Version: "1",
		Parameters: []string{"ticket", "repos", "stack", "delivery", "workspace"}}
	in := SuggestInput{
		Task:    store.Task{ID: "ab12", Title: "Add login", Body: "details"},
		RepoURL: "https://github.com/acme/app.git", Branch: "chief/ab12-add-login",
		Stack: map[string]any{"name": "go-service"},
	}
	p := map[string]any{}
	AutoFill(p, entry, in)
	ticket, _ := p["ticket"].(map[string]any)
	if ticket["key"] != "ab12" || ticket["title"] != "Add login" {
		t.Errorf("ticket = %v", p["ticket"])
	}
	delivery, _ := p["delivery"].(map[string]any)
	if delivery["mode"] != "pr" || delivery["branch"] != "chief/ab12-add-login" || delivery["baseBranch"] != "main" {
		t.Errorf("delivery = %v", p["delivery"])
	}
	if p["stack"].(map[string]any)["name"] != "go-service" {
		t.Errorf("stack = %v", p["stack"])
	}
	filled := fillWorkspace(p["workspace"], "ws_42").(map[string]any)
	if filled["reuse"] != "ws_42" {
		t.Errorf("nested workspace placeholder not filled: %v", filled)
	}
	if _, ok := p["ticketId"]; ok {
		t.Error("an undeclared parameter was set")
	}
}
