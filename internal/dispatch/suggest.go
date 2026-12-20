package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/geekychris/chief/internal/cloudstack"
	"github.com/geekychris/chief/internal/store"
)

// JSONRunner is the slice of orchestrator.ClaudeShell suggestion needs
// (swapped for a fake in tests).
type JSONRunner interface {
	RunJSON(ctx context.Context, prompt string, into any) error
}

// SuggestInput is everything the suggester knows about a ticket.
type SuggestInput struct {
	Task        store.Task
	ProjectName string
	RepoURL     string
	BaseBranch  string
	Branch      string
	// EnvTag / WorkflowTag are the raw [env:] / [workflow:] tag values.
	EnvTag      string
	WorkflowTag string
	// Override forces a workflow name (or ModeInteractive) — from
	// `chief dispatch --workflow`. Beats the tag.
	Override string
	// DefaultWorkflow comes from project.yaml cloud.default_workflow.
	DefaultWorkflow string
	// Estimate is the estimator's size (S/M/L) from task metadata, if any.
	Estimate string
	// Packs/Bundle/Base describe the project's configured recipe.
	Base   string
	Packs  []string
	Bundle string
	// Stack is the stack profile (GET /v1/sdlc/stacks/{name}) for workflows
	// that declare a `stack` parameter — the SDLC family. Nil when the
	// catalog has none or the endpoint could not provide it.
	Stack map[string]any
	// Catalog is the endpoint's workflow catalog (tag ticket preferred).
	Catalog []cloudstack.CatalogEntry
}

// SuggestEnv is the environment part of a suggestion.
type SuggestEnv struct {
	AddPacks []string `json:"add_packs,omitempty"`
	Bundle   string   `json:"bundle,omitempty"`
}

// Suggestion is chief's proposed dispatch, shown to the user for
// confirmation.
type Suggestion struct {
	Mode       string         `json:"mode"` // ModeInteractive | ModeWorkflow
	Workflow   string         `json:"workflow,omitempty"`
	Version    string         `json:"version,omitempty"`
	Digest     string         `json:"digest,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty"`
	Env        SuggestEnv     `json:"env"`
	Rationale  string         `json:"rationale,omitempty"`
	// Source records how the suggestion was produced: "claude", "tag",
	// "override", "default", "fallback".
	Source string `json:"source,omitempty"`
	// Problems lists parameter validation failures; a suggestion with
	// problems must not be dispatched without edits.
	Problems []string `json:"problems,omitempty"`
}

// WorkspacePlaceholder stands in for the workspace id in a suggestion's
// parameters; Runner substitutes the real id once the workspace exists.
const WorkspacePlaceholder = "${workspaceId}"

// rawSuggestion is the strict JSON shape requested from claude -p.
type rawSuggestion struct {
	Mode       string         `json:"mode"`
	Workflow   string         `json:"workflow"`
	Version    string         `json:"version"`
	Parameters map[string]any `json:"parameters"`
	Env        SuggestEnv     `json:"env"`
	Rationale  string         `json:"rationale"`
}

// Suggest produces a dispatch suggestion. claude may be nil (or fail), in
// which case the tag / override / project default / interactive-session
// is used and parameters are auto-filled only.
func Suggest(ctx context.Context, claude JSONRunner, in SuggestInput) Suggestion {
	forced := in.Override
	source := "override"
	if forced == "" && in.WorkflowTag != "" {
		forced, source = in.WorkflowTag, "tag"
	}

	var s Suggestion
	switch {
	case forced == ModeInteractive:
		s = Suggestion{Mode: ModeInteractive, Source: source, Rationale: "requested via " + source}
	case claude != nil:
		var raw rawSuggestion
		err := claude.RunJSON(ctx, BuildSuggestPrompt(in, forced), &raw)
		if err == nil {
			s = Suggestion{
				Mode: raw.Mode, Workflow: raw.Workflow, Version: raw.Version,
				Parameters: raw.Parameters, Env: raw.Env, Rationale: raw.Rationale, Source: "claude",
			}
			if forced != "" && s.Workflow != forced {
				s.Mode, s.Workflow, s.Version = ModeWorkflow, forced, ""
				s.Source = source
			}
		} else {
			s = fallbackSuggestion(in, forced, source)
			s.Rationale = strings.TrimSpace(s.Rationale + " (claude unavailable: " + err.Error() + ")")
		}
	default:
		s = fallbackSuggestion(in, forced, source)
	}
	return Finalize(s, in)
}

func fallbackSuggestion(in SuggestInput, forced, source string) Suggestion {
	if forced != "" {
		if forced == ModeInteractive {
			return Suggestion{Mode: ModeInteractive, Source: source}
		}
		return Suggestion{Mode: ModeWorkflow, Workflow: forced, Source: source, Rationale: "requested via " + source}
	}
	if in.DefaultWorkflow != "" && in.DefaultWorkflow != ModeInteractive {
		return Suggestion{Mode: ModeWorkflow, Workflow: in.DefaultWorkflow, Source: "default", Rationale: "project default_workflow"}
	}
	return Suggestion{Mode: ModeInteractive, Source: "fallback", Rationale: "interactive session (no workflow suggestion available)"}
}

// Finalize normalises a suggestion against the catalog: resolves the
// workflow's version/digest, merges the ticket's [env:] tag, auto-fills
// the standard parameters and validates the rest against parameterSpec.
func Finalize(s Suggestion, in SuggestInput) Suggestion {
	if s.Mode == "" {
		if s.Workflow == "" || s.Workflow == ModeInteractive {
			s.Mode = ModeInteractive
		} else {
			s.Mode = ModeWorkflow
		}
	}
	if s.Workflow == ModeInteractive {
		s.Mode, s.Workflow = ModeInteractive, ""
	}
	// Env: the ticket tag always applies on top of whatever was suggested.
	if in.EnvTag != "" {
		for _, item := range strings.Split(in.EnvTag, ",") {
			item = strings.TrimSpace(item)
			switch {
			case item == "":
			case strings.HasPrefix(item, "+"):
				if p := strings.TrimSpace(item[1:]); p != "" {
					s.Env.AddPacks = appendUnique(s.Env.AddPacks, p)
				}
			default:
				s.Env.Bundle = item
			}
		}
	}
	// Drop packs the recipe already has.
	var add []string
	for _, p := range s.Env.AddPacks {
		if !contains(in.Packs, p) {
			add = appendUnique(add, p)
		}
	}
	s.Env.AddPacks = add

	if s.Mode != ModeWorkflow {
		s.Parameters = nil
		s.Version, s.Digest = "", ""
		return s
	}
	entry, ok := findEntry(in.Catalog, s.Workflow)
	if !ok {
		s.Problems = append(s.Problems, fmt.Sprintf("workflow %q is not in the endpoint's catalog", s.Workflow))
		return s
	}
	if s.Version == "" || s.Version != entry.Version {
		s.Version = entry.Version
	}
	s.Digest = entry.Digest
	if s.Parameters == nil {
		s.Parameters = map[string]any{}
	}
	AutoFill(s.Parameters, entry, in)
	// Validate with the workspace placeholder counted as present.
	s.Problems = append(s.Problems, cloudstack.ValidateParameters(entry.Parameters, entry.ParameterSpec, s.Parameters)...)
	// Requirements the recipe can't satisfy are surfaced, not fatal.
	if entry.Catalog != nil {
		for _, capName := range entry.Catalog.RequiredCapabilities {
			if !contains(in.Packs, capName) && !contains(s.Env.AddPacks, capName) && in.Bundle == "" && s.Env.Bundle == "" {
				s.Env.AddPacks = appendUnique(s.Env.AddPacks, capName)
			}
		}
	}
	return s
}

// AutoFill sets the parameters chief can derive itself whenever the
// definition declares them: the catalog's workspaceParam (placeholder
// until the workspace exists), ticketId/taskId, title, body, branch,
// repoUrl. Values the model supplied for these are overwritten — chief's
// copy is authoritative.
func AutoFill(params map[string]any, entry cloudstack.CatalogEntry, in SuggestInput) {
	declared := map[string]bool{}
	for _, n := range entry.Parameters {
		declared[n] = true
	}
	for n := range entry.ParameterSpec {
		declared[n] = true
	}
	set := func(name string, v any) {
		if declared[name] {
			params[name] = v
		}
	}
	if entry.Catalog != nil && entry.Catalog.WorkspaceParam != "" {
		params[entry.Catalog.WorkspaceParam] = WorkspacePlaceholder
	} else if declared["workspaceId"] {
		params["workspaceId"] = WorkspacePlaceholder
	}
	set("ticketId", in.Task.ID)
	set("taskId", in.Task.ID)
	set("title", in.Task.Title)
	set("body", in.Task.Body)
	set("branch", in.Branch)
	set("baseBranch", in.BaseBranch)
	set("repoUrl", in.RepoURL)

	// The SDLC workflows take five structured parameters instead. The
	// workspace is the one chief already provisioned, so the run reuses it
	// rather than creating its own.
	set("ticket", map[string]any{"key": in.Task.ID, "title": in.Task.Title, "body": in.Task.Body})
	if in.RepoURL != "" {
		set("repos", []any{map[string]any{"url": in.RepoURL, "ref": nzs(in.BaseBranch, "main")}})
	}
	set("delivery", map[string]any{"mode": "pr", "branch": in.Branch, "baseBranch": nzs(in.BaseBranch, "main")})
	set("workspace", map[string]any{"reuse": WorkspacePlaceholder})
	if in.Stack != nil {
		set("stack", in.Stack)
	}
}

func nzs(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// BuildSuggestPrompt is the claude -p prompt asking for a strict-JSON
// dispatch suggestion.
func BuildSuggestPrompt(in SuggestInput, forced string) string {
	var b strings.Builder
	b.WriteString("You are chief's dispatcher. Choose how a backlog ticket should be executed in a cloud development workspace.\n\n")
	b.WriteString("## Ticket\n")
	fmt.Fprintf(&b, "id: %s\ntitle: %s\n", in.Task.ID, in.Task.Title)
	if in.Task.Category != "" {
		fmt.Fprintf(&b, "category: %s\n", in.Task.Category)
	}
	if in.Task.Priority != 0 {
		fmt.Fprintf(&b, "priority: %d\n", in.Task.Priority)
	}
	if in.Estimate != "" {
		fmt.Fprintf(&b, "estimate: %s\n", in.Estimate)
	}
	if in.Task.Body != "" {
		fmt.Fprintf(&b, "body:\n%s\n", in.Task.Body)
	}
	b.WriteString("\n## Repository\n")
	fmt.Fprintf(&b, "project: %s\nrepo: %s\nbase branch: %s\nwork branch: %s\n", in.ProjectName, in.RepoURL, nz(in.BaseBranch, "main"), in.Branch)
	fmt.Fprintf(&b, "environment recipe: base=%s packs=[%s] bundle=%s\n", in.Base, strings.Join(in.Packs, ", "), in.Bundle)
	if in.EnvTag != "" {
		fmt.Fprintf(&b, "ticket env tag: %s\n", in.EnvTag)
	}

	b.WriteString("\n## Options\n")
	fmt.Fprintf(&b, "- mode \"%s\" (built in): an interactive Claude Code session in the workspace, primed with the ticket; the human can attach and steer at any time. Good for exploratory, ambiguous or small tickets.\n", ModeInteractive)
	entries := append([]cloudstack.CatalogEntry(nil), in.Catalog...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	for _, e := range entries {
		fmt.Fprintf(&b, "- workflow %q version %q", e.Name, e.Version)
		if c := e.Catalog; c != nil {
			if c.Title != "" {
				fmt.Fprintf(&b, " — %s", c.Title)
			}
			b.WriteString("\n")
			if c.Summary != "" {
				fmt.Fprintf(&b, "  summary: %s\n", c.Summary)
			}
			if c.WhenToUse != "" {
				fmt.Fprintf(&b, "  when to use: %s\n", c.WhenToUse)
			}
			fmt.Fprintf(&b, "  interactive (needs a human at some point): %v\n", c.Interactive)
			if len(c.RequiredCapabilities) > 0 {
				fmt.Fprintf(&b, "  requires packs: %s\n", strings.Join(c.RequiredCapabilities, ", "))
			}
			if len(c.ParameterHints) > 0 {
				hints, _ := json.Marshal(c.ParameterHints)
				fmt.Fprintf(&b, "  parameter hints: %s\n", hints)
			}
		} else {
			b.WriteString("\n")
		}
		if len(e.Parameters) > 0 {
			fmt.Fprintf(&b, "  parameters: %s\n", strings.Join(e.Parameters, ", "))
		}
		if len(e.ParameterSpec) > 0 {
			spec, _ := json.Marshal(e.ParameterSpec)
			fmt.Fprintf(&b, "  parameterSpec: %s\n", spec)
		}
	}
	if forced != "" && forced != ModeInteractive {
		fmt.Fprintf(&b, "\nThe user has already chosen workflow %q; use it and only fill its parameters and env.\n", forced)
	}
	b.WriteString("\n## Answer\n")
	b.WriteString("Reply with ONLY a JSON object of this exact shape:\n")
	fmt.Fprintf(&b, `{"mode": "%s" | "%s", "workflow": "<name, empty for %s>", "version": "<version>", "parameters": {"<name>": <value>}, "env": {"add_packs": ["<pack>"], "bundle": ""}, "rationale": "<one or two sentences>"}`+"\n", ModeInteractive, ModeWorkflow, ModeInteractive)
	b.WriteString("Fill every required parameter with a value of the declared type. The workspace id, ticket id, title, body and branch parameters are filled in by chief — you may leave them out. Only add packs the ticket clearly needs that the recipe lacks.\n")
	return b.String()
}

func findEntry(cat []cloudstack.CatalogEntry, name string) (cloudstack.CatalogEntry, bool) {
	for _, e := range cat {
		if e.Name == name {
			return e, true
		}
	}
	return cloudstack.CatalogEntry{}, false
}

func appendUnique(xs []string, x string) []string {
	if contains(xs, x) {
		return xs
	}
	return append(xs, x)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func nz(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
