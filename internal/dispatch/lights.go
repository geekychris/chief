// Package dispatch runs chief tickets in cloud_stack workspaces: it
// suggests a workflow + environment, executes the dispatch (workspace →
// session or workflow run), and keeps a row of status lights current by
// polling cloud_stack and GitHub.
package dispatch

import (
	"regexp"
	"strings"
)

// Light names, left → right.
const (
	LightQueued    = "queued"
	LightEnv       = "env"
	LightProvision = "provision"
	LightLogin     = "login"
	LightPlan      = "plan"
	LightImplement = "implement"
	LightTest      = "test"
	LightReview    = "review"
	LightPR        = "pr"
	LightMerged    = "merged"
)

// LightOrder is the canonical left → right order.
var LightOrder = []string{
	LightQueued, LightEnv, LightProvision, LightLogin,
	LightPlan, LightImplement, LightTest, LightReview, LightPR, LightMerged,
}

// Light states.
const (
	Off     = "off"
	Active  = "active"
	Done    = "done"
	Failed  = "failed"
	Waiting = "waiting" // waiting on a human
)

// Lights maps light name → state. Missing names read as Off.
type Lights map[string]string

// NewLights returns every light Off.
func NewLights() Lights {
	l := Lights{}
	for _, n := range LightOrder {
		l[n] = Off
	}
	return l
}

// Get returns a light's state (Off when unset).
func (l Lights) Get(name string) string {
	if s, ok := l[name]; ok && s != "" {
		return s
	}
	return Off
}

// Set assigns a light's state.
func (l Lights) Set(name, state string) { l[name] = state }

// CompleteBefore marks every light left of name that is Active or Waiting
// as Done — progress further right implies the earlier stage finished.
// Off lights stay Off (a workflow without a test node never tested).
func (l Lights) CompleteBefore(name string) {
	for _, n := range LightOrder {
		if n == name {
			return
		}
		if s := l.Get(n); s == Active || s == Waiting {
			l[n] = Done
		}
	}
}

// Stage is the rightmost light that is not Off ("queued" when all off).
func (l Lights) Stage() string {
	stage := LightQueued
	for _, n := range LightOrder {
		if l.Get(n) != Off {
			stage = n
		}
	}
	return stage
}

// AnyState reports whether any light is in state s.
func (l Lights) AnyState(s string) bool {
	for _, n := range LightOrder {
		if l.Get(n) == s {
			return true
		}
	}
	return false
}

// Equal compares two light rows over LightOrder.
func (l Lights) Equal(o Lights) bool {
	for _, n := range LightOrder {
		if l.Get(n) != o.Get(n) {
			return false
		}
	}
	return true
}

// Clone copies the row.
func (l Lights) Clone() Lights {
	c := Lights{}
	for k, v := range l {
		c[k] = v
	}
	return c
}

// ---------- workflow node → light ----------

var (
	planRE      = regexp.MustCompile(`(?i)plan|design|spec|triage|scope`)
	testRE      = regexp.MustCompile(`(?i)test|verify|ci\b|check|lint|qa`)
	reviewRE    = regexp.MustCompile(`(?i)review|approv|gate|sign.?off`)
	prRE        = regexp.MustCompile(`(?i)\bpr\b|pull.?request|publish|merge|open.?pr|pr[-_]`)
	implementRE = regexp.MustCompile(`(?i)implement|code|build|fix|repair|develop|write|change|patch`)
)

// LightForNode maps a workflow node (logical id + kind) onto a light.
// Names win over kinds: "review" human node → review; "plan" agent node
// → plan. Unrecognised agent/action nodes count as implement; human
// nodes as review.
func LightForNode(logicalID, kind string) string {
	id := strings.ToLower(logicalID)
	switch {
	case prRE.MatchString(id):
		return LightPR
	case planRE.MatchString(id):
		return LightPlan
	case testRE.MatchString(id):
		return LightTest
	case reviewRE.MatchString(id):
		return LightReview
	case implementRE.MatchString(id):
		return LightImplement
	}
	switch kind {
	case "human", "session":
		return LightReview
	case "route":
		return "" // pure control flow; no light of its own
	}
	return LightImplement
}

// nodeLightState maps a workflow NodeState onto a light state; "" means
// the node does not contribute (skipped/superseded/cancelled).
func nodeLightState(state string) string {
	switch state {
	case "succeeded":
		return Done
	case "failed":
		return Failed
	case "waiting":
		return Waiting
	case "running", "ready":
		return Active
	case "pending", "blocked":
		return Off
	}
	return ""
}

// NodeView is the minimum of a workflow node instance lights need.
type NodeView struct {
	LogicalID string
	Kind      string
	State     string
}

// ApplyNodes folds a run's node instances into the plan..pr lights.
// Per light: any failed → failed; else any waiting → waiting; else any
// active → active; all done → done; done mixed with pending → active;
// all pending → off.
func (l Lights) ApplyNodes(nodes []NodeView) {
	type agg struct{ done, off, active, waiting, failed int }
	per := map[string]*agg{}
	for _, n := range nodes {
		light := LightForNode(n.LogicalID, n.Kind)
		if light == "" {
			continue
		}
		st := nodeLightState(n.State)
		if st == "" {
			continue
		}
		a := per[light]
		if a == nil {
			a = &agg{}
			per[light] = a
		}
		switch st {
		case Done:
			a.done++
		case Off:
			a.off++
		case Active:
			a.active++
		case Waiting:
			a.waiting++
		case Failed:
			a.failed++
		}
	}
	for light, a := range per {
		switch {
		case a.failed > 0:
			l[light] = Failed
		case a.waiting > 0:
			l[light] = Waiting
		case a.active > 0:
			l[light] = Active
		case a.done > 0 && a.off == 0:
			l[light] = Done
		case a.done > 0:
			l[light] = Active
		default:
			l[light] = Off
		}
	}
}

// ---------- interactive-session progress markers ----------

// stageMarkerRE matches the progress lines the interactive prompt asks
// Claude to print. The literal token never appears in the prompt itself
// (it is spelled out in words there), so the echoed prompt cannot
// trigger a false positive.
var stageMarkerRE = regexp.MustCompile(`CHIEF_STAGE:\s*(plan|implement|test|review|pr)\b`)

// ansiRE strips terminal escape sequences before marker matching.
var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// LastStageMarker returns the last stage marker found in PTY output, or
// "" when none.
func LastStageMarker(out []byte) string {
	clean := ansiRE.ReplaceAll(out, nil)
	ms := stageMarkerRE.FindAllSubmatch(clean, -1)
	if len(ms) == 0 {
		return ""
	}
	return string(ms[len(ms)-1][1])
}

// ApplyStageMarker moves the work lights to a reported stage: earlier
// active stages complete, the reported one goes active.
func (l Lights) ApplyStageMarker(stage string) {
	if stage == "" {
		return
	}
	l.CompleteBefore(stage)
	if l.Get(stage) == Off {
		l[stage] = Active
	}
}
