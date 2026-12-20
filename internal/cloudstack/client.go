// Package cloudstack is chief's HTTP client for a cloud_stack control
// plane. Chief always initiates (polling); cloud_stack never calls chief.
// Every route is under /v1 and authenticated with a shared bearer token.
//
// The client degrades gracefully against older cloud_stack builds: routes
// introduced by the chief⇄cloud_stack contract (workflow catalog,
// workspace label filters) fall back to older equivalents or report
// ErrUnsupported so callers can keep their own mapping.
package cloudstack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrUnsupported is returned when the endpoint lacks a contract route
// (404/405 on a path chief knows is optional).
var ErrUnsupported = errors.New("cloud_stack endpoint does not support this route")

// APIError is a non-2xx reply.
type APIError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *APIError) Error() string {
	msg := strings.TrimSpace(e.Body)
	var env struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(e.Body), &env) == nil && env.Error != "" {
		msg = env.Error
	}
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return fmt.Sprintf("cloud_stack %s %s: %d %s", e.Method, e.Path, e.Status, msg)
}

// IsNotFound reports whether err is a 404 (or 405, which chi returns for a
// path that exists only under another verb) from cloud_stack.
func IsNotFound(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status == http.StatusNotFound || ae.Status == http.StatusMethodNotAllowed
	}
	return false
}

// IsConflict reports whether err is a 409 from cloud_stack — e.g. a
// workspace slug still held by an archived workspace.
func IsConflict(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusConflict
}

// Client talks to one cloud_stack endpoint.
type Client struct {
	Name    string // endpoint name from config (for labels + messages)
	BaseURL string // e.g. https://cloud.example.com — no trailing /v1
	Token   string
	HTTP    *http.Client
}

// New returns a client with a sane default timeout.
func New(name, baseURL, token string) *Client {
	return &Client{
		Name:    name,
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// do issues method path (relative to /v1) with an optional JSON body and
// decodes a JSON reply into out (nil = discard).
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+"/v1"+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("cloud_stack %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Body: string(raw)}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("cloud_stack %s %s: decode: %w", method, path, err)
	}
	return nil
}

// ---------- catalog ----------

// Catalog returns the workflow catalog, optionally filtered by tag. When
// the endpoint predates GET /v1/workflow-catalog it falls back to
// GET /v1/workflows and keeps the latest published version per name
// (tag filtering is then applied client-side to whatever catalog blocks
// exist).
func (c *Client) Catalog(ctx context.Context, tag string) ([]CatalogEntry, error) {
	path := "/workflow-catalog"
	if tag != "" {
		path += "?tag=" + url.QueryEscape(tag)
	}
	var env struct {
		Items []CatalogEntry `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, path, nil, &env)
	if err == nil {
		return env.Items, nil
	}
	if !IsNotFound(err) {
		return nil, err
	}
	var defs struct {
		Definitions []definition `json:"definitions"`
	}
	if err := c.do(ctx, http.MethodGet, "/workflows", nil, &defs); err != nil {
		return nil, err
	}
	return latestPublished(defs.Definitions, tag), nil
}

func latestPublished(defs []definition, tag string) []CatalogEntry {
	latest := map[string]definition{}
	for _, d := range defs {
		if d.State != "" && d.State != "published" {
			continue
		}
		cur, ok := latest[d.Name]
		if !ok || d.CreatedAt.After(cur.CreatedAt) {
			latest[d.Name] = d
		}
	}
	out := make([]CatalogEntry, 0, len(latest))
	for _, d := range latest {
		e := CatalogEntry{
			Name: d.Name, Version: d.Version, Digest: d.Digest,
			Catalog: d.Catalog, Parameters: d.Parameters, ParameterSpec: d.ParameterSpec,
		}
		if tag != "" && !e.HasTag(tag) {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ---------- recipes ----------

// ResolveRecipe validates a manifest via POST /v1/recipes:resolve and
// returns the resolved recipe as raw JSON (chief only needs to know that
// it resolves, plus whatever it wants to show the user).
func (c *Client) ResolveRecipe(ctx context.Context, m Manifest) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodPost, "/recipes:resolve", m, &out)
	return out, err
}

// DetectDevcontainer asks cloud_stack to look for a devcontainer.json in a
// GitHub repo ("owner/name") and translate it to a manifest.
func (c *Client) DetectDevcontainer(ctx context.Context, repo, branch string) (DetectResult, error) {
	var out DetectResult
	err := c.do(ctx, http.MethodPost, "/recipes:detect-devcontainer", map[string]string{
		"repo": repo, "branch": branch,
	}, &out)
	return out, err
}

// ListPacks / ListBundles / ListBases return the recipe building blocks.
func (c *Client) ListPacks(ctx context.Context) ([]CatalogItem, error) {
	return c.listItems(ctx, "/recipes/packs")
}

func (c *Client) ListBundles(ctx context.Context) ([]CatalogItem, error) {
	return c.listItems(ctx, "/recipes/bundles")
}

func (c *Client) ListBases(ctx context.Context) ([]CatalogItem, error) {
	return c.listItems(ctx, "/recipes/base-images")
}

func (c *Client) listItems(ctx context.Context, path string) ([]CatalogItem, error) {
	var env struct {
		Items []CatalogItem `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, path, nil, &env)
	return env.Items, err
}

// ---------- workspaces ----------

// CreateWorkspaceFromRecipe creates (and auto-starts) a workspace in the
// given cloud_stack project from a manifest.
func (c *Client) CreateWorkspaceFromRecipe(ctx context.Context, projectID string, m Manifest) (CreateWorkspaceResult, error) {
	var out CreateWorkspaceResult
	err := c.do(ctx, http.MethodPost, "/projects/"+url.PathEscape(projectID)+"/workspaces:from-recipe", m, &out)
	return out, err
}

func (c *Client) GetWorkspace(ctx context.Context, id string) (Workspace, error) {
	var out Workspace
	err := c.do(ctx, http.MethodGet, "/workspaces/"+url.PathEscape(id), nil, &out)
	return out, err
}

// WorkspacesByLabel lists workspaces matching every label (AND). Returns
// ErrUnsupported when the endpoint has no label filter yet — callers then
// rely on chief's own task→workspace mapping.
func (c *Client) WorkspacesByLabel(ctx context.Context, labels map[string]string) ([]Workspace, error) {
	q := url.Values{}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		q.Add("label", k+"="+labels[k])
	}
	var env struct {
		Items []Workspace `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, "/workspaces?"+q.Encode(), nil, &env)
	if IsNotFound(err) {
		return nil, ErrUnsupported
	}
	return env.Items, err
}

// Runtimes lists a workspace's runtimes (newest state wins in callers).
func (c *Client) Runtimes(ctx context.Context, workspaceID string) ([]Runtime, error) {
	var env struct {
		Items []Runtime `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, "/workspaces/"+url.PathEscape(workspaceID)+"/runtimes", nil, &env)
	return env.Items, err
}

func (c *Client) GetRuntime(ctx context.Context, id string) (Runtime, error) {
	var out Runtime
	err := c.do(ctx, http.MethodGet, "/runtimes/"+url.PathEscape(id), nil, &out)
	return out, err
}

// SuspendWorkspace / ArchiveWorkspace drive the workspace lifecycle.
func (c *Client) SuspendWorkspace(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/workspaces/"+url.PathEscape(id)+":suspend", nil, nil)
}

func (c *Client) ArchiveWorkspace(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/workspaces/"+url.PathEscape(id)+":archive", nil, nil)
}

// ---------- sessions ----------

func (c *Client) CreateSession(ctx context.Context, workspaceID string, req CreateSessionRequest) (SessionView, error) {
	var out SessionView
	err := c.do(ctx, http.MethodPost, "/workspaces/"+url.PathEscape(workspaceID)+"/sessions", req, &out)
	return out, err
}

func (c *Client) GetSession(ctx context.Context, id string) (SessionView, error) {
	var out SessionView
	err := c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(id), nil, &out)
	return out, err
}

// WorkspaceSessions lists a workspace's sessions (durable + live overlay).
func (c *Client) WorkspaceSessions(ctx context.Context, workspaceID string) ([]SessionView, error) {
	var env struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/workspaces/"+url.PathEscape(workspaceID)+"/sessions", nil, &env); err != nil {
		return nil, err
	}
	out := make([]SessionView, 0, len(env.Items))
	for _, raw := range env.Items {
		// Items are either {session, live} or a flat session row depending
		// on the cloud_stack build; accept both.
		var v SessionView
		if err := json.Unmarshal(raw, &v); err == nil && v.Session.ID != "" {
			out = append(out, v)
			continue
		}
		var s Session
		if err := json.Unmarshal(raw, &s); err == nil && s.ID != "" {
			out = append(out, SessionView{Session: s})
		}
	}
	return out, nil
}

// SendInput writes text to a session's PTY. appendNewline=true makes the
// supervisor append "\r" (Enter) in the same write.
func (c *Client) SendInput(ctx context.Context, sessionID, text string, appendNewline bool) error {
	return c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(sessionID)+"/input", map[string]any{
		"text": text, "appendNewline": appendNewline,
	}, nil)
}

// SendAndRunGap is the pause between typing a prompt and pressing Enter.
// Same reason as cmux.SendAndRun: TUIs like claude treat a paste that
// ends in "\r" as a bracketed paste and may not submit it.
var SendAndRunGap = 150 * time.Millisecond

// SendAndRun types text (trailing newlines trimmed) and then submits it
// with a separate Enter keystroke — the cloud twin of cmux.SendAndRun.
func (c *Client) SendAndRun(ctx context.Context, sessionID, text string) error {
	trimmed := strings.TrimRight(text, "\r\n")
	if trimmed != "" {
		if err := c.SendInput(ctx, sessionID, trimmed, false); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(SendAndRunGap):
		}
	}
	return c.SendInput(ctx, sessionID, "", true)
}

// AttachURL is the WebSocket URL for a session's PTY. The token travels
// as a query parameter because WebSocket clients in browsers cannot set
// headers; chief's attach also sends the Authorization header.
func (c *Client) AttachURL(sessionID string) (string, error) {
	u, err := url.Parse(strings.TrimRight(c.BaseURL, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported cloud_stack URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/sessions/" + url.PathEscape(sessionID) + "/attach"
	if c.Token != "" {
		q := u.Query()
		q.Set("token", c.Token)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

// ---------- workflow runs ----------

func (c *Client) StartRun(ctx context.Context, req StartRunRequest) (Run, error) {
	var out Run
	err := c.do(ctx, http.MethodPost, "/workflow-runs", req, &out)
	return out, err
}

func (c *Client) GetRun(ctx context.Context, id string) (RunSnapshot, error) {
	var out RunSnapshot
	err := c.do(ctx, http.MethodGet, "/workflow-runs/"+url.PathEscape(id), nil, &out)
	return out, err
}

// RunEvents returns events with sequence > after, plus the new cursor.
func (c *Client) RunEvents(ctx context.Context, id string, after int) ([]RunEvent, int, error) {
	var env struct {
		Events []RunEvent `json:"events"`
		Cursor int        `json:"cursor"`
	}
	err := c.do(ctx, http.MethodGet, "/workflow-runs/"+url.PathEscape(id)+"/events?after="+strconv.Itoa(after), nil, &env)
	if err != nil {
		return nil, after, err
	}
	if env.Cursor < after {
		env.Cursor = after
	}
	return env.Events, env.Cursor, nil
}

// HumanTasks lists workflow human tasks; openOnly filters to open ones.
func (c *Client) HumanTasks(ctx context.Context, openOnly bool) ([]HumanTask, error) {
	path := "/workflow-human-tasks"
	if openOnly {
		path += "?open=1"
	}
	var env struct {
		Tasks []HumanTask `json:"tasks"`
	}
	err := c.do(ctx, http.MethodGet, path, nil, &env)
	return env.Tasks, err
}

func (c *Client) GetHumanTask(ctx context.Context, id string) (HumanTask, error) {
	var out HumanTask
	err := c.do(ctx, http.MethodGet, "/workflow-human-tasks/"+url.PathEscape(id), nil, &out)
	return out, err
}

// RespondHumanTask records a decision. expectedRevision must match the
// task's current revision (cloud_stack refuses conflicting replies).
func (c *Client) RespondHumanTask(ctx context.Context, id string, expectedRevision int, response map[string]any) (HumanTask, error) {
	var out HumanTask
	err := c.do(ctx, http.MethodPost, "/workflow-human-tasks/"+url.PathEscape(id)+"/responses", map[string]any{
		"expectedRevision": expectedRevision,
		"response":         response,
	}, &out)
	return out, err
}

// Transcript is GET /v1/sessions/{id}/transcript — the durable PTY output
// record (survives the pod). Data is the concatenated output after the
// requested offset; NextOffset is the cursor for the following call.
type Transcript struct {
	SessionID  string `json:"sessionId"`
	State      string `json:"state"`
	Data       []byte `json:"data"`
	NextOffset int64  `json:"nextOffset"`
	Complete   bool   `json:"complete"`
}

func (c *Client) SessionTranscript(ctx context.Context, id string, after int64) (Transcript, error) {
	var out Transcript
	err := c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(id)+"/transcript?after="+strconv.FormatInt(after, 10), nil, &out)
	return out, err
}

// StackProfile fetches an SDLC stack profile by name — the value an SDLC
// workflow's `stack` parameter takes.
func (c *Client) StackProfile(ctx context.Context, name string) (map[string]any, error) {
	var out map[string]any
	if err := c.do(ctx, http.MethodGet, "/sdlc/stacks/"+url.PathEscape(name), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}
