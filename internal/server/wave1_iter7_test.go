package server

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestRetryTitleOverrideAndPendingGuard(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 8, 16384, 8)
	info.Harnesses["claude"] = api.HarnessStatus{Installed: true, Ready: true, Models: []string{"sonnet", "opus"}}
	n := h.node("n1", info)

	spec := testSpec()
	run := h.run(spec)

	// 1. Terminal failed task retried with title + model updates both atomically.
	req := agentReq("w1")
	req.Title = "initial label"
	req.Model = "sonnet"
	h.declare(run, Caller{}, req)

	a1 := n.assigned()[0]
	n.start(a1)
	n.finish(a1, model.AttemptFinished{
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailExit, Message: "exit 1"},
	})

	newTitle := "escalated label"
	newModel := "opus"
	if _, err := h.e.Retry(run, Caller{}, "w1", api.RetryRequest{
		ExpectedRev: h.task(run, "w1").SpecRev,
		Title:       &newTitle,
		Model:       &newModel,
	}); err != nil {
		t.Fatalf("Retry with title+model: %v", err)
	}
	w1 := h.task(run, "w1")
	if w1.Spec.Title != newTitle || w1.Spec.Model != newModel || len(w1.PriorSpecs) != 1 {
		t.Fatalf("unexpected spec after retry: title=%q model=%q prior=%d", w1.Spec.Title, w1.Spec.Model, len(w1.PriorSpecs))
	}
	if prev := w1.SpecAt(w1.Attempts[0].SpecRev); prev.Title != "initial label" {
		t.Fatalf("prior attempt title = %q, want %q", prev.Title, "initial label")
	}

	// 2. Title-only retry on a failed task is permitted.
	a2 := n.assigned()[0]
	n.start(a2)
	n.finish(a2, model.AttemptFinished{
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailExit, Message: "exit 1"},
	})
	thirdTitle := "third label"
	if _, err := h.e.Retry(run, Caller{}, "w1", api.RetryRequest{
		ExpectedRev: h.task(run, "w1").SpecRev,
		Title:       &thirdTitle,
	}); err != nil {
		t.Fatalf("Retry with title-only on failed task: %v", err)
	}
	if got := h.task(run, "w1").Spec.Title; got != thirdTitle {
		t.Fatalf("title = %q, want %q", got, thirdTitle)
	}

	// 3. Unplaced pending task rejects title-only retry without retiring the attempt.
	// Create a task pinned to an unavailable label so it stays unplaced pending.
	info2 := nodeInfo(1, 8, 16384, 8)
	info2.Labels = map[string]string{"gpu": "yes"}
	info2.Harnesses["claude"] = api.HarnessStatus{Installed: true, Ready: true, Models: []string{"sonnet"}}
	n2 := h.node("n2", info2)
	h.e.Drain("n2", true)

	p := agentReq("p1")
	p.Title = "pending label"
	p.Model = "sonnet"
	p.Placement = model.Placement{Labels: map[string]string{"gpu": "yes"}}
	h.declare(run, Caller{}, p)
	pTask := h.task(run, "p1")
	if pTask.State != model.StatePending || len(pTask.Attempts) != 1 || pTask.Attempts[0].Phase != model.PhaseCreated {
		t.Fatalf("expected unplaced pending attempt, got state=%s attempts=%+v", pTask.State, pTask.Attempts)
	}

	cosmetic := "renamed pending"
	if _, err := h.e.Retry(run, Caller{}, "p1", api.RetryRequest{
		ExpectedRev: pTask.SpecRev,
		Title:       &cosmetic,
	}); errCode(err) != api.CodeConflict {
		t.Fatalf("title-only retry on pending task = %v, want conflict", err)
	}
	pTask = h.task(run, "p1")
	if len(pTask.Attempts) != 1 || pTask.Attempts[0].Phase != model.PhaseCreated || pTask.Spec.Title != "pending label" {
		t.Fatalf("title-only retry mutated pending task: title=%q attempts=%+v", pTask.Spec.Title, pTask.Attempts)
	}

	// 4. Pending task with placement + title overrides cleanly re-targets and renames.
	emptyLabels := map[string]string{}
	if _, err := h.e.Retry(run, Caller{}, "p1", api.RetryRequest{
		ExpectedRev: pTask.SpecRev,
		Title:       &cosmetic,
		Placement:   &api.PlacementPatch{Labels: &emptyLabels},
	}); err != nil {
		t.Fatalf("retry with placement+title on pending task: %v", err)
	}
	pTask = h.task(run, "p1")
	if pTask.Spec.Title != cosmetic || len(pTask.Attempts) != 2 || pTask.Attempts[0].Result == nil || pTask.Attempts[0].Result.Outcome != model.OutcomeStopped {
		t.Fatalf("unexpected pending retarget state: title=%q attempts=%+v", pTask.Spec.Title, pTask.Attempts)
	}
	_ = n2
}

func TestRetryTitlePreservesHistoricalCanaryClassification(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))

	spec := testSpec()
	spec.Goal = "normal production run"
	run := h.run(spec)

	req := agentReq("t1")
	req.Title = "canary smoke check"
	h.declare(run, Caller{}, req)

	a1 := n.assigned()[0]
	n.start(a1)
	h.advance(2 * time.Second)
	n.finish(a1, model.AttemptFinished{
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailExit, Message: "exit 1"},
		Metrics: model.Metrics{DurationMS: 2000},
	})

	prodTitle := "production fix"
	if _, err := h.e.Retry(run, Caller{}, "t1", api.RetryRequest{
		ExpectedRev: h.task(run, "t1").SpecRev,
		Title:       &prodTitle,
	}); err != nil {
		t.Fatalf("Retry with new title: %v", err)
	}
	a2 := n.assigned()[0]
	n.start(a2)
	h.advance(2 * time.Second)
	n.finish(a2, model.AttemptFinished{
		Outcome: model.OutcomeDone,
		Metrics: model.Metrics{DurationMS: 2000},
	})

	checkCanary := func(stage string) {
		t.Helper()
		o1 := h.e.obs.byKey[obsKey{run: run, attempt: a1}]
		o2 := h.e.obs.byKey[obsKey{run: run, attempt: a2}]
		if o1 == nil || o2 == nil {
			t.Fatalf("%s: missing obs o1=%v o2=%v", stage, o1, o2)
		}
		if !o1.canary {
			t.Fatalf("%s: attempt 1 canary = false, want true (SpecAt title was %q)", stage, h.task(run, "t1").SpecAt(h.task(run, "t1").Attempts[0].SpecRev).Title)
		}
		if o2.canary {
			t.Fatalf("%s: attempt 2 canary = true, want false", stage)
		}
	}

	checkCanary("live")
	// Force full replay rebuild and assert historical canary classification stays invariant.
	h.e.obs.rebuild([]*runState{h.e.runs[run]})
	checkCanary("replayed")
}
