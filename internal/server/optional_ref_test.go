package server

import (
	"slices"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// TestOptionalRefRetryPinsAndCascadeIsolation verifies all Wave 5 server
// invariants:
//   - Cancelling an optional_ref producer never cascade-cancels its consumer.
//   - Only advisory files (result.md and /publish/*) are exposed to optional_ref
//     consumers (never diff.patch or prompt.md).
//   - Automatic infra retry / lost replacement of the consumer pins its original
//     OptionalRef even if the optional producer is manually retried concurrently
//     (zero reconciler fault).
//   - Declaring a consumer referencing an already-timed-out or cancelled producer
//     succeeds and runs immediately.
func TestOptionalRefRetryPinsAndCascadeIsolation(t *testing.T) {
	t.Run("partial_advisory_only_and_infra_retry_pins_during_producer_retry", func(t *testing.T) {
		h := newHarness(t)
		n := h.node("n1", nodeInfo(1, 4, 8192, 4))
		run := h.run(testSpec())

		worker := agentReq("worker")
		worker.OptionalRef = []model.TaskID{"planner"}
		h.declare(run, Caller{}, agentReq("planner"), worker)

		// Only planner should be assigned initially.
		p := n.poll()
		if len(p.Assignments) != 1 || p.Assignments[0].Task.ID != "planner" {
			t.Fatalf("initial assignments = %+v, want only planner", p.Assignments)
		}
		planAtt := p.Assignments[0].Attempt
		n.start(planAtt)
		// Planner times out leaving a published plan.md AND a broken code diff.patch.
		n.finish(planAtt, model.AttemptFinished{
			Attempt: planAtt,
			Outcome: model.OutcomeTimedOut,
			Error:   &model.Failure{Code: model.FailTimeout, Message: "20s limit"},
			Patch: &model.Patch{
				Digest: dg("broken-diff"), Commit: gh("c-broken"), Tree: gh("t-broken"), Bytes: 256, Files: 1,
			},
			Published: []model.File{
				{Path: "plan.md", Digest: dg("plan-bytes"), Size: 128},
			},
		})

		// Worker unblocks automatically with Disposition=partial and ONLY plan.md (no diff.patch, no prompt.md!).
		p = n.poll()
		if len(p.Assignments) != 1 || p.Assignments[0].Task.ID != "worker" {
			t.Fatalf("post-timeout assignments = %+v, want worker", p.Assignments)
		}
		asg := p.Assignments[0]
		if len(asg.OptionalInputs) != 1 {
			t.Fatalf("OptionalInputs = %+v, want 1 entry", asg.OptionalInputs)
		}
		opt := asg.OptionalInputs[0]
		if opt.Task != "planner" || opt.Attempt != planAtt || opt.Disposition != model.OptPartial {
			t.Fatalf("OptionalInputs[0] = %+v, want planner/%s/partial", opt, planAtt)
		}
		if len(opt.Files) != 1 || opt.Files[0].Path != "plan.md" {
			t.Fatalf("advisory OptionalInputs[0].Files = %+v, want strictly [plan.md] (no diff.patch/prompt.md)", opt.Files)
		}

		// Now start worker, manually retry planner so planner is RUNNING again,
		// then fail worker with an infra error so the reconciler auto-retries worker!
		workerAtt1 := asg.Attempt
		n.start(workerAtt1)

		if _, err := h.e.Retry(run, Caller{}, "planner", api.RetryRequest{}); err != nil {
			t.Fatalf("manual Retry(planner): %v", err)
		}
		// Poll to start planner's retry attempt (planner is now active/running!).
		p = n.poll()
		if len(p.Assignments) != 1 || p.Assignments[0].Task.ID != "planner" {
			t.Fatalf("planner retry assignment = %+v", p.Assignments)
		}
		planAtt2 := p.Assignments[0].Attempt
		n.start(planAtt2)

		// Worker attempt 1 fails with an infra error -> reconciler must auto-retry
		// worker with its ORIGINAL pinned OptionalRef (planAtt, partial) and ZERO fault!
		n.finish(workerAtt1, model.AttemptFinished{
			Attempt: workerAtt1,
			Outcome: model.OutcomeFailed,
			Error:   &model.Failure{Code: model.FailInfra, Message: "node hiccup", Infra: true},
		})
		v := h.view(run)
		if v.Fault != "" {
			t.Fatalf("reconciler faulted during optional_ref auto-retry: %s", v.Fault)
		}
		p = n.poll()
		if len(p.Assignments) != 1 || p.Assignments[0].Task.ID != "worker" {
			t.Fatalf("worker infra-retry assignment = %+v, want worker", p.Assignments)
		}
		asg2 := p.Assignments[0]
		if len(asg2.OptionalInputs) != 1 || asg2.OptionalInputs[0].Attempt != planAtt || asg2.OptionalInputs[0].Disposition != model.OptPartial {
			t.Fatalf("worker retry lost pinned optional input: got %+v, want %s/partial", asg2.OptionalInputs, planAtt)
		}
	})

	t.Run("cancelled_producer_unblocks_consumer_without_cascade", func(t *testing.T) {
		h := newHarness(t)
		n := h.node("n1", nodeInfo(1, 4, 8192, 4))
		run := h.run(testSpec())

		worker := agentReq("worker")
		worker.OptionalRef = []model.TaskID{"planner"}
		h.declare(run, Caller{}, agentReq("planner"), worker)

		if _, err := h.e.Cancel(run, Caller{}, "planner", "skipped"); err != nil {
			t.Fatalf("Cancel(planner): %v", err)
		}
		if st := h.task(run, "worker").State; st == model.StateCancelled {
			t.Fatal("cancelling optional_ref producer must NOT cascade-cancel consumer")
		}
		p := n.poll()
		if len(p.Assignments) != 1 || p.Assignments[0].Task.ID != "worker" {
			t.Fatalf("expected worker assignment after planner cancel, got %+v", p.Assignments)
		}
		opt := p.Assignments[0].OptionalInputs
		if len(opt) != 1 || opt[0].Disposition != model.OptCancelled || len(opt[0].Files) != 0 {
			t.Fatalf("OptionalInputs = %+v, want cancelled with no files", opt)
		}

		// Declaring a new consumer referencing an already-cancelled producer is allowed.
		late := agentReq("late")
		late.OptionalRef = []model.TaskID{"planner"}
		h.declare(run, Caller{}, late)
		if got := h.task(run, "late").Spec.OptionalRef; !slices.Equal(got, []model.TaskID{"planner"}) {
			t.Fatalf("late OptionalRef = %v", got)
		}
		p = n.poll()
		if len(p.Assignments) != 1 || p.Assignments[0].Task.ID != "late" {
			t.Fatalf("expected late consumer to start immediately, got %+v", p.Assignments)
		}
	})
}
