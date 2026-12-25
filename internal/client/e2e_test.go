package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// End to end: a real server, a real node agent on the fake runtime running
// the fake harness, and a Lead session on a real checkout. Tasks are fake
// harness directives (see internal/harness/fake.go).

// until long-polls an agent's run until cond holds for the agent.
func (e *testEnv) until(s *Session, id, what string, cond func(Agent) bool) Agent {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		f, _, err := s.lookup(e.ctx, id)
		if err != nil {
			e.t.Fatal(err)
		}
		if ag := s.agentOf(e.ctx, f); cond(ag) {
			return ag
		}
		e.api.Run(e.ctx, f.view.Run.ID, f.view.Version, 5*time.Second)
	}
	e.t.Fatalf("timed out waiting for %s to be %s", id, what)
	return Agent{}
}

func running(a Agent) bool { return a.State == "running" }

func TestSpawnWaitApply(t *testing.T) {
	e := newEnv(t, map[string]string{"main.go": "package main\n", "README": "readme\n"})
	e.startNode("n1")
	s := e.session("lead")

	a1, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:out.txt:hello\nFAKE_RESULT:wrote out.txt", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if res.TimedOut || len(res.Settled) != 1 {
		t.Fatalf("wait: %+v", res)
	}
	got := res.Settled[0]
	if got.ID != "a1" || got.State != "done" || !got.Settled || got.Patch == nil || got.Patch.Files != 1 ||
		got.Summary != "wrote out.txt" || got.Tokens != 15 {
		t.Fatalf("settled agent %+v (patch %+v)", got, got.Patch)
	}

	ap, err := s.Apply(e.ctx, ApplyRequest{ID: "a1", ExpectedSHA: got.Patch.SHA[:8]})
	if err != nil {
		t.Fatal(err)
	}
	if !ap.Exact || !slices.Equal(ap.Paths, []string{"out.txt"}) || ap.SHA != got.Patch.SHA {
		t.Errorf("apply: %+v", ap)
	}
	if body := readFile(t, filepath.Join(e.repo, "out.txt")); body != "hello\n" {
		t.Errorf("out.txt = %q", body)
	}
	v, err := e.api.Run(e.ctx, model.RunID(a1.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !v.Run.Tasks["a1"].Applied || len(v.Run.Applied) != 1 || v.Run.Applied[0].Head == "" {
		t.Errorf("the apply is not recorded: %+v", v.Run.Applied)
	}
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "a1", ExpectedSHA: got.Patch.SHA})
	mustErr(t, err, "already applied")

	// The checkout changed, so the next agent stays in the unified run with a
	// per-task checkpoint Base reflecting the applied patch.
	a2, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_RESULT:looked", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	v2, err := e.api.Run(e.ctx, model.RunID(a2.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t2 := v2.Run.Tasks[model.TaskID(a2.ID)]
	if a2.Run != a1.Run || t2.Spec.Base == nil || t2.Spec.Base.Tree == v.Run.Base.Tree {
		t.Errorf("a spawn after an apply: run=%s (want %s) base=%+v", a2.Run, a1.Run, t2.Spec.Base)
	}
	st, _ := s.snapshotStore(e.ctx)
	ls := run(t, e.repo, "git", "--git-dir="+st.Dir(), "ls-tree", "--name-only", string(t2.Spec.Base.Tree))
	if !strings.Contains(ls, "out.txt") {
		t.Errorf("the checkpoint base lacks the applied file: %s", ls)
	}
	res, err = s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].ID != "a2" || res.Settled[0].Patch != nil {
		t.Fatalf("wait for a2: %+v %v", res, err)
	}
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "a2", ExpectedSHA: "12345678"})
	mustErr(t, err, "a2 changed nothing")
}

func TestApplyMergesAndConflicts(t *testing.T) {
	e := newEnv(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	e.startNode("n1")
	s := e.session("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:a.txt:agent", Harness: "fake", ID: "edit-a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:b.txt:agent", Harness: "fake", ID: "edit-b"}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 2 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	sha := map[string]string{}
	for _, ag := range res.Settled {
		sha[ag.ID] = ag.Patch.SHA
	}

	// A local edit to another file survives the apply.
	writeFile(t, filepath.Join(e.repo, "b.txt"), "local\n")
	writeFile(t, filepath.Join(e.repo, "new.txt"), "untracked\n")
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "edit-a", ExpectedSHA: sha["edit-b"]})
	mustErr(t, err, "not the patch of edit-a", sha["edit-a"])
	dry, err := s.Apply(e.ctx, ApplyRequest{ID: "edit-a", ExpectedSHA: sha["edit-a"], DryRun: true})
	if err != nil || !dry.DryRun || dry.Exact || !slices.Equal(dry.Paths, []string{"a.txt"}) {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	if readFile(t, filepath.Join(e.repo, "a.txt")) != "a\n" {
		t.Fatal("a dry run wrote")
	}
	ap, err := s.Apply(e.ctx, ApplyRequest{ID: "edit-a", ExpectedSHA: sha["edit-a"]})
	if err != nil {
		t.Fatal(err)
	}
	if ap.Exact || readFile(t, filepath.Join(e.repo, "a.txt")) != "agent\n" ||
		readFile(t, filepath.Join(e.repo, "b.txt")) != "local\n" || readFile(t, filepath.Join(e.repo, "new.txt")) != "untracked\n" {
		t.Errorf("apply with local edits: %+v", ap)
	}

	// The other agent's patch conflicts with the local edit: nothing is
	// written and nothing recorded.
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "edit-b", ExpectedSHA: sha["edit-b"]})
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.ID != "edit-b" || !slices.Equal(ce.Paths, []string{"b.txt"}) {
		t.Fatalf("conflict: %v", err)
	}
	if readFile(t, filepath.Join(e.repo, "b.txt")) != "local\n" {
		t.Error("a conflicting apply wrote")
	}
	f, _, _ := s.lookup(e.ctx, "edit-b")
	if f.task.Applied {
		t.Error("a conflicting apply was recorded")
	}
}

func TestFromSeesPredecessor(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	s := e.session("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:one.txt:1", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	a2, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:two.txt:2", Harness: "fake", From: []string{"a1"}})
	if err != nil {
		t.Fatal(err)
	}
	if a2.State != "blocked" || a2.Why != "waiting for a1" {
		t.Errorf("a2 = %s: %s", a2.State, a2.Why)
	}
	res, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"a2"}, TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].State != "done" {
		t.Fatalf("wait: %+v %v", res, err)
	}
	// Review and approval cover everything that applying a2 will land.
	ag := res.Settled[0]
	if ag.Node != "n1" || !slices.Equal(ag.Includes, []string{"a1"}) {
		t.Errorf("a2 ran on %q and includes %v", ag.Node, ag.Includes)
	}
	p := ag.Patch
	diff, err := s.Inspect(e.ctx, InspectRequest{ID: "a2", View: ViewDiff})
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || p.Files != 2 || p.Insertions != 2 || p.SHA != string(digestOf(diff.Text)) ||
		!strings.Contains(diff.Text, "two.txt") || !strings.Contains(diff.Text, "one.txt") {
		t.Fatalf("a2's patch %+v, diff:\n%s", p, diff.Text)
	}
	// Applying a2 brings the whole chain, merged against the run base.
	ap, err := s.Apply(e.ctx, ApplyRequest{ID: "a2", ExpectedSHA: p.SHA})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ap.Paths, []string{"one.txt", "two.txt"}) || !ap.Exact || !slices.Equal(ap.Includes, []string{"a1"}) {
		t.Errorf("apply a2: %+v", ap)
	}
	// a1 landed with it and is recorded as applied, so it cannot land twice.
	if f, _, _ := s.lookup(e.ctx, "a1"); !f.task.Applied {
		t.Error("a1 is not recorded as applied")
	}
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "a1", ExpectedSHA: "12345678"})
	mustErr(t, err, "a1 is already applied")
}

func TestApplyUneditedCombination(t *testing.T) {
	e := newEnv(t, map[string]string{"swarm.toml": defaultProject +
		"[checks.both]\ncommand = \"test -f one.txt && test -f two.txt\"\nrequired = true\n"})
	e.startNode("n1")
	s := e.session("lead")
	for _, r := range []SpawnRequest{
		{ID: "one", Task: "FAKE_WRITE:one.txt:1", Harness: "fake"},
		{ID: "two", Task: "FAKE_WRITE:two.txt:2", Harness: "fake"},
		{ID: "both", From: []string{"one", "two"}, Task: "FAKE_RESULT:combined", Harness: "fake"},
	} {
		if _, err := s.Spawn(e.ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"both"}, TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 1 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	ag := res.Settled[0]
	if ag.Patch == nil || ag.Patch.Files != 2 || len(ag.Checks) != 1 || ag.Checks[0].State != "done" {
		t.Fatalf("combined result %+v, patch %+v", ag, ag.Patch)
	}
	ap, err := s.Apply(e.ctx, ApplyRequest{ID: "both", ExpectedSHA: ag.Patch.SHA})
	if err != nil || !ap.Exact || !slices.Equal(ap.Includes, []string{"one", "two"}) ||
		!slices.Equal(ap.Paths, []string{"one.txt", "two.txt"}) {
		t.Fatalf("apply: %+v %v", ap, err)
	}
}

func TestRequiredCheckBlocksApply(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n", "swarm.toml": defaultProject +
		"[checks.test]\ncommand = \"echo checking; test -f good.txt || { echo no good.txt; exit 3; }\"\nrequired = true\n"})
	e.startNode("n1")
	s := e.session("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:bad.txt:x", Harness: "fake", ID: "bad"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:good.txt:x", Harness: "fake", ID: "good"}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 2 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	for _, ag := range res.Settled {
		if len(ag.Checks) != 1 || ag.Checks[0].Name != "test" || ag.Checks[0].Exit == nil {
			t.Fatalf("%s checks %+v", ag.ID, ag.Checks)
		}
		switch ag.ID {
		case "bad":
			if ag.Checks[0].State != "failed" || *ag.Checks[0].Exit != 3 || ag.Why != "check test failed (exit 3)" {
				t.Errorf("bad: %+v why %q", ag.Checks[0], ag.Why)
			}
			_, err := s.Apply(e.ctx, ApplyRequest{ID: "bad", ExpectedSHA: ag.Patch.SHA})
			mustErr(t, err, "required check test failed on bad (exit 3)", "inspect bad checks")
		case "good":
			if ag.Checks[0].State != "done" || *ag.Checks[0].Exit != 0 || ag.Why != "" {
				t.Errorf("good: %+v why %q", ag.Checks[0], ag.Why)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(e.repo, "bad.txt")); err == nil {
		t.Error("a refused apply wrote")
	}
	in, err := s.Inspect(e.ctx, InspectRequest{ID: "bad", View: ViewChecks})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in.Text, "== test: failed (exit 3)") || !strings.Contains(in.Text, "no good.txt") {
		t.Errorf("checks view:\n%s", in.Text)
	}
	in, err = s.Inspect(e.ctx, InspectRequest{ID: "bad", View: ViewHandoff})
	if err != nil || !strings.Contains(in.Text, "1 required, 0 advisory") || strings.Contains(in.Text, "no good.txt") {
		t.Errorf("expected failed check count without log in handoff: %+v, %v", in, err)
	}
}

func TestInspectViews(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	s := e.session("lead")
	task := "FAKE_WRITE:out.txt:hello\nFAKE_PUBLISH:notes.md:published note\nFAKE_TOOL_ERROR:no such file\nFAKE_RESULT:" + strings.Repeat("long answer ", 20)
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: task, Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_STDERR:something broke\nFAKE_EXIT:7", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60}); err != nil || len(res.Settled) != 2 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	view := func(id, v, path string, max int) *Inspection {
		t.Helper()
		in, err := s.Inspect(e.ctx, InspectRequest{ID: id, View: v, Path: path, MaxBytes: max})
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	if in := view("a1", "", "", 0); in.Agent == nil || in.Agent.ID != "a1" || len(in.Attempts) != 1 || in.Attempts[0].Outcome != "done" || in.Attempts[0].Node != "n1" {
		t.Errorf("status: %+v", in)
	}
	handoff := view("a1", ViewHandoff, "", 0)
	for _, want := range []string{"a1  done", "files=1 +1 -0", "out.txt", "notes.md", "checks  none", "long answer"} {
		if !strings.Contains(handoff.Text, want) {
			t.Errorf("handoff missing %q in %q", want, handoff.Text)
		}
	}
	if strings.Contains(handoff.Text, "+hello") || strings.Contains(handoff.Text, "published note") {
		t.Errorf("handoff expanded patch or artifact bodies: %q", handoff.Text)
	}
	if cut := view("a1", ViewHandoff, "", 16); !cut.Truncated || len(cut.Text) != 16 || cut.Bytes != int64(len(handoff.Text)) {
		t.Errorf("handoff cut: %+v", cut)
	}
	if in := view("a1", ViewDiff, "", 0); !strings.Contains(in.Text, "+hello") {
		t.Errorf("diff: %q", in.Text)
	}
	if in := view("a1", ViewResult, "", 0); !strings.HasPrefix(in.Text, "long answer") {
		t.Errorf("result: %q", in.Text)
	}
	if in := view("a1", ViewResult, "", 20); len(in.Text) != 20 || !in.Truncated || in.Bytes < 200 {
		t.Errorf("result cut: %+v", in)
	}
	if in := view("a1", ViewLog, "", 0); !strings.Contains(in.Text, "tool failed") || !strings.Contains(in.Text, "result") || strings.Contains(in.Text, "--- stderr") {
		t.Errorf("log:\n%s", in.Text)
	}
	if in := view("a1", ViewLog, "", 40); !in.Truncated || !strings.Contains(in.Text, "result") {
		t.Errorf("a cut log must keep its end:\n%s", in.Text)
	}
	if in := view("a1", ViewFiles, "", 0); len(in.Files) != 1 || in.Files[0].Path != "notes.md" {
		t.Errorf("files: %+v", in)
	}
	if in := view("a1", ViewFiles, "notes.md", 0); in.Text != "published note\n" {
		t.Errorf("file: %q", in.Text)
	}
	if _, err := s.Inspect(e.ctx, InspectRequest{ID: "a1", View: ViewFiles, Path: "nope"}); err == nil || !strings.Contains(err.Error(), "notes.md") {
		t.Errorf("missing file: %v", err)
	}
	if in := view("a2", ViewLog, "", 0); !strings.Contains(in.Text, "--- stderr ---\nsomething broke") {
		t.Errorf("a failed agent's log lacks its stderr:\n%s", in.Text)
	}
	if in := view("a2", ViewStatus, "", 0); in.Agent.State != "failed" || in.Agent.Why == "" || len(in.Attempts) != 1 ||
		in.Attempts[0].Outcome != "failed" || in.Attempts[0].Exit == nil || *in.Attempts[0].Exit != 7 {
		t.Errorf("failed status: %+v %+v", in.Agent, in.Attempts)
	}
	if in := view("a1", ViewChecks, "", 0); !strings.Contains(in.Text, "no checks ran") {
		t.Errorf("checks without checks: %q", in.Text)
	}
	if in := view("a1", ViewHistory, "", 0); !strings.Contains(in.Text, "a1 result @") ||
		!strings.Contains(in.Text, "a2 failed") || strings.Contains(in.Text, "Generated") {
		t.Errorf("expected recorded history of both agents without inference:\n%s", in.Text)
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	s := e.session("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_SLEEP:60", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_RESULT:after", Harness: "fake", From: []string{"a1"}}); err != nil {
		t.Fatal(err)
	}
	ag := e.until(s, "a1", "running", running)
	if ag.Activity == nil || ag.Activity.Node != "n1" {
		t.Errorf("running agent activity %+v", ag.Activity)
	}
	got, err := s.Cancel(e.ctx, CancelRequest{ID: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "cancelled" || !strings.HasPrefix(got.Why, "cancelled by lead") {
		t.Errorf("cancel returned %s %q", got.State, got.Why)
	}
	// a1 is not news to the Lead that cancelled it; a2, cancelled because
	// it builds on a1, is.
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].ID != "a2" {
		t.Fatalf("wait: %+v %v", res, err)
	}
	if ag := res.Settled[0]; ag.State != "cancelled" {
		t.Errorf("%s is %s; the cancel must cascade to a2, which builds on a1", ag.ID, ag.State)
	}
}

func TestWaitLoop(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	s := e.session("lead")
	for _, task := range []string{"FAKE_RESULT:quick", "FAKE_SLEEP:2", "FAKE_SLEEP:3"} {
		if _, err := s.Spawn(e.ctx, SpawnRequest{Task: task, Harness: "fake"}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]int{}
	for range 10 {
		// A fresh session each time, as repeated CLI calls are.
		res, err := e.session("lead").Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
		if err != nil {
			t.Fatal(err)
		}
		if res.TimedOut {
			t.Fatal("timed out")
		}
		if len(res.Settled) == 0 {
			break
		}
		for _, ag := range res.Settled {
			seen[ag.ID]++
		}
	}
	if len(seen) != 3 || seen["a1"] != 1 || seen["a2"] != 1 || seen["a3"] != 1 {
		t.Errorf("reported %v; want each of a1..a3 once", seen)
	}
}

func TestWaitSurvivesRestart(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	s := e.session("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_SLEEP:4\nFAKE_RESULT:survived", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	e.until(s, "a1", "running", running)
	type out struct {
		res *WaitResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 90})
		done <- out{res, err}
	}()
	// Nothing can be long-polled for "the wait is now polling"; a moment is
	// enough, and the agent sleeps well past it.
	time.Sleep(500 * time.Millisecond)
	e.restartServer()
	o := <-done
	if o.err != nil || o.res.TimedOut || len(o.res.Settled) != 1 || o.res.Settled[0].Summary != "survived" {
		t.Fatalf("wait across a restart: %+v %v", o.res, o.err)
	}
}

// TestAttemptMode drives a session inside a real attempt, through the
// attempt's own socket: it declares a child, waits for it, and asks the Lead
// a question that the Lead's Message answers.
func TestAttemptMode(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n", "swarm.toml": defaultProject + "[policy]\nmax_depth = 2\n"})
	e.startNode("n1")
	lead := e.session("lead")
	if _, err := lead.Spawn(e.ctx, SpawnRequest{Task: "FAKE_SLEEP:60", Harness: "fake", ID: "boss", MaxChildren: new(2)}); err != nil {
		t.Fatal(err)
	}
	e.until(lead, "boss", "running", running)
	f, _, err := lead.lookup(e.ctx, "boss")
	if err != nil {
		t.Fatal(err)
	}
	aid := f.task.Current().ID
	sock := e.socketOf(aid)
	home := t.TempDir()
	env := map[string]string{envSocket: sock, envRun: string(f.view.Run.ID), envTask: "boss", envAttempt: string(aid), "HOME": home}
	in, err := Open(e.ctx, Options{Getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatal(err)
	}

	child, err := in.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:c.txt:child\nFAKE_RESULT:child done", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if child.ID != "boss.1" || child.Parent != "boss" || child.Run != string(f.view.Run.ID) {
		t.Errorf("child %+v", child)
	}
	res, err := in.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].ID != "boss.1" || res.Settled[0].Summary != "child done" {
		t.Fatalf("the parent's wait: %+v %v", res, err)
	}
	agents, err := in.Agents(e.ctx)
	if err != nil || len(agents) != 1 || agents[0].ID != "boss.1" {
		t.Errorf("an agent sees %+v (%v); want only its own child", agents, err)
	}
	_, err = in.Apply(e.ctx, ApplyRequest{ID: "boss.1", ExpectedSHA: res.Settled[0].Patch.SHA})
	mustErr(t, err, "swarm pull")
	if _, err := os.Stat(filepath.Join(home, ".swarm", in.ID()+".json")); err != nil {
		t.Errorf("the agent's cursors are not under its HOME: %v", err)
	}

	// The Lead sees the child as boss's child.
	if ag := e.until(lead, "boss", "with a done child", func(a Agent) bool { return a.Children["done"] == 1 }); ag.State != "running" {
		t.Errorf("boss %+v", ag)
	}

	asked := make(chan *Message, 1)
	go func() {
		m, err := in.Ask(e.ctx, "lead", "which file?")
		if err != nil {
			t.Error(err)
		}
		asked <- m
	}()
	lres, err := lead.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil || len(lres.Messages) != 1 || lres.Messages[0].Kind != "question" || lres.Messages[0].From != "boss" {
		t.Fatalf("the Lead's wait did not wake on the question: %+v %v", lres, err)
	}
	q := lres.Messages[0]
	if ag := e.until(lead, "boss", "asking", func(a Agent) bool { return len(a.Questions) == 1 }); ag.Questions[0].ID != q.ID {
		t.Errorf("open questions %+v", ag.Questions)
	}
	sent, err := lead.Message(e.ctx, MessageRequest{To: "boss", Text: "main.go", ReplyTo: q.ID})
	if err != nil || sent.Kind != "answer" {
		t.Fatalf("answer: %+v %v", sent, err)
	}
	select {
	case m := <-asked:
		if m == nil || m.Body != "main.go" || m.ReplyTo != q.ID {
			t.Errorf("ask got %+v", m)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ask did not return after the answer")
	}
	_, err = lead.Message(e.ctx, MessageRequest{To: "boss", Text: "again", ReplyTo: q.ID})
	mustErr(t, err, q.ID+" was already answered", "without --reply-to")
	// A Lead that starts later in the checkout is not woken by a question
	// that was answered.
	questions := func(instance string) []Message {
		t.Helper()
		res, err := e.leadInstance("lead", instance).Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
		if err != nil {
			t.Fatal(err)
		}
		var qs []Message
		for _, m := range res.Messages {
			if m.Kind == "question" {
				qs = append(qs, m)
			}
		}
		return qs
	}
	if qs := questions("later-1"); len(qs) != 0 {
		t.Errorf("a later Lead is told of an answered question: %+v", qs)
	}

	// A note from the agent wakes the Lead's wait too, and is reported once.
	if _, err := in.Message(e.ctx, MessageRequest{To: "lead", Text: "halfway"}); err != nil {
		t.Fatal(err)
	}
	lres, err = lead.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil || len(lres.Messages) != 1 || lres.Messages[0].Body != "halfway" || len(lres.Running) != 1 {
		t.Fatalf("note: %+v %v", lres, err)
	}

	// An open question is news to a later Lead only until its sender ends.
	askCtx, stopAsk := context.WithCancel(e.ctx)
	defer stopAsk()
	go in.Ask(askCtx, "lead", "still there?")
	e.until(lead, "boss", "asking again", func(a Agent) bool { return len(a.Questions) == 1 })
	if qs := questions("later-2"); len(qs) != 1 || qs[0].Body != "still there?" {
		t.Errorf("a later Lead is not told of the open question: %+v", qs)
	}
	if _, err := lead.Cancel(e.ctx, CancelRequest{ID: "boss"}); err != nil {
		t.Fatal(err)
	}
	if qs := questions("later-3"); len(qs) != 0 {
		t.Errorf("a later Lead is told of a question from an agent that has ended: %+v", qs)
	}
}

// leadInstance opens one Lead instance (a harness conversation) of session.
func (e *testEnv) leadInstance(session, instance string) *Session {
	e.t.Helper()
	getenv := func(k string) string {
		if k == "CLAUDE_CODE_SESSION_ID" {
			return instance
		}
		return e.getenv(k)
	}
	s, err := Open(e.ctx, Options{Dir: e.repo, Session: session, API: e.api, Getenv: getenv})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// socketOf finds an attempt's API socket in the node's directory.
func (e *testEnv) socketOf(aid model.AttemptID) string {
	e.t.Helper()
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "cn*", "attempts", string(aid), "sock", "agent.sock"))
	if len(matches) != 1 {
		e.t.Fatalf("socket of %s: %v", aid, matches)
	}
	return matches[0]
}

// mcpSession is a session like session(name), with hints for the MCP tools.
func (e *testEnv) mcpSession(name string) *Session {
	e.t.Helper()
	s, err := Open(e.ctx, Options{Dir: e.repo, Session: name, API: e.api, Getenv: e.getenv, Hints: HintsMCP})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// TestBuildOnDeadAgent: an agent cannot be started from, or given a ref to,
// one that ended without a result: it would wait forever. The refusal says
// what to do in the syntax of the surface. One still running is fine.
func TestBuildOnDeadAgent(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	e.startNode("n1")
	s, m := e.session("lead"), e.mcpSession("lead")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_EXIT:3", Harness: "fake", ID: "failer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_SLEEP:60", Harness: "fake", ID: "slow"}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Wait(e.ctx, WaitRequest{IDs: []string{"failer"}, TimeoutSeconds: 60}); err != nil || res.Settled[0].State != "failed" {
		t.Fatalf("wait: %+v %v", res, err)
	}
	_, err := s.Spawn(e.ctx, SpawnRequest{Task: "fix", Harness: "fake", From: []string{"failer"}})
	mustErr(t, err, "failer ended failed", "could never start", "`swarm retry failer`", "`swarm inspect failer log`")
	_, err = s.Spawn(e.ctx, SpawnRequest{Task: "read", Harness: "fake", Ref: []string{"failer"}})
	mustErr(t, err, "failer ended failed")
	_, err = m.Spawn(e.ctx, SpawnRequest{Task: "fix", Harness: "fake", From: []string{"failer"}})
	mustErr(t, err, "failer ended failed", "`inspect_agent(failer, \"log\")`")
	if err != nil && strings.Contains(err.Error(), "swarm ") {
		t.Errorf("an MCP refusal names a command: %v", err)
	}

	// A message to an agent that has finished would never be read.
	_, err = s.Message(e.ctx, MessageRequest{To: "failer", Text: "try harder"})
	mustErr(t, err, "failer has finished (failed) and will not read it", "`swarm retry failer`")
	_, err = m.Message(e.ctx, MessageRequest{To: "failer", Text: "try harder"})
	mustErr(t, err, `inspect_agent(failer, "log")`, `retry_agent(id: "failer")`)

	// Building on a running agent waits for it; once it is cancelled, no
	// more agents can build on it.
	next, err := s.Spawn(e.ctx, SpawnRequest{Task: "after", Harness: "fake", From: []string{"slow"}})
	if err != nil || next.State != "blocked" {
		t.Fatalf("spawn from a running agent: %+v %v", next, err)
	}
	if _, err := s.Cancel(e.ctx, CancelRequest{ID: "slow"}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Spawn(e.ctx, SpawnRequest{Task: "after", Harness: "fake", From: []string{"slow"}})
	mustErr(t, err, "slow ended cancelled", "spawn a fresh agent")
	if err != nil && strings.Contains(err.Error(), "retry") {
		t.Errorf("a cancelled agent cannot be retried: %v", err)
	}
}

// TestApplyNextSteps: a conflict says how to resolve it by hand, and an
// apply whose changes are already in the checkout says so.
func TestApplyNextSteps(t *testing.T) {
	e := newEnv(t, map[string]string{"a.txt": "a\n"})
	e.startNode("n1")
	s := e.session("lead")
	for _, task := range []string{"FAKE_WRITE:a.txt:agent", "FAKE_WRITE:same.txt:same"} {
		if _, err := s.Spawn(e.ctx, SpawnRequest{Task: task, Harness: "fake"}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 60})
	if err != nil || len(res.Settled) != 2 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	sha := map[string]string{}
	for _, ag := range res.Settled {
		sha[ag.ID] = ag.Patch.SHA
	}
	writeFile(t, filepath.Join(e.repo, "a.txt"), "local\n")
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "a1", ExpectedSHA: sha["a1"]})
	mustErr(t, err, "conflicts", "resolve by hand: `swarm inspect a1 diff | git apply -3`")
	_, err = e.mcpSession("lead").Apply(e.ctx, ApplyRequest{ID: "a1", ExpectedSHA: sha["a1"]})
	mustErr(t, err, "`inspect_agent(a1, \"diff\")`", "`git apply -3`")
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "a1", ExpectedSHA: sha["a2"]})
	mustErr(t, err, "review that patch with `swarm inspect a1 diff`", "`swarm apply a1 "+sha["a1"][:12]+"`")

	writeFile(t, filepath.Join(e.repo, "same.txt"), "same\n")
	ap, err := s.Apply(e.ctx, ApplyRequest{ID: "a2", ExpectedSHA: sha["a2"]})
	if err != nil || len(ap.Paths) != 0 || ap.Note != "its changes are already in the checkout; recorded as applied" {
		t.Fatalf("apply of what is there already: %+v %v", ap, err)
	}
	if f, _, _ := s.lookup(e.ctx, "a2"); !f.task.Applied {
		t.Error("a2 is not recorded as applied")
	}
	_, err = s.Message(e.ctx, MessageRequest{To: "a2", Text: "one more thing"})
	mustErr(t, err, "a2 has finished (done) and will not read it", "spawn an agent from it: `swarm spawn --from a2 \"…\"`")
	_, err = e.mcpSession("lead").Message(e.ctx, MessageRequest{To: "a2", Text: "one more thing"})
	mustErr(t, err, "`spawn_agent(from: [a2], task: …)`")
}

func TestReadOnlyPublishedAndTruncatedSummary(t *testing.T) {
	e := newEnv(t, map[string]string{
		"main.go":    "package main\n",
		"swarm.toml": defaultProject + "[checks.fail]\ncommand = \"exit 1\"\nrequired = true\n",
	})
	e.startNode("n1")
	s := e.mcpSession("lead")

	longAnswer := strings.Repeat("finding ", 400) // 3200 bytes > summaryLen (2500)
	task := "FAKE_PUBLISH:audit.md:full report\nFAKE_RESULT:" + longAnswer
	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "audit", Task: task, Harness: "fake", ReadOnly: new(true)}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if res.TimedOut || len(res.Settled) != 1 {
		t.Fatalf("wait: %+v", res)
	}
	got := res.Settled[0]
	if !got.ReadOnly || got.State != "done" || !got.Settled || got.Patch != nil || len(got.Checks) != 0 {
		t.Fatalf("read-only agent = %+v (patch=%v checks=%v)", got, got.Patch, got.Checks)
	}
	if !slices.Equal(got.Published, []string{"audit.md"}) {
		t.Errorf("published = %v, want [audit.md]", got.Published)
	}
	if !strings.Contains(got.Summary, "[truncated: showing ") || !strings.Contains(got.Summary, "`inspect_agent(audit, \"result\")`") {
		t.Errorf("summary missing truncation hint: %q", got.Summary[max(0, len(got.Summary)-180):])
	}

	brief, err := s.Inspect(e.ctx, InspectRequest{ID: "audit", View: ViewHandoff})
	if err != nil || !strings.Contains(brief.Text, "audit.md") || !strings.Contains(brief.Text, "[see result]") || len(brief.Text) > 1500 {
		t.Errorf("expected bounded answer plus report name: %+v, %v", brief, err)
	}

	// Apply refuses a read-only agent clearly.
	_, err = s.Apply(e.ctx, ApplyRequest{ID: "audit", ExpectedSHA: "12345678"})
	mustErr(t, err, "ran read-only")

	// Building with From on a read-only agent is refused; Ref succeeds.
	_, err = s.Spawn(e.ctx, SpawnRequest{ID: "bad-child", Task: "FAKE_RESULT:no", Harness: "fake", From: []string{"audit"}})
	mustErr(t, err, "read-only", "use ref")

	if _, err := s.Spawn(e.ctx, SpawnRequest{ID: "follow", Task: "FAKE_RESULT:ok", Harness: "fake", Ref: []string{"audit"}}); err != nil {
		t.Fatalf("spawn with ref to read-only agent failed: %v", err)
	}
	res2, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 60})
	if err != nil || len(res2.Settled) != 1 || res2.Settled[0].State != "done" {
		t.Fatalf("wait follow: %+v %v", res2, err)
	}
}
