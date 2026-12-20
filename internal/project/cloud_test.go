package project

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geekychris/chief/internal/store"
)

func newCloudTestProject(t *testing.T, backlogMD string) (*Manager, store.Project, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := os.WriteFile(filepath.Join(dir, "backlog.md"), []byte(backlogMD), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := New(st)
	proj, err := mgr.Register(context.Background(), RegisterOpts{Path: dir, Name: "cloudy"})
	if err != nil {
		t.Fatal(err)
	}
	return mgr, proj, dir
}

func TestCloudCfgRoundTrip(t *testing.T) {
	mgr, proj, _ := newCloudTestProject(t, "## Backlog\n- [ ] {id:aaaa} x\n")
	ctx := context.Background()
	_, err := mgr.WriteYAML(ctx, proj.ID, func(pf *ProjectFile) {
		pf.Cloud = CloudCfg{
			Endpoint: "home", ProjectID: "prj_1", RepoURL: "https://github.com/o/r",
			DefaultWorkflow: "interactive-session",
			Recipe:          CloudRecipe{Base: "ubuntu-agent", Packs: []string{"claude-code", "go"}},
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	pf, err := mgr.ReadYAML(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pf.Cloud.Endpoint != "home" || pf.Cloud.Recipe.Base != "ubuntu-agent" || len(pf.Cloud.Recipe.Packs) != 2 || pf.Cloud.Recipe.IsZero() {
		t.Fatalf("cloud cfg = %+v", pf.Cloud)
	}
}

func TestBacklogTaskAndBodyLineAndMarkDone(t *testing.T) {
	mgr, _, dir := newCloudTestProject(t, "## Backlog\n- [ ] {id:aaaa} Ship [env:+go] [workflow:wf]\n- [ ] {id:bbbb} Other\n")
	ctx := context.Background()
	bt, err := mgr.BacklogTask(ctx, "aaaa")
	if err != nil || bt.Env != "+go" || bt.Workflow != "wf" {
		t.Fatalf("BacklogTask = %+v, %v", bt, err)
	}
	if err := mgr.AppendTaskBodyLine(ctx, "aaaa", "- PR: https://x/pull/1"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "backlog.md"))
	if !strings.Contains(string(b), "{id:aaaa} Ship [env:+go] [workflow:wf]\n  - PR: https://x/pull/1\n") {
		t.Fatalf("backlog after append:\n%s", b)
	}
	if err := mgr.MarkTaskDone(ctx, "aaaa"); err != nil {
		t.Fatal(err)
	}
	tk, err := mgr.Store.GetTask(ctx, "aaaa")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskDone {
		t.Fatalf("status = %s", tk.Status)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "backlog.md"))
	if strings.Contains(string(b), "{id:aaaa}") {
		t.Fatalf("done task should be swept out of backlog.md:\n%s", b)
	}
}
