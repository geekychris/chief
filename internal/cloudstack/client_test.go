package cloudstack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/geekychris/chief/internal/config"
	"github.com/gorilla/websocket"
)

func TestCatalogUsesCatalogRoute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Path != "/v1/workflow-catalog" || r.URL.Query().Get("tag") != "ticket" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		_, _ = io.WriteString(w, `{"items":[{"name":"ticket-plan","version":"2","digest":"sha256:x",
			"catalog":{"title":"Plan","whenToUse":"tickets","interactive":true,"tags":["ticket"],"workspaceParam":"workspaceId"},
			"parameters":["workspaceId","title"],"parameterSpec":{"title":{"type":"string"}}}]}`)
	}))
	defer srv.Close()
	c := New("t", srv.URL, "tok")
	items, err := c.Catalog(context.Background(), "ticket")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Catalog.WorkspaceParam != "workspaceId" || items[0].ParameterSpec["title"].Type != "string" {
		t.Fatalf("bad catalog: %+v", items)
	}
}

func TestCatalogFallsBackToWorkflows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/workflow-catalog":
			http.NotFound(w, r)
		case "/v1/workflows":
			_, _ = io.WriteString(w, `{"definitions":[
				{"name":"a","version":"1","digest":"d1","state":"published","createdAt":"2026-01-01T00:00:00Z"},
				{"name":"a","version":"2","digest":"d2","state":"published","createdAt":"2026-02-01T00:00:00Z"},
				{"name":"a","version":"3","digest":"d3","state":"draft","createdAt":"2026-03-01T00:00:00Z"},
				{"name":"b","version":"1","digest":"d4","state":"published","createdAt":"2026-01-01T00:00:00Z"}]}`)
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer srv.Close()
	items, err := New("t", srv.URL, "").Catalog(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Name != "a" || items[0].Version != "2" || items[1].Name != "b" {
		t.Fatalf("fallback picked wrong versions: %+v", items)
	}
}

func TestCreateWorkspaceFromRecipeShape(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/projects/prj_1/workspaces:from-recipe" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"workspace":{"id":"ws_1","state":"PROVISIONING"},"runtime":{"id":"rt_1","state":"PENDING"}}`)
	}))
	defer srv.Close()
	m := Manifest{
		APIVersion: ManifestAPIVersion, Kind: ManifestKind,
		Metadata: ManifestMeta{Name: "chief-ab12", Labels: map[string]string{"chief.task": "ab12"}},
		Spec: ManifestSpec{
			Repositories: []ManifestRepository{{URL: "https://github.com/o/r", Ref: "main", Path: "/workspace/r"}},
			Environment:  ManifestEnvironment{Base: "ubuntu-agent", Capabilities: []string{"claude-code", "go"}},
			Env:          map[string]string{"CLAUDE_USE_HOST_TOKEN": "1"},
		},
		Labels: map[string]string{"chief.task": "ab12"},
	}
	res, err := New("t", srv.URL, "x").CreateWorkspaceFromRecipe(context.Background(), "prj_1", m)
	if err != nil {
		t.Fatal(err)
	}
	if res.Workspace.ID != "ws_1" || res.Runtime.ID != "rt_1" {
		t.Fatalf("bad result %+v", res)
	}
	spec := got["spec"].(map[string]any)
	env := spec["environment"].(map[string]any)
	if env["base"] != "ubuntu-agent" || got["kind"] != "Workspace" {
		t.Fatalf("bad body %v", got)
	}
	if got["metadata"].(map[string]any)["labels"].(map[string]any)["chief.task"] != "ab12" {
		t.Fatalf("labels missing: %v", got)
	}
}

func TestWorkspacesByLabelUnsupported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query()["label"]; len(got) != 2 || got[0] != "chief.project=p" || got[1] != "chief.task=ab12" {
			t.Errorf("labels %v", got)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	_, err := New("t", srv.URL, "").WorkspacesByLabel(context.Background(), map[string]string{"chief.task": "ab12", "chief.project": "p"})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("want ErrUnsupported, got %v", err)
	}
}

func TestSendAndRunSplitsPromptAndEnter(t *testing.T) {
	old := SendAndRunGap
	SendAndRunGap = time.Millisecond
	defer func() { SendAndRunGap = old }()
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sessions/ses_1/input" {
			t.Errorf("path %s", r.URL.Path)
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer srv.Close()
	if err := New("t", srv.URL, "").SendAndRun(context.Background(), "ses_1", "do the thing\n\n"); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 {
		t.Fatalf("want 2 writes, got %d", len(bodies))
	}
	if bodies[0]["text"] != "do the thing" || bodies[0]["appendNewline"] != false {
		t.Fatalf("first write %v", bodies[0])
	}
	if bodies[1]["text"] != "" || bodies[1]["appendNewline"] != true {
		t.Fatalf("second write %v", bodies[1])
	}
}

func TestHumanTaskRespond(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			ExpectedRevision int            `json:"expectedRevision"`
			Response         map[string]any `json:"response"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.ExpectedRevision != 3 || b.Response["approved"] != true {
			t.Errorf("body %+v", b)
		}
		_, _ = io.WriteString(w, `{"id":"ht_1","state":"resolved"}`)
	}))
	defer srv.Close()
	ht, err := New("t", srv.URL, "").RespondHumanTask(context.Background(), "ht_1", 3, map[string]any{"approved": true})
	if err != nil || ht.State != "resolved" {
		t.Fatalf("%v %+v", err, ht)
	}
}

func TestAPIErrorMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(412)
		_, _ = io.WriteString(w, `{"error":"runtime is not ready"}`)
	}))
	defer srv.Close()
	_, err := New("t", srv.URL, "").CreateSession(context.Background(), "ws", CreateSessionRequest{Name: "x"})
	if err == nil || !strings.Contains(err.Error(), "runtime is not ready") || IsNotFound(err) {
		t.Fatalf("err %v", err)
	}
}

func TestAttachURL(t *testing.T) {
	u, err := New("t", "https://cs.example.com/", "a b").AttachURL("ses_1")
	if err != nil {
		t.Fatal(err)
	}
	if u != "wss://cs.example.com/v1/sessions/ses_1/attach?token=a+b" {
		t.Fatalf("got %s", u)
	}
}

func TestAttachBridgesBytesResizeAndDetach(t *testing.T) {
	up := websocket.Upgrader{}
	got := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "tok" {
			w.WriteHeader(401)
			return
		}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteMessage(websocket.BinaryMessage, []byte("hello$ "))
		_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"status","state":"running"}`))
		for {
			typ, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if typ == websocket.TextMessage {
				got <- "T:" + string(data)
			} else {
				got <- "B:" + string(data)
			}
		}
	}))
	defer srv.Close()

	c := New("t", srv.URL, "tok")
	u, _ := c.AttachURL("ses_1")
	stdinR, stdinW := io.Pipe()
	var out bytes.Buffer
	var outMu sync.Mutex
	resize := make(chan Size, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- Attach(context.Background(), AttachOptions{
			URL: u, Token: "tok", Stdin: stdinR,
			Stdout:      writerFunc(func(p []byte) (int, error) { outMu.Lock(); defer outMu.Unlock(); return out.Write(p) }),
			InitialSize: &Size{Rows: 24, Cols: 80}, Resize: resize, DetachKey: DetachKey,
		})
	}()
	expect := func(want string) {
		t.Helper()
		select {
		case g := <-got:
			if g != want {
				t.Fatalf("server got %q want %q", g, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for %q", want)
		}
	}
	expect(`T:{"type":"resize","rows":24,"cols":80}`)
	_, _ = stdinW.Write([]byte("ls\r"))
	expect("B:ls\r")
	resize <- Size{Rows: 50, Cols: 120}
	expect(`T:{"type":"resize","rows":50,"cols":120}`)
	_, _ = stdinW.Write([]byte{'x', DetachKey, 'y'})
	expect("B:x")
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrDetached) {
			t.Fatalf("want ErrDetached, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("attach did not return after detach")
	}
	outMu.Lock()
	defer outMu.Unlock()
	if out.String() != "hello$ " {
		t.Fatalf("stdout %q (control frame must be swallowed)", out.String())
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestValidateParameters(t *testing.T) {
	spec := map[string]Field{
		"title":    {Type: "string"},
		"priority": {Type: "string", Enum: []string{"low", "high"}},
		"max":      {Type: "number"},
		"dry":      {Type: "boolean", Optional: true},
		"note":     {Type: "string", Optional: true},
	}
	p := map[string]any{"title": "x", "priority": "medium", "max": "3", "dry": "true"}
	probs := ValidateParameters([]string{"title", "priority", "max", "workspaceId"}, spec, p)
	joined := strings.Join(probs, "; ")
	if !strings.Contains(joined, `"workspaceId" is required`) || !strings.Contains(joined, "must be one of") {
		t.Fatalf("problems: %v", probs)
	}
	if p["max"] != 3.0 || p["dry"] != true {
		t.Fatalf("coercion failed: %v", p)
	}
	if len(probs) != 2 {
		t.Fatalf("want 2 problems, got %v", probs)
	}
}

func TestResolveTokenOrder(t *testing.T) {
	old := keychainLookup
	defer func() { keychainLookup = old }()
	keychainLookup = func(_ context.Context, svc, acct string) (string, error) {
		if svc != KeychainService || acct != "home-lab" {
			t.Errorf("keychain %s %s", svc, acct)
		}
		return "kc-token", nil
	}
	ep := config.CloudStackEndpoint{Name: "home-lab", URL: "http://x", Token: "file-token"}
	if TokenEnvVar("home-lab") != "CHIEF_CLOUDSTACK_TOKEN_HOME_LAB" {
		t.Fatal(TokenEnvVar("home-lab"))
	}
	t.Setenv("CHIEF_CLOUDSTACK_TOKEN_HOME_LAB", "env-token")
	if tok, _ := ResolveToken(context.Background(), ep); tok != "env-token" {
		t.Fatalf("env should win, got %s", tok)
	}
	t.Setenv("CHIEF_CLOUDSTACK_TOKEN_HOME_LAB", "")
	if tok, _ := ResolveToken(context.Background(), ep); tok != "kc-token" {
		t.Fatalf("keychain should win, got %s", tok)
	}
	keychainLookup = func(context.Context, string, string) (string, error) { return "", errors.New("nope") }
	if tok, _ := ResolveToken(context.Background(), ep); tok != "file-token" {
		t.Fatalf("file fallback, got %s", tok)
	}
	ep.Token = ""
	if _, err := ResolveToken(context.Background(), ep); err == nil {
		t.Fatal("want error with no token anywhere")
	}
}
