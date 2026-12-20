package cmux

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeCmux writes a shell script that logs its argv and prints canned
// output per verb.
func fakeCmux(t *testing.T) (bin, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "log")
	bin = filepath.Join(dir, "cmux")
	script := `#!/bin/sh
echo "$@" >> "` + logPath + `"
case "$*" in
  *"workspace list"*) echo '{"workspaces":[{"ref":"workspace:7","current_directory":"/x"}]}' ;;
  *new-workspace*) echo "OK workspace:12 surface:40" ;;
  *new-surface*) echo "OK surface:41 pane:3" ;;
  *) echo OK ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logPath
}

func TestOpenCommandNewWorkspace(t *testing.T) {
	bin, logPath := fakeCmux(t)
	c := &Client{Binary: bin}
	res, err := c.OpenCommand(context.Background(), "", "demo #ab12 (cloud)", "/repo", "chief attach ab12")
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkspaceRef != "workspace:12" || res.SurfaceRef != "surface:40" || !res.NewWorkspace {
		t.Fatalf("res %+v", res)
	}
	log, _ := os.ReadFile(logPath)
	if !strings.Contains(string(log), "new-workspace --name demo #ab12 (cloud) --command chief attach ab12 --focus true --cwd /repo") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestOpenCommandReusesWorkspace(t *testing.T) {
	bin, logPath := fakeCmux(t)
	c := &Client{Binary: bin}
	res, err := c.OpenCommand(context.Background(), "workspace:7", "n", "", "chief attach ab12 --term")
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkspaceRef != "workspace:7" || res.SurfaceRef != "surface:41" || res.NewWorkspace {
		t.Fatalf("res %+v", res)
	}
	log, _ := os.ReadFile(logPath)
	s := string(log)
	if !strings.Contains(s, "new-surface --type terminal --workspace workspace:7") ||
		!strings.Contains(s, "send --surface surface:41 -- chief attach ab12 --term") ||
		!strings.Contains(s, "send-key --surface surface:41 -- enter") {
		t.Fatalf("log:\n%s", s)
	}
}

func TestParseRefFromOutput(t *testing.T) {
	if parseRefFromOutput("created workspace:3 ok", "workspace:") != "workspace:3" || parseRefFromOutput("nothing", "workspace:") != "" {
		t.Fatal("parseRefFromOutput")
	}
}
