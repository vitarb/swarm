package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
)

func runSpawn(c *cli, args []string) int {
	fs, lf := c.leadFlags("spawn")
	var r client.SpawnRequest
	var from, ref, optionalRef idsFlag
	var inputFiles filesFlag
	labels := labelFlag{}
	file := fs.String("file", "", "read the task from this file")
	var readOnly bool
	var maxChildren, maxParallel int
	fs.StringVar(&r.ID, "id", "", "the agent's id (default: the next free a<N>)")
	fs.StringVar(&r.Title, "title", "", "a short label (default: the task's first line)")
	fs.StringVar(&r.Role, "role", "", "named [roles.<name>] preset from swarm.toml")
	fs.StringVar(&r.Stage, "stage", "", "phase label (e.g. scout, plan, build, review)")
	fs.StringVar(&r.Track, "track", "", "logical workstream/wave grouping for symmetric peers coordination")
	fs.BoolVar(&r.Isolated, "isolated", false, "opt out of sibling peers discovery and broadcast notes")
	fs.BoolVar(&r.Hold, "hold", false, "hold at a gate until released with `swarm update ID --release`")
	fs.StringVar(&r.Key, "key", "", "optional server idempotency key")
	fs.StringVar(&r.Lease, "lease", "", "bind a pre-acquired fleet lease id to the run before declaring tasks")
	fs.StringVar(&r.Harness, "harness", "", "claude, codex, agy or pi (default: from role or swarm.toml)")
	fs.StringVar(&r.Model, "model", "", "model for the harness")
	fs.StringVar(&r.Effort, "effort", "", "reasoning effort")
	fs.Var(&from, "from", "start from these agents' results (repeatable or comma-separated)")
	fs.StringVar(&r.FromConflict, "from-conflict", "", "when multiple --from inputs conflict: fail (default) or ref (mount conflicting diff.patch under /inputs/<id>/)")
	fs.Var(&ref, "ref", "let the agent read these agents' reports and published files, under /inputs/<id>/")
	fs.Var(&optionalRef, "optional-ref", "advisory upstream agents mounted best-effort once settled (usable, partial, absent, or cancelled)")
	fs.StringVar(&r.DiffBase, "diff-base", "", "git ref or \"run_base\" whose diff against this task's base is mounted under /inputs/_diff/ (tasks without --from)")
	fs.Var(&inputFiles, "input-file", "upload a local file (PATH or DEST=PATH) mounted read-only under /inputs/_files/ (repeatable)")
	fs.BoolVar(&readOnly, "read-only", false, "mount the repository read-only (for audits and reviews)")
	fs.BoolVar(&r.SkipChecks, "skip-checks", false, "skip post-agent run checks on this task (for intermediate slices checked downstream)")
	fs.IntVar(&maxChildren, "max-children", 0, "let the agent start this many agents of its own")
	fs.StringVar(&r.ChildRole, "child-role", "", "default role inherited by children spawned by this agent")
	fs.IntVar(&r.TimeoutSeconds, "timeout", 0, "wall-clock limit in seconds")
	fs.Float64Var(&r.CPU, "cpu", 0, "cores")
	fs.IntVar(&r.MemoryMiB, "memory", 0, "memory limit in MiB")
	fs.StringVar(&r.Node, "node", "", "run on this node")
	fs.Var(labels, "label", "run on a node with this label key=value (repeatable)")
	fs.StringVar(&r.Goal, "goal", "", "run goal when starting a new run")
	fs.BoolVar(&r.NewRun, "new-run", false, "explicitly start a fresh run instead of adding to the active open run")
	fs.StringVar(&r.Run, "run", "", "target a specific open run id")
	fs.IntVar(&r.MaxTasks, "max-tasks", 0, "maximum agents in a newly created run")
	fs.IntVar(&maxParallel, "max-parallel", 0, "maximum concurrent running agents in a newly created run")
	fs.StringVar(&r.Workspace, "workspace", "", "pass \"none\" for a repo-less scratch run outside git")

	pos, set, code, ok := c.parseMixedSet(fs, args, 0, -1)
	if !ok {
		return code
	}
	task, err := c.taskText(pos, *file)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm spawn:", err)
		return exitUsage
	}
	r.Task, r.From, r.Ref, r.OptionalRef, r.InputFiles = task, from, ref, optionalRef, inputFiles
	if set["read-only"] {
		r.ReadOnly = &readOnly
	}
	if set["max-children"] {
		r.MaxChildren = &maxChildren
	}
	if set["max-parallel"] {
		r.MaxParallel = &maxParallel
	}
	if len(labels) > 0 {
		r.Labels = labels
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	ag, err := s.Spawn(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(ag)
	}
	agentTable(c.stdout, []client.Agent{*ag})
	for _, w := range ag.Warnings {
		fmt.Fprintf(c.stdout, "warning: %s\n", w)
	}
	return exitOK
}

func runPlan(c *cli, args []string) int {
	fs, lf := c.leadFlags("plan")
	file := fs.String("file", "", "read the batch plan JSON from this file")
	goal := fs.String("goal", "", "run goal when starting a new run (overrides JSON)")
	newRun := fs.Bool("new-run", false, "start a fresh run (overrides JSON)")
	runID := fs.String("run", "", "target a specific open run id (overrides JSON)")
	maxTasks := fs.Int("max-tasks", 0, "maximum agents in a newly created run (overrides JSON)")
	maxParallel := fs.Int("max-parallel", 0, "maximum concurrent running agents in a newly created run (overrides JSON)")
	leaseID := fs.String("lease", "", "bind a pre-acquired fleet lease id to the run before declaring tasks (overrides JSON)")
	workspace := fs.String("workspace", "", "pass \"none\" for a repo-less scratch run (overrides JSON)")

	pos, set, code, ok := c.parseMixedSet(fs, args, 0, 1)
	if !ok {
		return code
	}
	raw, err := c.planText(pos, *file)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm plan:", err)
		return exitUsage
	}
	var r client.SpawnBatchRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		fmt.Fprintln(c.stderr, "swarm plan: invalid JSON:", err)
		return exitUsage
	}
	if set["goal"] {
		r.Goal = *goal
	}
	if set["new-run"] {
		r.NewRun = *newRun
	}
	if set["run"] {
		r.Run = *runID
	}
	if set["max-tasks"] {
		r.MaxTasks = *maxTasks
	}
	if set["max-parallel"] {
		v := *maxParallel
		r.MaxParallel = &v
	}
	if set["lease"] {
		r.Lease = *leaseID
	}
	if set["workspace"] {
		r.Workspace = *workspace
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	res, err := s.SpawnBatch(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(res)
	}
	fmt.Fprintf(c.stdout, "run %s\n", res.Run)
	agentTable(c.stdout, res.Agents)
	for _, w := range res.Warnings {
		fmt.Fprintf(c.stdout, "warning: %s\n", w)
	}
	return exitOK
}

func (c *cli) planText(pos []string, file string) ([]byte, error) {
	switch {
	case file != "" && len(pos) > 0:
		return nil, errors.New("give the plan with --file or as an argument, not both")
	case file == "-":
		return io.ReadAll(stdin)
	case file != "":
		if !filepath.IsAbs(file) {
			file = filepath.Join(c.cwd, file)
		}
		return os.ReadFile(file)
	case len(pos) == 1 && pos[0] == "-":
		return io.ReadAll(stdin)
	case len(pos) == 1:
		p := pos[0]
		if !filepath.IsAbs(p) {
			p = filepath.Join(c.cwd, p)
		}
		return os.ReadFile(p)
	default:
		return nil, errors.New("give a plan JSON file: swarm plan --file plan.json (or - for stdin)")
	}
}

// textArg reads text from positional arguments, --file, or stdin ("-").
func (c *cli) textArg(pos []string, file, what, usage string) (string, error) {
	var data []byte
	var err error
	switch {
	case file != "" && len(pos) > 0:
		return "", fmt.Errorf("give the %s as arguments or with --file, not both", what)
	case file == "-":
		data, err = io.ReadAll(stdin)
	case file != "":
		if !filepath.IsAbs(file) {
			file = filepath.Join(c.cwd, file)
		}
		data, err = os.ReadFile(file)
	case len(pos) == 1 && pos[0] == "-":
		data, err = io.ReadAll(stdin)
	case len(pos) == 0:
		return "", errors.New(usage)
	default:
		return strings.Join(pos, " "), nil
	}
	return string(data), err
}

// taskText is the task from the arguments, a file, or stdin ("-").
func (c *cli) taskText(pos []string, file string) (string, error) {
	return c.textArg(pos, file, "task", `say what the agent should do: swarm spawn "task..." (or --file F, or - for stdin)`)
}

func runWait(c *cli, args []string) int {
	fs, lf := c.leadFlags("wait")
	var r client.WaitRequest
	fs.StringVar(&r.Run, "run", "", "wait on this run id (read-only; any run this token can read)")
	fs.BoolVar(&r.All, "all", false, "wait until every one has settled, not just the first")
	fs.BoolVar(&r.WaitMessages, "wait-messages", false, "wait for incoming messages, peer updates, or proposed gates even with zero active tasks (and wake immediately on worker notes and routine peer join/leave updates during --all or explicit ID waits)")
	fs.IntVar(&r.TimeoutSeconds, "timeout", 0, "give up after this many seconds (default 600)")
	fs.IntVar(&r.StallSeconds, "stall", 0, "wake early if any running agent produces no output for this many seconds (0 uses defaults.wait_stall_seconds, -1 disables)")
	fs.StringVar(&r.View, "view", "", "projection: full (default) or progress (skips answer summaries)")
	ids, code, ok := c.parseMixed(fs, args, 0, -1)
	if !ok {
		return code
	}
	// Positional ids are qualified against --run up front, like inspect.
	for _, id := range ids {
		if _, err := client.TargetID(id, r.Run); err != nil {
			fmt.Fprintln(c.stderr, "swarm wait:", err)
			return exitUsage
		}
	}
	r.IDs = ids
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	res, err := s.Wait(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(res)
	}
	printWait(c.stdout, scopeFlags(lf), res)
	return exitOK
}

func printWait(w io.Writer, scope string, res *client.WaitResult) {
	for _, ag := range res.Settled {
		agentTable(w, []client.Agent{ag})
		if ag.Summary != "" {
			fmt.Fprintln(w, indentText(ag.Summary))
		}
	}
	for _, m := range res.Messages {
		fmt.Fprintln(w, messageLine(m, scope))
	}
	if len(res.Board) > 0 || res.BoardOmitted > 0 {
		fmt.Fprintln(w, "board updates:")
		for _, b := range res.Board {
			meta := string(b.Kind)
			if b.Track != "" {
				meta += " " + b.Track
			}
			if b.Validity != "" && b.Validity != model.BoardCurrent {
				meta += " [" + string(b.Validity) + "]"
			}
			if b.Supersedes != "" {
				meta += " supersedes " + b.Supersedes
			}
			fmt.Fprintf(w, "  [%s %s] %s: %s\n", meta, b.ID, b.From, firstLineText(b.Body))
		}
		if res.BoardOmitted > 0 {
			fmt.Fprintf(w, "  (+%d older routine board entries skipped; run `swarm messages %s--board` to view all)\n", res.BoardOmitted, scope)
		}
	}
	if len(res.PeerUpdates) > 0 {
		fmt.Fprintln(w, "peer updates:")
		for _, pu := range res.PeerUpdates {
			line := fmt.Sprintf("  %s (%s) %s", pu.Member, pu.Status, pu.Action)
			if pu.Focus != "" {
				line += " — " + quote(pu.Focus, 60)
			}
			if len(pu.Scope) > 0 {
				line += " [scope: " + strings.Join(pu.Scope, ", ") + "]"
			}
			if len(pu.Overlaps) > 0 {
				var paths []string
				for _, ov := range pu.Overlaps {
					paths = append(paths, ov.Paths...)
				}
				line += " OVERLAP: " + strings.Join(paths, ", ")
			}
			fmt.Fprintln(w, line)
		}
	}
	if len(res.Gates) > 0 {
		fmt.Fprintln(w, "ready gates (waiting for release):")
		agentTable(w, res.Gates)
		nextSteps(w, scope, res.Gates)
	}
	if len(res.Stalled) > 0 {
		fmt.Fprintln(w, "stalled (no output):")
		agentTable(w, res.Stalled)
		if len(res.Stalled) == 1 {
			id := res.Stalled[0].ID
			fmt.Fprintf(w, "inspect with `swarm inspect %s%s log`, nudge with `swarm message %s%s 'note'`, or stop with `swarm cancel %s%s`\n",
				scope, id, scope, id, scope, id)
		} else {
			fmt.Fprintf(w, "inspect with `swarm inspect %sID log`, nudge with `swarm message %sID 'note'`, or stop with `swarm cancel %sID`\n",
				scope, scope, scope)
		}
	}
	if len(res.Running) > 0 && len(res.Stalled) == 0 {
		fmt.Fprintln(w, "still going:")
		agentTable(w, res.Running)
	}
	switch {
	case res.TimedOut:
		if scope != "" {
			fmt.Fprintf(w, "timed out; run `swarm wait %s` again to keep waiting\n", strings.TrimRight(scope, " "))
		} else {
			fmt.Fprintln(w, "timed out; run `swarm wait` again to keep waiting")
		}
	case res.Note != "":
		fmt.Fprintln(w, res.Note)
	}
	nextSteps(w, scope, res.Settled)
}

func firstLineText(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

const noAgents = "no agents yet; start one with `swarm spawn \"task...\"`"

func runStatus(c *cli, args []string) int {
	fs, lf := c.leadFlags("status")
	runID := fs.String("run", "", "show a specific run id (default: active open run)")
	view := fs.String("view", "", "projection: full (default) or progress (compact monitoring without fleet/roles/economics)")
	watch := fs.Bool("watch", false, "refresh the list until every agent settles")
	interval := fs.Duration("interval", 2*time.Second, "time between updates (with --watch)")
	pos, code, ok := c.parseMixed(fs, args, 0, 1)
	if !ok {
		return code
	}
	switch {
	case *watch && len(pos) != 0:
		fmt.Fprintln(c.stderr, "swarm status: --watch cannot be used with an agent id")
		return exitUsage
	case *watch && lf.json:
		fmt.Fprintln(c.stderr, "swarm status: --watch cannot be used with --json")
		return exitUsage
	case *watch && *interval <= 0:
		fmt.Fprintln(c.stderr, "swarm status: --interval must be positive")
		return exitUsage
	}
	if len(pos) == 1 {
		// The same --run conflict rule as inspect applies to the positional form.
		id, err := client.TargetID(pos[0], *runID)
		if err != nil {
			fmt.Fprintln(c.stderr, "swarm status:", err)
			return exitUsage
		}
		return c.inspect(lf, client.InspectRequest{ID: id, View: client.ViewStatus})
	}
	ctx, s, done, err := c.lead(lf)
	if *watch && errors.Is(err, context.Canceled) {
		return exitOK
	}
	if err != nil {
		return c.fail(err)
	}
	defer done()
	if *watch {
		// --watch --run A polls run A alone, read-only, not the session-wide list.
		agentsFn := s.Agents
		if *runID != "" {
			agentsFn = func(ctx context.Context) ([]client.Agent, error) {
				return s.AgentsInRun(ctx, model.RunID(*runID))
			}
		}
		if err := watchStatus(ctx, c.stdout, c.stderr, *interval, agentsFn); err != nil && !errors.Is(err, context.Canceled) {
			return c.fail(err)
		}
		return exitOK
	}
	st, err := s.Status(ctx, client.StatusRequest{Run: *runID, View: *view})
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(st)
	}
	if st.Run != nil {
		mode := ""
		if st.Run.Scratch {
			mode = " [scratch]"
		}
		stages := ""
		if len(st.Run.Stages) > 0 {
			stages = " stages=" + strings.Join(st.Run.Stages, ",")
		}
		primary := ""
		if st.Run.Primary != "" {
			primary = " lead=" + st.Run.Primary
		}
		fmt.Fprintf(c.stdout, "run %s (%s)%s%s%s  %s\n", st.Run.ID, st.Run.Status, mode, primary, stages, quote(st.Run.Goal, 60))
	}
	printWorkerChoice(c.stdout, st.Worker)
	showMembers := len(st.Members) > 1
	if !showMembers && len(st.Members) == 1 {
		m := st.Members[0]
		showMembers = !m.You || m.Focus != "" || len(m.Scope) > 0
	}
	if showMembers {
		var parts []string
		for _, m := range st.Members {
			status := m.Status
			if m.Primary {
				status = "lead"
			}
			s := fmt.Sprintf("%s(%s", m.ID, status)
			if m.You {
				s += ",you"
			}
			if m.Stale {
				s += ",stale"
			}
			if m.Focus != "" {
				s += " " + quote(m.Focus, 30)
			}
			if len(m.Scope) > 0 {
				s += " scope=" + clip(strings.Join(m.Scope, ","), 60)
			}
			s += ")"
			parts = append(parts, s)
		}
		fmt.Fprintf(c.stdout, "members: %s\n", strings.Join(parts, ", "))
	}
	for _, ov := range st.Overlaps {
		fmt.Fprintf(c.stdout, "overlap with %s (%s): %s\n", ov.With, ov.Kind, formatOverlapPaths(ov.Paths))
	}
	for _, al := range st.Alerts {
		fmt.Fprintf(c.stdout, "alert [%s]: %s\n", al.Category, al.Summary)
	}
	for _, pu := range st.PeerUpdates {
		fmt.Fprintf(c.stdout, "peer update: %s (%s) %s %s\n", pu.Member, pu.Status, pu.Action, quote(pu.Focus, 50))
	}
	for _, m := range st.UnreadMessages {
		fmt.Fprintln(c.stdout, messageLine(m, scopeFlags(lf)))
	}
	for _, w := range st.Warnings {
		fmt.Fprintf(c.stdout, "warning: %s\n", w)
	}
	if len(st.RepoRuns) > 0 {
		var remote []string
		for _, rr := range st.RepoRuns {
			if st.Run != nil && rr.ID == st.Run.ID {
				continue
			}
			label := rr.ID
			if rr.Primary != "" {
				label += " (lead:" + rr.Primary + ")"
			}
			if rr.Goal != "" {
				label += " " + quote(rr.Goal, 40)
			}
			remote = append(remote, label)
		}
		if len(remote) > 0 {
			fmt.Fprintf(c.stdout, "other repo runs: %s (`swarm join RUN`)\n", strings.Join(remote, "; "))
		}
	} else if len(st.OpenRuns) > 1 {
		var others []string
		for _, o := range st.OpenRuns {
			if st.Run == nil || o.ID != st.Run.ID {
				others = append(others, o.ID)
			}
		}
		if len(others) > 0 {
			fmt.Fprintf(c.stdout, "other open runs: %s (`swarm status --run ID`)\n", strings.Join(others, ", "))
		}
	}
	if len(st.Peers) > 0 {
		var ps []string
		for _, p := range st.Peers {
			ps = append(ps, string(p.ID))
		}
		fmt.Fprintf(c.stdout, "peers: %s\n", strings.Join(ps, ", "))
	}
	if len(st.Agents) == 0 {
		fmt.Fprintln(c.stdout, noAgents)
		if len(st.Roles) > 0 {
			names := make([]string, len(st.Roles))
			for i, role := range st.Roles {
				names[i] = role.Name
			}
			fmt.Fprintf(c.stdout, "roles: %s\n", strings.Join(names, ", "))
		}
		if len(st.Flows) > 0 {
			names := make([]string, len(st.Flows))
			for i, fl := range st.Flows {
				names[i] = fl.Name
			}
			fmt.Fprintf(c.stdout, "flows: %s\n", strings.Join(names, ", "))
		}
		return exitOK
	}
	agentTable(c.stdout, st.Agents)
	nextSteps(c.stdout, scopeFlags(lf), st.Agents)
	return exitOK
}

func watchStatus(ctx context.Context, w, errOut io.Writer, interval time.Duration, agents func(context.Context) ([]client.Agent, error)) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	first := true
	consecutiveFailures := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		list, err := agents(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			consecutiveFailures++
			if consecutiveFailures == 3 {
				return err
			}
			fmt.Fprintf(errOut, "swarm status: %v (retrying)\n", err)
		} else {
			consecutiveFailures = 0
			if !first {
				fmt.Fprintln(w)
			}
			first = false
			if len(list) == 0 {
				fmt.Fprintln(w, noAgents)
			} else {
				agentTable(w, list)
			}
			if !slices.ContainsFunc(list, func(ag client.Agent) bool { return !ag.Settled }) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func runInspect(c *cli, args []string) int {
	fs, lf := c.leadFlags("inspect")
	maxBytes := fs.Int("max-bytes", 0, "cut the text at this many bytes (default 60000; unlimited for diff; -1 for unlimited)")
	attempt := fs.Int("attempt", 0, "1-based attempt number to inspect instead of the deciding attempt")
	runID := fs.String("run", "", "target run id (inspect an agent of a specific run)")
	filePath := fs.String("path", "", "path to a published file (with view files; alias for positional PATH)")
	follow := fs.Bool("follow", false, "stream the log until the attempt finishes")
	fs.BoolVar(follow, "f", false, "shorthand for --follow")
	live := fs.Bool("live", false, "with view diff: capture a live working-tree diff from a running attempt")
	stat := fs.Bool("stat", false, "with view diff: show a compact per-file +/- diffstat summary instead of the full patch")
	verbose := fs.Bool("verbose", false, "with view log: show full captured shell output tails and fast tool durations")
	fs.BoolVar(verbose, "v", false, "shorthand for --verbose")
	pos, set, code, ok := c.parseMixedSet(fs, args, 1, 3)
	if !ok {
		return code
	}
	id, err := client.TargetID(pos[0], *runID)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm inspect:", err)
		return exitUsage
	}
	r := client.InspectRequest{ID: id, Attempt: *attempt, MaxBytes: *maxBytes, Verbose: *verbose, Live: *live, Stat: *stat}
	if len(pos) > 1 {
		r.View = pos[1]
	}
	if len(pos) > 2 {
		if set["path"] {
			fmt.Fprintln(c.stderr, "swarm inspect: give the file path positionally or with --path, not both")
			return exitUsage
		}
		r.Path = pos[2]
	} else if set["path"] {
		r.Path = *filePath
	}
	if !set["max-bytes"] && (r.View == client.ViewDiff || (r.View == client.ViewFiles && r.Path != "")) {
		r.MaxBytes = client.UnlimitedMaxBytes
	}
	if *live && r.View != client.ViewDiff {
		fmt.Fprintln(c.stderr, "swarm inspect: --live requires the diff view")
		return exitUsage
	}
	if *stat && r.View != client.ViewDiff {
		fmt.Fprintln(c.stderr, "swarm inspect: --stat requires the diff view")
		return exitUsage
	}
	if *follow {
		switch {
		case r.View != client.ViewLog:
			fmt.Fprintln(c.stderr, "swarm inspect: --follow requires the log view")
			return exitUsage
		case lf.json:
			fmt.Fprintln(c.stderr, "swarm inspect: --follow cannot be used with --json")
			return exitUsage
		case *attempt > 0:
			fmt.Fprintln(c.stderr, "swarm inspect: --follow cannot be used with --attempt")
			return exitUsage
		}
		ctx, s, done, err := c.lead(lf)
		if errors.Is(err, context.Canceled) {
			return exitOK
		}
		if err != nil {
			return c.fail(err)
		}
		defer done()
		if err := s.FollowLogVerbose(ctx, r.ID, c.stdout, *verbose); err != nil {
			return c.fail(err)
		}
		return exitOK
	}
	return c.inspect(lf, r)
}

func (c *cli) inspect(lf *leadFlags, r client.InspectRequest) int {
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	in, err := s.Inspect(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		if in.Agent != nil {
			atts := in.Attempts
			if atts == nil {
				atts = []client.Attempt{}
			}
			return c.emit(struct {
				Agent    *client.Agent    `json:"agent"`
				Attempts []client.Attempt `json:"attempts"`
			}{in.Agent, atts})
		}
		return c.emit(in)
	}
	switch {
	case in.Agent != nil:
		agentDetail(c.stdout, *in.Agent, in.Attempts)
	case len(in.Files) > 0:
		for _, f := range in.Files {
			fmt.Fprintf(c.stdout, "%8d  %s\n", f.Size, f.Path)
		}
	default:
		fmt.Fprint(c.stdout, in.Text)
		if in.Text != "" && !strings.HasSuffix(in.Text, "\n") {
			fmt.Fprintln(c.stdout)
		}
	}
	if in.Truncated {
		fmt.Fprintf(c.stderr, "WARNING: (cut to %d of %d bytes; --max-bytes -1 shows all)\n", len(in.Text), in.Bytes)
	}
	return exitOK
}

func runMessage(c *cli, args []string) int {
	fs, lf := c.leadFlags("message")
	var r client.MessageRequest
	file := fs.String("file", "", "read the message from this file")
	fs.StringVar(&r.Run, "run", "", "target run id (useful for peer-lead/board messages or disambiguating task ids)")
	fs.StringVar(&r.ReplyTo, "reply-to", "", "the question this answers")
	fs.StringVar(&r.Kind, "kind", "", "message kind: note, finding, warning, decision, or retraction")
	fs.StringVar(&r.Track, "track", "", "board track scope (lead-only; empty = run-wide)")
	fs.StringVar(&r.Supersedes, "supersedes", "", "prior board message id replaced or retracted")
	fs.BoolVar(&r.NotifyActive, "notify", false, "with board posts: also notify active eligible attempts")
	pos, code, ok := c.parseMixed(fs, args, 1, -1)
	if !ok {
		return code
	}
	r.To = pos[0]
	if r.Kind == "retraction" && len(pos) == 1 && *file == "" {
		r.Text = ""
	} else {
		text, err := c.textArg(pos[1:], *file, "message", "give the message text: swarm message ID 'text' (or --file F, or - for stdin)")
		if err != nil {
			fmt.Fprintln(c.stderr, "swarm message:", err)
			return exitUsage
		}
		r.Text = text
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	m, err := s.Message(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(m)
	}
	if m.To == "board" {
		scopeNote := ""
		if m.Track != "" {
			scopeNote = fmt.Sprintf(" (track %s)", m.Track)
		}
		if m.Notified > 0 {
			scopeNote += fmt.Sprintf(" [notified %d active]", m.Notified)
		}
		fmt.Fprintf(c.stdout, "posted %s %s to board%s\n", m.Kind, m.ID, scopeNote)
		return exitOK
	}
	fmt.Fprintf(c.stdout, "sent %s %s to %s\n", m.Kind, m.ID, m.To)
	return exitOK
}

func runNote(c *cli, args []string) int {
	fs, lf := c.leadFlags("note")
	var r client.MessageRequest
	r.To = "board"
	file := fs.String("file", "", "read the note from this file")
	warning := fs.Bool("warning", false, "post as a warning")
	decision := fs.Bool("decision", false, "post as a lead decision")
	retract := fs.String("retract", "", "retract prior board message ID")
	fs.StringVar(&r.Run, "run", "", "target run id")
	fs.StringVar(&r.Track, "track", "", "board track scope (lead-only; empty = run-wide)")
	fs.StringVar(&r.Supersedes, "supersedes", "", "replace prior board message ID")
	fs.BoolVar(&r.NotifyActive, "notify", false, "also notify active eligible attempts")
	pos, code, ok := c.parseMixed(fs, args, 0, -1)
	if !ok {
		return code
	}
	modes := 0
	if *warning {
		modes++
	}
	if *decision {
		modes++
	}
	if *retract != "" {
		modes++
	}
	if modes > 1 {
		fmt.Fprintln(c.stderr, "swarm note: --warning, --decision, and --retract are mutually exclusive")
		return exitUsage
	}
	switch {
	case *retract != "":
		if r.Supersedes != "" && r.Supersedes != *retract {
			fmt.Fprintln(c.stderr, "swarm note: --retract and --supersedes cannot name different IDs")
			return exitUsage
		}
		r.Kind = "retraction"
		r.Supersedes = *retract
		if len(pos) > 0 || *file != "" {
			text, err := c.textArg(pos, *file, "note", "")
			if err != nil {
				fmt.Fprintln(c.stderr, "swarm note:", err)
				return exitUsage
			}
			r.Text = text
		}
	default:
		if *warning {
			r.Kind = "warning"
		} else if *decision {
			r.Kind = "decision"
		} else {
			r.Kind = "finding"
		}
		text, err := c.textArg(pos, *file, "note", "give the note text: swarm note 'path: fact; evidence' (or --file F, or - for stdin)")
		if err != nil {
			fmt.Fprintln(c.stderr, "swarm note:", err)
			return exitUsage
		}
		r.Text = text
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	m, err := s.Message(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(m)
	}
	scopeNote := ""
	if m.Track != "" {
		scopeNote = fmt.Sprintf(" (track %s)", m.Track)
	}
	if m.Notified > 0 {
		scopeNote += fmt.Sprintf(" [notified %d active]", m.Notified)
	}
	fmt.Fprintf(c.stdout, "posted %s %s to board%s\n", m.Kind, m.ID, scopeNote)
	return exitOK
}

func runMessages(c *cli, args []string) int {
	fs, lf := c.leadFlags("messages")
	var r client.MessagesRequest
	fs.StringVar(&r.Run, "run", "", "target run id (works for open or closed runs)")
	fs.StringVar(&r.Task, "task", "", "filter to messages sent by, addressed to, or delivered to this task id")
	fs.BoolVar(&r.Board, "board", false, "show only Run Blackboard entries")
	fs.IntVar(&r.Limit, "limit", 0, "show at most the newest N messages (0 shows all)")
	if _, code, ok := c.parseMixed(fs, args, 0, 0); !ok {
		return code
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	res, err := s.Messages(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(res)
	}
	if len(res.Messages) == 0 {
		if r.Board {
			fmt.Fprintf(c.stdout, "no board entries in run %s\n", res.Run)
		} else {
			fmt.Fprintf(c.stdout, "no messages in run %s\n", res.Run)
		}
		return exitOK
	}
	fmt.Fprintf(c.stdout, "messages in run %s (%d)\n", res.Run, len(res.Messages))
	for _, m := range res.Messages {
		ts := m.Time.Local().Format("15:04:05")
		meta := ""
		if m.ReplyTo != "" {
			meta += " (reply to " + m.ReplyTo + ")"
		}
		if m.Supersedes != "" {
			meta += " (supersedes " + m.Supersedes + ")"
		}
		if m.Track != "" {
			meta += " [track=" + m.Track + "]"
		}
		if m.Validity != "" && m.Validity != "current" {
			meta += " [" + m.Validity + "]"
		}
		to := m.To
		if to == "" {
			to = "-"
		}
		fmt.Fprintf(c.stdout, "%s  %-5s  %-10s  %s -> %s%s\n", ts, m.ID, m.Kind, m.From, to, meta)
		if strings.TrimSpace(m.Body) != "" {
			for _, line := range strings.Split(strings.TrimRight(m.Body, "\n"), "\n") {
				fmt.Fprintf(c.stdout, "  %s\n", line)
			}
		}
	}
	return exitOK
}

func runAsk(c *cli, args []string) int {
	fs, lf := c.leadFlags("ask")
	to := fs.String("to", "", "who to ask: parent (default), lead, or an agent id")
	file := fs.String("file", "", "read the question from this file")
	pos, code, ok := c.parseMixed(fs, args, 0, -1)
	if !ok {
		return code
	}
	question, err := c.textArg(pos, *file, "question", "give the question: swarm ask 'question' (or --file F, or - for stdin)")
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm ask:", err)
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	m, err := s.Ask(ctx, *to, question)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(m)
	}
	fmt.Fprintln(c.stdout, m.Body)
	return exitOK
}

func runUpdate(c *cli, args []string) int {
	fs, lf := c.leadFlags("update")
	var (
		runID                                            string
		release, hold                                    bool
		title, role, stage, harness, modelName, effort   string
		task, file, promptAppend, fromConflict, diffBase string
		nodeName                                         string
		maxChildren, timeout, memMiB                     int
		expectedRev                                      uint64
		cpu                                              float64
		from, ref, optionalRef                           idsFlag
		labels                                           = labelFlag{}
		clearLabels                                      bool
	)
	fs.StringVar(&runID, "run", "", "target run id (disambiguate an agent id across runs)")
	fs.BoolVar(&release, "release", false, "release a held gate so the agent can start")
	fs.BoolVar(&hold, "hold", false, "hold the agent at a gate (pass --hold=false to release)")
	fs.Uint64Var(&expectedRev, "expected-rev", 0, "expected spec_rev (required when releasing another member's held gate)")
	fs.StringVar(&title, "title", "", "new short label")
	fs.StringVar(&role, "role", "", "new [roles.<name>] preset")
	fs.StringVar(&stage, "stage", "", "new phase label")
	fs.StringVar(&harness, "harness", "", "new harness: claude, codex, agy or pi")
	fs.StringVar(&modelName, "model", "", "new model name")
	fs.StringVar(&effort, "effort", "", "new reasoning effort")
	fs.StringVar(&task, "task", "", "replace the agent's prompt completely")
	fs.StringVar(&file, "file", "", "read replacement prompt from this file")
	fs.StringVar(&promptAppend, "prompt-append", "", "append instructions to the existing prompt")
	fs.Var(&from, "from", "replace from dependencies (pass --from '' to clear)")
	fs.StringVar(&fromConflict, "from-conflict", "", "new conflict policy: fail or ref")
	fs.Var(&ref, "ref", "replace ref dependencies (pass --ref '' to clear)")
	fs.Var(&optionalRef, "optional-ref", "replace optional_ref dependencies (pass --optional-ref '' to clear)")
	fs.StringVar(&diffBase, "diff-base", "", "update diff_base (pass --diff-base '' to clear)")
	fs.IntVar(&maxChildren, "max-children", 0, "new child delegation cap")
	fs.IntVar(&timeout, "timeout", 0, "new wall-clock limit in seconds")
	fs.Float64Var(&cpu, "cpu", 0, "new CPU reservation")
	fs.IntVar(&memMiB, "memory", 0, "new memory limit in MiB")
	fs.StringVar(&nodeName, "node", "", "new target node (pass --node '' to clear)")
	fs.Var(labels, "label", "replace node label selector key=value (repeatable)")
	fs.BoolVar(&clearLabels, "clear-labels", false, "clear node label selector")

	pos, set, code, ok := c.parseMixedSet(fs, args, 1, 1)
	if !ok {
		return code
	}
	if set["release"] && set["hold"] {
		fmt.Fprintln(c.stderr, "swarm update: --release and --hold cannot both be set")
		return exitUsage
	}
	if set["task"] && set["file"] {
		fmt.Fprintln(c.stderr, "swarm update: --task and --file cannot both be set")
		return exitUsage
	}
	targetID, err := client.TargetID(pos[0], runID)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm update:", err)
		return exitUsage
	}
	r := client.UpdateRequest{ID: targetID, ExpectedRev: expectedRev, PromptAppend: promptAppend}
	if set["release"] && release {
		f := false
		r.Hold = &f
	} else if set["hold"] {
		r.Hold = &hold
	}
	if set["title"] {
		r.Title = &title
	}
	if set["role"] {
		r.Role = &role
	}
	if set["stage"] {
		r.Stage = &stage
	}
	if set["harness"] {
		r.Harness = &harness
	}
	if set["model"] {
		r.Model = &modelName
	}
	if set["effort"] {
		r.Effort = &effort
	}
	if set["file"] {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(c.cwd, p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintln(c.stderr, "swarm update:", err)
			return exitUsage
		}
		txt := string(data)
		r.Task = &txt
	} else if set["task"] {
		r.Task = &task
	}
	if set["from"] {
		cp := append([]string{}, from...)
		r.From = &cp
	}
	if set["from-conflict"] {
		r.FromConflict = &fromConflict
	}
	if set["ref"] {
		cp := append([]string{}, ref...)
		r.Ref = &cp
	}
	if set["optional-ref"] {
		cp := append([]string{}, optionalRef...)
		r.OptionalRef = &cp
	}
	if set["diff-base"] {
		r.DiffBase = &diffBase
	}
	if set["max-children"] {
		r.MaxChildren = &maxChildren
	}
	if set["timeout"] {
		r.TimeoutSeconds = &timeout
	}
	if set["cpu"] {
		r.CPU = &cpu
	}
	if set["memory"] {
		r.MemoryMiB = &memMiB
	}
	if set["node"] {
		r.Node = &nodeName
	}
	if clearLabels {
		empty := map[string]string{}
		r.Labels = &empty
	} else if set["label"] {
		m := map[string]string(labels)
		r.Labels = &m
	}

	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	ag, err := s.Update(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(ag)
	}
	agentTable(c.stdout, []client.Agent{*ag})
	return exitOK
}

func runInterrupt(c *cli, args []string) int {
	fs, lf := c.leadFlags("interrupt")
	runID := fs.String("run", "", "target run id (disambiguate an agent id across runs)")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	targetID, err := client.TargetID(pos[0], *runID)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm interrupt:", err)
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	ag, err := s.Interrupt(ctx, client.InterruptRequest{ID: targetID})
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(ag)
	}
	fmt.Fprintf(c.stdout, "interrupted active child tool(s) of %s\n", ag.ID)
	return exitOK
}

func runCancel(c *cli, args []string) int {
	fs, lf := c.leadFlags("cancel")
	runID := fs.String("run", "", "target run id (disambiguate an agent id across runs)")
	reason := fs.String("reason", "", "why, for the record")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	targetID, err := client.TargetID(pos[0], *runID)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm cancel:", err)
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	ag, err := s.Cancel(ctx, client.CancelRequest{ID: targetID, Reason: *reason})
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(ag)
	}
	agentTable(c.stdout, []client.Agent{*ag})
	return exitOK
}

func runRetry(c *cli, args []string) int {
	fs, lf := c.leadFlags("retry")
	var (
		runID                                   string
		title, role, harness, modelName, effort string
		task, file, promptAppend, fromConflict  string
		nodeName                                string
		timeout, memMiB                         int
		cpu                                     float64
		labels                                  = labelFlag{}
		clearLabels                             bool
	)
	fs.StringVar(&runID, "run", "", "target run id (disambiguate an agent id across runs)")
	fs.StringVar(&title, "title", "", "override short label")
	fs.StringVar(&role, "role", "", "override [roles.<name>] preset")
	fs.StringVar(&harness, "harness", "", "override harness: claude, codex, agy or pi")
	fs.StringVar(&modelName, "model", "", "override model name")
	fs.StringVar(&effort, "effort", "", "override reasoning effort")
	fs.StringVar(&task, "task", "", "replace prompt completely")
	fs.StringVar(&file, "file", "", "read replacement prompt from this file")
	fs.StringVar(&promptAppend, "prompt-append", "", "append recovery instructions to the existing prompt")
	fs.StringVar(&fromConflict, "from-conflict", "", "override conflict policy: fail or ref")
	fs.IntVar(&memMiB, "memory", 0, "override memory limit in MiB")
	fs.IntVar(&timeout, "timeout", 0, "override wall-clock limit in seconds")
	fs.Float64Var(&cpu, "cpu", 0, "override CPU reservation")
	fs.StringVar(&nodeName, "node", "", "override target node (pass --node '' to clear)")
	fs.Var(labels, "label", "override node label selector key=value (repeatable)")
	fs.BoolVar(&clearLabels, "clear-labels", false, "clear node label selector")

	pos, set, code, ok := c.parseMixedSet(fs, args, 1, 1)
	if !ok {
		return code
	}
	if set["task"] && set["file"] {
		fmt.Fprintln(c.stderr, "swarm retry: --task and --file cannot both be set")
		return exitUsage
	}
	targetID, err := client.TargetID(pos[0], runID)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm retry:", err)
		return exitUsage
	}
	r := client.RetryRequest{ID: targetID, PromptAppend: promptAppend}
	if set["title"] {
		r.Title = &title
	}
	if set["role"] {
		r.Role = &role
	}
	if set["harness"] {
		r.Harness = &harness
	}
	if set["model"] {
		r.Model = &modelName
	}
	if set["effort"] {
		r.Effort = &effort
	}
	if set["file"] {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(c.cwd, p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintln(c.stderr, "swarm retry:", err)
			return exitUsage
		}
		txt := string(data)
		r.Task = &txt
	} else if set["task"] {
		r.Task = &task
	}
	if set["from-conflict"] {
		r.FromConflict = &fromConflict
	}
	if set["memory"] {
		r.MemoryMiB = &memMiB
	}
	if set["timeout"] {
		r.TimeoutSeconds = &timeout
	}
	if set["cpu"] {
		r.CPU = &cpu
	}
	if set["node"] {
		r.Node = &nodeName
	}
	if clearLabels {
		empty := map[string]string{}
		r.Labels = &empty
	} else if set["label"] {
		m := map[string]string(labels)
		r.Labels = &m
	}

	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	ag, err := s.Retry(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(ag)
	}
	agentTable(c.stdout, []client.Agent{*ag})
	return exitOK
}

func runAccept(c *cli, args []string) int {
	fs, lf := c.leadFlags("accept")
	runID := fs.String("run", "", "target run id (disambiguate an agent id across runs)")
	attempt := fs.String("attempt", "", "attempt id to accept (default: deciding attempt)")
	reason := fs.String("reason", "", "why this partial output is accepted")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	targetID, err := client.TargetID(pos[0], *runID)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm accept:", err)
		return exitUsage
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	ag, err := s.Accept(ctx, client.AcceptRequest{ID: targetID, Attempt: *attempt, Reason: *reason})
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(ag)
	}
	agentTable(c.stdout, []client.Agent{*ag})
	return exitOK
}

func runApply(c *cli, args []string) int {
	fs, lf := c.leadFlags("apply")
	var r client.ApplyRequest
	runID := fs.String("run", "", "target run id (disambiguate an agent id across runs)")
	fs.BoolVar(&r.DryRun, "dry-run", false, "say what would change; write nothing")
	fs.BoolVar(&r.Force, "force", false, "bypass pending/failing required checks or apply a reviewed partial patch from a terminal non-done agent")
	allSettled := fs.Bool("all-settled", false, "apply every unapplied settled agent patch in the run (skipping ancestors covered by downstream merges)")
	skipConflicts := fs.Bool("skip-conflicts", false, "with --all-settled or ID:SHA batch args: skip conflicting patches and continue applying remaining clean ones")
	pos, code, ok := c.parseMixed(fs, args, 0, -1)
	if !ok {
		return code
	}

	isBatchPairs := len(pos) > 0
	for _, p := range pos {
		if !strings.Contains(p, ":") {
			isBatchPairs = false
			break
		}
	}

	if *allSettled || isBatchPairs {
		if *allSettled && len(pos) > 0 {
			fmt.Fprintln(c.stderr, "swarm apply: --all-settled does not take positional arguments")
			return exitUsage
		}
		breq := client.ApplyBatchRequest{
			Run:           *runID,
			AllSettled:    *allSettled,
			DryRun:        r.DryRun,
			Force:         r.Force,
			SkipConflicts: *skipConflicts,
		}
		if isBatchPairs {
			for _, p := range pos {
				id, sha, ok := strings.Cut(p, ":")
				if !ok || strings.TrimSpace(id) == "" || strings.TrimSpace(sha) == "" {
					fmt.Fprintf(c.stderr, "swarm apply: invalid batch target %q; use ID:SHA\n", p)
					return exitUsage
				}
				breq.Targets = append(breq.Targets, client.ApplyTarget{ID: id, ExpectedSHA: sha})
			}
		}
		ctx, s, done, err := c.lead(lf)
		if err != nil {
			return c.fail(err)
		}
		defer done()
		bres, err := s.ApplyBatch(ctx, breq)
		if bres != nil {
			if lf.json {
				if code := c.emit(bres); code != exitOK {
					return code
				}
			} else {
				printApplyBatch(c.stdout, bres)
			}
		}
		if err != nil {
			return c.fail(err)
		}
		return exitOK
	}

	if *skipConflicts {
		fmt.Fprintln(c.stderr, "swarm apply: --skip-conflicts requires --all-settled or ID:SHA batch arguments")
		return exitUsage
	}
	if len(pos) < 1 || len(pos) > 2 {
		fmt.Fprintln(c.stderr, "swarm apply: give ID [SHA], ID:SHA..., or --all-settled")
		return exitUsage
	}
	targetID, err := client.TargetID(pos[0], *runID)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm apply:", err)
		return exitUsage
	}
	r.ID = targetID
	if len(pos) == 2 {
		r.ExpectedSHA = pos[1]
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	res, err := s.Apply(ctx, r)
	if err != nil {
		if code := c.fail(err); r.ExpectedSHA != "" || code != exitError {
			return code
		}
		return exitUsage // the sha was left out; the refusal names it
	}
	if lf.json {
		return c.emit(res)
	}
	printApply(c.stdout, r.ID, res)
	return exitOK
}

func printApplyBatch(out io.Writer, batch *client.ApplyBatchResult) {
	if len(batch.Applied) == 0 && len(batch.Skipped) == 0 && batch.Failed == nil {
		fmt.Fprintln(out, "no unapplied settled patches")
		return
	}
	for _, item := range batch.Applied {
		printApply(out, item.ID, &item.Result)
	}
	for _, sk := range batch.Skipped {
		fmt.Fprintf(out, "skipped conflict %s (sha %s): %s\n", sk.ID, short(sk.SHA), strings.Join(sk.Paths, ", "))
	}
	verb := "applied"
	if batch.DryRun {
		verb = "would apply"
	}
	fmt.Fprintf(out, "summary: %s %d patch(es), skipped %d conflict(s)", verb, len(batch.Applied), len(batch.Skipped))
	if failure := batch.Failed; failure != nil {
		fmt.Fprintf(out, ", stopped at %s (sha %s)", failure.ID, short(failure.SHA))
		switch {
		case failure.Written != nil:
			fmt.Fprint(out, " (patch landed without receipt)")
		case len(failure.PartialPaths) > 0:
			fmt.Fprintf(out, " (partial write: %d path(s) modified on disk: %s)", len(failure.PartialPaths), strings.Join(failure.PartialPaths, ", "))
		}
	}
	fmt.Fprintln(out)
}

func printApply(out io.Writer, id string, res *client.ApplyResult) {
	verb := "applied"
	if res.DryRun {
		verb = "would apply"
	}
	if res.Note != "" {
		fmt.Fprintf(out, "%s %s (sha %s): %s\n", verb, id, short(res.SHA), res.Note)
	} else {
		fmt.Fprintf(out, "%s %s (sha %s): %s\n", verb, id, short(res.SHA), plural(len(res.Paths), "path"))
	}
	for _, p := range res.Paths {
		fmt.Fprintln(out, "  "+p)
	}
	if len(res.Includes) > 0 {
		fmt.Fprintf(out, "with the work it was started from: %s\n", strings.Join(res.Includes, ", "))
	}
	if len(res.BypassedChecks) > 0 {
		fmt.Fprintf(out, "bypassed required checks: %s\n", strings.Join(res.BypassedChecks, ", "))
	}
	if !res.Exact {
		fmt.Fprintln(out, "note: the checkout had other changes, which were kept; the result is not exactly the tree the agent and its checks saw")
	}
}
