package claudetrace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSlugForPath(t *testing.T) {
	cases := map[string]string{
		"/Users/chris/code/claude_world/chief": "-Users-chris-code-claude-world-chief",
		"/foo":                                 "-foo",
		"foo":                                  "-foo",
		"/foo/bar/":                            "-foo-bar",
	}
	for in, want := range cases {
		if got := SlugForPath(in); got != want {
			t.Errorf("SlugForPath(%q) = %q, want %q", in, got, want)
		}
	}
	if SlugForPath("foo_bar") != SlugForPath("foo/bar") {
		t.Error("expected foo_bar and foo/bar to collide")
	}
}

func TestListSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := "/work/my_proj"

	got, err := ListSessions(cwd)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("missing dir: got %v, %v; want empty non-nil, nil", got, err)
	}

	dir := filepath.Join(home, ".claude", "projects", SlugForPath(cwd))
	if err := os.MkdirAll(filepath.Join(dir, "subdir.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	write := func(name, content string, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	write("old.jsonl", "abc", 0)
	write("new.jsonl", "abcdef", 10*time.Minute)
	write("notes.txt", "ignored", 20*time.Minute)

	got, err = ListSessions(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(got), got)
	}
	if got[0].ID != "new" || got[0].Size != 6 || got[1].ID != "old" || got[1].Size != 3 {
		t.Errorf("unexpected order/contents: %+v", got)
	}
	if got[0].Path != filepath.Join(dir, "new.jsonl") {
		t.Errorf("path = %q", got[0].Path)
	}
}
