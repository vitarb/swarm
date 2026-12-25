package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/node"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/runtime"
	"github.com/vitarb/swarm/internal/server/httpapi"
)

func TestLiveLeadUsage(t *testing.T) {
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"inspect", "a1", "--follow"}, "--follow requires the log view"},
		{[]string{"inspect", "a1", "diff", "-f"}, "--follow requires the log view"},
		{[]string{"inspect", "a1", "log", "--follow", "--json"}, "--follow cannot be used with --json"},
		{[]string{"status", "a1", "--watch"}, "--watch cannot be used with an agent id"},
		{[]string{"status", "--json", "--watch"}, "--watch cannot be used with --json"},
		{[]string{"status", "--watch", "--interval", "0s"}, "--interval must be positive"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := run(tt.args, &out, &stderr, func(string) string { return "" }, t.TempDir())
			if code != exitUsage || out.Len() != 0 || !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("exit %d, stdout %q, stderr %q (want %q)", code, out.String(), stderr.String(), tt.want)
			}
		})
	}
}

func TestAgentDetailMetrics(t *testing.T) {
	render := func(ag client.Agent) string {
		var w bytes.Buffer
		agentDetail(&w, ag, nil)
		return w.String()
	}
	out := render(client.Agent{ID: "a1", State: "done", Harness: "fake", Model: "opus", Effort: "high",
		Seconds: 90, Tokens: 1234, Turns: 7, ToolCalls: 12, ToolErrors: 2})
	for _, want := range []string{"model", "opus:high", "turns", "7", "tools", "12 (2 errors)",
		"time", "1m30s", "tokens", "1234"} {
		if !strings.Contains(out, want) {
			t.Errorf("status a1 missing %q:\n%s", want, out)
		}
	}
	out = render(client.Agent{ID: "a1", State: "done", Model: "opus", ToolCalls: 3})
	if !strings.Contains(out, "model") || strings.Contains(out, "opus:") {
		t.Errorf("model without effort:\n%s", out)
	}
	if strings.Contains(out, "turns") || strings.Contains(out, "errors") {
		t.Errorf("zero metrics shown:\n%s", out)
	}
	if out := render(client.Agent{ID: "a1", State: "done", ToolCalls: 4, ToolErrors: 1}); !strings.Contains(out, "4 (1 error)") {
		t.Errorf("one error pluralized:\n%s", out)
	}
}

func TestWatchStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var out, errOut strings.Builder
	polls := 0
	err := watchStatus(ctx, &out, &errOut, time.Millisecond, func(context.Context) ([]client.Agent, error) {
		polls++
		return []client.Agent{
			{ID: "a1", State: "done", Harness: "fake", Settled: true},
			{ID: "longer", State: "done", Harness: "fake", Settled: polls >= 2},
		}, nil
	})
	if err != nil || polls != 2 {
		t.Fatalf("watch made %d polls, error %v", polls, err)
	}
	table := "a1      done  fake  no changes\nlonger  done  fake  no changes\n"
	if want := table + "\n" + table; out.String() != want {
		t.Errorf("watch = %q, want %q", out.String(), want)
	}
}

func TestWatchStatusPollErrors(t *testing.T) {
	transient := errors.New("server unavailable")
	last := errors.New("server still unavailable")
	tests := []struct {
		name        string
		pollErrors  []error
		wantErr     error
		wantRetries int
	}{
		{"recovers on next poll", []error{transient, nil}, nil, 1},
		{"stops after three failures", []error{transient, transient, last}, last, 2},
		{"success resets failures", []error{transient, transient, nil, transient, transient, nil}, nil, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var out, errOut strings.Builder
			polls := 0
			err := watchStatus(ctx, &out, &errOut, time.Millisecond, func(context.Context) ([]client.Agent, error) {
				if polls == len(tt.pollErrors) {
					t.Fatal("unexpected extra poll")
				}
				err := tt.pollErrors[polls]
				polls++
				if err != nil {
					return nil, err
				}
				return []client.Agent{{ID: "a1", Settled: polls == len(tt.pollErrors)}}, nil
			})
			if !errors.Is(err, tt.wantErr) || polls != len(tt.pollErrors) {
				t.Fatalf("watch made %d polls with error %v, want %d polls with error %v", polls, err, len(tt.pollErrors), tt.wantErr)
			}
			if want := strings.Repeat("swarm status: server unavailable (retrying)\n", tt.wantRetries); errOut.String() != want {
				t.Errorf("stderr = %q, want %q", errOut.String(), want)
			}
			if strings.Contains(out.String(), transient.Error()) || (tt.wantErr != nil && out.Len() != 0) {
				t.Errorf("unexpected stdout %q", out.String())
			}
		})
	}
}

func TestWatchStatusCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listed := make(chan struct{})
	go func() {
		<-listed
		cancel()
	}()
	var out, errOut strings.Builder
	err := watchStatus(ctx, &out, &errOut, time.Hour, func(context.Context) ([]client.Agent, error) {
		close(listed)
		return []client.Agent{{ID: "a1", State: "running"}}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("watch after cancellation: %v", err)
	}
}

// leadEnv is a real server and node (the node runs jobs with a built swarm
// binary on the fake runtime) and a checkout, driven through the command
// table in-process.
type leadEnv struct {
	t    *testing.T
	env  map[string]string
	repo string
}

func newLeadEnv(t *testing.T) *leadEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the swarm binary and runs a node")
	}
	// Built before HOME moves, so the go tool keeps the user's caches.
	bin := filepath.Join(t.TempDir(), "swarm")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	home := t.TempDir()
	for k, v := range map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_STATE_HOME": filepath.Join(home, ".state"),
		"XDG_CACHE_HOME": filepath.Join(home, ".cache"), "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
	} {
		t.Setenv(k, v)
	}

	ctx, cancel := context.WithCancel(context.Background())
	objects, err := repo.Open(ctx, filepath.Join(t.TempDir(), "objects.git"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := httpapi.Open(ctx, httpapi.Options{Dir: t.TempDir(), Objects: objects, Token: "tok", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + l.Addr().String()
	hs := &http.Server{Handler: srv.Handler()}
	go hs.Serve(l)
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				srv.Engine().Tick()
			case <-ctx.Done():
				return
			}
		}
	}()

	nodeDir, err := os.MkdirTemp("", "ln") // short: socket paths have a 108-byte limit
	if err != nil {
		t.Fatal(err)
	}
	nodeVars := map[string]string{"PATH": t.TempDir(), "HOME": t.TempDir(), "SWARM_FAKE_HARNESS": "1"}
	rt := runtime.NewFake()
	rt.StopTimeout = 2 * time.Second
	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- node.Run(ctx, node.Options{
			Server: url, Token: "tok", Name: "n1", Dir: nodeDir, Runtime: rt, Unconfined: true, Self: bin, Version: "test",
			Config: config.Node{MaxTasks: 4, CPU: 4, MemoryMiB: 4096, CPUOvercommit: 1},
			Getenv: func(k string) string { return nodeVars[k] },
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-nodeDone
		srv.Engine().Shutdown()
		hs.Close()
		srv.Close()
		os.RemoveAll(nodeDir)
	})

	tokenFile := filepath.Join(home, "token")
	write(t, tokenFile, "tok\n")
	write(t, filepath.Join(home, ".config", config.AppName, "swarm.toml"),
		fmt.Sprintf("[client]\nserver = %q\ntoken_file = %q\n", url, tokenFile))
	e := &leadEnv{t: t, env: map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_STATE_HOME": filepath.Join(home, ".state"), "XDG_CACHE_HOME": filepath.Join(home, ".cache"),
		"SWARM_NO_AUTOSTART": "1", "SWARM_AGENT_SOCKET": "off"}}
	e.repo = t.TempDir()
	write(t, filepath.Join(e.repo, "README"), "readme\n")
	// An advisory check that always fails: shown with every agent, never
	// in the way of an apply.
	write(t, filepath.Join(e.repo, "swarm.toml"), "[workspace]\ndeps = \"none\"\n[defaults]\nmemory_mib = 256\n"+
		"[checks.lint]\ncommand = \"echo lint unhappy; exit 1\"\n")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@e", "commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = e.repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return e
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// swarm runs one command and returns its exit code and output.
func (e *leadEnv) swarm(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(args, &out, &errb, func(k string) string { return e.env[k] }, e.repo)
	return code, out.String(), errb.String()
}

// must runs a command that has to succeed.
func (e *leadEnv) must(args ...string) string {
	e.t.Helper()
	code, out, errs := e.swarm(args...)
	if code != exitOK {
		e.t.Fatalf("swarm %s: exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
	}
	return out
}

func TestLeadCLI(t *testing.T) {
	e := newLeadEnv(t)

	out := e.must("spawn", "--harness", "fake", "--model", "opus", "--effort", "high", "FAKE_WRITE:out.txt:hi")
	if !strings.HasPrefix(out, "a1") || !strings.Contains(out, "fake") || strings.Count(out, "\n") != 1 {
		t.Errorf("spawn printed %q", out)
	}
	stdin = strings.NewReader("FAKE_RESULT:read only\n")
	var a2 client.Agent
	if err := json.Unmarshal([]byte(e.must("spawn", "-", "--harness", "fake", "--json", "--id", "reader")), &a2); err != nil || a2.ID != "reader" {
		t.Fatalf("spawn --json from stdin: %+v %v", a2, err)
	}

	out = e.must("wait", "--all", "--timeout", "60")
	if !strings.Contains(out, "a1") || !strings.Contains(out, "done") || !strings.Contains(out, "1 file +1 -0 sha ") ||
		!strings.Contains(out, "no changes") || !strings.Contains(out, "  read only") || !strings.Contains(out, "lint:failed(1, advisory)") ||
		!strings.Contains(out, "review with `swarm inspect a1 diff`, apply with `swarm apply a1 ") {
		t.Errorf("wait printed:\n%s", out)
	}
	if out := e.must("wait", "--timeout", "1"); !strings.Contains(out, "nothing to wait for") {
		t.Errorf("a second wait printed:\n%s", out)
	}

	var st client.StatusResult
	if err := json.Unmarshal([]byte(e.must("status", "--json")), &st); err != nil || st.Run == nil || len(st.Agents) != 2 || st.Agents[0].Patch == nil || len(st.Fleet) == 0 {
		t.Fatalf("status --json: %+v %v", st, err)
	}
	if st.Worker == nil || st.Worker.Harness != "" || st.Worker.Problem == "" {
		t.Errorf("status --json should report no eligible worker on a fake-only node: %+v", st.Worker)
	}
	agents := st.Agents
	sha := agents[0].Patch.SHA
	if agents[0].Model == "" || agents[0].Effort == "" {
		t.Errorf("status --json model/effort missing: %+v", agents[0])
	}
	if agents[0].ToolCalls != 1 || agents[0].Usage == nil ||
		agents[0].Usage.InputTokens != 10 || agents[0].Usage.OutputTokens != 5 {
		t.Errorf("status --json metrics: %+v", agents[0])
	}
	// Run header, default worker, two agent lines, and one hint after the list.
	if out := e.must("status"); strings.Count(out, "\n") != 5 || !strings.Contains(out, "default worker: unresolved") || !strings.Contains(out, sha[:12]) ||
		!strings.HasSuffix(out, "review with `swarm inspect a1 diff`, apply with `swarm apply a1 "+sha[:12]+"`\n") {
		t.Errorf("status:\n%s", out)
	}
	if out := e.must("status", "a1"); !strings.Contains(out, "1 file +1 -0  sha "+sha) || !strings.Contains(out, "attempt 1 on n1: done") ||
		!strings.Contains(out, "tools") || !strings.Contains(out, "tokens") ||
		strings.Contains(out, "settled") || strings.Contains(out, "winner") {
		t.Errorf("status a1:\n%s", out)
	}
	log := e.must("inspect", "a1", "log")
	if strings.Contains(log, "tool done") {
		t.Errorf("the log shows completed tools:\n%s", log)
	}
	for _, flag := range []string{"--follow", "-f"} {
		if got := e.must("inspect", "a1", "log", flag); got == "" || got != log {
			t.Errorf("inspect log %s = %q, want %q", flag, got, log)
		}
	}
	if out := e.must("status", "--watch", "--interval", "10ms"); strings.Count(out, "\n") != 2 || !strings.Contains(out, sha[:12]) {
		t.Errorf("status --watch:\n%s", out)
	}
	if out := e.must("inspect", "a1", "diff"); !strings.Contains(out, "+hi") {
		t.Errorf("inspect diff:\n%s", out)
	}

	e.must("spawn", "--harness", "fake", "--from", "a1", "--id", "next", "FAKE_WRITE:more.txt:more")
	if out := e.must("wait", "next", "--timeout", "60"); !strings.Contains(out, "on n1") ||
		!strings.Contains(out, "includes a1") || !strings.Contains(out, "2 files +2 -0") {
		t.Errorf("waiting for a continuation:\n%s", out)
	}
	if out := e.must("status", "next"); !strings.Contains(out, "includes") || !strings.Contains(out, "node") {
		t.Errorf("status next:\n%s", out)
	}

	if code, _, errs := e.swarm("apply", "a1", "deadbeef00"); code != exitError || !strings.Contains(errs, sha) {
		t.Errorf("apply with a wrong sha: exit %d: %s", code, errs)
	}
	if code, _, errs := e.swarm("apply", "a1"); code != exitUsage ||
		!strings.Contains(errs, "give the sha of the patch you reviewed: a1's is "+sha[:12]+"; review it with `swarm inspect a1 diff`") {
		t.Errorf("apply without a sha: exit %d: %s", code, errs)
	}
	if out := e.must("apply", "a1", sha[:12], "--dry-run"); !strings.Contains(out, "would apply a1") {
		t.Errorf("dry run: %s", out)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "out.txt")); err == nil {
		t.Fatal("a dry run wrote")
	}
	if out := e.must("apply", "a1", sha[:12]); !strings.Contains(out, "applied a1") || !strings.Contains(out, "  out.txt") {
		t.Errorf("apply: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(e.repo, "out.txt")); string(b) != "hi\n" {
		t.Errorf("out.txt = %q", b)
	}

	// A conflict exits 3 and writes nothing.
	e.must("spawn", "--harness", "fake", "--id", "clash", "FAKE_WRITE:out.txt:agent")
	e.must("wait", "clash", "--timeout", "60")
	write(t, filepath.Join(e.repo, "out.txt"), "local\n")
	var stClash client.StatusResult
	json.Unmarshal([]byte(e.must("status", "--json")), &stClash)
	clash := stClash.Agents[len(stClash.Agents)-1]
	code, _, errs := e.swarm("apply", "clash", clash.Patch.SHA)
	if code != exitConflict || !strings.Contains(errs, "conflicts") || !strings.Contains(errs, "out.txt") {
		t.Errorf("conflicting apply: exit %d: %s", code, errs)
	}
	if b, _ := os.ReadFile(filepath.Join(e.repo, "out.txt")); string(b) != "local\n" {
		t.Errorf("a conflicting apply wrote %q", b)
	}

	// Changes already in the checkout are not "0 paths".
	e.must("spawn", "--harness", "fake", "--id", "same", "FAKE_WRITE:same.txt:same")
	e.must("wait", "same", "--timeout", "60")
	write(t, filepath.Join(e.repo, "same.txt"), "same\n")
	var stSame client.StatusResult
	json.Unmarshal([]byte(e.must("status", "--json")), &stSame)
	if out := e.must("apply", "same", stSame.Agents[len(stSame.Agents)-1].Patch.SHA); !strings.Contains(out, "its changes are already in the checkout; recorded as applied") {
		t.Errorf("apply of what is there: %s", out)
	}
	if out := e.must("spawn", "--harness", "fake", "--id", "broke", "FAKE_EXIT:2"); !strings.Contains(out, "broke") {
		t.Errorf("spawn: %s", out)
	}
	if out := e.must("wait", "broke", "--timeout", "60"); !strings.HasSuffix(out, "see why broke failed with `swarm inspect broke log`\n") {
		t.Errorf("wait for a failed agent:\n%s", out)
	}

	// Unified run: all spawns across applies and local edits stayed in one run;
	// agents are counted, not the tasks that check them.
	if out := e.must("runs"); strings.Count(out, "\n") != 1 || !strings.Contains(out, "5 done, 1 failed; 5 failed checks") {
		t.Errorf("runs:\n%s", out)
	}
	if out := e.must("nodes"); !strings.Contains(out, "n1") || !strings.Contains(out, "fake") {
		t.Errorf("nodes:\n%s", out)
	}
	runID := agents[0].Run
	if out := e.must("events", runID); !strings.Contains(out, `"type":"run.created"`) || !strings.Contains(out, `"type":"integration.applied"`) {
		t.Errorf("events:\n%s", out)
	}
	marker := filepath.Join(t.TempDir(), "hook")
	e.must("events", runID, "--exec", "cat >> "+marker)
	if b, _ := os.ReadFile(marker); !bytes.Contains(b, []byte(`"type":"run.created"`)) {
		t.Errorf("--exec saw %q", b)
	}
	if code, _, errs := e.swarm("inspect", "nope"); code != exitError || !strings.Contains(errs, `no agent "nope"`) ||
		!strings.Contains(errs, "`swarm status` lists them") {
		t.Errorf("inspect nope: exit %d %s", code, errs)
	}
	if code, _, errs := e.swarm("events", "zz"); code != exitError || !strings.Contains(errs, "no run zz; `swarm runs` lists") {
		t.Errorf("events zz: exit %d %s", code, errs)
	}
	if code, _, errs := e.swarm("drain", "zz"); code != exitError || !strings.Contains(errs, "node zz is not registered; `swarm nodes` lists them") {
		t.Errorf("drain zz: exit %d %s", code, errs)
	}

	// Outside a checkout, commands needing one say so instead of naming an
	// internal session; `status` still succeeds so Leads can inspect fleet/roles
	// before starting a scratch run.
	var out2, errb bytes.Buffer
	for _, args := range [][]string{{"wait", "--timeout", "1"}, {"runs"}} {
		out2.Reset()
		errb.Reset()
		code := run(args, &out2, &errb, func(k string) string { return e.env[k] }, t.TempDir())
		if code != exitError || !strings.Contains(errb.String(), "not inside a git repository") || strings.Contains(errb.String()+out2.String(), "dir-") {
			t.Errorf("%v outside a checkout: exit %d\n%s%s", args, code, out2.String(), errb.String())
		}
	}
	out2.Reset()
	errb.Reset()
	if code := run([]string{"status"}, &out2, &errb, func(k string) string { return e.env[k] }, t.TempDir()); code != exitOK || strings.Contains(out2.String()+errb.String(), "dir-") {
		t.Errorf("status outside a checkout: exit %d\n%s%s", code, out2.String(), errb.String())
	}
}

func TestLeadMessageFormattingAndScopeHints(t *testing.T) {
	// F2: long technical questions (>500 chars) are not prematurely truncated.
	longBody := strings.Repeat("signature_check() ", 80) + "FINAL_TOKEN"
	scope := scopeFlags(&leadFlags{dir: "/tmp/my repo", session: "bench-s1"})
	got := messageLine(client.Message{ID: "m14", Kind: "question", From: "geom-mat", Body: longBody}, scope)
	if !strings.Contains(got, "FINAL_TOKEN") {
		t.Errorf("question body truncated too aggressively:\n%s", got)
	}
	// F3 & F4: hint carries explicit --dir / --session and uses single quotes.
	wantHint := "answer with: swarm message --dir '/tmp/my repo' --session 'bench-s1' geom-mat --reply-to m14 '...'"
	if !strings.Contains(got, wantHint) {
		t.Errorf("hint = %q, want substring %q", got, wantHint)
	}

	var buf bytes.Buffer
	nextSteps(&buf, scope, []client.Agent{{
		ID:      "a1",
		State:   "done",
		Settled: true,
		Patch:   &client.Patch{SHA: "0123456789abcdef"},
	}})
	if !strings.Contains(buf.String(), "swarm inspect --dir '/tmp/my repo' --session 'bench-s1' a1 diff") ||
		!strings.Contains(buf.String(), "swarm apply --dir '/tmp/my repo' --session 'bench-s1' a1 0123456789ab") {
		t.Errorf("nextSteps omitted scope flags:\n%s", buf.String())
	}

	// F6: input_conflict prints --from/--ref recovery guidance instead of empty log hint.
	buf.Reset()
	nextSteps(&buf, scope, []client.Agent{{
		ID:      "integrate",
		State:   "input_conflict",
		Settled: true,
	}})
	if !strings.Contains(buf.String(), "--from") || !strings.Contains(buf.String(), "--ref") || strings.Contains(buf.String(), "inspect") {
		t.Errorf("input_conflict nextSteps wrong:\n%s", buf.String())
	}

	buf.Reset()
	nextSteps(&buf, scope, []client.Agent{{ID: "integrate", State: "input_conflict", Settled: true, RetryBlocked: "ancestor mgr is done"}})
	if strings.Contains(buf.String(), "swarm retry") || !strings.Contains(buf.String(), "ancestor mgr is done") {
		t.Errorf("suggested ineligible retry: %s", buf.String())
	}

	// F9: timed_out agent with partial patch surfaces --force salvage command.
	buf.Reset()
	nextSteps(&buf, scope, []client.Agent{{
		ID:      "fix-qa",
		State:   "timed_out",
		Settled: true,
		Patch:   &client.Patch{SHA: "d75eebf75f8bf029"},
	}})
	if !strings.Contains(buf.String(), "swarm apply --dir '/tmp/my repo' --session 'bench-s1' fix-qa d75eebf75f8b --force") {
		t.Errorf("partial patch nextSteps missing --force:\n%s", buf.String())
	}

	// F8: stalled agent prints actionable stall output in printWait.
	buf.Reset()
	printWait(&buf, scope, &client.WaitResult{
		Stalled: []client.Agent{{
			ID:       "fix-qa",
			State:    "running",
			Activity: &client.Activity{Phase: "tool", Doing: "bash: timeout 300", Quiet: 180},
		}},
	})
	if !strings.Contains(buf.String(), "stalled (no output):") || !strings.Contains(buf.String(), "swarm cancel --dir '/tmp/my repo' --session 'bench-s1' fix-qa") {
		t.Errorf("printWait stalled output wrong:\n%s", buf.String())
	}
}

func TestSpawnAndPlanTextShowAttachmentWarnings(t *testing.T) {
	e := newLeadEnv(t)
	e.must("spawn", "--hold", "--harness", "fake", "owner gate")
	for _, tc := range []struct {
		branch string
		args   []string
	}{
		{"spawn-peer", []string{"spawn", "--hold", "--harness", "fake", "peer gate"}},
		{"plan-peer", []string{"plan", "--file", "plan.json"}},
	} {
		t.Run(tc.branch, func(t *testing.T) {
			wt := filepath.Join(t.TempDir(), tc.branch)
			if out, err := exec.Command("git", "-C", e.repo, "worktree", "add", "-b", tc.branch, wt).CombinedOutput(); err != nil {
				t.Fatalf("git worktree add: %v\n%s", err, out)
			}
			t.Cleanup(func() { _ = exec.Command("git", "-C", e.repo, "worktree", "remove", "--force", wt).Run() })
			if tc.branch == "plan-peer" {
				write(t, filepath.Join(wt, "plan.json"), `{"tasks":[{"task":"batch gate","hold":true,"harness":"fake"}]}`)
			}
			out := e.mustIn(wt, tc.args...)
			for _, want := range []string{"warning: attached to existing repo run", "scope overlap was unevaluated", "join_run(focus, scope)"} {
				if !strings.Contains(out, want) {
					t.Errorf("%v output missing %q:\n%s", tc.args, want, out)
				}
			}
		})
	}
}

func TestScopedGateAndUsageDetails(t *testing.T) {
	ag := client.Agent{ID: "publish", State: "blocked", ReadyGate: true, By: "lead:main", LastAuthor: "lead:review", SpecRev: 7}
	scope := scopeFlags(&leadFlags{session: "review"})
	var status, wait bytes.Buffer
	nextSteps(&status, scope, []client.Agent{ag})
	printWait(&wait, scope, &client.WaitResult{Gates: []client.Agent{ag}})
	for _, msg := range []string{status.String(), wait.String()} {
		for _, want := range []string{"lead:review", "swarm inspect " + scope + "publish prompt", "swarm update " + scope + "publish --release --expected-rev 7"} {
			if !strings.Contains(msg, want) {
				t.Errorf("missing %q in %s", want, msg)
			}
		}
	}
	var detail bytes.Buffer
	agentDetail(&detail, client.Agent{ID: "done", State: "failed", TokenReported: true, TokenPartial: true}, nil)
	if !strings.Contains(detail.String(), "0 (partial)") {
		t.Errorf("missing reported zero in %s", detail.String())
	}
}

func TestBatchApplyReportsPartialResults(t *testing.T) {
	e := newLeadEnv(t)
	e.must("spawn", "--harness", "fake", "--id", "one", "FAKE_WRITE:README:first")
	e.must("spawn", "--harness", "fake", "--id", "two", "FAKE_WRITE:README:second")
	e.must("spawn", "--harness", "fake", "--id", "extra", "FAKE_WRITE:extra:last")
	e.must("wait", "--all", "--timeout", "60")

	code, out, stderr := e.swarm("apply", "--all-settled", "--dry-run")
	if code != exitConflict || !strings.Contains(out, "would apply one") || !strings.Contains(out, "stopped at two") ||
		!strings.Contains(stderr, "conflicts") || strings.Contains(out, "would apply extra") {
		t.Fatalf("dry-run: %d %q %q", code, out, stderr)
	}
	for _, preview := range []bool{true, false} {
		args := []string{"apply", "--all-settled", "--json"}
		if preview {
			args = append(args, "--dry-run")
		}
		code, out, stderr = e.swarm(args...)
		var res client.ApplyBatchResult
		if err := json.Unmarshal([]byte(out), &res); err != nil || code != exitConflict ||
			res.DryRun != preview || len(res.Applied) != 1 || res.Applied[0].ID != "one" ||
			res.Failed == nil || res.Failed.ID != "two" || res.Failed.SHA == "" ||
			len(res.Failed.Paths) != 1 || res.Failed.Paths[0] != "README" || res.Failed.Written != nil {
			t.Fatalf("preview=%t: %d %q %q", preview, code, out, stderr)
		}
		want := "first\n"
		if preview {
			want = "readme\n"
		}
		if b, err := os.ReadFile(filepath.Join(e.repo, "README")); err != nil || string(b) != want {
			t.Fatalf("README: %q %v", b, err)
		}
		if _, err := os.Stat(filepath.Join(e.repo, "extra")); !os.IsNotExist(err) {
			t.Fatalf("batch continued after error: %v", err)
		}
	}
}
