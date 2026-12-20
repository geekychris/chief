package backlog

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseEnvAndWorkflowTags(t *testing.T) {
	src := "## Cloud\n" +
		"- [ ] {id:ab12} Port the parser [env:+go,+node] [workflow:ticket-plan] [priority:high]\n" +
		"- [ ] {id:cd34} Build the C++ thing [env:cpp-dev]\n" +
		"- [ ] {id:ef56} Plain task\n"
	tasks := ParseFile(src)
	if len(tasks) != 3 {
		t.Fatalf("want 3 tasks, got %d", len(tasks))
	}
	if tasks[0].Env != "+go,+node" || tasks[0].Workflow != "ticket-plan" || tasks[0].Title != "Port the parser" || tasks[0].Priority != 5 {
		t.Fatalf("task0 = %+v", tasks[0])
	}
	if tasks[1].Env != "cpp-dev" || tasks[1].Workflow != "" {
		t.Fatalf("task1 = %+v", tasks[1])
	}
	if tasks[2].Env != "" || tasks[2].Workflow != "" {
		t.Fatalf("task2 = %+v", tasks[2])
	}
}

func TestParseEnvTag(t *testing.T) {
	cases := map[string]EnvSpec{
		"+go,+node":         {AddPacks: []string{"go", "node"}},
		"cpp-dev":           {Bundle: "cpp-dev"},
		" +rust , backend ": {AddPacks: []string{"rust"}, Bundle: "backend"},
		"":                  {},
		"+,,":               {},
	}
	for in, want := range cases {
		got := ParseEnvTag(in)
		if !reflect.DeepEqual(got.AddPacks, want.AddPacks) && !(len(got.AddPacks) == 0 && len(want.AddPacks) == 0) {
			t.Errorf("%q packs = %v want %v", in, got.AddPacks, want.AddPacks)
		}
		if got.Bundle != want.Bundle {
			t.Errorf("%q bundle = %q want %q", in, got.Bundle, want.Bundle)
		}
	}
	if s := (EnvSpec{AddPacks: []string{"go"}, Bundle: "b"}).String(); s != "+go,b" {
		t.Fatalf("String() = %q", s)
	}
}

func TestAppendRoundTripsCloudTags(t *testing.T) {
	out, err := AppendToFile("", NewTaskInput{ID: "ab12", Title: "Ship it", Env: "+go", Workflow: "interactive-session"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "- [ ] {id:ab12} Ship it [env:+go] [workflow:interactive-session]") {
		t.Fatalf("rendered:\n%s", out)
	}
	tasks := ParseFile(out)
	if len(tasks) != 1 || tasks[0].Env != "+go" || tasks[0].Workflow != "interactive-session" || tasks[0].Title != "Ship it" {
		t.Fatalf("round trip = %+v", tasks)
	}
}

func TestUpdateTaskPreservesCloudTagsByDefault(t *testing.T) {
	src := "## Backlog\n- [ ] {id:ab12} Old title [env:cpp-dev] [workflow:review]\n  body line\n"
	tasks := ParseFile(src)
	out, err := UpdateTask(src, tasks, UpdateTaskInput{ID: "ab12", Title: "New title", Priority: 2})
	if err != nil {
		t.Fatal(err)
	}
	re := ParseFile(out)
	if re[0].Title != "New title" || re[0].Env != "cpp-dev" || re[0].Workflow != "review" || re[0].Body != "  body line" {
		t.Fatalf("tags/body not preserved: %+v\n%s", re[0], out)
	}
	// Explicit clear.
	empty := ""
	out2, err := UpdateTask(out, re, UpdateTaskInput{ID: "ab12", Title: "New title", Env: &empty})
	if err != nil {
		t.Fatal(err)
	}
	re2 := ParseFile(out2)
	if re2[0].Env != "" || re2[0].Workflow != "review" {
		t.Fatalf("clear env failed: %+v", re2[0])
	}
}

func TestAppendBodyLine(t *testing.T) {
	src := "## Backlog\n" +
		"- [ ] {id:ab12} First [env:+go] [blocks:cd34]\n" +
		"  existing body\n" +
		"- [ ] {id:cd34} Second\n"
	tasks := ParseFile(src)
	out, err := AppendBodyLine(src, tasks, "ab12", "- PR: https://github.com/o/r/pull/7")
	if err != nil {
		t.Fatal(err)
	}
	want := "## Backlog\n" +
		"- [ ] {id:ab12} First [env:+go] [blocks:cd34]\n" +
		"  existing body\n" +
		"  - PR: https://github.com/o/r/pull/7\n" +
		"- [ ] {id:cd34} Second\n"
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	// Idempotent.
	again, err := AppendBodyLine(out, ParseFile(out), "ab12", "- PR: https://github.com/o/r/pull/7")
	if err != nil || again != out {
		t.Fatalf("not idempotent: %v\n%s", err, again)
	}
	// Task with no body; last in file.
	out3, err := AppendBodyLine(out, ParseFile(out), "cd34", "note")
	if err != nil || !strings.HasSuffix(out3, "- [ ] {id:cd34} Second\n  note\n") {
		t.Fatalf("no-body append: %v\n%s", err, out3)
	}
}
