package main

// Cloud dispatch commands: run tickets in cloud_stack workspaces and get
// at them like any other cmux surface.
//
//	chief dispatch <task> [--yes] [--workflow X] [--endpoint Y]
//	chief dispatch cancel <task> [--archive]
//	chief board [--all] [--watch 5]
//	chief attach <task> [--term]  |  chief attach --session <id> --endpoint <name>
//	chief cloud open <task> [--term] | send | setup | endpoints
//	chief gates  |  chief gates respond <id> approve|reject [--comment …]

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/geekychris/chief/internal/cloudstack"
	"github.com/geekychris/chief/internal/config"
	"github.com/geekychris/chief/internal/dispatch"
	"github.com/geekychris/chief/internal/methods"
	"github.com/geekychris/chief/internal/project"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// confirm asks a y/N question on the controlling terminal.
func confirm(question string) bool {
	fmt.Printf("%s [y/N] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

func stdoutIsTTY() bool { return term.IsTerminal(int(os.Stdout.Fd())) }

// ---------- dispatch ----------

func dispatchCmd() *cobra.Command {
	var yes, jsonOut, saveEnv bool
	var workflow, endpoint, extra, packs, bundle, base string
	var params []string
	cmd := &cobra.Command{
		Use:   "dispatch <task-id>",
		Short: "Run a ticket in a fresh cloud_stack workspace (suggests workflow + env, asks to confirm)",
		Long: `Asks chiefd to suggest how the ticket should run — a cloud_stack workflow from
the endpoint's catalog or the built-in "interactive-session" mode — plus any
environment packs it needs, shows the proposal, and on confirmation creates
one workspace for the ticket (branch chief/<id>-<slug>) and starts the work.

The ticket's [workflow:name] and [env:+pack,…|bundle] tags steer the
suggestion; --workflow overrides both. --base, --bundle and --packs edit the
environment for this dispatch (--packs a,b replaces the pack list; --packs +a,+b
adds to it; --bundle none clears the bundle); --save-env also stores the result as
the project's cloud.recipe. ` + "`chief cloud catalog`" + ` lists the workflows.
Track progress with ` + "`chief board`" + `.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			fmt.Fprintln(os.Stderr, "asking chiefd for a suggestion (catalog + claude -p)…")
			var sug methods.DispatchSuggestResponse
			if err := c.Call("dispatch.suggest", methods.DispatchSuggestRequest{
				TaskID: args[0], Workflow: workflow, Endpoint: endpoint,
			}, &sug); err != nil {
				return err
			}
			plan := sug.Plan
			plan.Extra = extra
			for _, kv := range params {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("--param wants key=value, got %q", kv)
				}
				if plan.Parameters == nil {
					plan.Parameters = map[string]any{}
				}
				var jv any
				if json.Unmarshal([]byte(v), &jv) == nil {
					plan.Parameters[k] = jv
				} else {
					plan.Parameters[k] = v
				}
			}
			if packs != "" || bundle != "" || base != "" {
				env := applyEnvFlags(sug.Env, base, bundle, packs)
				plan.Env, plan.AddPacks, plan.Bundle = &env, nil, ""
				sug.Env = env
			}
			if saveEnv && plan.Env == nil {
				env := sug.Env
				plan.Env = &env
			}
			if jsonOut {
				b, _ := json.MarshalIndent(sug, "", "  ")
				fmt.Println(string(b))
			} else {
				printSuggestion(sug, plan)
			}
			if len(sug.Suggestion.Problems) > 0 && len(params) == 0 {
				return errors.New("suggestion has parameter problems; fix with --param key=value or pick another --workflow")
			}
			if !yes && !confirm("Dispatch?") {
				fmt.Println("not dispatched")
				return nil
			}
			var resp methods.DispatchStartResponse
			if err := c.Call("dispatch.start", methods.DispatchStartRequest{Plan: plan, SaveEnv: saveEnv}, &resp); err != nil {
				return err
			}
			fmt.Printf("dispatched %s → %s (branch %s). Follow it with `chief board`; open it with `chief cloud open %s`.\n",
				resp.Dispatch.TaskID, resp.Dispatch.Endpoint, resp.Dispatch.Branch, resp.Dispatch.TaskID)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "dispatch without asking for confirmation")
	cmd.Flags().StringVar(&workflow, "workflow", "", `workflow name, or "interactive-session"`)
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "cloud_stack endpoint name (default: project's cloud.endpoint)")
	cmd.Flags().StringArrayVar(&params, "param", nil, "override a run parameter (key=value; JSON values accepted)")
	cmd.Flags().StringVar(&extra, "extra", "", "extra instruction appended to the interactive prompt")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print the raw suggestion JSON")
	cmd.Flags().StringVar(&base, "base", "", "base image for this dispatch (default: the recipe's)")
	cmd.Flags().StringVar(&bundle, "bundle", "", `bundle for this dispatch ("none" clears it)`)
	cmd.Flags().StringVar(&packs, "packs", "", "packs: a,b replaces the list; +a,+b adds to it")
	cmd.Flags().BoolVar(&saveEnv, "save-env", false, "also save the dispatch environment as the project's cloud.recipe")
	cmd.AddCommand(dispatchCancelCmd(), dispatchRefreshCmd())
	return cmd
}

// applyEnvFlags edits a suggested environment with dispatch's --base,
// --bundle and --packs flags.
func applyEnvFlags(env dispatch.Env, base, bundle, packs string) dispatch.Env {
	out := dispatch.Env{Base: env.Base, Packs: append([]string{}, env.Packs...), Bundle: env.Bundle}
	if base != "" {
		out.Base = base
	}
	switch bundle {
	case "":
	case "none", "-":
		out.Bundle = ""
	default:
		out.Bundle = bundle
	}
	if packs == "" {
		return out
	}
	var add, set []string
	for _, p := range strings.Split(packs, ",") {
		p = strings.TrimSpace(p)
		switch {
		case p == "":
		case strings.HasPrefix(p, "+"):
			if q := strings.TrimSpace(p[1:]); q != "" {
				add = append(add, q)
			}
		default:
			set = append(set, p)
		}
	}
	if len(set) > 0 {
		out.Packs = set
	}
	for _, p := range add {
		dup := false
		for _, have := range out.Packs {
			dup = dup || have == p
		}
		if !dup {
			out.Packs = append(out.Packs, p)
		}
	}
	return out
}

func printSuggestion(sug methods.DispatchSuggestResponse, plan dispatch.Plan) {
	s := sug.Suggestion
	fmt.Printf("Task      %s  %s  (%s)\n", sug.Task.ID, sug.Task.Title, sug.ProjectName)
	fmt.Printf("Endpoint  %s   branch %s\n", sug.Endpoint, sug.Branch)
	if s.Mode == dispatch.ModeWorkflow {
		fmt.Printf("Run       workflow %s@%s\n", s.Workflow, s.Version)
	} else {
		fmt.Printf("Run       %s (Claude session primed with the ticket)\n", dispatch.ModeInteractive)
	}
	env := fmt.Sprintf("base=%s packs=[%s]", sug.Recipe.Base, strings.Join(sug.Recipe.Packs, ","))
	if b := nzStr(plan.Bundle, sug.Recipe.Bundle); b != "" {
		env += " bundle=" + b
	}
	if len(plan.AddPacks) > 0 {
		env += " +[" + strings.Join(plan.AddPacks, ",") + "]"
	}
	if plan.Env != nil {
		env = fmt.Sprintf("base=%s packs=[%s]", nzStr(plan.Env.Base, sug.Recipe.Base), strings.Join(plan.Env.Packs, ","))
		if plan.Env.Bundle != "" {
			env += " bundle=" + plan.Env.Bundle
		}
		env += " (edited)"
	}
	fmt.Printf("Env       %s\n", env)
	if len(plan.Parameters) > 0 {
		keys := make([]string, 0, len(plan.Parameters))
		for k := range plan.Parameters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Println("Params")
		for _, k := range keys {
			b, _ := json.Marshal(plan.Parameters[k])
			v := string(b)
			if len(v) > 100 {
				v = v[:97] + "…"
			}
			fmt.Printf("  %-14s %s\n", k, v)
		}
	}
	if s.Rationale != "" {
		fmt.Printf("Why       %s  [%s]\n", s.Rationale, s.Source)
	}
	for _, p := range s.Problems {
		fmt.Printf("PROBLEM   %s\n", p)
	}
}

func nzStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func dispatchCancelCmd() *cobra.Command {
	var archive bool
	cmd := &cobra.Command{
		Use:   "cancel <task-id>",
		Short: "Stop tracking a dispatch and suspend (or --archive) its workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.DispatchCancelResponse
			if err := c.Call("dispatch.cancel", methods.DispatchCancelRequest{TaskID: args[0], Archive: archive}, &resp); err != nil {
				return err
			}
			fmt.Printf("cancelled %s (workspace %s)\n", args[0], resp.Dispatch.WorkspaceID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&archive, "archive", false, "archive the workspace instead of suspending it")
	return cmd
}

func dispatchRefreshCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "refresh <task-id>",
		Short: "Poll a dispatch now instead of waiting for chiefd's next tick",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.DispatchStartResponse
			if err := c.Call("dispatch.refresh", methods.CloudSessionRequest{TaskID: args[0]}, &resp); err != nil {
				return err
			}
			d := resp.Dispatch
			fmt.Printf("%s  %s  %s\n", dispatch.RenderLights(d.Lights, stdoutIsTTY()), d.TaskID, d.Stage)
			if d.Error != "" {
				fmt.Println("error:", d.Error)
			}
			return nil
		},
	}
}

// ---------- board ----------

func boardCmd() *cobra.Command {
	var all, noColor, jsonOut bool
	var projectRef string
	var watch int
	cmd := &cobra.Command{
		Use:   "board",
		Short: "Every open ticket — local and cloud — with its status lights",
		Long: `Lights, left → right: queued env provision login plan implement test review pr merged.
○ off · ● green done · ● yellow (blinking) active · ● amber waiting on you · ● red failed.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			color := stdoutIsTTY() && !noColor
			for {
				c, err := dial()
				if err != nil {
					return err
				}
				var resp methods.DispatchListResponse
				err = c.Call("dispatch.list", methods.DispatchListRequest{All: all, ProjectID: projectRef}, &resp)
				c.Close()
				if err != nil {
					return err
				}
				if jsonOut {
					b, _ := json.MarshalIndent(resp.Rows, "", "  ")
					fmt.Println(string(b))
					return nil
				}
				if watch > 0 && color {
					fmt.Print("\x1b[H\x1b[2J")
				}
				printBoard(resp.Rows, color)
				if watch <= 0 {
					return nil
				}
				time.Sleep(time.Duration(watch) * time.Second)
			}
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "include finished dispatches")
	cmd.Flags().StringVar(&projectRef, "project", "", "limit to one project")
	cmd.Flags().IntVar(&watch, "watch", 0, "refresh every N seconds")
	cmd.Flags().BoolVar(&noColor, "no-color", false, "plain glyphs (A/W/F suffixes)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print raw rows")
	return cmd
}

func printBoard(rows []methods.BoardRow, color bool) {
	if len(rows) == 0 {
		fmt.Println("no open tickets")
		return
	}
	header := "q e p l p i t r p m"
	if !color {
		header = "lights (q env prov login plan impl test review pr merged)"
	}
	fmt.Printf("%-19s  %-4s  %-14s  %-7s  %-9s  %s\n", header, "ID", "PROJECT", "WHERE", "STAGE", "TITLE")
	for _, r := range rows {
		lights := dispatch.RenderLights(r.Lights, color)
		if !color {
			// Pad plain output to a stable width (A/W/F suffixes vary).
			if n := utf8.RuneCountInString(lights); n < 26 {
				lights += strings.Repeat(" ", 26-n)
			}
		}
		title := r.Title
		if utf8.RuneCountInString(title) > 48 {
			title = string([]rune(title)[:47]) + "…"
		}
		fmt.Printf("%s  %-4s  %-14s  %-7s  %-9s  %s\n", lights, r.TaskID, clipStr(r.ProjectName, 14), r.Where, r.Stage, title)
		if hint := boardHint(r); hint != "" {
			fmt.Printf("%-19s  %s\n", "", hint)
		}
	}
}

func boardHint(r methods.BoardRow) string {
	switch r.Where {
	case "cloud":
		d := r.Dispatch
		var parts []string
		if d != nil && d.Error != "" {
			parts = append(parts, "error: "+clipStr(d.Error, 60))
		}
		if d != nil && d.FinishedAt == nil {
			parts = append(parts, "chief cloud open "+r.TaskID+" [--term]")
			if dispatch.Lights(r.Lights).AnyState(dispatch.Waiting) {
				parts = append(parts, "chief gates")
			}
		}
		if d != nil && d.PRURL != "" {
			parts = append(parts, d.PRURL)
		}
		return strings.Join(parts, " · ")
	case "backlog":
		return ""
	}
	return ""
}

func clipStr(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// ---------- attach ----------

func attachCmd() *cobra.Command {
	var termFlag bool
	var sessionID, endpoint string
	cmd := &cobra.Command{
		Use:   "attach [task-id]",
		Short: "Attach this terminal to a cloud ticket's Claude session (or --term shell). Detach: Ctrl-]",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
			defer cancel()
			if sessionID == "" {
				if len(args) != 1 {
					return errors.New("give a task id, or --session <id> --endpoint <name>")
				}
				c, err := dial()
				if err != nil {
					return err
				}
				var resp methods.CloudSessionResponse
				err = c.Call("cloud.session", methods.CloudSessionRequest{TaskID: args[0], Term: termFlag}, &resp)
				c.Close()
				if err != nil {
					return err
				}
				sessionID, endpoint = resp.SessionID, resp.Endpoint
				if resp.State == cloudstack.SessionAwaitingLogin {
					fmt.Fprintln(os.Stderr, "Claude is waiting for a login in this workspace — run /login; the held prompt is sent once auth succeeds.")
				}
			}
			client, err := attachClient(ctx, endpoint)
			if err != nil {
				return err
			}
			return runAttach(ctx, client, sessionID)
		},
	}
	cmd.Flags().BoolVar(&termFlag, "term", false, "attach to a plain bash session in the workspace (created on first use)")
	cmd.Flags().StringVar(&sessionID, "session", "", "attach to this cloud_stack session id directly")
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "endpoint for --session (default: config default)")
	return cmd
}

// attachClient resolves the endpoint locally (config + env/Keychain token)
// and, failing that, asks chiefd — the usual case inside a cmux surface,
// whose shell has no token env var.
func attachClient(ctx context.Context, endpoint string) (*cloudstack.Client, error) {
	cfg, err := config.Load()
	if err == nil {
		client, cerr := cloudstack.ClientFor(ctx, cfg.CloudStack, endpoint)
		if cerr == nil {
			return client, nil
		}
		err = cerr
	}
	c, derr := dial()
	if derr != nil {
		return nil, err
	}
	defer c.Close()
	var resp methods.CloudCredentialsResponse
	if cerr := c.Call("cloud.credentials", methods.CloudCredentialsRequest{Endpoint: endpoint}, &resp); cerr != nil {
		return nil, fmt.Errorf("%v (and chiefd: %w)", err, cerr)
	}
	return cloudstack.New(resp.Endpoint, resp.URL, resp.Token), nil
}

// runAttach puts the tty in raw mode and bridges it to the session PTY.
func runAttach(ctx context.Context, client *cloudstack.Client, sessionID string) error {
	u, err := client.AttachURL(sessionID)
	if err != nil {
		return err
	}
	inFd, outFd := int(os.Stdin.Fd()), int(os.Stdout.Fd())
	opts := cloudstack.AttachOptions{
		URL: u, Token: client.Token, Stdin: os.Stdin, Stdout: os.Stdout,
		DetachKey: cloudstack.DetachKey,
	}
	if term.IsTerminal(outFd) {
		if cols, rows, err := term.GetSize(outFd); err == nil {
			opts.InitialSize = &cloudstack.Size{Rows: rows, Cols: cols}
		}
		resize := make(chan cloudstack.Size, 1)
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if cols, rows, err := term.GetSize(outFd); err == nil {
					select {
					case resize <- cloudstack.Size{Rows: rows, Cols: cols}:
					default:
					}
				}
			}
		}()
		opts.Resize = resize
	}
	fmt.Fprintf(os.Stderr, "attached to %s on %s — detach with Ctrl-]\r\n", sessionID, client.Name)
	if term.IsTerminal(inFd) {
		old, err := term.MakeRaw(inFd)
		if err != nil {
			return err
		}
		defer term.Restore(inFd, old)
	}
	err = cloudstack.Attach(ctx, opts)
	switch {
	case errors.Is(err, cloudstack.ErrDetached):
		fmt.Fprint(os.Stderr, "\r\n[detached — the session keeps running]\r\n")
		return nil
	case err == nil:
		fmt.Fprint(os.Stderr, "\r\n[session closed]\r\n")
		return nil
	}
	return err
}

// ---------- cloud ----------

func cloudCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cloud",
		Short: "cloud_stack integration: open sessions, send text, set up environments",
	}
	cmd.AddCommand(cloudOpenCmd(), cloudSendCmd(), cloudSetupCmd(), cloudEndpointsCmd(), cloudCatalogCmd())
	return cmd
}

func cloudCatalogCmd() *cobra.Command {
	var endpoint, project, tag string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "catalog",
		Short: "List the workflows an endpoint offers for dispatch (title, when to use)",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.DispatchCatalogResponse
			if err := c.Call("dispatch.catalog", methods.DispatchCatalogRequest{Endpoint: endpoint, Project: project, Tag: tag}, &resp); err != nil {
				return err
			}
			if jsonOut {
				b, _ := json.MarshalIndent(resp, "", "  ")
				fmt.Println(string(b))
				return nil
			}
			printCatalog(os.Stdout, resp)
			return nil
		},
	}
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "cloud_stack endpoint name (default: project's or the default endpoint)")
	cmd.Flags().StringVar(&project, "project", "", "project whose cloud.endpoint to use")
	cmd.Flags().StringVar(&tag, "tag", "", `only workflows with this catalog tag (e.g. "ticket")`)
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print raw JSON")
	return cmd
}

func printCatalog(w io.Writer, resp methods.DispatchCatalogResponse) {
	fmt.Fprintf(w, "Workflows on %s (use with `chief dispatch <task> --workflow NAME`):\n\n", resp.Endpoint)
	for _, e := range resp.Entries {
		name := e.Name
		if e.Version != "" {
			name += "@" + e.Version
		}
		flags := ""
		if e.Builtin {
			flags = " [built-in]"
		} else if e.Interactive {
			flags = " [needs a human]"
		}
		fmt.Fprintf(w, "%s%s\n", name, flags)
		if e.Title != "" {
			fmt.Fprintf(w, "  %s\n", e.Title)
		}
		if e.Summary != "" {
			fmt.Fprintf(w, "  summary:     %s\n", e.Summary)
		}
		if e.WhenToUse != "" {
			fmt.Fprintf(w, "  when to use: %s\n", e.WhenToUse)
		}
		if len(e.Tags) > 0 {
			fmt.Fprintf(w, "  tags:        %s\n", strings.Join(e.Tags, ", "))
		}
		fmt.Fprintln(w)
	}
}

func cloudOpenCmd() *cobra.Command {
	var termFlag bool
	cmd := &cobra.Command{
		Use:   "open <task-id>",
		Short: "Open a new cmux surface attached to the ticket's Claude session (or --term shell)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.CloudOpenResponse
			if err := c.Call("cloud.open", methods.CloudOpenRequest{TaskID: args[0], Term: termFlag}, &resp); err != nil {
				return err
			}
			where := "added to workspace " + resp.WorkspaceRef
			if resp.NewWorkspace {
				where = "in new cmux workspace " + resp.WorkspaceRef
			}
			fmt.Printf("opened %s %s\n  session %s · command: %s\n", nzStr(resp.SurfaceRef, "surface"), where, resp.SessionID, resp.Command)
			return nil
		},
	}
	cmd.Flags().BoolVar(&termFlag, "term", false, "open a plain bash session instead of Claude")
	return cmd
}

func cloudSendCmd() *cobra.Command {
	var termFlag bool
	cmd := &cobra.Command{
		Use:   "send <task-id> <text…>",
		Short: "Type text into the ticket's cloud Claude session (or --term shell) and press Enter",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.CloudSendResponse
			if err := c.Call("cloud.send", methods.CloudSendRequest{TaskID: args[0], Text: strings.Join(args[1:], " "), Term: termFlag}, &resp); err != nil {
				return err
			}
			fmt.Println("sent to", resp.SessionID)
			return nil
		},
	}
	cmd.Flags().BoolVar(&termFlag, "term", false, "send to the plain terminal session")
	return cmd
}

func cloudSetupCmd() *cobra.Command {
	var yes bool
	var endpoint, csProject, repo, branch, base, bundle, packs, defWorkflow string
	cmd := &cobra.Command{
		Use:   "setup [project]",
		Short: "Propose (devcontainer detect + claude -p) and save a project's cloud environment",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := ""
			if len(args) == 1 {
				ref = args[0]
			} else {
				p, err := resolvePath(nil)
				if err != nil {
					return err
				}
				ref = p
			}
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			req := methods.CloudSetupRequest{
				Project: ref, Endpoint: endpoint, ProjectID: csProject, RepoURL: repo, Branch: branch,
				DefaultWorkflow: defWorkflow,
			}
			fmt.Fprintln(os.Stderr, "proposing an environment (this can take a minute)…")
			var prop methods.CloudSetupResponse
			if err := c.Call("cloud.setup", req, &prop); err != nil {
				return err
			}
			rec := prop.Proposal.Recipe
			if base != "" {
				rec.Base = base
			}
			if bundle != "" {
				rec.Bundle = bundle
			}
			if packs != "" {
				rec.Packs = nil
				for _, p := range strings.Split(packs, ",") {
					if p = strings.TrimSpace(p); p != "" {
						rec.Packs = append(rec.Packs, p)
					}
				}
			}
			printProposal(prop, rec)
			if prop.Cloud.ProjectID == "" {
				fmt.Println("NOTE      no cloud_stack project id yet — pass --cs-project prj_… (dispatch needs it)")
			}
			if !yes && !confirm("Save to .chief/project.yaml?") {
				fmt.Println("not saved")
				return nil
			}
			req.Save = true
			req.Recipe = &rec
			var saved methods.CloudSetupResponse
			if err := c.Call("cloud.setup", req, &saved); err != nil {
				return err
			}
			fmt.Printf("saved cloud config (endpoint %s, project %s)\n", saved.Cloud.Endpoint, saved.Cloud.ProjectID)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "save without asking")
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "cloud_stack endpoint name")
	cmd.Flags().StringVar(&csProject, "cs-project", "", "cloud_stack project id the workspaces belong to")
	cmd.Flags().StringVar(&repo, "repo", "", "repo URL to clone (default: git origin)")
	cmd.Flags().StringVar(&branch, "branch", "", "base branch (default main)")
	cmd.Flags().StringVar(&base, "base", "", "override the proposed base image")
	cmd.Flags().StringVar(&packs, "packs", "", "override the proposed packs (comma-separated)")
	cmd.Flags().StringVar(&bundle, "bundle", "", "use a bundle")
	cmd.Flags().StringVar(&defWorkflow, "default-workflow", "", `cloud.default_workflow (a catalog name or "interactive-session")`)
	return cmd
}

func printProposal(resp methods.CloudSetupResponse, rec project.CloudRecipe) {
	p := resp.Proposal
	fmt.Printf("Endpoint  %s\nRepo      %s\n", resp.Cloud.Endpoint, nzStr(resp.Cloud.RepoURL, p.RepoURL))
	fmt.Printf("Base      %s\nPacks     %s\n", rec.Base, strings.Join(rec.Packs, ", "))
	if rec.Bundle != "" {
		fmt.Printf("Bundle    %s\n", rec.Bundle)
	}
	if p.Rationale != "" {
		fmt.Printf("Why       %s\n", p.Rationale)
	}
	if p.Devcontainer {
		fmt.Println("Source    devcontainer.json")
	}
	fmt.Printf("Resolves  %v\n", p.Resolved)
	for _, w := range p.Warnings {
		fmt.Printf("WARN      %s\n", w)
	}
	if len(p.AvailablePacks) > 0 {
		fmt.Printf("Available packs: %s\n", strings.Join(p.AvailablePacks, ", "))
	}
	if len(p.AvailableBundles) > 0 {
		fmt.Printf("Available bundles: %s\n", strings.Join(p.AvailableBundles, ", "))
	}
}

func cloudEndpointsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "endpoints",
		Short: "List configured cloud_stack endpoints and whether a token resolves",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.CloudEndpointsResponse
			if err := c.Call("cloud.endpoints", nil, &resp); err != nil {
				return err
			}
			if len(resp.Endpoints) == 0 {
				p, _ := config.Path()
				fmt.Printf("no endpoints — add cloudstack.endpoints to %s\n", p)
				return nil
			}
			for _, e := range resp.Endpoints {
				def := " "
				if e.Default {
					def = "*"
				}
				tok := "token ok"
				if !e.HasToken {
					tok = e.Error
				}
				fmt.Printf("%s %-12s %-40s %s\n", def, e.Name, e.URL, tok)
			}
			return nil
		},
	}
}

// ---------- gates ----------

func gatesCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "gates",
		Short: "Open workflow human tasks (approvals) for dispatched tickets",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.GatesListResponse
			if err := c.Call("gates.list", methods.GatesListRequest{All: all}, &resp); err != nil {
				return err
			}
			for _, e := range resp.Errors {
				fmt.Fprintln(os.Stderr, "warning:", e)
			}
			if len(resp.Gates) == 0 {
				fmt.Println("no open gates")
				return nil
			}
			for _, g := range resp.Gates {
				task := g.TaskID
				if task == "" {
					task = "-"
				}
				fmt.Printf("%s  task %s  %s  [%s]\n    %s\n", g.HumanTask.ID, task, clipStr(g.Title, 50), g.Endpoint, g.HumanTask.Question)
				if g.HumanTask.SessionID != "" {
					fmt.Printf("    live session: chief attach --session %s --endpoint %s\n", g.HumanTask.SessionID, g.Endpoint)
				}
			}
			fmt.Println("\nrespond: chief gates respond <id> approve|reject [--comment …]")
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "include gates of runs chief did not dispatch")
	cmd.AddCommand(gatesRespondCmd())
	return cmd
}

func gatesRespondCmd() *cobra.Command {
	var comment, endpoint string
	cmd := &cobra.Command{
		Use:   "respond <human-task-id> approve|reject",
		Short: "Approve or reject a workflow human task",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return err
			}
			defer c.Close()
			var resp methods.GatesRespondResponse
			if err := c.Call("gates.respond", methods.GatesRespondRequest{
				ID: args[0], Decision: args[1], Comment: comment, Endpoint: endpoint,
			}, &resp); err != nil {
				return err
			}
			fmt.Printf("%s → %s\n", resp.HumanTask.ID, resp.HumanTask.State)
			return nil
		},
	}
	cmd.Flags().StringVar(&comment, "comment", "", "comment recorded with the decision")
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "endpoint holding the task (default: search)")
	return cmd
}
