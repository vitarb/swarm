package client

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// These tests run against a real server and no node: agents stay pending,
// which is all that run selection, ids and refusals need.

func TestImplicitRuns(t *testing.T) {
	e := newEnv(t, map[string]string{"main.go": "package main\n"})
	s := e.session("s1")
	a1, err := s.Spawn(e.ctx, SpawnRequest{Task: "first\nwith details", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if a1.ID != "a1" || a1.Title != "first" || a1.State != "pending" || a1.Harness != "fake" {
		t.Errorf("a1 = %+v", a1)
	}
	a2, err := s.Spawn(e.ctx, SpawnRequest{Task: "second", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if a2.ID != "a2" || a2.Run != a1.Run {
		t.Errorf("an unchanged tree must reuse the run: a2 = %s in %s, a1 in %s", a2.ID, a2.Run, a1.Run)
	}

	writeFile(t, filepath.Join(e.repo, "main.go"), "package main // edited\n")
	a3, err := s.Spawn(e.ctx, SpawnRequest{Task: "third", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if a3.ID != "a3" || a3.Run != a1.Run {
		t.Fatalf("a changed tree must stay in the unified active run with a checkpoint base: a3 = %s in %s, a1 in %s", a3.ID, a3.Run, a1.Run)
	}
	r1, err := e.api.Run(e.ctx, model.RunID(a1.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	spec := r1.Run.Spec
	if spec.Session != "s1" || spec.Repo != filepath.Base(e.repo) || spec.Goal != "first" {
		t.Errorf("spec labels: session %q repo %q goal %q", spec.Session, spec.Repo, spec.Goal)
	}
	if o := spec.Workspace.Origin; o == nil || o.Path != e.repo || !model.ValidName(string(o.Node)) {
		t.Errorf("origin %+v", o)
	}
	t3 := r1.Run.Tasks["a3"]
	if t3.Spec.Base == nil || !t3.Spec.Base.Dirty || r1.Run.Base.Dirty || r1.Run.Base.Head == "" {
		t.Errorf("checkpoint base: r1 %+v, a3 %+v", r1.Run.Base, t3.Spec.Base)
	}
	if r1.Run.Base.Tree == t3.Spec.Base.Tree {
		t.Error("a3 checkpoint base has the same tree as run base")
	}
	// The second snapshot is an increment on the first.
	st, err := s.snapshotStore(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	parent := strings.TrimSpace(run(t, e.repo, "git", "--git-dir="+st.Dir(), "rev-parse", string(t3.Spec.Base.Commit)+"^"))
	if parent != string(r1.Run.Base.Commit) {
		t.Errorf("snapshot parent %s, want %s", parent, r1.Run.Base.Commit)
	}

	// Another process in the same session sees the same agents and picks up
	// the numbering.
	s2 := e.session("s1")
	agents, err := s2.Agents(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	if !slices.Equal(ids, []string{"a1", "a2", "a3"}) {
		t.Errorf("agents %v", ids)
	}
	a4, err := s2.Spawn(e.ctx, SpawnRequest{Task: "fourth", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if a4.ID != "a4" || a4.Run != a1.Run {
		t.Errorf("a4 = %s in %s, want unified run %s", a4.ID, a4.Run, a1.Run)
	}
	// Explicit new_run rotates to a fresh run with its own goal.
	a5, err := s.Spawn(e.ctx, SpawnRequest{Task: "fifth", Harness: "fake", NewRun: true, Goal: "second track"})
	if err != nil {
		t.Fatal(err)
	}
	if a5.Run == a1.Run {
		t.Fatalf("new_run reused run %s", a1.Run)
	}
	r5, err := e.api.Run(e.ctx, model.RunID(a5.Run), 0, 0)
	if err != nil || r5.Run.Spec.Goal != "second track" {
		t.Fatalf("new_run goal = %q (err=%v)", r5.Run.Spec.Goal, err)
	}
	// Another session does not see them.
	other, err := e.session("s2").Agents(e.ctx)
	if err != nil || len(other) != 0 {
		t.Errorf("session s2 sees %v (%v)", other, err)
	}
}

func TestConcurrentFirstSpawns(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	const n = 4
	var wg sync.WaitGroup
	agents := make([]*Agent, n)
	errs := make([]error, n)
	for i := range n {
		s := e.session("s1") // separate sessions: nothing serializes them in-process
		wg.Go(func() { agents[i], errs[i] = s.Spawn(e.ctx, SpawnRequest{Task: "go", Harness: "fake"}) })
	}
	wg.Wait()
	runs, ids := map[string]bool{}, map[string]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("spawn %d: %v", i, errs[i])
		}
		runs[agents[i].Run], ids[agents[i].ID] = true, true
	}
	if len(runs) != 1 || len(ids) != n {
		t.Errorf("concurrent first spawns made runs %v and ids %v", runs, ids)
	}
}

func TestFromRouting(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	s := e.session("s1")
	a1, err := s.Spawn(e.ctx, SpawnRequest{Task: "one", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.repo, "f"), "y\n")
	a2, err := s.Spawn(e.ctx, SpawnRequest{Task: "two", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if a2.Run != a1.Run {
		t.Fatalf("a2 should share unified run %s, got %s", a1.Run, a2.Run)
	}
	fix, err := s.Spawn(e.ctx, SpawnRequest{Task: "fix one", Harness: "fake", From: []string{"a1"}, ID: "fix-a1"})
	if err != nil {
		t.Fatal(err)
	}
	if fix.Run != a1.Run || fix.ID != "fix-a1" || !slices.Equal(fix.From, []string{"a1"}) || fix.State != "blocked" {
		t.Errorf("fix = %+v, want blocked in a1's run %s", fix, a1.Run)
	}
	_, err = s.Spawn(e.ctx, SpawnRequest{Task: "both", Harness: "fake", From: []string{"a1", "a2"}})
	mustErr(t, err, "different base snapshots")
	a3, err := s.Spawn(e.ctx, SpawnRequest{Task: "other run", Harness: "fake", NewRun: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Spawn(e.ctx, SpawnRequest{Task: "cross run", Harness: "fake", From: []string{"a1", a3.ID}})
	mustErr(t, err, "belong to different runs", a1.Run, a3.Run)
	_, err = s.Spawn(e.ctx, SpawnRequest{Task: "x", Ref: []string{"nope"}})
	mustErr(t, err, `no agent "nope"`, "a1", "a2", "fix-a1")
}

func TestRefusals(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	s := e.session("s1")
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "one", Harness: "fake", ID: "mine"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		err   error
		parts []string
	}{
		{"duplicate id", spawnErr(e, s, SpawnRequest{Task: "x", ID: "mine"}), []string{"already has an agent mine"}},
		{"bad id", spawnErr(e, s, SpawnRequest{Task: "x", ID: "Bad Id"}), []string{"not a valid name"}},
		{"reserved id", spawnErr(e, s, SpawnRequest{Task: "x", ID: "lead"}), []string{"reserved"}},
		{"empty task", spawnErr(e, s, SpawnRequest{Task: "  \n"}), []string{"task is empty"}},
		{"unknown harness", spawnErr(e, s, SpawnRequest{Task: "x", Harness: "gpt"}), []string{"claude, codex, agy, pi"}},
		{"apply pending", applyErr(e, s, ApplyRequest{ID: "mine", ExpectedSHA: "12345678"}), []string{"mine is pending, not done"}},
		{"apply unknown", applyErr(e, s, ApplyRequest{ID: "zz", ExpectedSHA: "12345678"}), []string{`no agent "zz"`, "mine"}},
		{"bad view", inspectErr(e, s, InspectRequest{ID: "mine", View: "tree"}), []string{"no view", "status, prompt, diff"}},
		{"reply to nothing", messageErr(e, s, MessageRequest{To: "mine", Text: "hi", ReplyTo: "m99"}), []string{"no message m99", "no open question"}},
		{"retry pending", retryErr(e, s, "mine"), []string{"still pending"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { mustErr(t, c.err, c.parts...) })
	}

	// The same refusals, written for an MCP Lead.
	m := e.mcpSession("s1")
	for _, c := range []struct {
		err   error
		parts []string
	}{
		{inspectErr(e, m, InspectRequest{ID: "zz"}), []string{`no agent "zz" in this session; ` + "`swarm_status` lists them: mine"}},
		{messageErr(e, m, MessageRequest{To: "mine", Text: "hi", ReplyTo: "m99"}), []string{"send it without reply_to"}},
		{applyErr(e, m, ApplyRequest{ID: "mine", ExpectedSHA: "12345678"}), []string{"wait for it with `wait_agents(ids: [mine])`"}},
	} {
		mustErr(t, c.err, c.parts...)
		if strings.Contains(c.err.Error(), "swarm ") {
			t.Errorf("an MCP refusal names a command: %v", c.err)
		}
	}
	_, err := e.session("empty").Inspect(e.ctx, InspectRequest{ID: "a1"})
	mustErr(t, err, "this session has no agents yet; start one with `swarm spawn")

	for _, err := range []error{applyErr(e, s, ApplyRequest{ID: "zz", ExpectedSHA: "12345678"}),
		inspectErr(e, s, InspectRequest{ID: "zz"}), messageErr(e, s, MessageRequest{To: "zz", Text: "hi"}),
		spawnErr(e, s, SpawnRequest{Task: "x", From: []string{"zz"}})} {
		if !errors.Is(err, ErrUnknownAgent) {
			t.Errorf("%v does not wrap ErrUnknownAgent", err)
		}
	}
	if err := spawnErr(e, s, SpawnRequest{Task: "x", ID: "mine"}); errors.Is(err, ErrUnknownAgent) {
		t.Errorf("a duplicate id reads as unknown: %v", err)
	}

	// What the server refuses is said plainly too.
	if err := retryErr(e, s, "mine"); strings.Contains(err.Error(), "cancel") {
		t.Fatalf("retry pending without overrides must not advise cancelling (which makes retry impossible): %v", err)
	}
	// An unplaced pending attempt can now be updated cleanly in place.
	if ag, err := s.Update(e.ctx, UpdateRequest{ID: "mine", Model: new("m2")}); err != nil {
		t.Fatalf("update unplaced pending attempt failed: %v", err)
	} else if ag.Model != "m2" {
		t.Fatalf("updated pending agent model = %q, want m2", ag.Model)
	}
	if ag, err := s.Retry(e.ctx, RetryRequest{ID: "mine", Model: new("m3")}); err != nil {
		t.Fatalf("retry pending with overrides failed: %v", err)
	} else if ag.Model != "m3" {
		t.Fatalf("re-targeted pending agent model = %q, want m3", ag.Model)
	}
	if _, err := s.Cancel(e.ctx, CancelRequest{ID: "mine"}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Cancel(e.ctx, CancelRequest{ID: "mine"})
	mustErr(t, err, "already ended (cancelled)")
	_, err = s.Retry(e.ctx, RetryRequest{ID: "mine"})
	mustErr(t, err, "cancelled and cannot be retried")
}

func spawnErr(e *testEnv, s *Session, r SpawnRequest) error {
	_, err := s.Spawn(e.ctx, r)
	return err
}

func applyErr(e *testEnv, s *Session, r ApplyRequest) error {
	_, err := s.Apply(e.ctx, r)
	return err
}

func inspectErr(e *testEnv, s *Session, r InspectRequest) error {
	_, err := s.Inspect(e.ctx, r)
	return err
}

func messageErr(e *testEnv, s *Session, r MessageRequest) error {
	_, err := s.Message(e.ctx, r)
	return err
}

func retryErr(e *testEnv, s *Session, id string) error {
	_, err := s.Retry(e.ctx, RetryRequest{ID: id})
	return err
}

func TestWaitWithoutNode(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	s := e.session("s1")
	res, err := s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
	if err != nil || res.TimedOut || len(res.Settled)+len(res.Running) != 0 || !strings.HasPrefix(res.Note, "nothing to wait for") {
		t.Fatalf("an empty session waits for nothing, and says so: %+v %v", res, err)
	}
	if res, err := e.mcpSession("s1").Wait(e.ctx, WaitRequest{TimeoutSeconds: 1}); err != nil || !strings.Contains(res.Note, "`wait_agents(ids: [ID])`") {
		t.Fatalf("the note for MCP: %+v %v", res, err)
	}
	if _, err := s.Spawn(e.ctx, SpawnRequest{Task: "x", Harness: "fake"}); err != nil {
		t.Fatal(err)
	}
	res, err = s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
	if err != nil || !res.TimedOut || len(res.Running) != 1 || res.Running[0].Why == "" || res.Note != "" {
		t.Fatalf("a pending agent times the wait out: %+v %v", res, err)
	}
	// A cancel settles it; the Lead knows, so the next wait has nothing to
	// report, and asked for by id it is reported all the same.
	if _, err := s.Cancel(e.ctx, CancelRequest{ID: "a1", Reason: "changed my mind"}); err != nil {
		t.Fatal(err)
	}
	res, err = s.Wait(e.ctx, WaitRequest{TimeoutSeconds: 1})
	if err != nil || len(res.Settled) != 0 || res.TimedOut {
		t.Fatalf("a cancelled agent is reported as news: %+v %v", res, err)
	}
	res, err = s.Wait(e.ctx, WaitRequest{IDs: []string{"a1"}})
	if err != nil || len(res.Settled) != 1 || res.Settled[0].Why != "cancelled: changed my mind" {
		t.Fatalf("asked for by id, a cancelled agent is reported: %+v %v", res, err)
	}
	if in, err := s.Inspect(e.ctx, InspectRequest{ID: "a1", View: ViewLog}); err != nil || in.Text != "a1 never started (cancelled)\n" {
		t.Errorf("the log of an agent cancelled before it started: %+v %v", in, err)
	}
}

func TestWaitTransitiveFailureAndRetryAfterReopen(t *testing.T) {
	e := newEnv(t, map[string]string{"f": "x\n"})
	node := model.NodeID("n1")
	info := api.NodeInfo{
		Protocol: api.ProtocolVersion, Version: "test", Epoch: 1, OS: "linux", Arch: "amd64",
		CPU: 8, MemoryMiB: 16384, CPUOvercommit: 1, MaxTasks: 8,
		Harnesses: map[string]api.HarnessStatus{"fake": {Installed: true, Ready: true}},
	}
	if _, err := e.api.Register(e.ctx, node, info); err != nil {
		t.Fatal(err)
	}
	poll := func() *api.PollResponse {
		t.Helper()
		r, err := e.api.Poll(e.ctx, node, api.PollRequest{Epoch: 1, WaitSeconds: 0})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	finish := func(asg api.Assignment, outcome model.Outcome) {
		t.Helper()
		fin := &model.AttemptFinished{Outcome: outcome}
		if outcome == model.OutcomeDone {
			fin.Patch = &model.Patch{Digest: digestOf(string(asg.Attempt)), Commit: asg.Base.Commit, Tree: asg.Base.Tree}
		}
		_, err := e.api.Records(e.ctx, asg.Attempt, api.RecordsRequest{
			Node: node, Epoch: 1,
			Records: []api.Record{
				{Seq: 1, Started: &model.AttemptStarted{StartTree: asg.Base.Tree}},
				{Seq: 2, Finished: fin},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	s := e.session("s-chain")
	for _, req := range []SpawnRequest{
		{ID: "a1", Task: "root 1", Harness: "fake"},
		{ID: "a2", Task: "mid", Harness: "fake", From: []string{"a1"}},
		{ID: "a3", Task: "leaf", Harness: "fake", From: []string{"a2"}},
		{ID: "r2", Task: "ref mid", Harness: "fake", Ref: []string{"a1"}},
		{ID: "r3", Task: "ref leaf", Harness: "fake", Ref: []string{"r2"}},
		{ID: "b1", Task: "root 2", Harness: "fake"},
		{ID: "joint", Task: "join", Harness: "fake", From: []string{"a1", "b1"}},
	} {
		if _, err := s.Spawn(e.ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	for _, asg := range poll().Assignments {
		finish(asg, model.OutcomeFailed)
	}

	// All 7 agents must settle immediately (no timeout on A->B->C or ref chains).
	res, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 5})
	if err != nil || res.TimedOut || len(res.Settled) != 7 {
		t.Fatalf("first wait: timedOut=%v settled=%d err=%v", res.TimedOut, len(res.Settled), err)
	}

	// Reopen a fresh Session reading persisted cursors from disk, retry both roots,
	// and verify Wait(All: true) waits for the entire chain to recover and complete.
	s2 := e.session("s-chain")
	if _, err := s2.Retry(e.ctx, RetryRequest{ID: "a1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Retry(e.ctx, RetryRequest{ID: "b1"}); err != nil {
		t.Fatal(err)
	}

	done := make(chan *WaitResult, 1)
	errCh := make(chan error, 1)
	go func() {
		r, werr := s2.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 10})
		if werr != nil {
			errCh <- werr
			return
		}
		done <- r
	}()

	completed := 0
	deadline := time.Now().Add(5 * time.Second)
	for completed < 7 && time.Now().Before(deadline) {
		resp := poll()
		if len(resp.Assignments) == 0 {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		for _, asg := range resp.Assignments {
			finish(asg, model.OutcomeDone)
			completed++
		}
	}
	if completed != 7 {
		t.Fatalf("completed %d assignments after retry, want 7", completed)
	}
	select {
	case err := <-errCh:
		t.Fatal(err)
	case r := <-done:
		if r.TimedOut || len(r.Settled) != 7 {
			t.Fatalf("recovery wait: timedOut=%v settled=%d", r.TimedOut, len(r.Settled))
		}
		for _, ag := range r.Settled {
			if ag.State != "done" {
				t.Errorf("agent %s state = %s, want done", ag.ID, ag.State)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for recovered chain")
	}
}
