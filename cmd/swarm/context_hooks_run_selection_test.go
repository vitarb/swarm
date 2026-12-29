package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
)

// TestV5ContextAndHooks verifies P1 #11:
//   - Down/idle server returns {} (agy) or 0 bytes (claude/codex/context --quiet-if-idle)
//     quickly without starting a daemon.
//   - Active repo run emits exact harness wire formats including run id, lead, focus,
//     and coordination cue, and discovers the run from a sibling git worktree.
func TestV5ContextAndHooks(t *testing.T) {
	// 1. Down server: never starts a daemon, returns fast with {} / empty.
	idleRepo := t.TempDir()
	downEnv := func(k string) string {
		switch k {
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME":
			return t.TempDir()
		case "SWARM_CONFIG":
			f := filepath.Join(t.TempDir(), "swarm.toml")
			_ = os.WriteFile(f, []byte("[client]\nserver = \"http://127.0.0.1:1\"\n"), 0o600)
			return f
		}
		return os.Getenv(k)
	}
	start := time.Now()
	var out, errb bytes.Buffer
	if code := run([]string{"context", "--dir", idleRepo, "--quiet-if-idle"}, &out, &errb, downEnv, idleRepo); code != exitOK || out.Len() != 0 {
		t.Fatalf("idle context: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"hook", "agy", "--dir", idleRepo}, &out, &errb, downEnv, idleRepo); code != exitOK || strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("idle hook agy: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run([]string{"hook", "claude", "--dir", idleRepo}, &out, &errb, downEnv, idleRepo); code != exitOK || out.Len() != 0 {
		t.Fatalf("idle hook claude: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("idle probes too slow: %v", elapsed)
	}

	// 2. Active run on a live server, probed from a sibling git worktree!
	e := newLeadEnv(t)
	// Pick an explicit default for the dry run. Only the fake worker is installed.
	write(t, filepath.Join(e.repo, "swarm.toml"), "[workspace]\ndeps = \"none\"\n[defaults]\nharness = \"codex\"\n")
	wtB := filepath.Join(t.TempDir(), "wt-b")
	if cmdOut, err := exec.Command("git", "-C", e.repo, "worktree", "add", "-b", "hook-b", wtB).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, cmdOut)
	}
	t.Cleanup(func() { _ = exec.Command("git", "-C", e.repo, "worktree", "remove", "--force", wtB).Run() })

	// Start an active run in main worktree A.
	e.must("spawn", "--id", "w1", "--goal", "refactor auth", "--harness", "fake", "FAKE_SLEEP:30")

	// Probe via `swarm context` from worktree B!
	ctxOut := e.mustIn(wtB, "context", "--quiet-if-idle")
	if !strings.Contains(ctxOut, "Active Swarm run") || !strings.Contains(ctxOut, "refactor auth") || !strings.Contains(ctxOut, "join_run") {
		t.Fatalf("context from wtB unexpected:\n%s", ctxOut)
	}

	// Probe via `swarm hook agy` reading workspacePaths from stdin!
	oldStdin := stdin
	stdin = strings.NewReader(`{"invocationNum":0,"conversationId":"conv-1","workspacePaths":[` + mustJSONString(wtB) + `]}`)
	defer func() { stdin = oldStdin }()
	agyOut := e.mustIn(t.TempDir(), "hook", "agy")
	var agyResp struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(agyOut), &agyResp); err != nil || len(agyResp.InjectSteps) != 1 {
		t.Fatalf("hook agy JSON invalid: %v\n%s", err, agyOut)
	}
	if !strings.Contains(agyResp.InjectSteps[0].SystemMessage.SystemMessage, "refactor auth") {
		t.Fatalf("hook agy text = %q", agyResp.InjectSteps[0].SystemMessage.SystemMessage)
	}

	// Probe via `swarm hook claude` and `swarm hook codex` reading cwd from stdin!
	stdin = strings.NewReader(`{"cwd":` + mustJSONString(wtB) + `}`)
	claudeOut := e.mustIn(t.TempDir(), "hook", "claude")
	if !strings.Contains(claudeOut, "refactor auth") {
		t.Fatalf("hook claude = %q", claudeOut)
	}
	stdin = strings.NewReader(`{"cwd":` + mustJSONString(wtB) + `}`)
	codexOut := e.mustIn(t.TempDir(), "hook", "codex")
	if !strings.Contains(codexOut, "refactor auth") {
		t.Fatalf("hook codex = %q", codexOut)
	}

	// Verify `swarm join`, `swarm flow --dry-run`, `swarm inspect prompt`, and `swarm leave` CLI parity!
	joinOut := e.mustIn(wtB, "join", "--name", "planner-b", "--status", "planning", "--focus", "tests", "--scope", "a.txt")
	if !strings.Contains(joinOut, "joined run") || !strings.Contains(joinOut, "planner-b (planning") {
		t.Fatalf("swarm join = %q", joinOut)
	}
	flowPreview := e.mustIn(wtB, "flow", "implement-accept", "--prefix", "ia", "--dry-run", "design caching")
	if !strings.Contains(flowPreview, "default worker: codex") || strings.Count(flowPreview, "harness=codex") != 2 ||
		!strings.Contains(flowPreview, "preview flow implement-accept") || !strings.Contains(flowPreview, "ia-impl") || !strings.Contains(flowPreview, "ia-accept") {
		t.Fatalf("swarm flow --dry-run = %q", flowPreview)
	}
	override := e.mustIn(wtB, "flow", "implement-accept", "--harness", "pi", "--dry-run", "design caching")
	if strings.Count(override, "harness=pi") != 2 {
		t.Fatalf("swarm flow --harness --dry-run = %q", override)
	}
	promptOut := e.mustIn(wtB, "inspect", "w1", "prompt")
	if !strings.Contains(promptOut, "FAKE_SLEEP:30") {
		t.Fatalf("swarm inspect w1 prompt = %q", promptOut)
	}
	leaveOut := e.mustIn(wtB, "leave")
	if !strings.Contains(leaveOut, "left run") {
		t.Fatalf("swarm leave = %q", leaveOut)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestHookFingerprint is stable under volatile churn: member order, scope
// order, ready-gate order, and BusyModels never change it, while low-churn
// changes (focus, status, lead, gates, cluster runs) do.
func TestHookFingerprint(t *testing.T) {
	base := func() contextProbe {
		return contextProbe{
			Available: true,
			RepoRuns: []api.RunSummary{{
				ID: "r1", Primary: "main",
				Members: []api.MemberSummary{
					{ID: "main", Status: model.MemberActive, Primary: true, Focus: "auth", Scope: []string{"b", "a"}},
					{ID: "pl", Status: model.MemberPlanning, Focus: "docs", Scope: []string{"docs/"}},
				},
				ReadyGates: []string{"g2", "g1"},
			}},
			Cluster: []api.RunSummary{{ID: "r0", Repo: "other"}, {ID: "r2", Repo: "more"}},
		}
	}
	want := probeFingerprint(base())
	if want == "" || len(want) != 16 {
		t.Fatalf("fingerprint = %q", want)
	}

	// Same low-churn state in a different order, plus volatile busy models:
	// the fingerprint must not move.
	shuffled := base()
	shuffled.RepoRuns[0].Members = []api.MemberSummary{
		{ID: "pl", Status: model.MemberPlanning, Focus: "docs", Scope: []string{"docs/"}},
		{ID: "main", Status: model.MemberActive, Primary: true, Focus: "auth", Scope: []string{"a", "b"}},
	}
	shuffled.RepoRuns[0].ReadyGates = []string{"g1", "g2"}
	shuffled.Cluster = []api.RunSummary{{ID: "r2", Repo: "more"}, {ID: "r0", Repo: "other"}}
	shuffled.BusyModels = map[string]int{"opus": 3} // volatile: excluded
	if got := probeFingerprint(shuffled); got != want {
		t.Errorf("fingerprint changed under volatile churn: %q != %q", got, want)
	}

	for name, mutate := range map[string]func(p *contextProbe){
		"focus":   func(p *contextProbe) { p.RepoRuns[0].Members[0].Focus = "other" },
		"status":  func(p *contextProbe) { p.RepoRuns[0].Members[1].Status = model.MemberActive },
		"primary": func(p *contextProbe) { p.RepoRuns[0].Primary = "pl" },
		"gates":   func(p *contextProbe) { p.RepoRuns[0].ReadyGates = []string{"g1"} },
		"scope":   func(p *contextProbe) { p.RepoRuns[0].Members[1].Scope = nil },
		"cluster": func(p *contextProbe) { p.Cluster = nil },
		"members": func(p *contextProbe) { p.RepoRuns = nil },
	} {
		with := base()
		mutate(&with)
		if got := probeFingerprint(with); got == want {
			t.Errorf("%s change did not alter the fingerprint", name)
		}
	}
	if got := probeFingerprint(contextProbe{Available: true, BusyModels: map[string]int{"opus": 1}}); got != "" {
		t.Errorf("empty state fingerprint = %q, want \"\"", got)
	}
}

// TestHookDeltaTransitions drives runHook through the per-session delta cache
// with a stubbed probe: turn 1 injects, unchanged turns cost 0 tokens, a
// changed fingerprint re-injects with a prefix, and a closed repo run emits
// the idle notice.
func TestHookDeltaTransitions(t *testing.T) {
	oldProbe := probeSwarmContext
	defer func() { probeSwarmContext = oldProbe }()
	var probe contextProbe
	probeCalls := 0
	probeSwarmContext = func(_ context.Context, _ string, _ func(string) string) contextProbe {
		probeCalls++
		return probe
	}
	setProbe := func(p contextProbe) { probe = p }

	state := t.TempDir()
	env := func(k string) string {
		switch k {
		case "XDG_STATE_HOME":
			return state
		case "HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME":
			return t.TempDir()
		}
		return ""
	}
	work := t.TempDir()

	hook := func(stdinBody, harness string, args ...string) string {
		t.Helper()
		oldStdin := stdin
		stdin = strings.NewReader(stdinBody)
		defer func() { stdin = oldStdin }()
		var out, errb bytes.Buffer
		full := append([]string{"hook", harness}, args...)
		if code := run(full, &out, &errb, env, work); code != exitOK {
			t.Fatalf("swarm %v: exit %d err=%q", full, code, errb.String())
		}
		return out.String()
	}
	payload := func(idKey, idVal string) string {
		return `{"invocationNum":0,` + mustJSONString(idKey) + ":" + mustJSONString(idVal) + "," +
			mustJSONString("workspacePaths") + ":[" + mustJSONString(work) + "]}"
	}
	activeRun := contextProbe{Available: true, Fingerprint: "fp1",
		RepoRuns: []api.RunSummary{{ID: "r1", Primary: "main"}}, Text: "RUN-1"}

	// --- AgY: turn 1 injects, turn 2 is silent, turn 3 re-injects, turn 4 closes.
	setProbe(activeRun)
	if out := hook(payload("conversationId", "conv-x"), "agy"); !strings.Contains(out, "RUN-1") {
		t.Fatalf("agy turn 1: %q", out)
	}
	if out := hook(payload("conversationId", "conv-x"), "agy"); strings.TrimSpace(out) != "{}" {
		t.Fatalf("agy turn 2 should be {}, got %q", out)
	}
	setProbe(contextProbe{Available: true, Fingerprint: "fp2",
		RepoRuns: []api.RunSummary{{ID: "r1", Primary: "main"}}, Text: "RUN-2"})
	if out := hook(payload("conversationId", "conv-x"), "agy"); !strings.Contains(out, "Swarm update:") || !strings.Contains(out, "RUN-2") {
		t.Fatalf("agy turn 3 (changed): %q", out)
	}
	setProbe(contextProbe{Available: true})
	if out := hook(payload("conversationId", "conv-x"), "agy"); !strings.Contains(out, "active Swarm run on this repo has closed (repo is now idle)") {
		t.Fatalf("agy turn 4 (closed): %q", out)
	}
	// A different session starts fresh.
	setProbe(activeRun)
	if out := hook(payload("conversationId", "conv-y"), "agy"); !strings.Contains(out, "RUN-1") {
		t.Fatalf("agy other session: %q", out)
	}
	// Unreachable server never updates the cache and says nothing.
	setProbe(contextProbe{Available: false})
	if out := hook(payload("conversationId", "conv-y"), "agy"); strings.TrimSpace(out) != "{}" {
		t.Fatalf("agy down server: %q", out)
	}
	setProbe(activeRun)
	if out := hook(payload("conversationId", "conv-y"), "agy"); strings.TrimSpace(out) != "{}" {
		t.Fatalf("agy after recovery should stay silent: %q", out)
	}

	// --- Claude/Codex: strict UserPromptSubmit JSON, 0 bytes when unchanged.
	var hookOut struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	setProbe(contextProbe{Available: true, Fingerprint: "fp9",
		RepoRuns: []api.RunSummary{{ID: "r9"}}, Text: "CLAUDE-1"})
	out := hook(payload("session_id", "s-1"), "claude")
	if err := json.Unmarshal([]byte(out), &hookOut); err != nil {
		t.Fatalf("claude hook JSON invalid (%v): %q", err, out)
	}
	if hookOut.HookSpecificOutput.HookEventName != "UserPromptSubmit" || !strings.Contains(hookOut.HookSpecificOutput.AdditionalContext, "CLAUDE-1") {
		t.Fatalf("claude hook output = %+v", hookOut)
	}
	if out := hook(payload("session_id", "s-1"), "claude"); out != "" {
		t.Fatalf("claude unchanged turn should emit 0 bytes, got %q", out)
	}
	// --no-delta bypasses the cache for manual debugging.
	if out := hook("", "claude", "--dir", work, "--no-delta"); !strings.Contains(out, "CLAUDE-1") {
		t.Fatalf("claude --no-delta: %q", out)
	}
	// A fresh Codex session injects once, then goes silent.
	if out := hook("", "codex", "--dir", work); !strings.Contains(out, "CLAUDE-1") {
		t.Fatalf("codex first turn: %q", out)
	}
	if out := hook("", "codex", "--dir", work); out != "" {
		t.Fatalf("codex unchanged turn: %q", out)
	}

	// --- AgY numbered invocations short-circuit before any probe at all.
	probeCalls = 0
	oldStdin := stdin
	stdin = strings.NewReader(`{"invocationNum":2,"conversationId":"conv-z","cwd":` + mustJSONString(work) + `}`)
	var out2 bytes.Buffer
	code := run([]string{"hook", "agy"}, &out2, &bytes.Buffer{}, env, work)
	stdin = oldStdin
	if code != exitOK || strings.TrimSpace(out2.String()) != "{}" || probeCalls != 0 {
		t.Fatalf("agy invocationNum=2 must short-circuit to {} with 0 probes: code=%d out=%q probes=%d", code, out2.String(), probeCalls)
	}
	// invocationNum=0 is the first turn: it probes and honors the delta cache.
	probeCalls = 0
	stdin = strings.NewReader(`{"invocationNum":0,"cwd":` + mustJSONString(work) + `}`)
	var out0 bytes.Buffer
	if code = run([]string{"hook", "agy"}, &out0, &bytes.Buffer{}, env, work); code != exitOK {
		t.Fatalf("hook agy turn 0: %d", code)
	}
	stdin = oldStdin
	if probeCalls != 1 || strings.TrimSpace(out0.String()) == "" || out0.String() == "{}\n" {
		t.Fatalf("agy invocationNum=0 must probe: probes=%d out=%q", probeCalls, out0.String())
	}
}

func (e *leadEnv) mustIn(dir string, args ...string) string {
	e.t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb, func(k string) string { return e.env[k] }, dir)
	if code != exitOK {
		e.t.Fatalf("swarm %v (in %s): exit %d\nstdout: %s\nstderr: %s", args, dir, code, out.String(), errb.String())
	}
	return out.String()
}

func TestAgYHookProbesOnlyForClassifiedFirstInvocation(t *testing.T) {
	root := t.TempDir()
	oldProbe, oldStdin := probeSwarmContext, stdin
	defer func() { probeSwarmContext, stdin = oldProbe, oldStdin }()
	calls := 0
	probeSwarmContext = func(_ context.Context, dir string, _ func(string) string) contextProbe {
		calls++
		if dir != root {
			t.Errorf("probe directory %q, want --dir override %q", dir, root)
		}
		return contextProbe{Text: "FIRST"}
	}
	large := strings.Repeat("x", 128<<10)
	for _, tc := range []struct {
		name, body string
		probe      bool
	}{
		{"first with large input", `{"prompt":"` + large + `","invocationNum":0,"cwd":"/from-stdin"}`, true},
		{"later with large input", `{"prompt":"` + large + `","invocationNum":2}`, false},
		{"later with directory override", `{"invocationNum":2}`, false},
		{"missing", `{"conversationId":"c"}`, false},
		{"null", `{"invocationNum":null}`, false},
		{"negative", `{"invocationNum":-1}`, false},
		{"string", `{"invocationNum":"0"}`, false},
		{"truncated", `{"invocationNum":0,"prompt":"`, false},
		{"duplicate", `{"invocationNum":3,"invocationNum":0}`, false},
		{"trailing document", `{"invocationNum":0}{"invocationNum":2}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			stdin = strings.NewReader(tc.body)
			var out, errb bytes.Buffer
			if code := run([]string{"hook", "agy", "--dir", root, "--no-delta"}, &out, &errb, os.Getenv, t.TempDir()); code != exitOK {
				t.Fatalf("exit %d: %s", code, &errb)
			}
			if tc.probe {
				if calls != before+1 || !strings.Contains(out.String(), "FIRST") {
					t.Fatalf("first invocation made %d probes, output %q", calls-before, out.String())
				}
			} else if calls != before || out.String() != "{}\n" {
				t.Fatalf("unclassified or later invocation made %d probes, output %q", calls-before, out.String())
			}
		})
	}
}

func TestHookDeltaCacheConcurrentUseAndExpiry(t *testing.T) {
	state := t.TempDir()
	env := func(k string) string {
		if k == "XDG_STATE_HOME" {
			return state
		}
		return ""
	}
	now := time.Now().Truncate(time.Second)
	run := contextProbe{Available: true, Fingerprint: "active", Text: "repo run", RepoRuns: []api.RunSummary{{ID: "r1"}}}
	const peers = 12
	results := make(chan string, peers)
	start := make(chan struct{})
	for range peers {
		go func() {
			<-start
			results <- hookDeltaText(env, "shared", run, now)
		}()
	}
	close(start)
	var injected int
	for range peers {
		if result := <-results; result != "" {
			injected++
		}
	}
	if injected != 1 {
		t.Fatalf("shared key announced %d times, want once", injected)
	}
	hookDeltaText(env, "idle", run, now)
	if out := hookDeltaText(env, "shared", run, now.Add(23*time.Hour)); out != "" {
		t.Fatalf("unchanged state reannounced: %q", out)
	}
	hookDeltaText(env, "new", run, now.Add(25*time.Hour))
	if _, err := os.Lstat(hookDeltaFile(env, "idle")); !os.IsNotExist(err) {
		t.Fatalf("expired entry survived pruning: %v", err)
	}
	if out := hookDeltaText(env, "shared", run, now.Add(25*time.Hour)); out != "" {
		t.Fatalf("recently used shared state was pruned: %q", out)
	}
	if out := hookDeltaText(env, "shared", contextProbe{Available: true}, now.Add(50*time.Hour)); out != "" {
		t.Fatalf("expired state generated a closure notice: %q", out)
	}
}

func TestHookDeltaCacheRejectsSymlinksAndOversizedReads(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	raw, err := json.Marshal(hookDeltaState{FP: "active", HadRepoRun: true, Updated: now})
	if err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large")
	if err := os.WriteFile(large, append(raw, bytes.Repeat([]byte{' '}, hookDeltaMaxBytes)...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, large} {
		if got := readHookDelta(path, now); got.FP != "" {
			t.Errorf("unexpected cache hit from %s: %+v", path, got)
		}
	}
	if got := readHookDelta(good, now); got.FP != "active" {
		t.Fatalf("regular cache file unreadable: %+v", got)
	}
}
func TestFormatOverlapPaths(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"a.go", "b.go"}, "a.go, b.go"},
		{[]string{"1", "2", "3", "4", "5"}, "1, 2, 3, 4, 5"},
		{[]string{"1", "2", "3", "4", "5", "6", "7"}, "1, 2, 3, 4, 5 (+2 more)"},
	}
	for _, tc := range cases {
		if got := formatOverlapPaths(tc.in); got != tc.want {
			t.Errorf("formatOverlapPaths(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestCLIUniformRunFlag checks the uniform --run flag across read-oriented
// commands (inspect, wait, runs close, join, leave) from another checkout,
// and the refusal when a positional RUN and --run disagree.
func TestCLIUniformRunFlag(t *testing.T) {
	e := newLeadEnv(t)
	var ag client.Agent
	if err := json.Unmarshal([]byte(e.must("spawn", "--harness", "fake", "--json", "FAKE_RESULT:done")), &ag); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	runID := ag.Run

	// An unrelated git checkout: another session, another repository.
	other := t.TempDir()
	write(t, filepath.Join(other, "x.txt"), "x\n")
	write(t, filepath.Join(other, "swarm.toml"), "[workspace]\ndeps = \"none\"\n")
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@e", "commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = other
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	inOther := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		code := run(args, &out, &errb, func(k string) string { return e.env[k] }, other)
		return code, out.String(), errb.String()
	}

	// status, inspect (bare id via --run and a qualified id) read the foreign run.
	if _, out, _ := inOther("status", "--run", runID); !strings.Contains(out, runID) {
		t.Errorf("status --run from elsewhere:\n%s", out)
	}
	if _, out, _ := inOther("inspect", "--run", runID, "a1", "status"); !strings.Contains(out, "a1") {
		t.Errorf("inspect --run from elsewhere:\n%s", out)
	}
	if _, out, _ := inOther("inspect", runID+"/a1", "status"); !strings.Contains(out, "a1") {
		t.Errorf("inspect <run>/<task> from elsewhere:\n%s", out)
	}
	// wait --run on the foreign run reports its settled agent.
	if _, out, _ := inOther("wait", "--run", runID, "--timeout", "60"); !strings.Contains(out, "a1") || !strings.Contains(out, "done") {
		t.Errorf("wait --run from elsewhere:\n%s", out)
	}
	// A conflicting qualified id and --run is a usage error.
	if code, _, errs := inOther("inspect", "--run", "r-other", runID+"/a1"); code != exitUsage ||
		!strings.Contains(errs, "belongs to run") {
		t.Errorf("inspect conflicting --run: exit %d: %s", code, errs)
	}
	// Mutating a foreign run stays refused.
	if code, _, errs := inOther("spawn", "--run", runID, "--harness", "fake", "FAKE_RESULT:no"); code == exitOK ||
		!strings.Contains(errs, "belongs to session") {
		t.Errorf("cross-session spawn: exit %d: %s", code, errs)
	}

	// join and leave accept --run, and refuse a disagreeing positional.
	if out := e.must("join", "--run", runID, "--name", "cli-run"); !strings.Contains(out, "joined run "+runID) {
		t.Errorf("join --run: %q", out)
	}
	if out := e.must("leave", "--run", runID); !strings.Contains(out, "left run "+runID) {
		t.Errorf("leave --run: %q", out)
	}
	for _, cmd := range [][]string{{"join", runID, "--run", "r-other"}, {"leave", runID, "--run", "r-other"}} {
		code, _, errs := e.swarm(cmd...)
		if code != exitUsage || !strings.Contains(errs, "disagree") {
			t.Errorf("swarm %s: exit %d: %s", strings.Join(cmd, " "), code, errs)
		}
	}

	// runs close accepts --run, refuses a disagreeing positional, then closes.
	code, _, errs := e.swarm("runs", "close", runID, "--run", "r-other")
	if code != exitUsage || !strings.Contains(errs, "disagree") {
		t.Errorf("runs close conflicting: exit %d: %s", code, errs)
	}
	if out := e.must("runs", "close", "--run", runID, "--reason", "done here"); !strings.Contains(out, "closed run "+runID) {
		t.Errorf("runs close --run: %q", out)
	}
}

// TestCLIStatusRunSelector covers the status and runs-close fixes: the
// positional status form applies the same --run conflict validator as inspect,
// a bare positional id qualifies within --run, --watch --run polls only that
// run (a busy second run cannot keep it awake), and runs close checks flag
// presence so `RUN --run=` is rejected like join and leave.
func TestCLIStatusRunSelector(t *testing.T) {
	e := newLeadEnv(t)
	var ag client.Agent
	if err := json.Unmarshal([]byte(e.must("spawn", "--harness", "fake", "--json", "FAKE_RESULT:done")), &ag); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	runA := ag.Run
	// A second run whose agent stays unsettled: a session-wide watch would
	// never settle while run A has.
	var bAg client.Agent
	if err := json.Unmarshal([]byte(e.must("spawn", "--workspace", "none", "--goal", "run two", "--harness", "fake", "--hold", "--json", "hold here")), &bAg); err != nil {
		t.Fatalf("spawn second run: %v", err)
	}
	runB := bAg.Run
	if runB == runA {
		t.Fatalf("second run reused run %s", runA)
	}

	// The positional form refuses a qualified id from another run.
	if code, _, errs := e.swarm("status", runA+"/a1", "--run", "r-other"); code != exitUsage ||
		!strings.Contains(errs, "belongs to run") {
		t.Errorf("status conflicting --run: exit %d: %s", code, errs)
	}
	// A bare positional id qualifies within --run.
	if _, out, _ := e.swarm("status", "a1", "--run", runA); !strings.Contains(out, "a1") {
		t.Errorf("status a1 --run %s:\n%s", runA, out)
	}

	// --watch --run A settles on run A alone despite the busy second run.
	done := make(chan error, 1)
	go func() {
		var out, errb bytes.Buffer
		code := run([]string{"status", "--watch", "--run", runA, "--interval", "50ms"}, &out, &errb,
			func(k string) string { return e.env[k] }, e.repo)
		switch {
		case code != exitOK:
			done <- fmt.Errorf("status --watch --run: exit %d: %s%s", code, out.String(), errb.String())
		case !strings.Contains(out.String(), "a1"):
			done <- fmt.Errorf("status --watch --run missing a1:\n%s", out.String())
		default:
			done <- nil
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("status --watch --run never settled: it watched beyond run A")
	}

	// wait qualifies positional ids against --run: B/agent --run A is a usage
	// error before anything resolves.
	if code, _, errs := e.swarm("wait", "--run", runA, runB+"/a1"); code != exitUsage ||
		!strings.Contains(errs, "belongs to run") {
		t.Errorf("wait conflicting --run: exit %d: %s", code, errs)
	}

	// runs close checks flag presence: RUN --run= is a disagreement.
	if code, _, errs := e.swarm("runs", "close", runA, "--run="); code != exitUsage ||
		!strings.Contains(errs, "disagree") {
		t.Errorf("runs close RUN --run=: exit %d: %s", code, errs)
	}
	if out := e.must("runs", "close", runA, "--reason", "done here"); !strings.Contains(out, "closed run "+runA) {
		t.Errorf("runs close: %q", out)
	}
}
