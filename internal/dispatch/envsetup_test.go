package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geekychris/chief/internal/cloudstack"
)

func TestProposeRecipe(t *testing.T) {
	var resolved map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/recipes/base-images":
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"ubuntu-agent"}},{"metadata":{"name":"java-21-agent"}}]}`)
		case "/v1/recipes/packs":
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"claude-code"}},{"metadata":{"name":"git-tools"}},{"metadata":{"name":"go"}},{"metadata":{"name":"node"}}]}`)
		case "/v1/recipes/bundles":
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"backend-go"}}]}`)
		case "/v1/recipes:detect-devcontainer":
			var b map[string]string
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b["repo"] != "me/demo" {
				t.Errorf("detect repo %v", b)
			}
			_, _ = io.WriteString(w, `{"detected":false,"reason":"none"}`)
		case "/v1/recipes:resolve":
			_ = json.NewDecoder(r.Body).Decode(&resolved)
			_, _ = io.WriteString(w, `{"contentHash":"h"}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x"), 0o644)
	fc := &fakeClaude{reply: `{"base":"ubuntu-agent","packs":["go","not-a-pack"],"bundle":"","rationale":"go module"}`}
	p, err := ProposeRecipe(context.Background(), cloudstack.New("t", srv.URL, ""), fc, dir, "https://github.com/me/demo", "main")
	if err != nil {
		t.Fatal(err)
	}
	if p.Recipe.Base != "ubuntu-agent" || strings.Join(p.Recipe.Packs, ",") != "claude-code,git-tools,go" || !p.Resolved {
		t.Fatalf("proposal %+v", p)
	}
	if !strings.Contains(fc.prompt, "go.mod") || !strings.Contains(fc.prompt, "backend-go") {
		t.Fatalf("prompt %s", fc.prompt)
	}
	if resolved["spec"].(map[string]any)["environment"].(map[string]any)["base"] != "ubuntu-agent" {
		t.Fatalf("resolve body %v", resolved)
	}
}

func TestLocalRepoURL(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[core]\n\tbare = false\n[remote \"origin\"]\n\turl = git@github.com:me/demo.git\n"), 0o644)
	if u := LocalRepoURL(dir); u != "https://github.com/me/demo" {
		t.Fatalf("url %q", u)
	}
}
