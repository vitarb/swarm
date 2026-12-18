package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestLostThenLateDoneWins(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	first := n1.assigned()
	if len(first) != 1 {
		t.Fatalf("n1 got %v", first)
	}
	a1 := first[0]
	n1.start(a1)

	// n1 goes silent; n2 keeps polling.
	for range 11 {
		h.advance(time.Minute)
		n2.poll()
	}
	h.tick(2 * time.Second)
	if a := h.view(run).Run.Attempt(a1); a.Lost == nil || !strings.Contains(a.Lost.Reason, "offline") {
		t.Fatalf("a1 not lost: %+v", a.Lost)
	}
	resp := n2.poll()
	if len(resp.Assignments) != 1 || resp.Assignments[0].Attempt == a1 {
		t.Fatalf("no replacement on n2: %+v", resp.Assignments)
	}
	a2 := resp.Assignments[0].Attempt
	if c := h.view(run).Run.Attempt(a2).Cause; c != model.CauseLost {
		t.Errorf("replacement cause %q", c)
	}
	n2.start(a2)

	// n1 comes back and finishes first: its result wins.
	n1.poll()
	n1.done(a1)
	if task := h.task(run, "a"); task.State != model.StateDone || task.Winner != a1 {
		t.Fatalf("a is %s won by %q, want done by %s", task.State, task.Winner, a1)
	}
	resp = n2.poll()
	if !slices.Equal(resp.Stop, []model.AttemptID{a2}) {
		t.Fatalf("n2 stop = %v, want %s", resp.Stop, a2)
	}
	n2.obey(resp)
	if task := h.task(run, "a"); task.State != model.StateDone || task.Winner != a1 {
		t.Errorf("the stopped replacement changed the task: %s %q", task.State, task.Winner)
	}
	if resp := n2.poll(); !empty(resp) {
		t.Errorf("n2 still told %+v", resp)
	}
}

func TestPlacedTimeoutOnlyBeforeAcknowledgement(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
	ids := n.assigned()
	a1, b1 := ids[0], ids[1]
	delete(n.held, b1) // the node never takes b's assignment

	// a is acknowledged and prepares its workspace for half an hour.
	for range 30 {
		h.advance(time.Minute)
		resp := n.poll()
		if h.attempt(run, "b").ID == b1 && h.view(run).Run.Attempt(b1).Lost == nil && len(resp.Assignments) != 1 {
			t.Fatalf("b's assignment not re-offered: %+v", resp.Assignments)
		}
		delete(n.held, b1)
	}
	if a := h.view(run).Run.Attempt(a1); a.Lost != nil || a.Phase != model.PhasePlaced {
		t.Errorf("acknowledged a1 after 30 min: phase %s, lost %+v", a.Phase, a.Lost)
	}
	// b was never acknowledged: lost after 3 min and replaced.
	b := h.view(run).Run.Attempt(b1)
	if b.Lost == nil || !strings.HasPrefix(b.Lost.Reason, "not acknowledged within") ||
		b.Lost.Time.Sub(t0) > 4*time.Minute {
		t.Fatalf("b1 lost mark %+v", b.Lost)
	}
	if task := h.task(run, "b"); len(task.Attempts) < 2 || task.Attempts[1].Cause != model.CauseLost {
		t.Errorf("b not replaced: %+v", task.Attempts)
	}
	n.complete(a1)
	if st := h.state(run, "a"); st != model.StateDone {
		t.Errorf("a is %s", st)
	}
}

func TestRestartKeepsReReportedPlacement(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a1 := n.assigned()[0]
	n.poll()
	h.advance(time.Hour) // the server is down for an hour
	h.restart()
	n.register()
	h.advance(time.Minute)
	n.poll()
	h.tick(10 * time.Minute)
	n.poll()
	if a := h.view(run).Run.Attempt(a1); a.Lost != nil {
		t.Errorf("re-reported placement lost after a restart: %+v", a.Lost)
	}
}

// A lost attempt with no attempts left finishes the task as failed/lost; a
// waiting parent sees it, and the node's late result is refused.
func TestLostOutOfAttemptsFinishes(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	spec := testSpec()
	spec.Policy.MaxDepth, spec.Policy.MaxAttempts = 2, 1
	run := h.run(spec)
	h.declare(run, Caller{}, managerReq("m", 1))
	m := n1.assigned()[0]
	n1.start(m)
	n1.wait(m, true)
	if err := h.e.Drain("n1", true); err != nil {
		t.Fatal(err)
	}
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
	h.declare(run, Caller{Attempt: m}, agentReq("c"))
	c := n2.assigned()[0]
	n2.start(c)
	for range 12 { // n2 goes silent, n1 keeps polling
		h.advance(time.Minute)
		n1.poll()
	}
	task := h.task(run, "c")
	res := task.Current().Result
	if task.State != model.StateFailed || res == nil || res.Error.Code != model.FailLost || !res.Error.Infra ||
		!strings.Contains(res.Error.Message, "offline") || len(task.Attempts) != 1 {
		t.Fatalf("c is %s with %+v", task.State, res)
	}
	if st := h.state(run, "m"); st != model.StateRunning {
		t.Errorf("the waiting parent is %s", st)
	}
	// n2 comes back with a result: refused, and told to stop.
	_, err := h.e.Records(c, api.RecordsRequest{Node: "n2", Epoch: 1, Records: []api.Record{
		{Seq: 2, Finished: &model.AttemptFinished{Outcome: model.OutcomeDone, Patch: donePatch("c")}},
	}})
	if errCode(err) != api.CodeConflict {
		t.Errorf("late result: %v, want conflict", err)
	}
	if resp := n2.poll(); !slices.Equal(resp.Stop, []model.AttemptID{c}) {
		t.Errorf("stop %v, want %s", resp.Stop, c)
	}
}

func TestInfraFailureRetriedUpToMaxAttempts(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec()) // max_attempts 3
	h.declare(run, Caller{}, agentReq("a"))
	infra := model.AttemptFinished{Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: "spawn", Message: "unit failed", Infra: true}}
	for i := range 3 {
		ids := n.assigned()
		if len(ids) != 1 {
			t.Fatalf("round %d: assigned %v", i, ids)
		}
		n.start(ids[0])
		n.finish(ids[0], infra)
	}
	if ids := n.assigned(); len(ids) != 0 {
		t.Errorf("a fourth attempt was offered: %v", ids)
	}
	task := h.task(run, "a")
	if task.State != model.StateFailed || len(task.Attempts) != 3 || task.Attempts[1].Cause != model.CauseRetry {
		t.Errorf("a is %s with %d attempts", task.State, len(task.Attempts))
	}

	// A manual retry is not bounded.
	if _, err := h.e.Retry(run, Caller{}, "a", api.RetryRequest{}); err != nil {
		t.Fatal(err)
	}
	n.complete(n.assigned()[0])
	if task := h.task(run, "a"); task.State != model.StateDone || task.Current().Cause != model.CauseManual {
		t.Errorf("after manual retry a is %s", task.State)
	}
	if _, err := h.e.Retry(run, Caller{}, "a", api.RetryRequest{}); errCode(err) != api.CodeConflict {
		t.Errorf("retrying a done task: %v", err)
	}
}

func TestUnschedulableAfterPendingTimeout(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec()) // pending timeout 600 s
	req := agentReq("gpu")
	req.Placement.Labels = map[string]string{"gpu": "true"}
	h.declare(run, Caller{}, req) // before any node registers: accepted, it waits
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	if why := h.view(run).Pending["gpu"]; why != "no machine has label gpu=true" {
		t.Errorf("pending reason %q", why)
	}
	h.advance(10 * time.Minute)
	n.poll()
	if st := h.state(run, "gpu"); st != model.StatePending {
		t.Fatalf("gpu is %s at the timeout", st)
	}
	h.advance(time.Second)
	n.poll()
	task := h.task(run, "gpu")
	res := task.Current().Result
	if task.State != model.StateFailed || res.Error.Code != model.FailUnschedulable ||
		res.Error.Message != "no machine has label gpu=true" || res.Error.Infra {
		t.Errorf("gpu is %s with %+v", task.State, res.Error)
	}
	if len(task.Attempts) != 1 {
		t.Errorf("unschedulable was retried: %d attempts", len(task.Attempts))
	}
	if _, ok := h.view(run).Pending["gpu"]; ok {
		t.Error("a failed task still has a pending reason")
	}
}

func TestBusyClusterIsNotUnschedulable(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 1))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
	a := n.assigned()[0]
	n.start(a)
	if why := h.view(run).Pending["b"]; why != "waiting for capacity on n1 (max_tasks 1/1: claude×1)" {
		t.Errorf("pending reason %q", why)
	}
	for range 30 {
		h.advance(time.Minute)
		n.poll()
		h.e.Tick()
	}
	if st := h.state(run, "b"); st != model.StatePending {
		t.Fatalf("b is %s after 30 busy minutes", st)
	}
	n.done(a)
	n.complete(n.assigned()[0])
	h.wantStates(run, map[model.TaskID]model.TaskState{"a": model.StateDone, "b": model.StateDone})
}

func TestNodeEpochs(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(2, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a1 := n.assigned()[0]
	n.start(a1)

	bad := nodeInfo(1, 4, 8192, 4)
	if _, err := h.e.Register("n1", bad); errCode(err) != api.CodeConflict {
		t.Errorf("older epoch: %v", err)
	}
	bad.Protocol = api.ProtocolVersion + 1
	if _, err := h.e.Register("n1", bad); errCode(err) != api.CodeProtocol {
		t.Errorf("protocol mismatch: %v", err)
	}
	if _, err := h.e.Poll(t.Context(), "n9", api.PollRequest{Epoch: 1}); errCode(err) != api.CodeNotFound {
		t.Errorf("unregistered node: %v", err)
	}

	// The agent restarts without the attempt: it is lost and replaced.
	n.info.Epoch = 3
	n.held = map[model.AttemptID]api.AttemptReport{}
	n.register()
	if _, err := h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 2}); errCode(err) != api.CodeConflict {
		t.Errorf("stale epoch poll: %v", err)
	}
	resp := n.poll()
	if a := h.view(run).Run.Attempt(a1); a.Lost == nil {
		t.Fatal("attempt not reported after a restart is not lost")
	}
	if len(resp.Assignments) != 1 || resp.Assignments[0].Epoch != 3 {
		t.Fatalf("replacement %+v", resp.Assignments)
	}
	// A record from the old epoch is refused.
	if _, err := h.e.Records(resp.Assignments[0].Attempt, api.RecordsRequest{Node: "n1", Epoch: 2,
		Records: []api.Record{{Seq: 1, Started: &model.AttemptStarted{StartTree: gh("s")}}}}); errCode(err) != api.CodeConflict {
		t.Errorf("stale epoch records: %v", err)
	}
}

func TestDrainAndNodes(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	if err := h.e.Drain("n1", true); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Drain("n9", true); errCode(err) != api.CodeNotFound {
		t.Errorf("drain unknown: %v", err)
	}
	h.declare(run, Caller{}, agentReq("a"))
	if resp := n1.poll(); !resp.Drain || len(resp.Assignments) != 0 {
		t.Errorf("draining n1 told %+v", resp)
	}
	a := n2.assigned()[0]
	n2.start(a)
	n2.wait(a, true)
	n2.poll()
	h.advance(2 * time.Minute)
	n2.poll()
	views := h.e.Nodes()
	if len(views) != 2 || views[0].State != api.NodeOffline || views[1].State != api.NodeReady {
		t.Fatalf("nodes %+v", views)
	}
	if v := views[1]; v.Attempts != 1 || v.Waiting != 1 || v.ReservedMiB != 1024 || v.ReservedCPU != 0 {
		t.Errorf("n2 reservations %+v", v)
	}
	n2.wait(a, false)
	n2.poll()
	if v := h.e.Nodes()[1]; v.Attempts != 1 || v.Waiting != 0 || v.ReservedCPU == 0 {
		t.Errorf("n2 after resuming %+v", v)
	}
	n1.poll()
	if views := h.e.Nodes(); views[0].State != api.NodeDraining {
		t.Errorf("n1 is %s", views[0].State)
	}
}

func TestPrepareFailureDoesNotRetrySingleNode(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec()) // max_attempts 3
	h.declare(run, Caller{}, agentReq("a"))

	ids := n1.assigned()
	if len(ids) != 1 {
		t.Fatalf("n1 got %v", ids)
	}
	n1.finish(ids[0], model.AttemptFinished{
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailPrepare, Message: "login expired", Infra: true},
	})
	if ids := n1.assigned(); len(ids) != 0 {
		t.Fatalf("unexpected retry on single node: %v", ids)
	}
	task := h.task(run, "a")
	if task.State != model.StateFailed || len(task.Attempts) != 1 {
		t.Fatalf("a is %s with %d attempts, want failed with 1 attempt", task.State, len(task.Attempts))
	}
	if task.Current().Result.Error.Infra {
		t.Errorf("recorded error still marked Infra=true on single-node prepare failure")
	}

	// Registering another node later must not resurrect an already-settled task.
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
	if ids := n2.assigned(); len(ids) != 0 {
		t.Fatalf("settled task resurrected on n2: %v", ids)
	}
}

func TestPrepareFailureFailsOverToUntriedNode(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec()) // max_attempts 3
	h.declare(run, Caller{}, agentReq("a"))

	a1 := n1.assigned()[0]
	prepFail := model.AttemptFinished{
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailPrepare, Message: "login expired", Infra: true},
	}
	n1.finish(a1, prepFail)
	if ids := n1.assigned(); len(ids) != 0 {
		t.Fatalf("retry bounced back to n1: %v", ids)
	}
	got2 := n2.assigned()
	if len(got2) != 1 {
		t.Fatalf("expected failover attempt on n2, got %v", got2)
	}
	// If n2 also fails prepare, no untried node remains: stop at 2 attempts even with max_attempts 3.
	n2.finish(got2[0], prepFail)
	if ids := append(n1.assigned(), n2.assigned()...); len(ids) != 0 {
		t.Fatalf("unexpected third attempt after every node failed prepare: %v", ids)
	}
	task := h.task(run, "a")
	if task.State != model.StateFailed || len(task.Attempts) != 2 {
		t.Fatalf("a is %s with %d attempts, want failed with 2 attempts", task.State, len(task.Attempts))
	}
}

// A retry after a prepare failure waits for the busy node it has not tried
// rather than go back to the one that just failed, and is not failed as
// unschedulable while it waits: that node is running work.
func TestPrepareRetryWaitsForBusyUntriedNode(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 1))
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 1))
	run := h.run(testSpec()) // pending timeout 600 s
	busy := agentReq("busy")
	busy.Placement.Node = "n2"
	h.declare(run, Caller{}, busy)
	x := n2.assigned()[0]
	n2.start(x)
	h.declare(run, Caller{}, agentReq("a"))
	a1 := n1.assigned()[0]
	n1.finish(a1, model.AttemptFinished{
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailPrepare, Message: "login expired", Infra: true},
	})

	for range 20 {
		h.advance(time.Minute)
		if ids := n1.assigned(); len(ids) != 0 {
			t.Fatalf("the retry went back to n1: %v", ids)
		}
		n2.poll()
		h.e.Tick()
	}
	if st := h.state(run, "a"); st != model.StatePending {
		t.Fatalf("a is %s after 20 minutes behind busy n2, want pending", st)
	}
	if why := h.view(run).Pending["a"]; why != "waiting for capacity on n2 (max_tasks 1/1: claude×1)" {
		t.Errorf("pending reason %q", why)
	}
	n2.done(x)
	ids := n2.assigned()
	if len(ids) != 1 || ids[0] == a1 {
		t.Fatalf("n2 got %v, want the retry", ids)
	}
	n2.complete(ids[0])
	if task := h.task(run, "a"); task.State != model.StateDone || len(task.Attempts) != 2 {
		t.Errorf("a is %s with %d attempts", task.State, len(task.Attempts))
	}
}

// Starvation is measured without a break: a task queued for long behind a
// busy node is not failed the moment that node misses its lease for a few
// seconds.
func TestShortNodeGapIsNotUnschedulable(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 1))
	run := h.run(testSpec()) // pending timeout 600 s
	h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
	a := n.assigned()[0]
	n.start(a)
	for range 15 {
		h.advance(time.Minute)
		n.poll()
		h.e.Tick()
	}
	// n1 misses its lease for a few seconds: b is starved now.
	h.tick(DefaultLease + 5*time.Second)
	if st := h.state(run, "b"); st != model.StatePending {
		t.Fatalf("b is %s after a short gap in n1's lease", st)
	}
	if why := h.view(run).Pending["b"]; why != "node n1 is offline" {
		t.Fatalf("setup: pending reason %q, want n1 offline", why)
	}
	n.poll()
	h.tick(time.Second)
	if st := h.state(run, "b"); st != model.StatePending {
		t.Fatalf("b is %s once n1 is back", st)
	}
	n.done(a)
	n.complete(n.assigned()[0])
	h.wantStates(run, map[model.TaskID]model.TaskState{"a": model.StateDone, "b": model.StateDone})
}

// TestUnrunnableRefusedAtDeclaration: with a node online, a task no
// registered node could ever take, even idle, is refused at once with the
// reason and what would work, whoever declares it.
func TestUnrunnableRefusedAtDeclaration(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 4, 8192, 4)
	info.Harnesses = map[string]api.HarnessStatus{
		"codex":  {Installed: true, Ready: true},
		"pi":     {Installed: true, Ready: true},
		"claude": {Installed: true},
	}
	n := h.node("n1", info)
	run := h.run(testSpec()) // default harness claude
	req := func(id model.TaskID, change func(*api.TaskRequest)) api.TaskRequest {
		r := agentReq(id)
		change(&r)
		return r
	}
	tests := []struct {
		name string
		req  api.TaskRequest
		want string
	}{
		{"not installed", req("x", func(r *api.TaskRequest) { r.Harness = "agy" }),
			"no machine can run agy (n1: not installed); ready here: codex, pi — pass a harness that is ready, or install agy"},
		{"not logged in", req("x", func(*api.TaskRequest) {}),
			"no machine can run claude (n1: not logged in); ready here: codex, pi — pass a harness that is ready, or log claude in"},
		{"too many CPUs", req("x", func(r *api.TaskRequest) { r.Harness, r.Resources.CPU = "codex", 500 }),
			"asks for 500 CPUs; the largest machine has 4"},
		{"too much memory", req("x", func(r *api.TaskRequest) { r.Harness, r.Resources.MemoryMiB = "codex", 99999999 }),
			"asks for 99999999 MiB of memory; the largest machine has 8192 MiB"},
		{"label", req("x", func(r *api.TaskRequest) { r.Harness, r.Placement.Labels = "codex", map[string]string{"gpu": "1"} }),
			"no machine has label gpu=1; drop the label, or give a machine that label"},
		{"pinned elsewhere", req("x", func(r *api.TaskRequest) { r.Harness, r.Placement.Node = "codex", "bob" }),
			"pinned to node bob, which is not registered; the machines here are n1 — pin one of them, or none"},
	}
	for _, tt := range tests {
		_, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{tt.req}})
		if errCode(err) != api.CodeInvalid || err.Error() != tt.want {
			t.Errorf("%s: %v (%s), want %q", tt.name, err, errCode(err), tt.want)
		}
	}
	if got := len(h.view(run).Run.Tasks); got != 0 {
		t.Fatalf("%d tasks declared by refused calls", got)
	}

	// An agent starting a child goes the same way.
	one := 1
	h.declare(run, Caller{}, req("m", func(r *api.TaskRequest) { r.Harness, r.MaxChildren = "codex", &one }))
	m := n.assigned()[0]
	n.start(m)
	_, err := h.e.Declare(run, Caller{Attempt: m}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("m.1")}})
	if errCode(err) != api.CodeInvalid || !strings.Contains(err.Error(), "log claude in") {
		t.Errorf("a child no machine can run: %v", err)
	}
}

// TestRunnableLaterIsAccepted: what only has to wait is accepted: no node
// registered yet, a node that is busy, a node that is offline for now.
func TestRunnableLaterIsAccepted(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("early")) // the registry is empty
	n := h.node("n1", nodeInfo(1, 1, 2048, 1))
	h.wantStates(run, map[model.TaskID]model.TaskState{"early": model.StatePlaced})
	h.declare(run, Caller{}, agentReq("busy")) // n1 is full but could take it
	if why := h.view(run).Pending["busy"]; !strings.Contains(why, "waiting for capacity") {
		t.Errorf("busy: pending %q", why)
	}
	big := nodeInfo(1, 16, 65536, 4)
	h.node("n2", big)
	h.advance(10 * time.Minute) // n2 goes quiet; n1 polls on
	n.poll()
	req := agentReq("large")
	req.Resources.CPU = 8
	h.declare(run, Caller{}, req) // only n2, now offline, is large enough
	if st := h.state(run, "large"); st != model.StatePending {
		t.Errorf("large is %s", st)
	}
}

// TestCheckDeclaredByReconcilerIsNotRefused: a check no node can run is
// still declared after the agent and waits out the pending timeout.
func TestCheckDeclaredByReconcilerIsNotRefused(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	spec := withCheck(testSpec(), "test", true)
	spec.Checks[0].Resources.MemoryMiB = 99999
	run := h.run(spec)
	h.declare(run, Caller{}, agentReq("a"))
	n.complete(n.assigned()[0])
	if st := h.state(run, "check.test.a"); st != model.StatePending {
		t.Fatalf("check.test.a is %s", st)
	}
	if why := h.view(run).Pending["check.test.a"]; !strings.Contains(why, "the largest machine has 8192 MiB") {
		t.Errorf("pending %q", why)
	}
}

func TestNodesReportsHostUsageAndLiveMem(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 16, 65536, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	aid := n1.assigned()[0]
	n1.start(aid)

	host := &api.HostUsage{
		CPUCores: 16, CPUUsedCores: 6.4, Load1: 7.2,
		MemTotalMiB: 65536, MemAvailableMiB: 45056, MemUsedMiB: 20480,
	}
	if _, err := h.e.Poll(t.Context(), "n1", api.PollRequest{
		Epoch: 1,
		Attempts: []api.AttemptReport{{
			Attempt: aid, Stage: api.StageRunning,
			Progress: api.Progress{MemoryMiB: 312},
		}},
		Host: host,
	}); err != nil {
		t.Fatal(err)
	}
	views := h.e.Nodes()
	if len(views) != 1 || views[0].Host == nil {
		t.Fatalf("nodes = %+v, want Host telemetry", views)
	}
	if got := views[0]; got.Host.CPUUsedCores != 6.4 || got.Host.MemAvailableMiB != 45056 || got.LiveMiB != 312 {
		t.Errorf("node view = %+v (host %+v)", got, got.Host)
	}

	// Once the node goes offline, stale Host and LiveMiB are omitted.
	h.advance(2 * time.Minute)
	views = h.e.Nodes()
	if views[0].State != api.NodeOffline || views[0].Host != nil || views[0].LiveMiB != 0 {
		t.Errorf("offline node kept live metrics: %+v", views[0])
	}
}

func TestNodesSnapshotGPUReports(t *testing.T) {
	h := newHarness(t)
	h.node("n1", nodeInfo(1, 16, 65536, 4))
	poll := func(host *api.HostUsage) {
		t.Helper()
		if _, err := h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 1, Host: host}); err != nil {
			t.Fatal(err)
		}
	}
	host := &api.HostUsage{GPUs: []api.GPUUsage{{
		Name: "card", Utilization: new(0), TemperatureC: new(40),
		PowerWatts: new(20.5), PowerLimitWatts: new(125.0),
	}}}
	poll(host)
	mutate := func(g *api.GPUUsage) {
		g.Name = "changed"
		*g.Utilization, *g.TemperatureC = 100, 90
		*g.PowerWatts, *g.PowerLimitWatts = 80, 150
	}
	mutate(&host.GPUs[0])
	for range 2 {
		g := &h.e.Nodes()[0].Host.GPUs[0]
		if g.Name != "card" || *g.Utilization != 0 || *g.TemperatureC != 40 ||
			*g.PowerWatts != 20.5 || *g.PowerLimitWatts != 125 {
			t.Fatalf("node shared a mutable GPU reading: %+v", g)
		}
		mutate(g)
	}
	poll(&api.HostUsage{CPUCores: 16})
	if got := h.e.Nodes()[0].Host; got == nil || got.CPUCores != 16 || len(got.GPUs) > 0 {
		t.Fatalf("failed GPU probe left stale data: %+v", got)
	}
	poll(host)
	poll(nil)
	if got := h.e.Nodes()[0].Host; got != nil {
		t.Fatalf("failed host probe left stale data: %+v", got)
	}
}
