package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestModelLimitsCrossRunAndWaitingManager(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 8, 16384, 8)
	info.ModelLimits = map[string]int{"local/heavy-model": 1}
	n := h.node("worker-1", info)

	s1, s2 := testSpec(), testSpec()
	s1.Session, s2.Session = "s1", "s2"
	s1.Policy.MaxDepth = 2
	r1 := h.run(s1)
	r2 := h.run(s2)

	// Start a heavy-model manager in r1 and a second task for the same model in r2.
	mgr := managerReq("mgr", 2)
	mgr.Model = "local/heavy-model"
	h.declare(r1, Caller{}, mgr)
	m1 := n.assigned()[0]
	n.start(m1)

	w2 := agentReq("w2")
	w2.Model = "local/heavy-model"
	h.declare(r2, Caller{}, w2)
	if got := n.assigned(); len(got) != 0 {
		t.Fatalf("second heavy-model task placed despite ModelLimits=1: %v", got)
	}
	if reason := h.view(r2).Pending["w2"]; !strings.Contains(reason, "waiting for model slot") {
		t.Fatalf("pending reason = %q, want model slot message", reason)
	}

	// A different model on the same node places immediately.
	q := agentReq("q1")
	q.Model = "local/fast-model"
	h.declare(r2, Caller{}, q)
	if got := n.assigned(); len(got) != 1 {
		t.Fatalf("fast-model task blocked by heavy-model ModelLimits: %v", got)
	}

	// When mgr reports Waiting=true, it releases the model slot so w2 can place.
	n.wait(m1, true)
	if got := n.assigned(); len(got) != 1 || h.task(r2, "w2").State != model.StatePlaced {
		t.Fatalf("waiting manager did not release model slot: assigned=%v state=%s", got, h.task(r2, "w2").State)
	}
}

func TestUpdateRetryAcceptCloseAndBaseInheritance(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))

	spec := testSpec()
	spec.Checks = []model.CheckSpec{{Name: "test", Command: "go test ./...", Required: true, Resources: res(1, 1024)}}
	roTrue := true
	spec.Roles = map[string]model.RoleSpec{
		"scout":  {Harness: "claude", Model: "sonnet", ReadOnly: &roTrue, Resources: model.Resources{MemoryMiB: 512}},
		"worker": {Harness: "claude", Model: "opus", Resources: model.Resources{MemoryMiB: 2048}},
	}
	run := h.run(spec)

	// Lead declares checkpointed wave1 + downstream wave2 in one batch; wave2 inherits checkpoint base.
	ckpt := &model.Base{Tree: gh("ckpt-tree"), Commit: gh("ckpt-commit")}
	t1 := agentReq("w1")
	t1.Role = "worker"
	t1.Base = ckpt
	t2 := agentReq("w2", "w1")
	t2.Role = "worker"
	t2.Hold = true
	h.declare(run, Caller{}, t1, t2)

	if got := h.task(run, "w2").Spec.Base; got == nil || got.Commit != ckpt.Commit {
		t.Fatalf("w2 did not inherit checkpoint base: %+v", got)
	}
	// Updating w1's base while w2 depends on it via from must fail.
	otherBase := &model.Base{Tree: gh("other-tree"), Commit: gh("other-commit")}
	w1 := h.task(run, "w1")
	if _, err := h.e.UpdateTask(run, Caller{}, "w1", api.UpdateTaskRequest{ExpectedRev: w1.SpecRev, Base: otherBase}); err == nil {
		t.Fatal("expected base update to be rejected")
	}

	// w1 runs, fails with partial patch; retry with override bumps SpecRev atomically.
	a1 := n.assigned()[0]
	n.start(a1)
	n.finish(a1, model.AttemptFinished{
		Outcome: model.OutcomeOOM,
		Error:   &model.Failure{Code: model.FailOOM, Message: "oom"},
		Patch:   donePatch("w1-partial"),
	})
	// Retry with memory bump and role-compatible model override.
	mem := 4096
	newModel := "opus-4"
	if _, err := h.e.Retry(run, Caller{}, "w1", api.RetryRequest{
		ExpectedRev: h.task(run, "w1").SpecRev,
		Model:       &newModel,
		Resources:   &api.ResourcePatch{MemoryMiB: &mem},
	}); err != nil {
		t.Fatalf("Retry with override: %v", err)
	}
	w1 = h.task(run, "w1")
	if w1.Spec.Resources.MemoryMiB != 4096 || w1.Spec.Model != "opus-4" || len(w1.PriorSpecs) != 1 {
		t.Fatalf("unexpected updated w1 spec: %+v prior=%d", w1.Spec, len(w1.PriorSpecs))
	}
	a2 := n.assigned()[0]
	n.complete(a2)
	// Checks spawned for w1 must inherit w1's checkpoint base!
	chk := h.view(run).Run.CheckTask("test", "w1")
	if chk == nil || chk.Spec.Base == nil || chk.Spec.Base.Commit != ckpt.Commit {
		t.Fatalf("check task did not inherit checkpoint base: %+v", chk)
	}
	n.complete(n.assigned()[0])

	// w2 is now a ready gate; CloseRun without force must refuse!
	if !h.view(run).Run.ReadyGate(h.task(run, "w2")) {
		t.Fatal("expected w2 to be a ready gate")
	}
	if _, err := h.e.CloseRun(run, Caller{}, api.CloseRunRequest{}); errCode(err) != api.CodeConflict {
		t.Fatalf("CloseRun with ready gate: got %v, want conflict", err)
	}
	// Release w2 via UpdateTask.
	holdFalse := false
	if _, err := h.e.UpdateTask(run, Caller{}, "w2", api.UpdateTaskRequest{
		ExpectedRev: h.task(run, "w2").SpecRev,
		Hold:        &holdFalse,
	}); err != nil {
		t.Fatalf("release w2: %v", err)
	}
	w2a := n.assigned()[0]
	n.start(w2a)
	n.finish(w2a, model.AttemptFinished{
		Outcome: model.OutcomeTimedOut,
		Error:   &model.Failure{Code: model.FailTimeout, Message: "timeout"},
		Result:  dg("partial answer"),
		Patch:   donePatch("w2-partial"),
	})
	// Accept partial output on w2.
	if _, err := h.e.AcceptTask(run, Caller{}, "w2", api.AcceptTaskRequest{Attempt: w2a, Reason: "usable"}); err != nil {
		t.Fatalf("AcceptTask: %v", err)
	}
	// CloseRun succeeds once all tasks are terminal.
	if _, err := h.e.CloseRun(run, Caller{}, api.CloseRunRequest{Reason: "done"}); err != nil {
		t.Fatalf("CloseRun: %v", err)
	}

	// Verify attempt-attributed Stats separates attempt 1 (opus, OOM) from attempt 2 (opus-4, Done)!
	stats := h.e.Stats(spec.Repo, time.Time{})
	if stats.Summary.Runs != 1 || stats.Summary.Agents != 2 || stats.Summary.Retries != 1 ||
		stats.Summary.RetryWins != 1 || stats.Summary.Gates != 1 || stats.Summary.AcceptedPartial != 1 {
		t.Fatalf("unexpected stats summary: %+v", stats.Summary)
	}
	var sawOpusOOM, sawOpus4Done bool
	for _, row := range stats.Rows {
		if row.Model == "opus" && row.OOM == 1 && row.TimedOut == 1 && row.Done == 0 {
			sawOpusOOM = true
		}
		if row.Model == "opus-4" && row.Done == 1 && row.OOM == 0 {
			sawOpus4Done = true
		}
	}
	if !sawOpusOOM || !sawOpus4Done {
		t.Fatalf("attempt-level stats conflated models: %+v", stats.Rows)
	}

	// Scratch run skips checks.
	scSpec := testSpec()
	scSpec.Session = "scratch-sess"
	scSpec.Workspace = model.Workspace{Deps: model.DepsNone, Scratch: true}
	scRun := h.run(scSpec)
	h.declare(scRun, Caller{}, agentReq("s1"))
	n.complete(n.assigned()[0])
	if got := h.view(scRun).Run.Order; !slices.Equal(got, []model.TaskID{"s1"}) {
		t.Fatalf("scratch run declared checks: %v", got)
	}
}
