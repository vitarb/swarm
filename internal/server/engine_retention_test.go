package server

import (
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// retentionHarness keeps runs for an hour and records what is pruned.
func retentionHarness(t *testing.T) (*harness, *[]Pruned) {
	h := newHarness(t)
	var pruned []Pruned
	h.cfg.Retention = time.Hour
	h.cfg.OnPrune = func(p Pruned) {
		h.e.Nodes() // called outside the engine lock: this would deadlock otherwise
		pruned = append(pruned, p)
	}
	h.restart()
	return h, &pruned
}

// keepAlive advances the clock in steps, polling and ticking like a server.
func keepAlive(h *harness, d time.Duration, nodes ...*fakeNode) {
	for step := time.Duration(0); step < d; step += time.Minute {
		h.advance(time.Minute)
		for _, n := range nodes {
			n.poll()
		}
		h.e.Tick()
	}
}

func TestRetentionClosesThenPrunes(t *testing.T) {
	h, pruned := retentionHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	r1 := h.run(testSpec())
	h.declare(r1, Caller{}, agentReq("a"))
	a1 := n.assigned()[0]
	n.complete(a1)
	n.held[a1] = api.AttemptReport{Attempt: a1, Stage: api.StageCapturing} // the node forgets to drop it

	keepAlive(h, 61*time.Minute, n)
	if run := h.view(r1).Run; run.Status != model.StatusClosed || run.Closed.Reason != "idle" || run.Closed.By != model.ActorSystem {
		t.Fatalf("idle run: %s %+v", run.Status, run.Closed)
	}

	// A second run on the same base, with the same prompt.
	r2 := h.run(testSpec())
	h.declare(r2, Caller{}, agentReq("a"))
	for _, a := range n.poll().Assignments {
		n.complete(a.Attempt)
	}
	_, version, _ := h.e.View(t.Context(), r1, 0, 0)
	waiter := async(func() (uint64, error) {
		_, v, err := h.e.View(t.Context(), r1, version, 5*time.Second)
		return v, err
	})
	keepAlive(h, 58*time.Minute, n)
	if len(*pruned) != 0 {
		t.Fatalf("pruned too early: %+v", *pruned)
	}
	notYet(t, waiter)
	keepAlive(h, 3*time.Minute, n)

	if len(*pruned) != 1 {
		t.Fatalf("pruned %+v, want r1", *pruned)
	}
	p := (*pruned)[0]
	if !slices.Equal(p.Runs, []model.RunID{r1}) || !slices.Equal(p.Attempts, []model.AttemptID{a1}) {
		t.Errorf("pruned runs %v attempts %v", p.Runs, p.Attempts)
	}
	patch := donePatch(string(a1))
	if !slices.Equal(p.Commits, []model.GitHash{patch.Commit}) {
		t.Errorf("commits %v: want only r1's result, not the shared base", p.Commits)
	}
	if !slices.Equal(p.Artifacts, []model.Digest{patch.Digest}) {
		t.Errorf("artifacts %v: want only r1's patch, not the shared prompt", p.Artifacts)
	}

	// The pruned run is gone everywhere.
	if r := await(t, waiter); errCode(r.err) != api.CodeNotFound {
		t.Errorf("waiter on the pruned run: %+v", r)
	}
	if _, _, err := h.e.View(t.Context(), r1, 0, 0); errCode(err) != api.CodeNotFound {
		t.Errorf("view: %v", err)
	}
	if runs := h.e.Runs(""); len(runs) != 1 || runs[0].ID != r2 {
		t.Errorf("runs %+v", runs)
	}
	rec := api.RecordsRequest{Node: "n1", Epoch: 1, Records: []api.Record{{Seq: 1, Started: &model.AttemptStarted{StartTree: gh("s")}}}}
	if _, err := h.e.Records(a1, rec); errCode(err) != api.CodeNotFound {
		t.Errorf("records for a pruned attempt: %v", err)
	}
	if resp := n.poll(); !slices.Contains(resp.Unknown, a1) {
		t.Errorf("pruned attempt still reported: unknown %v", resp.Unknown)
	}

	// The last run naming the base and prompt takes them along.
	keepAlive(h, 62*time.Minute, n)
	if len(*pruned) != 2 {
		t.Fatalf("pruned %+v, want r2 too", *pruned)
	}
	p = (*pruned)[1]
	if !slices.Contains(p.Commits, testBase().Commit) || !slices.Contains(p.Artifacts, dg("do a")) {
		t.Errorf("last run's prune %+v lacks the shared base or prompt", p)
	}
	if len(h.e.Runs("")) != 0 || h.st.count(r1)+h.st.count(r2) != 0 {
		t.Error("runs left behind")
	}
}

func TestRetentionKeepsRunsWithLiveAttempts(t *testing.T) {
	h, pruned := retentionHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	n.start(n.assigned()[0])
	keepAlive(h, 3*time.Hour, n)
	if st := h.view(run).Run.Status; st != model.StatusOpen || len(*pruned) != 0 {
		t.Errorf("run with a live attempt: %s, pruned %v", st, *pruned)
	}
}

func TestRetentionForgetsOfflineNodes(t *testing.T) {
	h, _ := retentionHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	h.node("n2", nodeInfo(1, 4, 8192, 4))
	keepAlive(h, time.Hour, n1)
	if len(h.e.Nodes()) != 2 {
		t.Fatal("forgot a node within the retention period")
	}
	keepAlive(h, 2*time.Minute, n1)
	if nodes := h.e.Nodes(); len(nodes) != 1 || nodes[0].ID != "n1" {
		t.Errorf("nodes %+v", nodes)
	}
	if _, err := h.e.Poll(t.Context(), "n2", api.PollRequest{Epoch: 1}); errCode(err) != api.CodeNotFound {
		t.Errorf("forgotten node polls: %v", err)
	}
}

// A node that dies while it runs an attempt must not keep the run for ever:
// the lost attempt never finishes, and nothing else will happen to the run.
func TestRetentionIgnoresLostAttempts(t *testing.T) {
	h, pruned := retentionHarness(t)
	gone := h.node("n1", nodeInfo(1, 4, 8192, 4))
	spec := testSpec()
	spec.Policy.MaxAttempts = 2
	run := h.run(spec)
	h.declare(run, Caller{}, agentReq("a"))
	first := gone.assigned()[0]
	gone.start(first)

	// n1 goes silent; a second node takes the replacement and finishes it.
	h.advance(DefaultLease + DefaultLostTimeout + time.Minute)
	h.e.Tick()
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
	for _, a := range n2.poll().Assignments {
		n2.complete(a.Attempt)
	}
	v := h.view(run).Run
	if a := v.Attempt(first); a.Lost == nil || !a.Active() || v.Tasks["a"].State != model.StateDone {
		t.Fatalf("setup: first attempt %+v, task %s", a, v.Tasks["a"].State)
	}

	keepAlive(h, 61*time.Minute, n2)
	if st := h.view(run).Run.Status; st != model.StatusClosed {
		t.Fatalf("run with only a lost attempt left is %s after the retention period", st)
	}
	keepAlive(h, 62*time.Minute, n2)
	if len(*pruned) != 1 || !slices.Equal((*pruned)[0].Runs, []model.RunID{run}) {
		t.Fatalf("pruned %+v, want the run", *pruned)
	}

	// If the node ever comes back, it is told to drop what it holds.
	gone.register()
	if resp := gone.poll(); !slices.Equal(resp.Unknown, []model.AttemptID{first}) {
		t.Errorf("returning node is told %+v, want Unknown %s", resp, first)
	}
}

// A created attempt that nothing needs any more must not keep the run alive:
// the reconciler finishes it as stopped, and the run idle-closes.
func TestRetentionStopsUnneededCreatedAttempts(t *testing.T) {
	stoppedUnstarted := func(t *testing.T, a *model.Attempt) {
		t.Helper()
		if a.Phase != model.PhaseFinished || a.Result.Outcome != model.OutcomeStopped ||
			a.Result.Error.Code != model.FailStopped || !a.Started.IsZero() {
			t.Fatalf("attempt %s is %s with %+v, want stopped before it started", a.ID, a.Phase, a.Result)
		}
	}
	t.Run("task cancelled while waiting for capacity", func(t *testing.T) {
		h, _ := retentionHarness(t)
		n := h.node("n1", nodeInfo(1, 4, 8192, 1))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
		a := n.assigned()[0]
		n.start(a)
		if _, err := h.e.Cancel(run, Caller{}, "b", "not needed"); err != nil {
			t.Fatal(err)
		}
		stoppedUnstarted(t, h.attempt(run, "b"))
		n.done(a)
		keepAlive(h, 61*time.Minute, n)
		if st := h.view(run).Run.Status; st != model.StatusClosed {
			t.Fatalf("run is %s after the retention period", st)
		}
	})
	t.Run("lost attempt comes back done before its replacement is placed", func(t *testing.T) {
		h, _ := retentionHarness(t)
		n := h.node("n1", nodeInfo(1, 4, 8192, 1))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("a"))
		a1 := n.assigned()[0]
		n.start(a1)
		h.tick(DefaultLease + DefaultLostTimeout + time.Minute)
		if h.attempt(run, "a").ID == a1 {
			t.Fatal("setup: no replacement for the lost attempt")
		}
		n.poll() // back, still holding a1: the replacement has no room
		n.done(a1)
		if task := h.task(run, "a"); task.State != model.StateDone || task.Winner != a1 {
			t.Fatalf("a is %s won by %q", task.State, task.Winner)
		}
		stoppedUnstarted(t, h.attempt(run, "a"))
		if ids := n.assigned(); len(ids) != 0 {
			t.Fatalf("the replacement was still offered: %v", ids)
		}
		keepAlive(h, 61*time.Minute, n)
		if st := h.view(run).Run.Status; st != model.StatusClosed {
			t.Fatalf("run is %s after the retention period", st)
		}
	})
}
