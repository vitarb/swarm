package server

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// orgRun starts a run allowing two levels and a manager m running on n.
func orgRun(h *harness, n *fakeNode, maxChildren int) (model.RunID, model.AttemptID) {
	h.t.Helper()
	spec := testSpec()
	spec.Policy.MaxDepth = 2
	run := h.run(spec)
	h.declare(run, Caller{}, managerReq("m", maxChildren))
	m := n.assigned()[0]
	n.start(m)
	return run, m
}

func TestOrgDelegationAndBudgets(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))
	run, m := orgRun(h, n, 2)
	mc := Caller{Attempt: m}

	resp := h.declare(run, mc, agentReq("c1"))
	if c1 := h.task(run, "c1"); c1.Spec.Parent != "m" || c1.Depth != 2 || c1.By != model.ActorTask("m") || resp.Seq == 0 {
		t.Errorf("c1 declared as %+v by %s", c1.Spec, c1.By)
	}
	// The parent is forced from the caller, whatever the request says.
	h.declare(run, mc, managerReq("c2", 1))
	if p := h.task(run, "c2").Spec.Parent; p != "m" {
		t.Errorf("c2's parent %q", p)
	}
	// A refusal says which limit and its value, with no event or sentinel
	// prefix: an agent's shell shows it as it is.
	budget := func(what string, err error, msg string) {
		t.Helper()
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != api.CodeBudget || ae.Message != msg {
			t.Errorf("%s: %v, want budget %q", what, err, msg)
		}
	}
	_, err := h.e.Declare(run, mc, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("c3")}})
	budget("third child", err, "task c3: m already has as many agents as its max_children = 2 allows")
	// c2 may not go deeper than max_depth = 2.
	asg := n.poll().Assignments
	var c2 model.AttemptID
	for _, a := range asg {
		if a.Task.ID == "c2" {
			c2 = a.Attempt
		}
	}
	n.start(c2)
	_, err = h.e.Declare(run, Caller{Attempt: c2}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("g")}})
	budget("grandchild past max_depth", err, "task g: depth 3 exceeds policy.max_depth = 2")
	// A task without max_children may not delegate.
	h2 := newHarness(t)
	n2 := h2.node("n1", nodeInfo(1, 8, 16384, 8))
	run2, solo := orgRun(h2, n2, 0)
	_, err = h2.e.Declare(run2, Caller{Attempt: solo}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("x")}})
	budget("delegation not granted", err, "task x: m may not start agents of its own (its max_children is 0)")
	// Scope: an attempt of another run, and lead-only actions.
	if _, err := h.e.Declare(run, Caller{Attempt: "r-x-1"}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("x")}}); errCode(err) != api.CodeForbidden {
		t.Errorf("foreign attempt: %v", err)
	}
	if err := h.e.Authorize("", mc, ActCreateRun); errCode(err) != api.CodeForbidden {
		t.Errorf("task creating a run: %v", err)
	}
	if err := h.e.Authorize(run, mc, ActRead); err != nil {
		t.Errorf("task reading its run: %v", err)
	}
	if err := h.e.Authorize("other", mc, ActRead); errCode(err) != api.CodeForbidden {
		t.Errorf("task reading another run: %v", err)
	}
}

func TestOrgCancellation(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))
	run, m := orgRun(h, n, 2)
	mc := Caller{Attempt: m}
	h.declare(run, mc, agentReq("c1"), agentReq("c2"))
	ids := n.assigned()
	n.complete(ids[0]) // c1 done
	n.start(ids[1])    // c2 running

	// A task cancels only its own descendants.
	if _, err := h.e.Cancel(run, Caller{Attempt: ids[1]}, "c1", ""); errCode(err) != api.CodeForbidden {
		t.Errorf("sibling cancel: %v", err)
	}
	if _, err := h.e.Retry(run, Caller{Attempt: ids[1]}, "m", api.RetryRequest{}); errCode(err) != api.CodeForbidden {
		t.Errorf("retrying the parent: %v", err)
	}

	// Cancelling the parent cancels non-terminal descendants only.
	if _, err := h.e.Cancel(run, Caller{}, "m", "enough"); err != nil {
		t.Fatal(err)
	}
	h.wantStates(run, map[model.TaskID]model.TaskState{
		"m": model.StateCancelled, "c1": model.StateDone, "c2": model.StateCancelled,
	})
	resp := n.poll()
	if !slices.Equal(resp.Stop, []model.AttemptID{m, ids[1]}) {
		t.Errorf("stop %v, want m and c2", resp.Stop)
	}
	// A child declared under a cancelled parent whose attempt still runs.
	if _, err := h.e.Declare(run, mc, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("late")}}); errCode(err) != api.CodeConflict {
		t.Errorf("child of a cancelled parent: %v, want conflict", err)
	}
	n.obey(resp)
	// ... and once its attempt has finished.
	if _, err := h.e.Declare(run, mc, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("later")}}); errCode(err) != api.CodeForbidden {
		t.Errorf("child from a finished attempt: %v, want forbidden", err)
	}
}

func TestParentFinishingCancelsRunningChildren(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))
	run, m := orgRun(h, n, 2)
	h.declare(run, Caller{Attempt: m}, agentReq("c1"))
	c1 := n.assigned()[0]
	n.start(c1)
	// The manager cancels and retries its own child.
	if _, err := h.e.Cancel(run, Caller{Attempt: m}, "c1", "redo"); err != nil {
		t.Fatal(err)
	}
	n.obey(n.poll())
	if _, err := h.e.Retry(run, Caller{Attempt: m}, "c1", api.RetryRequest{}); errCode(err) != api.CodeConflict {
		t.Errorf("retrying a cancelled child: %v", err)
	}
	h.declare(run, Caller{Attempt: m}, agentReq("c2"))
	c2 := n.assigned()[0]
	n.start(c2)
	n.done(m)
	if st := h.state(run, "c2"); st != model.StateCancelled {
		t.Fatalf("c2 is %s after its parent finished", st)
	}
	if resp := n.poll(); !slices.Equal(resp.Stop, []model.AttemptID{c2}) {
		t.Errorf("stop %v, want c2", resp.Stop)
	}
}

func TestDependentsOfCancelledTaskAreCancelled(t *testing.T) {
	h := newHarness(t)
	h.node("n1", nodeInfo(1, 8, 16384, 8))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b", "a"), agentReq("c", "b"), agentReq("x"))
	if _, err := h.e.Cancel(run, Caller{}, "a", ""); err != nil {
		t.Fatal(err)
	}
	h.wantStates(run, map[model.TaskID]model.TaskState{
		"a": model.StateCancelled, "b": model.StateCancelled, "c": model.StateCancelled, "x": model.StatePlaced,
	})
	if reason := h.task(run, "c").Cancelled.Reason; reason != "input b was cancelled" {
		t.Errorf("c cancelled because %q", reason)
	}
}

// Two managers fill a node's two slots and wait for two children each.
// Waiting frees the slots, so the children run and everything completes.
func TestWaitingManagersDoNotDeadlock(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 2))
	spec := testSpec()
	spec.Policy.MaxDepth = 2
	run := h.run(spec)
	h.declare(run, Caller{}, managerReq("m1", 2), managerReq("m2", 2))
	ms := n.assigned()
	for i, m := range ms {
		n.start(m)
		p := []string{"m1", "m2"}[i]
		h.declare(run, Caller{Attempt: m}, agentReq(model.TaskID(p+"a")), agentReq(model.TaskID(p+"b")))
	}
	if why := h.view(run).Pending["m1a"]; why != "waiting for capacity on n1 (max_tasks 2/2: claude×2)" {
		t.Errorf("pending reason %q", why)
	}
	for _, m := range ms {
		n.wait(m, true)
	}
	for round := 0; round < 3; round++ {
		ids := n.assigned()
		if summary := h.e.Runs("")[0]; summary.Waiting != 2 || summary.ActiveChecks != 0 {
			t.Errorf("waiting managers in round %d: %+v", round, summary)
		}
		if round < 2 && len(ids) != 2 {
			t.Fatalf("round %d: %d children placed, want 2", round, len(ids))
		}
		for _, id := range ids {
			n.complete(id)
		}
	}
	for _, m := range ms {
		n.wait(m, false)
		n.poll()
		n.done(m)
	}
	for id, task := range h.view(run).Run.Tasks {
		if task.State != model.StateDone {
			t.Errorf("%s is %s", id, task.State)
		}
	}
}

// The same with memory too small for any child: the children fail as
// unschedulable after the pending timeout and the parents can see why.
func TestWaitingManagersStarveChildren(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 2048, 2))
	spec := testSpec()
	spec.Policy.MaxDepth = 2
	run := h.run(spec)
	h.declare(run, Caller{}, managerReq("m1", 2), managerReq("m2", 2))
	ms := n.assigned()
	for i, m := range ms {
		n.start(m)
		n.wait(m, true)
		h.declare(run, Caller{Attempt: m}, agentReq(model.TaskID([]string{"m1", "m2"}[i]+"a")))
	}
	n.poll()
	parentView, version, err := h.e.View(t.Context(), run, 0, 0)
	if err != nil || len(parentView) == 0 {
		t.Fatal(err)
	}
	h.advance(10*time.Minute + time.Second)
	n.poll()
	for _, c := range []model.TaskID{"m1a", "m2a"} {
		task := h.task(run, c)
		if task.State != model.StateFailed || task.Current().Result.Error.Code != model.FailUnschedulable {
			t.Errorf("%s is %s", c, task.State)
		}
	}
	// A parent waiting on the view (as `swarm wait` does) sees the change.
	if _, v, _ := h.e.View(t.Context(), run, version, time.Second); v <= version {
		t.Error("view did not move")
	}
	h.wantStates(run, map[model.TaskID]model.TaskState{
		"m1": model.StateRunning, "m2": model.StateRunning, "m1a": model.StateFailed, "m2a": model.StateFailed,
	})
}

// A manager that fails takes its unfinished children with it; its retry may
// delegate again, because cancelled children do not count toward
// max_children. policy.max_tasks counts every agent task, so a spawn and
// cancel loop still ends.
func TestRetriedManagerDelegatesAgain(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))
	run, m := orgRun(h, n, 2) // policy.max_tasks 10
	h.declare(run, Caller{Attempt: m}, agentReq("c1"), agentReq("c2"))
	for _, a := range n.assigned() {
		n.start(a)
	}
	n.finish(m, model.AttemptFinished{Outcome: model.OutcomeFailed, Error: &model.Failure{Code: model.FailExit}})
	h.wantStates(run, map[model.TaskID]model.TaskState{
		"m": model.StateFailed, "c1": model.StateCancelled, "c2": model.StateCancelled,
	})
	n.obey(n.poll())

	if _, err := h.e.Retry(run, Caller{}, "m", api.RetryRequest{}); err != nil {
		t.Fatal(err)
	}
	m2 := n.assigned()[0]
	n.start(m2)
	mc := Caller{Attempt: m2}
	h.declare(run, mc, agentReq("d1"), agentReq("d2"))
	if _, err := h.e.Declare(run, mc, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("d3")}}); errCode(err) != api.CodeBudget {
		t.Errorf("third live child: %v, want over budget", err)
	}

	// Spawn and cancel until the run's max_tasks says no.
	last := model.TaskID("d2")
	for i := 0; ; i++ {
		if _, err := h.e.Cancel(run, mc, last, "again"); err != nil {
			t.Fatal(err)
		}
		last = model.TaskID(fmt.Sprintf("e%d", i))
		_, err := h.e.Declare(run, mc, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq(last)}})
		if err != nil {
			var ae *api.Error
			if !errors.As(err, &ae) || ae.Code != api.CodeBudget || !strings.Contains(ae.Message, "policy.max_tasks = 10") {
				t.Fatalf("spawn %d: %v, want the max_tasks refusal", i, err)
			}
			break
		}
		if i > 10 {
			t.Fatal("max_tasks did not stop a spawn and cancel loop")
		}
	}
	if got := len(h.view(run).Run.Order); got != 10 {
		t.Errorf("the run holds %d agent tasks, want policy.max_tasks = 10", got)
	}
}
