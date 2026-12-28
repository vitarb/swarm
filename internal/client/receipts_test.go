package client

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestInspectAttemptReceipts(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	run := &model.Run{
		ID:     "r-rcpt",
		Status: model.StatusOpen,
		Base:   model.Base{Commit: model.GitHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), Tree: model.GitHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")},
	}
	inZero := int64(0)
	inTok := int64(1200)
	outTok := int64(300)
	cacheTok := int64(5000)
	exitZero := 0
	exitOne := 1
	patchDigest := model.Digest("1111111111111111111111111111111111111111111111111111111111111111")
	resDigest := model.Digest("2222222222222222222222222222222222222222222222222222222222222222")
	pubDigest := model.Digest("3333333333333333333333333333333333333333333333333333333333333333")

	spec1 := model.TaskSpec{
		ID: "a1", Kind: model.KindAgent, Harness: "codex", Model: "gpt-6.2-sol",
		Resources: model.Resources{CPU: 4, MemoryMiB: 8192, TimeoutSeconds: 600},
	}
	spec2 := spec1
	spec2.Harness = "agy"
	spec2.Model = "gemini-4-neon-high"

	lostAt := t0.Add(15 * time.Second)
	a1 := &model.Attempt{
		ID: "r-rcpt-1", Task: "a1", N: 1, Cause: model.CauseInitial, SpecRev: 1,
		Phase: model.PhaseFinished, Node: "node-a",
		Created: t0, Placed: t0.Add(500 * time.Millisecond), Started: t0.Add(1 * time.Second), Finished: t0.Add(20 * time.Second),
		Lost: &model.Mark{Time: lostAt, Reason: "node lost"},
		Result: &model.AttemptFinished{
			Attempt: "r-rcpt-1", Outcome: model.OutcomeFailed, Exit: &exitOne,
			Error:   &model.Failure{Code: model.FailExit, Message: "exit 1"},
			Metrics: model.Metrics{DurationMS: 19000, CPUSeconds: 4.5, PeakMemoryMiB: 512, Turns: 5, ToolCalls: 12, ToolErrors: 1, Partial: true},
			Usage:   model.Usage{InputTokens: &inZero, OutputTokens: &inZero},
		},
	}
	a2 := &model.Attempt{
		ID: "r-rcpt-2", Task: "a1", N: 2, Cause: model.CauseManual, SpecRev: 2,
		Phase: model.PhaseFinished, Node: "node-a", Model: "gemini-4-neon-high",
		Created: t0.Add(25 * time.Second), Placed: t0.Add(26 * time.Second), Started: t0.Add(27 * time.Second), Finished: t0.Add(67 * time.Second),
		Result: &model.AttemptFinished{
			Attempt: "r-rcpt-2", Outcome: model.OutcomeDone, Exit: &exitZero,
			Metrics:   model.Metrics{DurationMS: 40000, CPUSeconds: 12.25, PeakMemoryMiB: 1024, Turns: 8, ToolCalls: 19},
			Usage:     model.Usage{InputTokens: &inTok, OutputTokens: &outTok, CacheReadTokens: &cacheTok},
			Result:    resDigest,
			Patch:     &model.Patch{Digest: patchDigest, Commit: run.Base.Commit, Tree: run.Base.Tree, Bytes: 420, Files: 2},
			Published: []model.File{{Path: "report.md", Digest: pubDigest, Size: 128}},
		},
	}
	a3 := &model.Attempt{
		ID: "r-rcpt-3", Task: "a1", N: 3, Cause: model.CauseManual, SpecRev: 2,
		Phase: model.PhaseRunning, Node: "node-a",
		Created: t0.Add(70 * time.Second), Placed: t0.Add(70*time.Second + 200*time.Millisecond), Started: t0.Add(71 * time.Second),
	}

	task := &model.Task{
		Spec: spec2, SpecRev: 2,
		PriorSpecs: []model.SpecRevision{{Seq: 1, Spec: spec1}},
		Attempts:   []*model.Attempt{a1, a2, a3},
		State:      model.StateRunning,
	}
	run.Tasks = map[model.TaskID]*model.Task{"a1": task}
	run.Order = []model.TaskID{"a1"}

	v := &api.RunView{
		Run: run,
		Live: map[model.AttemptID]api.Live{
			"r-rcpt-3": {
				Progress: api.Progress{
					Turns: 3, ToolCalls: 7, CPUSeconds: 2.1, PeakMemoryMiB: 320,
					Usage: model.Usage{InputTokens: &inTok, OutputTokens: &outTok, Partial: true},
				},
			},
		},
	}

	now := t0.Add(81 * time.Second)
	got := attempts(v, task, now)
	if len(got) != 3 {
		t.Fatalf("got %d attempts, want 3", len(got))
	}

	// Attempt 1: lost + failed + reported-zero usage + partial metrics + queue/duration.
	r1 := got[0]
	if r1.Cause != model.CauseInitial || r1.Phase != string(model.PhaseFinished) || r1.ErrorCode != model.FailExit {
		t.Fatalf("r1 lifecycle mismatch: %+v", r1)
	}
	if !r1.Lost || r1.LostAt == nil || !r1.LostAt.Equal(lostAt) {
		t.Fatalf("r1 lost metadata missing: %+v", r1)
	}
	if r1.QueueMS == nil || *r1.QueueMS != 500 || r1.DurationMS == nil || *r1.DurationMS != 19000 {
		t.Fatalf("r1 timing mismatch: queue=%v dur=%v", r1.QueueMS, r1.DurationMS)
	}
	if !r1.TokenReported || r1.Usage == nil || r1.Tokens != 0 {
		t.Fatalf("r1 reported zero usage must stay distinct from missing: reported=%v usage=%+v", r1.TokenReported, r1.Usage)
	}
	if !r1.MetricsPartial || r1.CPUSeconds == nil || *r1.CPUSeconds != 4.5 || r1.PeakMemoryMiB == nil || *r1.PeakMemoryMiB != 512 {
		t.Fatalf("r1 metrics mismatch: %+v", r1)
	}

	// Attempt 2: done + artifacts + normalized usage + complete metrics.
	r2 := got[1]
	if r2.PatchSHA != string(patchDigest) || r2.ResultSHA != string(resDigest) || len(r2.Published) != 1 || r2.Published[0] != "report.md" {
		t.Fatalf("r2 artifacts mismatch: %+v", r2)
	}
	if r2.MetricsPartial || !r2.TokenReported || r2.Usage == nil || r2.Usage.InputTokens != 1200 || r2.Usage.CacheReadTokens != 5000 {
		t.Fatalf("r2 usage/metrics mismatch: %+v", r2)
	}

	// Attempt 3: running live progress + elapsed duration + partial flags.
	r3 := got[2]
	if r3.Phase != string(model.PhaseRunning) || r3.DurationMS == nil || *r3.DurationMS != 10000 {
		t.Fatalf("r3 active duration mismatch: %+v", r3)
	}
	if !r3.MetricsPartial || !r3.TokenPartial || r3.Turns != 3 || r3.CPUSeconds == nil || *r3.CPUSeconds != 2.1 {
		t.Fatalf("r3 live progress mismatch: %+v", r3)
	}

	// Agent projection marks HasActiveAttempts when any non-lost attempt is active.
	ag := projectAgent(v, task, nil, model.AddrLead, "", now, HintsCLI)
	if !ag.HasActiveAttempts {
		t.Fatalf("expected HasActiveAttempts=true while r-rcpt-3 is active")
	}

	// Never-started task emits non-nil empty slice and HasActiveAttempts=false.
	never := &model.Task{Spec: model.TaskSpec{ID: "a2", Kind: model.KindAgent, Hold: true}, State: model.StateBlocked}
	if empty := attempts(v, never, now); empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty attempts slice, got %#v", empty)
	}
	agNever := projectAgent(v, never, nil, model.AddrLead, "", now, HintsCLI)
	if agNever.HasActiveAttempts {
		t.Fatalf("expected HasActiveAttempts=false for never-started task")
	}
}

func TestReceiptRetryAndLateFinish(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("fast", "")
	b.agent("slow", "")
	fast := b.attempt("fast", model.PhaseRunning)
	slow := b.attempt("slow", model.PhaseRunning)
	stream := ReceiptStream{run: *b.run}
	step := func(body model.Body) *Receipt {
		t.Helper()
		b.now = b.now.Add(time.Second)
		got, err := stream.Apply(model.Event{Seq: stream.run.Seq + 1, Time: b.now, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	fail := step(&model.AttemptFinished{Attempt: fast, Outcome: model.OutcomeFailed, Metrics: model.Metrics{CPUSeconds: 1}})
	if fail.Winner || fail.Attempt.CPUSeconds == nil || *fail.Attempt.CPUSeconds != 1 {
		t.Fatalf("failed attempt %+v", fail)
	}
	if step(&model.AttemptCreated{Task: "fast", Attempt: "retry", Cause: model.CauseManual, SpecRev: b.run.Task("fast").SpecRev}) != nil {
		t.Fatal("creation produced a receipt")
	}
	win := step(&model.AttemptFinished{Attempt: "retry", Outcome: model.OutcomeDone, Result: digestOf("winner")})
	if !win.Winner || win.Attempt.N != 2 || win.Attempt.ResultSHA != string(digestOf("winner")) {
		t.Fatalf("retry %+v", win)
	}
	if step(&model.TaskCancelled{Task: "slow", Reason: "already won"}) != nil {
		t.Fatal("cancellation produced a synthetic attempt")
	}
	late := step(&model.AttemptFinished{Attempt: slow, Outcome: model.OutcomeDone, Result: digestOf("late")})
	if late.Winner || late.Attempt.ResultSHA != string(digestOf("late")) || fail.Attempt.Outcome != "failed" || !win.Winner || !(fail.Seq < win.Seq && win.Seq < late.Seq) {
		t.Fatalf("earlier results changed or late completion won: %+v %+v %+v", fail, win, late)
	}
}
