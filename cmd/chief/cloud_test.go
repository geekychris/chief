package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/geekychris/chief/internal/dispatch"
	"github.com/geekychris/chief/internal/methods"
)

func TestApplyEnvFlags(t *testing.T) {
	in := dispatch.Env{Base: "ubuntu-agent", Packs: []string{"claude-code", "go"}, Bundle: "go-dev"}
	if got := applyEnvFlags(in, "", "", "+node,+go"); strings.Join(got.Packs, ",") != "claude-code,go,node" || got.Bundle != "go-dev" {
		t.Fatalf("add: %+v", got)
	}
	got := applyEnvFlags(in, "debian", "none", "rust,+node")
	if got.Base != "debian" || got.Bundle != "" || strings.Join(got.Packs, ",") != "rust,node" {
		t.Fatalf("replace: %+v", got)
	}
	if strings.Join(in.Packs, ",") != "claude-code,go" {
		t.Fatal("input mutated")
	}
}

func TestPrintCatalog(t *testing.T) {
	var b bytes.Buffer
	printCatalog(&b, methods.DispatchCatalogResponse{Endpoint: "home", Entries: []methods.CatalogRow{
		{Name: "interactive-session", Builtin: true, Title: "Interactive"},
		{Name: "ticket-review", Version: "2", Title: "Review", WhenToUse: "medium tickets", Interactive: true},
	}})
	out := b.String()
	for _, want := range []string{"interactive-session [built-in]", "ticket-review@2 [needs a human]", "when to use: medium tickets"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}
