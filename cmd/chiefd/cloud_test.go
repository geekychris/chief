package main

import (
	"context"
	"encoding/json"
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
	"github.com/geekychris/chief/internal/config"
	"github.com/geekychris/chief/internal/dispatch"
	"github.com/geekychris/chief/internal/ipc"
	"github.com/geekychris/chief/internal/methods"
	"github.com/geekychris/chief/internal/project"
	"github.com/geekychris/chief/internal/store"
)

func TestShellQuoteAndAttachCommand(t *testing.T) {
	if shellQuote("/usr/local/bin/chief") != "/usr/local/bin/chief" {
		t.Fatal("plain path should be unquoted")
	}
	if shellQuote("/Users/me/My Apps/chief") != "'/Users/me/My Apps/chief'" || shellQuote("it's") != `'it'\''s'` {
		t.Fatal("quoting")
	}
	if got := attachCommand("chief", "home", "ses_1"); got != "chief attach --session ses_1 --endpoint home" {
		t.Fatalf("got %q", got)
	}
}

func newCloudFixture(t *testing.T, h http.Handler) (*cloudDeps, store.Project) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	_ = os.WriteFile(filepath.Join(dir, "backlog.md"), []byte("## Backlog\n- [ ] {id:ab12} Cloud one\n- [ ] {id:cd34} Local one\n"), 0o644)
	mgr := project.New(st)
	proj, err := mgr.Register(context.Background(), project.RegisterOpts{Path: dir, Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Setenv(cloudstack.TokenEnvVar("home"), "tok")
	cfg := config.Config{CloudStack: config.CloudStackConfig{
		Default: "home", Endpoints: []config.CloudStackEndpoint{{Name: "home", URL: srv.URL}},
	}}
	return newCloudDeps(st, mgr, cfg, nil, nil), proj
}

func TestSendToCloudAndBoard(t *testing.T) {
	cloudstack.SendAndRunGap = time.Millisecond
	var mu sync.Mutex
	var inputs []map[string]any
	d, proj := newCloudFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.URL.Path == "/v1/sessions/ses_1/input":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			inputs = append(inputs, b)
			mu.Unlock()
			w.WriteHeader(204)
		case r.URL.Path == "/v1/sessions/ses_t1":
			_, _ = io.WriteString(w, `{"session":{"id":"ses_t1","state":"completed"}}`)
		case r.URL.Path == "/v1/workspaces/ws_1/sessions" && r.Method == "POST":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["kind"] != "shell" || b["command"].([]any)[0] != "bash" {
				t.Errorf("term session req %v", b)
			}
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"session":{"id":"ses_t2","state":"running"}}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	ctx := context.Background()
	l := dispatch.NewLights()
	l.Set(dispatch.LightImplement, dispatch.Active)
	if err := d.st.UpsertDispatch(ctx, store.Dispatch{
		TaskID: "ab12", ProjectID: proj.ID, Endpoint: "home", WorkspaceID: "ws_1",
		ClaudeSessionID: "ses_1", TermSessionID: "ses_t1", Mode: dispatch.ModeInteractive,
		Branch: "chief/ab12-cloud-one", Lights: l, Stage: "implement",
	}); err != nil {
		t.Fatal(err)
	}

	// task.send routes the dispatched task to the cloud session.
	tk, _ := d.st.GetTask(ctx, "ab12")
	resp, handled, err := d.sendToCloud(ctx, tk, "please also add tests")
	if err != nil || !handled || resp.SurfaceRef != "cloud:ses_1" {
		t.Fatalf("sendToCloud = %+v %v %v", resp, handled, err)
	}
	if len(inputs) != 2 || inputs[0]["text"] != "please also add tests" || inputs[1]["appendNewline"] != true {
		t.Fatalf("inputs %v", inputs)
	}
	local, _ := d.st.GetTask(ctx, "cd34")
	if _, handled, _ := d.sendToCloud(ctx, local, "x"); handled {
		t.Fatal("undispatched task must fall through to cmux")
	}

	// Dead terminal session is replaced.
	raw, _ := json.Marshal(methods.CloudSessionRequest{TaskID: "ab12", Term: true})
	out, err := d.handleSession(ipc.HandlerContext{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if sr := out.(methods.CloudSessionResponse); sr.SessionID != "ses_t2" || sr.Endpoint != "home" {
		t.Fatalf("session %+v", sr)
	}
	saved, _ := d.st.GetDispatch(ctx, "ab12")
	if saved.TermSessionID != "ses_t2" {
		t.Fatalf("term session not saved: %+v", saved)
	}

	// Board: cloud row first with its lights, then the local/backlog row.
	rows, err := d.boardRows(ctx, methods.DispatchListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].TaskID != "ab12" || rows[0].Where != "cloud" || rows[0].Lights["implement"] != "active" || rows[1].Where != "backlog" {
		t.Fatalf("rows %+v", rows)
	}
	if !strings.Contains(dispatch.RenderLights(rows[0].Lights, false), "●A") {
		t.Fatal("render")
	}
}

func TestCatalogRecipeOptionsAndSessions(t *testing.T) {
	d, proj := newCloudFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/v1/workflow-catalog":
			_, _ = io.WriteString(w, `{"items":[
				{"name":"zz-other","version":"1","catalog":{"title":"Other"}},
				{"name":"ticket-review","version":"2","parameters":["workspaceId","title"],
				 "parameterSpec":{"title":{"type":"string"}},
				 "catalog":{"title":"Review","summary":"plan, implement, review","whenToUse":"medium tickets","tags":["ticket"],"interactive":true,"workspaceParam":"workspaceId"}}]}`)
		case "/v1/recipes/base-images":
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"ubuntu-agent","description":"Ubuntu"},"spec":{"from":"ubuntu:24.04"}}]}`)
		case "/v1/recipes/packs":
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"go"},"spec":{"requires":["git-tools"]}},{"metadata":{"name":"git-tools"}}]}`)
		case "/v1/recipes/bundles":
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"go-dev"},"spec":{"packs":["go","git-tools"],"suggestedBase":"ubuntu-agent"}}]}`)
		case "/v1/workspaces/ws_1/sessions":
			_, _ = io.WriteString(w, `{"items":[
				{"session":{"id":"ses_1","workspaceId":"ws_1","name":"chief-claude-ab12","kind":"agent","state":"awaiting_login"}},
				{"session":{"id":"ses_t1","workspaceId":"ws_1","name":"chief-term","kind":"shell","state":"running"},"live":{"state":"running"}},
				{"session":{"id":"ses_plan","workspaceId":"ws_1","name":"plan","kind":"agent","state":"ready"},"live":{"state":"waiting_for_input"}}]}`)
		case "/v1/sessions/ses_plan":
			_, _ = io.WriteString(w, `{"session":{"id":"ses_plan","workspaceId":"ws_1","name":"plan","kind":"agent","state":"ready"}}`)
		case "/v1/sessions/ses_foreign":
			_, _ = io.WriteString(w, `{"session":{"id":"ses_foreign","workspaceId":"ws_9","name":"x","kind":"agent","state":"ready"}}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	ctx := context.Background()
	_, _ = d.mgr.WriteYAML(ctx, proj.ID, func(pf *project.ProjectFile) {
		pf.Cloud.Recipe = project.CloudRecipe{Base: "ubuntu-agent", Packs: []string{"git-tools"}}
	})

	// dispatch.catalog: built-in first, ticket-tagged before the rest.
	raw, _ := json.Marshal(methods.DispatchCatalogRequest{TaskID: "ab12"})
	out, err := d.handleCatalog(ipc.HandlerContext{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	cat := out.(methods.DispatchCatalogResponse)
	if cat.Endpoint != "home" || len(cat.Entries) != 3 || cat.Entries[0].Name != dispatch.ModeInteractive || !cat.Entries[0].Builtin ||
		cat.Entries[1].Name != "ticket-review" || cat.Entries[1].WhenToUse != "medium tickets" || !cat.Entries[1].Interactive ||
		cat.Entries[1].ParameterSpec["title"].Type != "string" || cat.Entries[2].Name != "zz-other" {
		t.Fatalf("catalog %+v", cat)
	}

	// cloud.recipe_options: spec fields decoded, project recipe attached.
	raw, _ = json.Marshal(methods.CloudRecipeOptionsRequest{TaskID: "ab12"})
	out, err = d.handleRecipeOptions(ipc.HandlerContext{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	ro := out.(methods.CloudRecipeOptionsResponse)
	if len(ro.Bases) != 1 || ro.Bases[0].Description != "Ubuntu" || len(ro.Packs) != 2 || ro.Packs[0].Requires[0] != "git-tools" ||
		ro.Bundles[0].SuggestedBase != "ubuntu-agent" || len(ro.Bundles[0].Packs) != 2 || ro.Recipe == nil || ro.Recipe.Base != "ubuntu-agent" {
		t.Fatalf("recipe options %+v", ro)
	}

	// cloud.sessions: roles tagged, live state preferred.
	if err := d.st.UpsertDispatch(ctx, store.Dispatch{
		TaskID: "ab12", ProjectID: proj.ID, Endpoint: "home", WorkspaceID: "ws_1",
		ClaudeSessionID: "ses_1", TermSessionID: "ses_t1", Mode: dispatch.ModeWorkflow, Lights: dispatch.NewLights(),
	}); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(methods.CloudSessionsRequest{TaskID: "ab12"})
	out, err = d.handleSessions(ipc.HandlerContext{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	ss := out.(methods.CloudSessionsResponse).Sessions
	if len(ss) != 3 || ss[0].Role != "claude" || ss[0].State != "awaiting_login" || ss[1].Role != "term" ||
		ss[2].Role != "" || ss[2].State != "waiting_for_input" || ss[2].Name != "plan" {
		t.Fatalf("sessions %+v", ss)
	}

	// cloud.session by id: own workspace ok, foreign refused.
	raw, _ = json.Marshal(methods.CloudSessionRequest{TaskID: "ab12", SessionID: "ses_plan"})
	out, err = d.handleSession(ipc.HandlerContext{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if sr := out.(methods.CloudSessionResponse); sr.SessionID != "ses_plan" || sr.Name != "plan" || sr.Kind != "agent" {
		t.Fatalf("session %+v", sr)
	}
	raw, _ = json.Marshal(methods.CloudSessionRequest{TaskID: "ab12", SessionID: "ses_foreign"})
	if _, err := d.handleSession(ipc.HandlerContext{}, raw); err == nil {
		t.Fatal("foreign session must be refused")
	}
}

func TestStartSaveEnvWritesRecipe(t *testing.T) {
	d, proj := newCloudFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500) // the background execute may hit this; irrelevant here
	}))
	ctx := context.Background()
	raw, _ := json.Marshal(methods.DispatchStartRequest{Plan: dispatch.Plan{TaskID: "ab12"}, SaveEnv: true})
	if _, err := d.handleStart(ipc.HandlerContext{}, raw); err == nil {
		t.Fatal("save_env without env must be refused")
	}
	env := &dispatch.Env{Base: "ubuntu-agent", Packs: []string{"go", "node"}, Bundle: "web"}
	raw, _ = json.Marshal(methods.DispatchStartRequest{Plan: dispatch.Plan{TaskID: "ab12", Env: env}, SaveEnv: true})
	// Start itself fails (no project_id/repo configured) but the env is saved first.
	_, _ = d.handleStart(ipc.HandlerContext{}, raw)
	pf, err := d.mgr.ReadYAML(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := pf.Cloud.Recipe; r.Base != "ubuntu-agent" || strings.Join(r.Packs, ",") != "go,node" || r.Bundle != "web" {
		t.Fatalf("recipe %+v", r)
	}
}
