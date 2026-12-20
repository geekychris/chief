package dispatch

import (
	"fmt"
	"strings"

	"github.com/geekychris/chief/internal/store"
)

// ModeInteractive is the built-in "interactive session" mode: a claude
// session in the workspace, primed with the ticket, that the user can
// attach to at any time.
const ModeInteractive = "interactive-session"

// ModeWorkflow runs a cloud_stack workflow definition.
const ModeWorkflow = "workflow"

// RenderCloudPrompt is the initial prompt for an interactive-session
// dispatch. It carries the ticket plus the cloud contract: work on the
// branch, push, open a PR with gh, and report progress with stage
// markers chief's poller reads from the transcript.
func RenderCloudPrompt(t store.Task, projectName, branch, baseBranch, extra string) string {
	if baseBranch == "" {
		baseBranch = "main"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[chief task %s] %s\n", t.ID, t.Title)
	if projectName != "" {
		fmt.Fprintf(&b, "Project: %s\n", projectName)
	}
	if t.Category != "" {
		fmt.Fprintf(&b, "Category: %s\n", t.Category)
	}
	if t.Priority != 0 {
		fmt.Fprintf(&b, "Priority: %d\n", t.Priority)
	}
	if t.Body != "" {
		b.WriteString("\n")
		b.WriteString(t.Body)
		b.WriteString("\n")
	}
	b.WriteString("\nYou are running in a fresh cloud workspace with the repository already cloned. How to deliver this ticket:\n")
	fmt.Fprintf(&b, "1. Create and switch to the working branch: git switch -c %s (it is also in $CHIEF_BRANCH). Base it on %s.\n", branch, baseBranch)
	b.WriteString("2. Do the work. Commit in small, well-described commits on that branch.\n")
	b.WriteString("3. Run the project's tests/linters and fix what you broke.\n")
	fmt.Fprintf(&b, "4. Push the branch (git push -u origin %s) and open a pull request with `gh pr create --base %s --fill` (add a summary of what changed and how it was tested; reference chief task %s in the body). GH_TOKEN is already configured.\n", branch, baseBranch, t.ID)
	b.WriteString("5. Do not edit backlog.md — chief marks the ticket done when the PR merges.\n")
	b.WriteString("\nProgress reporting: whenever you move to a new stage, print on its own line the word CHIEF_STAGE immediately followed by a colon, a space and the stage name, where the stage name is one of plan, implement, test, review, pr. Chief watches for these lines to update its status lights.\n")
	if extra != "" {
		b.WriteString("\n")
		b.WriteString(extra)
		b.WriteString("\n")
	}
	return b.String()
}
