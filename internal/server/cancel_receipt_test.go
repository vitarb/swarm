package server

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestCancelThenForceCloseAcceptsLateFinish(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("w1"))

	p := n.poll()
	if len(p.Assignments) != 1 {
		t.Fatalf("expected 1 assignment, got %d", len(p.Assignments))
	}
	aid := p.Assignments[0].Attempt
	n.start(aid)

	// Cancel the running task; ordinary CloseRun(force=false) must reject while the attempt is active.
	if _, err := h.e.Cancel(run, Caller{}, "w1", "deadline"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if _, err := h.e.CloseRun(run, Caller{}, api.CloseRunRequest{Reason: "done", Force: false}); errCode(err) != api.CodeConflict {
		t.Fatalf("CloseRun(force=false) while cancelled attempt active = %v (code %s), want conflict", err, errCode(err))
	}

	// Force-close succeeds, and the node's late AttemptFinished record is still accepted
	// without allowing the cancelled task to win.
	if _, err := h.e.CloseRun(run, Caller{}, api.CloseRunRequest{Reason: "deadline force", Force: true}); err != nil {
		t.Fatalf("CloseRun(force=true): %v", err)
	}
	h.clock.Advance(500 * time.Millisecond)
	inTok := int64(4200)
	outTok := int64(800)
	fin := model.AttemptFinished{
		Attempt: aid,
		Outcome: model.OutcomeStopped,
		Error:   &model.Failure{Code: model.FailStopped, Message: "stopped"},
		Metrics: model.Metrics{DurationMS: 1850, CPUSeconds: 1.44, PeakMemoryMiB: 256, Turns: 4, ToolCalls: 9, Partial: true},
		Usage:   model.Usage{InputTokens: &inTok, OutputTokens: &outTok, Partial: true},
		Published: []model.File{
			{Path: "partial.md", Digest: dg("partial"), Size: 64},
		},
	}
	n.finish(aid, fin)

	tk := h.task(run, "w1")
	if tk.State != model.StateCancelled || tk.Winner != "" {
		t.Fatalf("cancelled task must stay cancelled with no winner: state=%s winner=%s", tk.State, tk.Winner)
	}
	att := h.view(run).Run.Attempt(aid)
	if att.Phase != model.PhaseFinished || att.Result == nil {
		t.Fatalf("late finish was not recorded on attempt: %+v", att)
	}
	if att.Result.Metrics.CPUSeconds != 1.44 || len(att.Result.Published) != 1 {
		t.Fatalf("late finish metrics/artifacts lost: %+v", att.Result)
	}

	// Re-delivering the same finish after an engine restart must be idempotent.
	h.restart()
	if _, err := h.e.Records(aid, api.RecordsRequest{
		Node: n.id, Epoch: n.info.Epoch,
		Records: []api.Record{{Seq: n.seq[aid], Finished: &fin}},
	}); err != nil {
		t.Fatalf("duplicate late finish after restart returned error: %v", err)
	}
	if got := h.view(run).Run.Attempt(aid); got.Phase != model.PhaseFinished || got.Result.Metrics.CPUSeconds != 1.44 {
		t.Fatalf("attempt state corrupted after restart duplicate finish: %+v", got)
	}
}
