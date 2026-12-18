package server

import (
	"errors"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestOfflineLostAttemptReleasesCaps(t *testing.T) {
	for _, limit := range []string{"run", "harness"} {
		t.Run(limit, func(t *testing.T) {
			h := newHarness(t)
			spec := testSpec()
			if limit == "run" {
				spec.Policy.MaxParallel = 1
			} else {
				h.cfg.MaxConcurrent = map[string]int{"claude": 1}
				h.restart()
			}
			n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
			run := h.run(spec)
			h.declare(run, Caller{}, agentReq("a"))
			first := n1.assigned()[0]
			n1.start(first)
			n1.poll() // the last report before the partition includes the running attempt
			n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
			h.advance(DefaultLease + DefaultLostTimeout)
			if got := n2.assigned(); len(got) != 0 {
				t.Fatalf("replaced before the loss deadline: %v", got)
			}
			h.tick(time.Second)
			got := n2.assigned()
			if len(got) != 1 || got[0] == first {
				t.Fatalf("replacement %v, pending %v", got, h.view(run).Pending)
			}
			n2.start(got[0])

			// A live report from the lost attempt counts again until it stops.
			n1.poll()
			n2.done(got[0])
			if limit == "harness" {
				run = h.run(spec) // the harness cap also protects other runs
			}
			h.declare(run, Caller{}, agentReq("b"))
			if st := h.state(run, "b"); st != model.StatePending {
				t.Fatalf("live lost attempt should occupy the slot, b is %s", st)
			}
			h.advance(DefaultLease + time.Second)
			if a := n2.assigned(); len(a) != 1 || a[0] != h.attempt(run, "b").ID {
				t.Fatalf("expired report still holds the slot: %v", a)
			}
		})
	}
}

func TestOnlyCurrentManagerCanWrite(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run, first := orgRun(h, n1, 3)
	n1.poll()
	h.advance(DefaultLease + DefaultLostTimeout + time.Second)
	n2 := h.node("n2", nodeInfo(1, 4, 8192, 4))
	next := n2.assigned()[0]
	n2.start(next)
	h.declare(run, Caller{Attempt: next}, agentReq("failed"), agentReq("child"))
	failed := h.attempt(run, "failed").ID
	n2.poll()
	n2.start(failed)
	n2.finish(failed, model.AttemptFinished{Outcome: model.OutcomeFailed})
	n1.poll()
	old := Caller{Attempt: first}
	if _, err := h.e.Declare(run, old, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("duplicate")}}); errCode(err) != api.CodeConflict {
		t.Errorf("lost manager declaring work: %v", err)
	}
	if _, err := h.e.Cancel(run, old, "child", ""); errCode(err) != api.CodeConflict {
		t.Errorf("lost manager cancelling child: %v", err)
	}
	if _, err := h.e.Retry(run, old, "failed", api.RetryRequest{}); errCode(err) != api.CodeConflict {
		t.Errorf("lost manager retrying child: %v", err)
	}
	msg := api.MessageRequest{To: "lead", Kind: model.MsgNote, Body: "status"}
	if _, err := h.e.Post(run, old, msg); errCode(err) != api.CodeConflict {
		t.Errorf("lost manager posting: %v", err)
	}
	if _, err := h.e.Post(run, Caller{Attempt: next}, msg); err != nil {
		t.Fatalf("replacement posting: %v", err)
	}
	// Late results still compete. Once one wins, the other loses write
	// authority immediately, before it polls for its stop.
	n1.done(first)
	if h.task(run, "m").Winner != first {
		t.Fatal("late finish should still win")
	}
	if _, err := h.e.Post(run, Caller{Attempt: next}, msg); errCode(err) != api.CodeConflict {
		t.Errorf("losing manager posting: %v", err)
	}
}

// pinnedRun is a run only its origin node can take: the dependency
// directories exist only in that node's checkout.
func pinnedRun(h *harness, origin model.NodeID) model.RunID {
	h.t.Helper()
	spec := testSpec()
	spec.Workspace = model.Workspace{Deps: model.DepsBind, Origin: &model.Origin{Node: origin, Path: "/src"}}
	return h.run(spec)
}

// A node agent that comes back after a server restart is admitted at its own
// epoch, and its registered placement is honoured at once. Until it
// registers, the restored node is offline and its run's task stays pending.
func TestRestoredNodeWaitsForRegister(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(5, 4, 8192, 4))
	n2 := h.node("n2", nodeInfo(2, 4, 8192, 4))
	run := pinnedRun(h, "n1")
	h.declare(run, Caller{}, agentReq("a"))
	n1.done(n1.assigned()[0])

	h.restart()
	if nodes := h.e.Nodes(); len(nodes) != 2 {
		t.Fatalf("restored nodes: %+v", nodes)
	}
	for _, v := range h.e.Nodes() {
		if v.State != api.NodeOffline {
			t.Errorf("%s: restored node is %s, want offline", v.ID, v.State)
		}
	}
	// An old agent's poll is refused until it registers again, and a second
	// live node cannot stand in for the pinned one.
	if _, err := h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 5}); errCode(err) != api.CodeNotFound {
		t.Fatalf("poll of a restored node: %v", err)
	}
	n2.register()
	h.declare(run, Caller{}, agentReq("b"))
	if st := h.state(run, "b"); st != model.StatePending {
		t.Fatalf("b is %s while its pinned node has not registered", st)
	}
	if ids := n2.assigned(); len(ids) != 0 {
		t.Fatalf("the pinned run went to the wrong node: %v", ids)
	}

	// An epoch older than the persisted one is still refused.
	if _, err := h.e.Register("n1", nodeInfo(4, 4, 8192, 4)); errCode(err) != api.CodeConflict {
		t.Fatalf("older epoch registered: %v", err)
	}
	n1.register()
	if got := n1.assigned(); len(got) != 1 || got[0] != h.attempt(run, "b").ID {
		t.Fatalf("placement after register: %v", got)
	}
	if a := h.attempt(run, "b"); a.Node != "n1" {
		t.Fatalf("b was placed on %s, want the pinned n1", a.Node)
	}
	// The re-registration was stored, so the next restart sees the new record.
	if nodes, err := h.st.Nodes(); err != nil || len(nodes) != 2 {
		t.Fatalf("nodes = %v, %v", nodes, err)
	}
}

// Drain and the node's epoch survive a restart.
func TestDrainAndEpochSurviveRestart(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(7, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	if err := h.e.Drain("n1", true); err != nil {
		t.Fatal(err)
	}

	h.restart()
	if _, err := h.e.Register("n1", nodeInfo(6, 4, 8192, 4)); errCode(err) != api.CodeConflict {
		t.Fatalf("older epoch registered: %v", err)
	}
	n1.register()
	if resp := n1.poll(); !resp.Drain {
		t.Fatalf("drain lost across the restart: %+v", resp)
	}
	if err := h.e.Drain("n1", false); err != nil {
		t.Fatal(err)
	}
	h.restart()
	n1.register()
	if resp := n1.poll(); resp.Drain {
		t.Fatalf("undrain lost across the restart: %+v", resp)
	}
}

// Forget and retention drop the durable record with the in-memory node.
func TestForgetAndRetentionDeleteNodeRecords(t *testing.T) {
	t.Run("forget", func(t *testing.T) {
		h := newHarness(t)
		h.node("n1", nodeInfo(1, 4, 8192, 4))
		h.node("n2", nodeInfo(1, 4, 8192, 4))
		if err := h.e.Forget("n1"); err != nil {
			t.Fatal(err)
		}
		nodes, _ := h.st.Nodes()
		if len(nodes) != 1 || nodes["n2"] == nil {
			t.Fatalf("nodes after forget: %v", nodes)
		}
		h.restart()
		if views := h.e.Nodes(); len(views) != 1 || views[0].ID != "n2" {
			t.Fatalf("n1 came back: %+v", views)
		}
	})
	t.Run("retention", func(t *testing.T) {
		h, _ := retentionHarness(t)
		h.node("n1", nodeInfo(1, 4, 8192, 4))
		// n1 goes silent; no poll keeps its lease alive.
		for range 65 { // past the lease and the hour of retention
			h.advance(time.Minute)
			h.e.Tick()
		}
		if nodes, _ := h.st.Nodes(); len(nodes) != 0 {
			t.Fatalf("retention left node records: %v", nodes)
		}
		if views := h.e.Nodes(); len(views) != 0 {
			t.Fatalf("nodes = %+v", views)
		}
	})
}

// A node record that does not parse is skipped, and a record without a
// LastSeen starts its lease clock at startup.
func TestRestoreSkipsMalformedNodeRecords(t *testing.T) {
	h := newHarness(t)
	h.node("n1", nodeInfo(1, 4, 8192, 4))
	if err := h.st.SaveNode("bad", []byte("not json")); err != nil {
		t.Fatal(err)
	}
	if err := h.st.SaveNode("nold", []byte(`{"info":{"protocol":1,"epoch":3}}`)); err != nil {
		t.Fatal(err)
	}
	h.restart()

	views := h.e.Nodes()
	if len(views) != 2 {
		t.Fatalf("nodes = %+v, want n1 and nold, with bad skipped", views)
	}
	for _, v := range views {
		if v.State != api.NodeOffline {
			t.Errorf("%s: restored node is %s, want offline", v.ID, v.State)
		}
	}
	// nold's LastSeen is the restart time, not the zero time.
	for _, v := range views {
		if v.ID == "nold" && !v.LastSeen.Equal(t0) {
			t.Errorf("nold last seen %v, want the startup time", v.LastSeen)
		}
	}
}

// A run's --node placement (Placement.Node) is part of its log: after a
// restart the pinned task waits for its node to register again, and another
// live node that registers first never stands in for it.
func TestRestartHonoursPlacementNode(t *testing.T) {
	h := newHarness(t)
	spec := testSpec()
	spec.Placement.Node = "worker-1"
	run := h.run(spec)
	n1 := h.node("worker-1", nodeInfo(5, 4, 8192, 4))
	n2 := h.node("n2", nodeInfo(2, 4, 8192, 4))
	h.declare(run, Caller{}, agentReq("a"))
	if got := n1.assigned(); len(got) != 1 {
		t.Fatalf("a before the restart: %v", got)
	}
	if got := n2.assigned(); len(got) != 0 {
		t.Fatalf("a drifted to n2 before the restart: %v", got)
	}
	at := h.attempt(run, "a").ID
	n1.start(at)
	n1.done(at)

	h.restart()
	// n2 comes back and is live; worker-1 has not registered again.
	n2.register()
	h.declare(run, Caller{}, agentReq("b"))
	if st := h.state(run, "b"); st != model.StatePending {
		t.Fatalf("b is %s while its pinned node has not registered", st)
	}
	if ids := n2.assigned(); len(ids) != 0 {
		t.Fatalf("the pinned task went to the wrong node: %v", ids)
	}
	n1.register()
	got := n1.assigned()
	if len(got) != 1 || got[0] != h.attempt(run, "b").ID {
		t.Fatalf("placement after register: %v", got)
	}
	if a := h.attempt(run, "b"); a.Node != "worker-1" {
		t.Fatalf("b was placed on %s, want the pinned worker-1", a.Node)
	}
}

// A node whose record the store refuses to delete stays registered: the
// next sweep after the failure retries, and only then forgets it.
func TestRetentionRetriesFailedNodeDelete(t *testing.T) {
	h, _ := retentionHarness(t)
	h.node("n1", nodeInfo(1, 4, 8192, 4))
	h.st.nodeErr = errors.New("disk gone")
	for range 65 { // past the lease and the hour of retention
		h.advance(time.Minute)
		h.e.Tick()
	}
	if views := h.e.Nodes(); len(views) != 1 || views[0].ID != "n1" {
		t.Fatalf("the node was forgotten while its record still lives: %+v", views)
	}
	if nodes, _ := h.st.Nodes(); len(nodes) != 1 || nodes["n1"] == nil {
		t.Fatalf("store records during the failure: %v", nodes)
	}
	// Once the store works again, the retry drops node and record together.
	h.st.nodeErr = nil
	for range 65 {
		h.advance(time.Minute)
		h.e.Tick()
	}
	if views := h.e.Nodes(); len(views) != 0 {
		t.Fatalf("the retry left the node: %+v", views)
	}
	if nodes, _ := h.st.Nodes(); len(nodes) != 0 {
		t.Fatalf("the retry left records: %v", nodes)
	}
}
