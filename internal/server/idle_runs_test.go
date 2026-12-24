package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestNoLocalQueueStillReconcilesAndReservesCapacity(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 1, 1024, 1))
	first, second := h.run(testSpec()), h.run(testSpec())
	h.declare(first, Caller{}, agentReq("busy"))
	a := n.assigned()[0]
	n.start(a)
	n.poll()
	h.declare(second, Caller{}, agentReq("waiting"))

	// An already-placed attempt must shed stale reasons, even while a
	// different run still has a queue and needs this node's resources.
	rs := h.e.runs[first]
	rs.pending = map[model.TaskID]string{"busy": "stale"}
	rs.starved = map[model.AttemptID]time.Time{a: t0}
	var checked bool
	h.setDecider(func(run *model.Run, cl *Cluster, now time.Time) Decision {
		if run.ID == first {
			checked = true
			if len(cl.Holdings) != 0 || len(cl.Queue) != 0 {
				t.Error("built a global scheduling snapshot without a local queue")
			}
			if cl.Nodes[n.id] == nil || cl.Timing.Lease != h.e.cfg.Lease {
				t.Error("lost node liveness information")
			}
		}
		return Decide(run, cl, now)
	})
	h.tick(time.Second)
	h.setDecider(Decide)
	if !checked || len(rs.pending) != 0 || len(rs.starved) != 0 {
		t.Fatalf("checked=%v pending=%v starved=%v", checked, rs.pending, rs.starved)
	}
	if v := h.view(second); v.Run.Task("waiting").State != model.StatePending || v.Pending["waiting"] == "" {
		t.Fatalf("capacity of busy run not reserved: %+v", v)
	}
	n.done(a)
	if v := h.view(second); v.Run.Task("waiting").State != model.StatePlaced || len(v.Pending) != 0 {
		t.Fatalf("queued run did not take released capacity: %+v", v)
	}
}

// BenchmarkSettleRunning holds total active work fixed while varying the
// number of runs. No local attempt needs placement during measurement.
func BenchmarkSettleRunning(b *testing.B) {
	const agents = 2000
	for _, runs := range []int{1, 50} {
		b.Run(fmt.Sprintf("%dx%d", runs, agents/runs), func(b *testing.B) {
			e, err := New(newMemStore(), Config{}, func() time.Time { return t0 })
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(e.Shutdown)
			n := &NodeState{ID: "n1", Info: nodeInfo(1, agents, 1024*agents, agents), LastSeen: t0, Reported: true, Held: map[model.AttemptID]api.AttemptReport{}}
			e.nodes[n.ID] = n
			spec := testSpec()
			spec.Policy.MaxTasks, spec.Policy.MaxParallel = agents/runs, agents/runs
			for i := range runs {
				id := model.RunID(fmt.Sprintf("run-%d", i))
				r := &rb{tb: b, run: new(model.Run), now: t0}
				r.do(&model.RunCreated{Run: id, Spec: spec, Base: testBase()})
				for j := range agents / runs {
					task := model.TaskID(fmt.Sprintf("task-%d", j))
					aid := attemptID(id, j+1)
					r.agent(task)
					r.do(&model.AttemptCreated{Task: task, Attempt: aid, SpecRev: r.run.Seq, Cause: model.CauseInitial}).place(aid, n.ID).start(aid)
					n.Held[aid] = api.AttemptReport{Attempt: aid, Stage: api.StageRunning}
				}
				e.add(newRunState(id, r.run))
			}
			b.ReportAllocs()
			for b.Loop() {
				e.settle()
			}
			for _, rs := range e.order {
				if rs.fault != "" || rs.dirty {
					b.Fatalf("unexpected change in %s: %s", rs.id, rs.fault)
				}
			}
		})
	}
}
