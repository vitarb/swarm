package httpapi

import (
	"os"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

func TestPlacementByLabel(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	gpu := e.node("gpu", nodeInfo(4, 4, map[string]string{"gpu": "yes"}))
	plain := e.node("plain", nodeInfo(4, 4, nil))
	run := e.createRun()
	want := task("needs-gpu")
	want.Placement.Labels = map[string]string{"gpu": "yes"}
	e.declare(run, want)
	// A label no machine has is refused at once, with the label named.
	nowhere := task("needs-tpu")
	nowhere.Placement.Labels = map[string]string{"tpu": "yes"}
	_, err := e.lead.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{nowhere}})
	if errCode(err) != api.CodeInvalid || !strings.Contains(err.Error(), "tpu=yes") {
		t.Fatalf("declaring needs-tpu: %v", err)
	}

	if as := gpu.assignment(); as.Task.ID != "needs-gpu" {
		t.Fatalf("gpu node got %s", as.Task.ID)
	}
	if resp := plain.poll(0); len(resp.Assignments) != 0 {
		t.Fatalf("plain node got %+v", resp.Assignments)
	}
	if e.view(run).Run.Task("needs-tpu") != nil {
		t.Fatal("the refused task was declared")
	}
}

func TestPlacementByCapacity(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	a := e.node("a", nodeInfo(1, 4, nil))
	b := e.node("b", nodeInfo(1, 4, nil))
	run := e.createRun()
	e.declare(run, task("t1"), task("t2"), task("t3"))

	first, second := a.assignment(), b.assignment()
	if first.Task.ID != "t1" || second.Task.ID != "t2" {
		t.Fatalf("placed %s on a and %s on b", first.Task.ID, second.Task.ID)
	}
	if st := e.state(run, "t3"); st != model.StatePending {
		t.Fatalf("t3 is %s with both nodes full", st)
	}
	b.done(second)
	if as := b.assignment(); as.Task.ID != "t3" {
		t.Fatalf("freed node got %s", as.Task.ID)
	}
}

// TestPlacementLocality: a `from` successor goes to the node that holds its
// predecessor's result, even when another node is emptier and sorts first.
func TestPlacementLocality(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	z := e.node("z", nodeInfo(4, 4, nil))
	run := e.createRun()
	e.declare(run, task("first"))
	z.done(z.assignment())

	a := e.node("a", nodeInfo(4, 4, nil))
	e.declare(run, task("second", "first"))
	if as := z.assignment(); as.Task.ID != "second" || len(as.From) != 1 || as.From[0].Task != "first" {
		t.Fatalf("z got %+v", as)
	}
	if resp := a.poll(0); len(resp.Assignments) != 0 {
		t.Fatalf("a got %+v", resp.Assignments)
	}
}

func TestDuplicates(t *testing.T) {
	eachStore(t, func(t *testing.T, memory bool) {
		e := newEnv(t, memory, server.Config{})
		ctx := e.ctx
		run := e.createRun()

		// Keyed declare twice: one task, same answer.
		req := api.DeclareRequest{Key: "k1", Tasks: []api.TaskRequest{task("t1")}}
		r1, err := e.lead.Declare(ctx, run, req)
		if err != nil {
			t.Fatal(err)
		}
		r2, err := e.lead.Declare(ctx, run, req)
		if err != nil || r2.Seq != r1.Seq || len(r2.Tasks) != 1 {
			t.Fatalf("second declare: %+v %v, first %+v", r2, err, r1)
		}

		// A record batch replayed is acknowledged, not applied twice.
		n := e.node("n1", nodeInfo(4, 4, nil))
		as := n.assignment()
		batch := []api.Record{
			{Seq: 1, Started: &model.AttemptStarted{StartTree: as.Base.Tree}},
			{Seq: 2, Finished: &model.AttemptFinished{Outcome: model.OutcomeFailed, Error: &model.Failure{Code: "exit"}}},
		}
		seq := e.view(run).Run.Seq
		if acked := n.records(as.Attempt, batch...); acked != 2 {
			t.Fatalf("acked %d", acked)
		}
		after := e.view(run).Run.Seq
		if acked := n.records(as.Attempt, batch...); acked != 2 {
			t.Fatalf("replay acked %d", acked)
		}
		if again := e.view(run).Run.Seq; again != after || after <= seq {
			t.Fatalf("seq %d -> %d -> %d", seq, after, again)
		}

		// Artifact re-PUT succeeds and leaves the file alone.
		body := "artifact bytes"
		d := digest(body)
		if err := e.lead.PutArtifact(ctx, d, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		path := e.srv.artifacts.path(d)
		before := stat(t, path)
		if err := e.lead.PutArtifact(ctx, d, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(before, stat(t, path)) {
			t.Fatal("re-PUT rewrote the artifact")
		}

		// Bundle re-push: the same commit uploaded twice is accepted.
		if err := e.lead.PutBundle(ctx, bundleOf(t, e.objects, e.base.Commit)); err != nil {
			t.Fatal(err)
		}
		if err := e.lead.PutBundle(ctx, bundleOf(t, e.objects, e.base.Commit)); err != nil {
			t.Fatal(err)
		}
	})
}
