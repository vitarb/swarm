package server

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestAcceptReportWithPendingFrom(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	reader := agentReq("reader")
	reader.Ref = []model.TaskID{"source"}
	gate := agentReq("gate", "source")
	gate.Hold = true
	h.declare(run, Caller{}, agentReq("source"), reader, gate)
	a := n.assigned()[0]
	n.start(a)
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed, Result: dg("partial report")})
	req := api.AcceptTaskRequest{Attempt: a}
	seq := h.view(run).Run.Seq
	if _, err := h.e.AcceptTask(run, Caller{}, "source", req); errCode(err) != api.CodeConflict ||
		!strings.Contains(err.Error(), "gate") || !strings.Contains(err.Error(), "from") {
		t.Fatalf("accept should identify the consumer requiring a commit, got %v", err)
	}
	if r := h.view(run).Run; r.Seq != seq || r.Tasks["source"].Accepted != nil {
		t.Fatalf("refusal changed the run: seq=%d, accepted=%+v", r.Seq, r.Tasks["source"].Accepted)
	}
	// Removing the only code consumer makes report-only promotion useful.
	if _, err := h.e.Cancel(run, Caller{}, "gate", "abandon code changes"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.AcceptTask(run, Caller{}, "source", req); err != nil {
		t.Fatal(err)
	}
	if a := h.attempt(run, "reader"); len(a.Ref) != 1 || a.Ref[0].Attempt != req.Attempt {
		t.Fatalf("reader did not receive the accepted report: %+v", a.Ref)
	}
}

func TestAcceptCommitForHeldConsumer(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	gate := agentReq("gate", "source")
	gate.Hold = true
	h.declare(run, Caller{}, agentReq("source"), gate)
	a := n.assigned()[0]
	n.start(a)
	// A valid snapshot can have zero changed files. The report is usable
	// output and the commit is sufficient for the from edge.
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeTimedOut, Result: dg("partial"), Patch: donePatch("empty")})
	if _, err := h.e.AcceptTask(run, Caller{}, "source", api.AcceptTaskRequest{Attempt: a}); err != nil {
		t.Fatal(err)
	}
	if r := h.view(run).Run; !r.ReadyGate(r.Tasks["gate"]) {
		t.Fatal("gate did not become ready")
	}
}

func TestReplayPreviouslyAcceptedReport(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("source"), agentReq("join", "source"))
	a := n.assigned()[0]
	n.start(a)
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed, Result: dg("report")})
	// Older servers allowed a report to be accepted despite a from edge.
	ev := model.Event{Seq: h.view(run).Run.Seq + 1, Time: h.clock.Now(), Actor: model.ActorLead,
		Body: &model.TaskAccepted{Task: "source", Attempt: a}}
	if _, _, err := h.st.Append(run, ev); err != nil {
		t.Fatal(err)
	}
	h.restart()
	r := h.view(run).Run
	if r.Tasks["source"].Accepted == nil || r.DeadInput(r.Tasks["join"]) != "source" {
		t.Fatal("previous acceptance did not survive replay")
	}
}

func TestReportAcceptedBeforeNewDependency(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	gate := agentReq("gate")
	gate.Hold = true
	h.declare(run, Caller{}, agentReq("source"), gate)
	a := n.assigned()[0]
	n.start(a)
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed, Result: dg("partial")})
	if _, err := h.e.AcceptTask(run, Caller{}, "source", api.AcceptTaskRequest{Attempt: a}); err != nil {
		t.Fatal(err)
	}
	r := h.view(run).Run
	if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{
		agentReq("other"), agentReq("consumer", "source"),
	}}); errCode(err) != api.CodeConflict || !strings.Contains(err.Error(), "source") {
		t.Errorf("stale declaration should reject report-only from: %v", err)
	}
	ids := []model.TaskID{"source"}
	rev := r.Task("gate").SpecRev
	if _, err := h.e.UpdateTask(run, Caller{}, "gate", api.UpdateTaskRequest{ExpectedRev: rev, From: &ids}); errCode(err) != api.CodeConflict {
		t.Errorf("stale rewire should reject report-only from: %v", err)
	}
	if got := h.view(run).Run; got.Seq != r.Seq || got.Task("other") != nil {
		t.Fatal("rejected dependency changes must be atomic")
	}
	if _, err := h.e.UpdateTask(run, Caller{}, "gate", api.UpdateTaskRequest{ExpectedRev: rev, Ref: &ids}); err != nil {
		t.Fatalf("ref to accepted report: %v", err)
	}
}

func TestNewEdgesToStrandedInputs(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	gate := agentReq("gate", "source")
	gate.Hold = true
	h.declare(run, Caller{}, agentReq("source"), gate, agentReq("join", "gate"))
	a := n.assigned()[0]
	n.start(a)
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed})
	reader := agentReq("reader")
	reader.Ref = []model.TaskID{"join"}
	if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{reader}}); errCode(err) != api.CodeConflict ||
		!strings.Contains(err.Error(), "source") {
		t.Errorf("new edge to indirectly stranded input: %v", err)
	}
	// Adding a valid edge while retaining the failed one is still allowed.
	h.declare(run, Caller{}, agentReq("fallback"))
	ids := []model.TaskID{"source", "fallback"}
	update := func(from []model.TaskID) {
		t.Helper()
		if _, err := h.e.UpdateTask(run, Caller{}, "gate", api.UpdateTaskRequest{
			ExpectedRev: h.task(run, "gate").SpecRev, From: &from,
		}); err != nil {
			t.Fatal(err)
		}
	}
	update(ids)
	update(ids[1:])
	h.declare(run, Caller{}, reader)
}

func TestInputConflictRetryEligibility(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 4, 8192, 4))
	run, mgr := orgRun(h, n, 1)
	h.declare(run, Caller{}, agentReq("left"), agentReq("right"))
	for _, a := range n.assigned() {
		n.complete(a)
	}
	h.declare(run, Caller{Attempt: mgr}, agentReq("merge", "left", "right"))
	n.finish(n.assigned()[0], model.AttemptFinished{Outcome: model.OutcomeInputConflict})
	for _, active := range []bool{true, false} {
		r := h.view(run).Run
		merge := r.Task("merge")
		if ok, reason := r.CanRetry(merge); ok != active {
			t.Fatalf("manager active=%t, CanRetry=%t %s", active, ok, reason)
		}
		demote := "ref"
		_, err := h.e.Retry(run, Caller{}, "merge", api.RetryRequest{ExpectedRev: merge.SpecRev, FromConflict: &demote})
		if !active {
			if errCode(err) != api.CodeConflict {
				t.Fatalf("retry under settled manager: %v", err)
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n.finish(n.assigned()[0], model.AttemptFinished{Outcome: model.OutcomeInputConflict})
		n.done(mgr)
	}
}
