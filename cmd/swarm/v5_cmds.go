package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

// contextProbeTimeout bounds `swarm context` and `swarm hook` end-to-end
// (including git RepoKey lookup and loopback HTTP queries) so session startup
// is never delayed.
var contextProbeTimeout = 250 * time.Millisecond

type sliceFlag []client.FlowSlice

func (f *sliceFlag) String() string { return "" }
func (f *sliceFlag) Set(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return fmt.Errorf("slice must not be empty")
	}
	// Accept optional "id=task..." or "id@role=task..." prefix.
	// '@' is excluded from model.ValidName, so id@role=task is unambiguous.
	if lhs, rhs, ok := strings.Cut(v, "="); ok && strings.TrimSpace(rhs) != "" {
		lhs = strings.TrimSpace(lhs)
		if id, role, hasRole := strings.Cut(lhs, "@"); hasRole {
			id, role = strings.TrimSpace(id), strings.TrimSpace(role)
			if !model.ValidName(id) {
				return fmt.Errorf("slice id %q is not a valid name", id)
			}
			if !model.ValidName(role) {
				return fmt.Errorf("slice role %q is not a valid name", role)
			}
			*f = append(*f, client.FlowSlice{ID: id, Role: role, Task: strings.TrimSpace(rhs)})
			return nil
		}
		if model.ValidName(lhs) {
			*f = append(*f, client.FlowSlice{ID: lhs, Task: strings.TrimSpace(rhs)})
			return nil
		}
	}
	*f = append(*f, client.FlowSlice{Task: v})
	return nil
}

type stepResourcesFlag map[string]client.FlowResources

func (f stepResourcesFlag) String() string { return "" }
func (f stepResourcesFlag) Set(v string) error {
	step, spec, ok := strings.Cut(strings.TrimSpace(v), "=")
	step = strings.TrimSpace(step)
	spec = strings.TrimSpace(spec)
	if !ok || step == "" || spec == "" {
		return fmt.Errorf("want step=cpu:N,mem:M,timeout:T (got %q)", v)
	}
	res := f[step]
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, raw, ok := strings.Cut(part, ":")
		k, raw = strings.TrimSpace(k), strings.TrimSpace(raw)
		if !ok || k == "" || raw == "" {
			return fmt.Errorf("step %q: want key:value in %q", step, part)
		}
		switch k {
		case "cpu":
			n, err := strconv.ParseFloat(raw, 64)
			if err != nil || n <= 0 {
				return fmt.Errorf("step %q: invalid cpu %q", step, raw)
			}
			res.CPU = n
		case "mem", "memory", "memory_mib":
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				return fmt.Errorf("step %q: invalid memory MiB %q", step, raw)
			}
			res.MemoryMiB = n
		case "timeout", "timeout_seconds":
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				return fmt.Errorf("step %q: invalid timeout seconds %q", step, raw)
			}
			res.TimeoutSeconds = n
		default:
			return fmt.Errorf("step %q: unknown resource key %q (valid: cpu, mem, timeout)", step, k)
		}
	}
	f[step] = res
	return nil
}

func runJoin(c *cli, args []string) int {
	fs, lf := c.leadFlags("join")
	var (
		r     client.JoinRunRequest
		scope idsFlag
	)
	fs.StringVar(&r.Name, "name", "", "member name (default: generated)")
	fs.StringVar(&r.Status, "status", "", "participant status: active (default on join) or planning")
	fs.StringVar(&r.Focus, "focus", "", "short summary of your feature/track")
	fs.Var(&scope, "scope", "repo-relative file/dir prefix you plan to touch (repeatable or comma-separated)")
	fs.BoolVar(&r.Primary, "primary", false, "transfer the run's Primary lead role to this member")
	fs.BoolVar(&r.Takeover, "takeover", false, "reclaim a stale (>15m idle) member name using --expected-rev")
	fs.Uint64Var(&r.ExpectedRev, "expected-rev", 0, "expected member revision when using --takeover")
	runFlag := fs.String("run", "", "run id to join (same as the positional RUN)")
	pos, set, code, ok := c.parseMixedSet(fs, args, 0, 1)
	if !ok {
		return code
	}
	if len(pos) == 1 {
		r.Run = pos[0]
	}
	if set["run"] {
		if r.Run != "" && r.Run != *runFlag {
			fmt.Fprintf(c.stderr, "swarm join: RUN %q and --run %q disagree; pass one\n", r.Run, *runFlag)
			return exitUsage
		}
		r.Run = *runFlag
	}
	if set["scope"] {
		r.Scope = append([]string{}, scope...)
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	res, err := s.JoinRun(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(res)
	}
	if res.Member != nil {
		fmt.Fprintf(c.stdout, "joined run %s as %s (%s; primary: %s)\n", res.Run, res.Member.ID, res.Member.Status, res.Primary)
		if res.Member.Focus != "" {
			fmt.Fprintf(c.stdout, "focus: %s\n", res.Member.Focus)
		}
		if len(res.Member.Scope) > 0 {
			fmt.Fprintf(c.stdout, "scope: %s\n", strings.Join(res.Member.Scope, ", "))
		}
	}
	for _, ov := range res.Overlaps {
		fmt.Fprintf(c.stdout, "overlap with %s (%s): %s\n", ov.With, ov.Kind, formatOverlapPaths(ov.Paths))
	}
	if res.OverlapsTruncated {
		fmt.Fprintln(c.stdout, "(note: one or more patches exceeded 64 paths; overlap coverage may be partial)")
	}
	return exitOK
}

func formatOverlapPaths(paths []string) string {
	const maxShow = 5
	if len(paths) <= maxShow {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(paths[:maxShow], ", "), len(paths)-maxShow)
}

func runLeave(c *cli, args []string) int {
	fs, lf := c.leadFlags("leave")
	member := fs.String("member", "", "remove another stale member id instead of leaving yourself")
	expectedRev := fs.Uint64("expected-rev", 0, "expected member revision when removing a non-stale member")
	runFlag := fs.String("run", "", "run id to leave (same as the positional RUN)")
	pos, set, code, ok := c.parseMixedSet(fs, args, 0, 1)
	if !ok {
		return code
	}
	r := client.JoinRunRequest{Leave: *member == "", RemoveMember: *member, ExpectedRev: *expectedRev}
	if len(pos) == 1 {
		r.Run = pos[0]
	}
	if set["run"] {
		if r.Run != "" && r.Run != *runFlag {
			fmt.Fprintf(c.stderr, "swarm leave: RUN %q and --run %q disagree; pass one\n", r.Run, *runFlag)
			return exitUsage
		}
		r.Run = *runFlag
	}
	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	res, err := s.JoinRun(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(res)
	}
	if res.Removed != "" {
		fmt.Fprintf(c.stdout, "removed %s from run %s (primary: %s)\n", res.Removed, res.Run, res.Primary)
	} else {
		fmt.Fprintf(c.stdout, "left run %s\n", res.Run)
	}
	return exitOK
}

func runFlow(c *cli, args []string) int {
	fs, lf := c.leadFlags("flow")
	var (
		r             client.SpawnFlowRequest
		slices        sliceFlag
		roles         = labelFlag{}
		stepResources = stepResourcesFlag{}
		from          idsFlag
		ref           idsFlag
		noGate        bool
		gate          bool
		maxParallel   int
	)
	file := fs.String("file", "", "read the task from this file")
	fs.StringVar(&r.Prefix, "prefix", "", "task id prefix (default: collision-free auto-prefix)")
	fs.StringVar(&r.Harness, "harness", "", "worker harness for flow steps without a slice or role harness (claude, codex, agy, pi)")
	fs.Var(&slices, "slice", "parallel slice ('task', 'id=task', or 'id@role=task', repeatable)")
	fs.Var(roles, "role", "override a flow step role as step=role (repeatable)")
	fs.Float64Var(&r.CPU, "cpu", 0, "default CPU cores for flow tasks without explicit step/slice overrides")
	fs.IntVar(&r.MemoryMiB, "memory", 0, "default memory limit in MiB for flow tasks without explicit step/slice overrides")
	fs.IntVar(&r.TimeoutSeconds, "timeout", 0, "default wall-clock limit in seconds for flow tasks without explicit step/slice overrides")
	fs.Var(stepResources, "step-resources", "override resources for a flow step as step=cpu:N,mem:M,timeout:T (repeatable)")
	fs.Var(&from, "from", "upstream agent ids whose code changes this flow builds on")
	fs.Var(&ref, "ref", "upstream agent ids whose published files this flow references")
	fs.BoolVar(&noGate, "no-gate", false, "override a preset and run without a gate")
	fs.BoolVar(&gate, "gate", false, "hold acceptance or finalization for manual release")
	fs.BoolVar(&r.Preview, "dry-run", false, "preview expanded tasks and budget without creating a run or declaring tasks")
	fs.BoolVar(&r.Preview, "preview", false, "alias for --dry-run")
	fs.StringVar(&r.Goal, "goal", "", "run goal when starting a new run")
	fs.IntVar(&r.MaxTasks, "max-tasks", 0, "maximum agents in a newly created run")
	fs.IntVar(&maxParallel, "max-parallel", 0, "maximum concurrent running agents in a newly created run")
	fs.BoolVar(&r.NewRun, "new-run", false, "explicitly start a fresh run")
	fs.StringVar(&r.Run, "run", "", "target a specific open run id")
	fs.StringVar(&r.Lease, "lease", "", "bind a pre-acquired fleet lease id to the run before declaring tasks")
	fs.StringVar(&r.Key, "key", "", "optional idempotency key")

	pos, set, code, ok := c.parseMixedSet(fs, args, 1, -1)
	if !ok {
		return code
	}
	r.Flow = pos[0]
	task, err := c.textArg(pos[1:], *file, "task", `give a task: swarm flow <name> "task..." (or --file F, or - for stdin)`)
	if err != nil {
		fmt.Fprintln(c.stderr, "swarm flow:", err)
		return exitUsage
	}
	r.Task = task
	r.Slices = slices
	if len(roles) > 0 {
		r.Roles = roles
	}
	if len(stepResources) > 0 {
		r.StepResources = map[string]client.FlowResources(stepResources)
	}
	r.From, r.Ref = from, ref
	if set["no-gate"] && set["gate"] {
		fmt.Fprintln(c.stderr, "swarm flow: --gate and --no-gate cannot both be set")
		return exitUsage
	}
	if set["no-gate"] && noGate {
		f := false
		r.Gate = &f
	} else if set["gate"] {
		r.Gate = &gate
	}
	if set["max-parallel"] {
		r.MaxParallel = &maxParallel
	}

	ctx, s, done, err := c.lead(lf)
	if err != nil {
		return c.fail(err)
	}
	defer done()
	res, err := s.SpawnFlow(ctx, r)
	if err != nil {
		return c.fail(err)
	}
	if lf.json {
		return c.emit(res)
	}
	if res.Preview {
		runLabel := res.Run
		if runLabel == "" {
			runLabel = "(new run)"
		}
		fmt.Fprintf(c.stdout, "preview flow %s (prefix=%s, run=%s, tasks=%d, remaining_budget=%d)\n",
			res.Flow, res.Prefix, runLabel, res.TaskCount, res.RemainingBudget)
		printWorkerChoice(c.stdout, res.Worker)
		tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
		for _, t := range res.Tasks {
			var flags []string
			if t.Stage != "" {
				flags = append(flags, "["+t.Stage+"]")
			}
			if t.Role != "" {
				flags = append(flags, "role="+t.Role)
			}
			if t.Harness != "" {
				flags = append(flags, "harness="+t.Harness)
			}
			if t.ReadOnly {
				flags = append(flags, "ro")
			}
			if t.SkipChecks {
				flags = append(flags, "skip-checks")
			}
			if t.Hold {
				flags = append(flags, "hold")
			}
			if t.Isolated {
				flags = append(flags, "isolated")
			}
			if t.CPU > 0 {
				flags = append(flags, fmt.Sprintf("cpu=%g", t.CPU))
			}
			if t.MemoryMiB > 0 {
				flags = append(flags, fmt.Sprintf("mem=%dMiB", t.MemoryMiB))
			}
			if t.TimeoutSeconds > 0 {
				flags = append(flags, fmt.Sprintf("timeout=%ds", t.TimeoutSeconds))
			}
			if len(t.From) > 0 {
				flags = append(flags, "from="+strings.Join(t.From, ","))
			}
			if len(t.Ref) > 0 {
				flags = append(flags, "ref="+strings.Join(t.Ref, ","))
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", t.ID, strings.Join(flags, " "), quote(t.Title, 55))
		}
		tw.Flush()
	} else {
		fmt.Fprintf(c.stdout, "run %s  flow %s (%d tasks)\n", res.Run, res.Flow, res.TaskCount)
		agentTable(c.stdout, res.Agents)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(c.stdout, "warning: %s\n", w)
	}
	return exitOK
}

// ---- Fast standalone local context & per-turn discovery hooks ------------

type contextProbe struct {
	Available       bool             `json:"available"`
	Server          string           `json:"server,omitempty"`
	RepoKey         string           `json:"repo_key,omitempty"`
	Fingerprint     string           `json:"fingerprint,omitempty"`
	RepoRuns        []api.RunSummary `json:"repo_runs,omitempty"`
	Cluster         []api.RunSummary `json:"cluster,omitempty"`
	BusyLocalModels map[string]int   `json:"busy_local_models,omitempty"`
	BusyCloudModels map[string]int   `json:"busy_cloud_models,omitempty"`
	BusyModels      map[string]int   `json:"busy_models,omitempty"`
	Text            string           `json:"text,omitempty"`
}

// probeSwarmContext is indirected so tests can drive runHook's delta logic
// without a live server.
var probeSwarmContext = probeSwarmContextImpl

// ---- Low-churn fingerprint & per-session delta cache -----------------------

// The fingerprint covers only low-churn state (who is in which run, their
// status/focus/scope, ready gates, and other cluster runs). Volatile fields
// such as BusyModels and running-task counts are excluded so context is
// injected once per meaningful change, not every turn.
type fpMember struct {
	ID     string   `json:"id"`
	Status string   `json:"status,omitempty"`
	Focus  string   `json:"focus,omitempty"`
	Scope  []string `json:"scope,omitempty"`
}

type fpRun struct {
	ID         string     `json:"id"`
	Primary    string     `json:"primary,omitempty"`
	Members    []fpMember `json:"members,omitempty"`
	ReadyGates []string   `json:"ready_gates,omitempty"`
	BoardSeq   uint64     `json:"board_seq,omitempty"`
}

type fpClusterRun struct {
	ID   string `json:"id"`
	Repo string `json:"repo,omitempty"`
}

type fpState struct {
	RepoRuns []fpRun        `json:"repo_runs"`
	Cluster  []fpClusterRun `json:"cluster"`
}

// probeFingerprint returns the hex sha256[:16] of the canonical (sorted)
// low-churn state, or "" when there is nothing to fingerprint.
func probeFingerprint(res contextProbe) string {
	if len(res.RepoRuns) == 0 && len(res.Cluster) == 0 {
		return ""
	}
	st := fpState{RepoRuns: []fpRun{}, Cluster: []fpClusterRun{}}
	for _, r := range res.RepoRuns {
		fr := fpRun{ID: string(r.ID), Primary: r.Primary, ReadyGates: slices.Sorted(slices.Values(r.ReadyGates)), BoardSeq: r.BoardSeq}
		for _, m := range r.Members {
			fr.Members = append(fr.Members, fpMember{
				ID:     m.ID,
				Status: string(m.Status),
				Focus:  m.Focus,
				Scope:  slices.Sorted(slices.Values(m.Scope)),
			})
		}
		slices.SortFunc(fr.Members, func(a, b fpMember) int { return strings.Compare(a.ID, b.ID) })
		st.RepoRuns = append(st.RepoRuns, fr)
	}
	for _, r := range res.Cluster {
		st.Cluster = append(st.Cluster, fpClusterRun{ID: string(r.ID), Repo: r.Repo})
	}
	slices.SortFunc(st.RepoRuns, func(a, b fpRun) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(st.Cluster, func(a, b fpClusterRun) int { return strings.Compare(a.ID, b.ID) })
	b, _ := json.Marshal(st)
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum)[:16]
}

// hookDeltaState is the per-session memory of the last fingerprint we told
// the harness about, so repeated identical probes cost 0 tokens.
type hookDeltaState struct {
	FP         string    `json:"fp"`
	HadRepoRun bool      `json:"had_repo_run"`
	Updated    time.Time `json:"updated"`
}

const (
	hookDeltaTTL           = 24 * time.Hour
	hookDeltaPruneInterval = time.Hour
	hookDeltaMaxBytes      = 4096
)

func hookDeltaFile(getenv func(string) string, key string) string {
	stateDir := config.StateDir(getenv)
	if stateDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(stateDir, "hook-deltas", fmt.Sprintf("%x", sum)[:16]+".json")
}

// hookDeltaText turns a probe into the text worth injecting into one harness
// turn: "" when the state is unchanged (or the server is down), the notice
// when the repo's run closed, and a prefixed summary when anything changed.
// The cache is only written when the server was reachable, so a flaky link
// never loses state.
func hookDeltaText(getenv func(string) string, key string, p contextProbe, now time.Time) string {
	if !p.Available {
		return ""
	}
	path := hookDeltaFile(getenv, key)
	if path == "" {
		return p.Text
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return p.Text
	}
	// Serialize read, replace, and pruning across hook processes.
	lock, err := os.Open(dir)
	if err != nil {
		return p.Text
	}
	defer lock.Close()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return p.Text
	}

	prev := readHookDelta(path, now)
	next := hookDeltaState{FP: p.Fingerprint, HadRepoRun: len(p.RepoRuns) > 0, Updated: now}
	if prev != (hookDeltaState{}) || next.FP != "" {
		b, _ := json.Marshal(next)
		_ = writeHookDelta(path, b, now)
	}
	pruneHookDeltas(dir, now)
	if p.Fingerprint == prev.FP {
		return ""
	}
	var out string
	switch {
	case p.Fingerprint == "":
		if !prev.HadRepoRun {
			// Only un-announced cluster chatter vanished: nothing to tell.
			out = ""
			break
		}
		out = "Swarm update: active Swarm run on this repo has closed (repo is now idle)."
	case prev.FP == "":
		out = p.Text
	case prev.HadRepoRun && len(p.RepoRuns) == 0:
		out = "Swarm update: active Swarm run on this repo has closed.\n" + p.Text
	default:
		out = "Swarm update:\n" + p.Text
	}
	return out
}

func readHookDelta(path string, now time.Time) hookDeltaState {
	// O_NOFOLLOW rejects symlinks and O_NONBLOCK avoids hanging on a FIFO
	// before we can check whether the opened file is regular.
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return hookDeltaState{}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > hookDeltaMaxBytes {
		return hookDeltaState{}
	}
	raw, err := io.ReadAll(io.LimitReader(f, hookDeltaMaxBytes+1))
	var st hookDeltaState
	if err != nil || len(raw) > hookDeltaMaxBytes || json.Unmarshal(raw, &st) != nil ||
		st.Updated.IsZero() || now.Sub(st.Updated) >= hookDeltaTTL {
		return hookDeltaState{}
	}
	return st
}

func writeHookDelta(path string, data []byte, now time.Time) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".delta-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Chtimes(f.Name(), now, now); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// pruneHookDeltas runs under the cache lock at most once an hour. File
// modification times track last use even when a fingerprint stays the same.
func pruneHookDeltas(dir string, now time.Time) {
	stamp := filepath.Join(dir, ".pruned")
	if fi, err := os.Lstat(stamp); err == nil && now.Sub(fi.ModTime()) < hookDeltaPruneInterval {
		return
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) >= hookDeltaTTL {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	_ = writeHookDelta(stamp, nil, now)
}

func runContext(c *cli, args []string) int {
	fs := c.flags("context")
	dir := fs.String("dir", "", "working directory to inspect (default: current directory)")
	quiet := fs.Bool("quiet-if-idle", false, "output nothing when server is down or no active runs exist")
	asJSON := fs.Bool("json", false, "print structured JSON")
	if code, ok := c.parse(fs, args); !ok {
		return code
	}
	targetDir := *dir
	if targetDir == "" {
		targetDir = c.cwd
	}
	p := probeSwarmContext(context.Background(), targetDir, c.env)
	if *asJSON {
		return c.emit(p)
	}
	if p.Text == "" {
		if *quiet {
			return exitOK
		}
		if !p.Available {
			fmt.Fprintf(c.stdout, "swarm server unavailable at %s\n", p.Server)
		} else {
			fmt.Fprintln(c.stdout, "no active swarm runs")
		}
		return exitOK
	}
	fmt.Fprintln(c.stdout, p.Text)
	return exitOK
}

func runHook(c *cli, args []string) int {
	fs := c.flags("hook")
	dir := fs.String("dir", "", "override the working directory from the hook payload")
	noDelta := fs.Bool("no-delta", false, "print the full context on every call instead of only changes")
	pos, code, ok := c.parseMixed(fs, args, 1, 1)
	if !ok {
		return code
	}
	harness := pos[0]
	if harness != "agy" && harness != "claude" && harness != "codex" {
		fmt.Fprintf(c.stderr, "swarm hook: unknown harness %q (want agy, claude, or codex)\n", harness)
		return exitUsage
	}
	input := readHookInput()
	targetDir := *dir
	if targetDir == "" {
		targetDir = input.dir(c.cwd)
	}
	// Only the first (zero-based) AgY invocation may probe.
	if harness == "agy" && !input.InvocationNum.first {
		fmt.Fprintln(c.stdout, "{}")
		return exitOK
	}
	key := harness + ":" + input.SessionID
	if harness == "agy" && input.ConversationID != "" {
		key = "agy:" + input.ConversationID
	}
	if strings.HasSuffix(key, ":") {
		key = harness + ":dir:" + targetDir
	}
	p := probeSwarmContext(context.Background(), targetDir, c.env)
	text := p.Text
	if !*noDelta {
		text = hookDeltaText(c.env, key, p, time.Now())
	}
	switch harness {
	case "agy":
		empty := struct{}{}
		if text == "" {
			b, _ := json.Marshal(empty)
			fmt.Fprintln(c.stdout, string(b))
			return exitOK
		}
		payload := map[string]any{
			"injectSteps": []map[string]any{
				{
					"systemMessage": map[string]string{
						"systemMessage": text,
					},
				},
			},
		}
		b, _ := json.Marshal(payload)
		fmt.Fprintln(c.stdout, string(b))
		return exitOK
	case "claude", "codex":
		if text == "" {
			return exitOK // 0 bytes: an unchanged turn costs nothing
		}
		// Strict JSON accepted by Claude Code and Codex's
		// UserPromptSubmitHookSpecificOutputWire.
		b, _ := json.Marshal(struct {
			HookSpecificOutput struct {
				HookEventName     string `json:"hookEventName"`
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}{HookSpecificOutput: struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		}{HookEventName: "UserPromptSubmit", AdditionalContext: text}})
		fmt.Fprintln(c.stdout, string(b))
		return exitOK
	}
	return exitOK
}

// hookInput is the JSON payload AgY (PreInvocation), Claude Code, and Codex
// pipe into hook commands on stdin.
type hookInput struct {
	CWD            string         `json:"cwd"`
	WorkspacePaths []string       `json:"workspacePaths"`
	WorkspaceSnake []string       `json:"workspace_paths"`
	ConversationID string         `json:"conversationId"`
	SessionID      string         `json:"session_id"`
	InvocationNum  hookInvocation `json:"invocationNum"`
	HookEventName  string         `json:"hook_event_name"`
}

type hookInvocation struct {
	seen  bool
	first bool
}

func (i *hookInvocation) UnmarshalJSON(raw []byte) error {
	if i.seen {
		return fmt.Errorf("duplicate invocationNum")
	}
	var n *int
	if err := json.Unmarshal(raw, &n); err != nil {
		return err
	}
	i.seen = true
	i.first = n != nil && *n == 0
	return nil
}

func (in hookInput) dir(fallbackDir string) string {
	if len(in.WorkspacePaths) > 0 && in.WorkspacePaths[0] != "" {
		return in.WorkspacePaths[0]
	}
	if len(in.WorkspaceSnake) > 0 && in.WorkspaceSnake[0] != "" {
		return in.WorkspaceSnake[0]
	}
	if in.CWD != "" {
		return in.CWD
	}
	return fallbackDir
}

// readHookInput parses the optional stdin JSON from AgY/Claude/Codex hook
// payloads, falling back to an empty input when stdin is a terminal, empty,
// or unparseable.
func readHookInput() hookInput {
	var in hookInput
	// Skip blocking on a terminal stdin (e.g. manual `swarm hook agy`).
	if f, ok := stdin.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			return in
		}
	}
	const maxPayload = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(stdin, maxPayload+1))
	if err != nil || len(raw) > maxPayload || json.Unmarshal(raw, &in) != nil {
		return hookInput{}
	}
	return in
}

// probeSwarmContextImpl performs a fast, read-only, single-deadline local discovery
// query WITHOUT calling client.Open (never starts a server, never prunes cursors).
func probeSwarmContextImpl(parent context.Context, dir string, getenv func(string) string) contextProbe {
	ctx, cancel := context.WithTimeout(parent, contextProbeTimeout)
	defer cancel()

	if dir == "" {
		dir, _ = os.Getwd()
	}
	absDir, err := filepath.Abs(dir)
	if err == nil {
		dir = absDir
	}
	root := client.RepoRoot(ctx, dir)
	cfgStart := dir
	if root != "" {
		cfgStart = root
	}
	cfg, err := config.Load(config.Options{Env: getenv, ProjectFile: config.FindProjectFile(cfgStart)})
	if err != nil {
		return contextProbe{}
	}
	res := contextProbe{Server: cfg.Client.Server}
	nodeID, _ := config.NodeID(cfg.Node.Name)
	if root != "" {
		res.RepoKey = client.DetectRepoKey(ctx, root, nodeID)
	}

	var token string
	if data, err := os.ReadFile(cfg.TokenFile()); err == nil {
		token = strings.TrimSpace(string(data))
	}
	cli, err := api.New(cfg.Client.Server, token, api.WithTimeout(contextProbeTimeout))
	if err != nil {
		return res
	}
	openRuns, err := cli.RunsFiltered(ctx, api.RunsFilter{Status: model.StatusOpen})
	if err != nil {
		return res
	}
	res.Available = true

	for _, r := range openRuns {
		if res.RepoKey != "" && r.RepoKey == res.RepoKey {
			res.RepoRuns = append(res.RepoRuns, r)
		} else {
			res.Cluster = append(res.Cluster, r)
		}
	}
	if nodes, err := cli.Nodes(ctx); err == nil {
		busyLocal := map[string]int{}
		busyCloud := map[string]int{}
		busyUnknown := map[string]int{}
		for _, n := range nodes {
			for _, am := range n.ActiveModels {
				if am.Count <= 0 || am.Model == "" {
					continue
				}
				switch am.Locality {
				case api.LocalityLocal:
					busyLocal[am.Model] += am.Count
				case api.LocalityCloud:
					busyCloud[am.Model] += am.Count
				default:
					busyUnknown[am.Model] += am.Count
				}
			}
		}
		if len(busyLocal) > 0 {
			res.BusyLocalModels = busyLocal
		}
		if len(busyCloud) > 0 {
			res.BusyCloudModels = busyCloud
		}
		if len(busyUnknown) > 0 {
			res.BusyModels = busyUnknown
		}
	}
	res.Fingerprint = probeFingerprint(res)
	res.Text = formatContextText(res)
	return res
}

func formatBusyCounts(m map[string]int) string {
	var ms []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		ms = append(ms, fmt.Sprintf("%s×%d", k, m[k]))
	}
	return strings.Join(ms, ", ")
}

func formatContextText(p contextProbe) string {
	hasBusy := len(p.BusyLocalModels) > 0 || len(p.BusyCloudModels) > 0 || len(p.BusyModels) > 0
	if !p.Available || (len(p.RepoRuns) == 0 && len(p.Cluster) == 0 && !hasBusy) {
		return ""
	}
	var lines []string
	if len(p.RepoRuns) > 0 {
		for _, r := range p.RepoRuns {
			var parts []string
			if r.Goal != "" {
				parts = append(parts, fmt.Sprintf("goal: %q", clip(r.Goal, 70)))
			}
			if r.Primary != "" {
				parts = append(parts, "lead: "+r.Primary)
			}
			if len(r.Members) > 0 {
				var ms []string
				for _, m := range r.Members {
					label := ""
					switch {
					case m.ID == r.Primary:
						label = "lead"
					case m.Status == model.MemberPlanning:
						label = "planning"
					case m.Focus == "" && len(m.Scope) == 0:
						label = "active"
					}
					s := m.ID + "(" + label
					if m.Focus != "" {
						s += fmt.Sprintf(" %q", clip(m.Focus, 40))
					}
					if len(m.Scope) > 0 {
						s += " scope=" + strings.Join(m.Scope, ",")
					}
					s += ")"
					ms = append(ms, s)
				}
				parts = append(parts, "members: "+strings.Join(ms, ", "))
			}
			if len(r.Stages) > 0 {
				parts = append(parts, "stages: "+strings.Join(r.Stages, ","))
			}
			if len(r.ReadyGates) > 0 {
				parts = append(parts, "ready_gates: "+strings.Join(r.ReadyGates, ","))
			}
			if r.BoardCount > 0 {
				parts = append(parts, fmt.Sprintf("board: %d (inspect with `swarm messages --board`)", r.BoardCount))
			}
			lines = append(lines, fmt.Sprintf("Active Swarm run %s on this repo (%s).", r.ID, strings.Join(parts, "; ")))
		}
		lines = append(lines, `Coordinate via swarm_status / join_run(focus, scope) if your work overlaps or uses Swarm workers; independent small edits do not need to join.`)
	}
	if len(p.Cluster) > 0 || hasBusy {
		var extra []string
		if len(p.Cluster) > 0 {
			var others []string
			for _, r := range p.Cluster {
				label := string(r.ID)
				if r.Repo != "" {
					label += " (" + r.Repo + ")"
				}
				others = append(others, label)
			}
			extra = append(extra, "other active Swarm runs: "+strings.Join(others, ", "))
		}
		if len(p.BusyLocalModels) > 0 {
			extra = append(extra, "busy local models: "+formatBusyCounts(p.BusyLocalModels))
		}
		if len(p.BusyCloudModels) > 0 {
			extra = append(extra, "busy cloud models: "+formatBusyCounts(p.BusyCloudModels))
		}
		if len(p.BusyModels) > 0 {
			extra = append(extra, "busy models: "+formatBusyCounts(p.BusyModels))
		}
		lines = append(lines, "Swarm cluster: "+strings.Join(extra, "; ")+".")
	}
	return strings.Join(lines, "\n")
}
