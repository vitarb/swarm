package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// TestWave1PendingUpdateLifecycleBudgetAndStats exercises the full WP3 cycle:
// offline declaration warning -> pending UpdateTask retarget -> Hold gate
// (verifying ReadyGate and CheckAcceptance) -> release -> placement -> infra
// failure -> automatic retry (proving unplaced retirements never burn
// policy.max_attempts across decide/exhausted/AutoRetryable) -> success ->
// store restart/replay -> Stats execution-ordinal accuracy.
func TestWave1PendingUpdateLifecycleBudgetAndStats(t *testing.T) {
	h := newHarness(t)

	info := nodeInfo(1, 8, 16384, 4)
	info.Harnesses["pi"] = api.HarnessStatus{
		Installed: true,
		Ready:     true,
		Models:    []string{"qwen4-local/qwen4-35b", "mistral5-local/mistral5-nano"},
		Aliases: map[string]string{
			"qwen4":   "qwen4-local/qwen4-35b",
			"mistral": "mistral5-local/mistral5-nano",
		},
	}
	n := h.node("gpu-a", info)
	n.pollInference([]api.InferenceModel{
		{Model: "qwen4-local/qwen4-35b", State: api.ModelOffline, Slots: 2},
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 4, Busy: 0},
	})

	spec := testSpec()
	spec.Policy.MaxAttempts = 2
	run := h.run(spec)

	// 1. Declare an upstream task plus a pending task targeting offline qwen4.
	reqUp := agentReq("up")
	reqUp.Harness = "pi"
	reqUp.Model = "mistral"
	reqWork := agentReq("work")
	reqWork.Harness = "pi"
	reqWork.Model = "qwen4"

	resp, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{reqUp, reqWork}})
	if err != nil {
		t.Fatalf("Declare: %v", err)
	}
	if !slices.ContainsFunc(resp.Warnings, func(w string) bool {
		return strings.Contains(w, "task work") && strings.Contains(w, "offline")
	}) {
		t.Fatalf("expected offline declaration warning for work, got: %v", resp.Warnings)
	}
	if slices.ContainsFunc(resp.Warnings, func(w string) bool {
		return strings.Contains(w, "task up")
	}) {
		t.Fatalf("unexpected offline warning for ready model on up: %v", resp.Warnings)
	}

	// Start up (still live while we rewire work onto it).
	upAttempt := n.assigned()[0]
	n.start(upAttempt)

	// Confirm work is pending with an unplaced PhaseCreated attempt 1.
	wTask := h.task(run, "work")
	if wTask.State != model.StatePending || len(wTask.Attempts) != 1 || wTask.Attempts[0].Phase != model.PhaseCreated || wTask.Attempts[0].Node != "" {
		t.Fatalf("work initial state = %s attempts=%+v", wTask.State, wTask.Attempts)
	}

	// 2. Retarget unplaced pending work via UpdateTask and hold it at a gate while
	// wiring From: [up] (still live), then fail up with report-only to verify
	// CheckAcceptance protects never-started consumers.
	holdTrue := true
	mistral := "mistral"
	fromUp := []model.TaskID{"up"}
	if _, err := h.e.UpdateTask(run, Caller{}, "work", api.UpdateTaskRequest{
		ExpectedRev: wTask.SpecRev,
		Model:       &mistral,
		Hold:        &holdTrue,
		From:        &fromUp,
	}); err != nil {
		t.Fatalf("UpdateTask on unplaced pending task failed: %v", err)
	}
	n.failReportOnly(upAttempt)
	wTask = h.task(run, "work")
	if wTask.State != model.StateBlocked || !slices.Equal(wTask.BlockedOn, []model.TaskID{"up"}) {
		t.Fatalf("work after pending update+from = state=%s blocked=%v", wTask.State, wTask.BlockedOn)
	}
	if wTask.GoverningAttempt() != nil || wTask.HasStartedAttempt() {
		t.Fatalf("retired unplaced attempt still governs or counts as started: gov=%v started=%v", wTask.GoverningAttempt(), wTask.HasStartedAttempt())
	}
	// CheckAcceptance must still refuse accepting up's report-only failure because
	// work (never started) depends on up via from.
	if err := h.view(run).Run.CheckAcceptance(h.task(run, "up")); err == nil {
		t.Fatalf("CheckAcceptance allowed report-only acceptance while never-started consumer depends on it via from")
	}

	// Now rewire work off up (back to run.Base) while keeping Hold=true -> ReadyGate!
	emptyFrom := []model.TaskID{}
	baseCopy := h.view(run).Run.Base
	if _, err := h.e.UpdateTask(run, Caller{}, "work", api.UpdateTaskRequest{
		ExpectedRev: wTask.SpecRev,
		From:        &emptyFrom,
		Base:        &baseCopy,
	}); err != nil {
		t.Fatalf("UpdateTask clear from: %v", err)
	}
	rView := h.view(run).Run
	wTask = rView.Tasks["work"]
	if !rView.ReadyGate(wTask) || wTask.GateReadySeq == 0 || wTask.State != model.StateBlocked {
		t.Fatalf("held updated task did not become ReadyGate: state=%s ready=%v gateSeq=%d", wTask.State, rView.ReadyGate(wTask), wTask.GateReadySeq)
	}

	// 3. Release gate -> reconciler creates attempt 2 and places it on gpu-a!
	holdFalse := false
	if _, err := h.e.UpdateTask(run, Caller{}, "work", api.UpdateTaskRequest{
		ExpectedRev: wTask.SpecRev,
		Hold:        &holdFalse,
	}); err != nil {
		t.Fatalf("UpdateTask release gate: %v", err)
	}
	assigned := n.assigned()
	if len(assigned) != 1 {
		t.Fatalf("expected 1 placed attempt after release, got %v", assigned)
	}
	aPlaced1 := assigned[0]
	n.start(aPlaced1)

	// 4. Fail placed attempt 1 with an infrastructure error. Even though
	// len(wTask.Attempts) == 2 == MaxAttempts (attempt 1 was unplaced retired,
	// attempt 2 was placed), PlacedAttempts() == 1 < 2, so the reconciler MUST
	// automatically retry it (attempt 3)!
	n.failInfra(aPlaced1)

	wTask = h.task(run, "work")
	if len(wTask.Attempts) != 3 {
		t.Fatalf("expected automatic retry attempt #3 after 1 unplaced retired + 1 placed infra fail, got %d attempts (state=%s)", len(wTask.Attempts), wTask.State)
	}
	assigned2 := n.assigned()
	if len(assigned2) != 1 || assigned2[0] == aPlaced1 {
		t.Fatalf("expected replacement attempt placed, got %v", assigned2)
	}
	n.complete(assigned2[0])
	if st := h.state(run, "work"); st != model.StateDone {
		t.Fatalf("work final state = %s, want done", st)
	}

	// 5. Verify full engine restart and replay from the event store preserves exact folded state.
	h.restart()
	n.register()
	n.pollInference([]api.InferenceModel{
		{Model: "qwen4-local/qwen4-35b", State: api.ModelOffline, Slots: 2},
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 4, Busy: 0},
	})
	replayed := h.view(run).Run
	if replayed.Tasks["work"].State != model.StateDone || replayed.Tasks["work"].PlacedAttempts() != 2 {
		t.Fatalf("replayed work state=%s placed=%d", replayed.Tasks["work"].State, replayed.Tasks["work"].PlacedAttempts())
	}

	// 6. Verify Stats execution-ordinal accounting:
	// work had: Attempt 1 (unplaced stopped -> skipped), Attempt 2 (placed infra fail -> execN=1),
	// Attempt 3 (placed done -> execN=2, RetryWin=1).
	// Also test a clean retarget-then-first-pass-success task to verify FirstDone=1, Retries=0!
	reqClean := agentReq("clean-retarget")
	reqClean.Harness = "pi"
	reqClean.Model = "qwen4"
	if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{reqClean}}); err != nil {
		t.Fatal(err)
	}
	ct := h.task(run, "clean-retarget")
	if _, err := h.e.UpdateTask(run, Caller{}, "clean-retarget", api.UpdateTaskRequest{
		ExpectedRev: ct.SpecRev,
		Model:       &mistral,
	}); err != nil {
		t.Fatalf("UpdateTask clean-retarget: %v", err)
	}
	n.complete(n.assigned()[0])

	stats := h.e.Stats(spec.Repo, time.Time{})
	for _, row := range stats.Rows {
		if row.Model == "qwen4-local/qwen4-35b" || row.Model == "qwen4" {
			t.Fatalf("unplaced retired qwen4 attempts polluted stats rows: %+v", stats.Rows)
		}
		if row.Model == "mistral5-local/mistral5-nano" {
			// up (execN=1 failed), work (execN=1 failed, execN=2 done), clean-retarget (execN=1 done):
			// Attempts=4, FirstAttempts=3, FirstDone=1, Done=2, Failed=2, Stopped=0!
			if row.Stopped != 0 {
				t.Errorf("mistral row counted unplaced retired stopped attempts: %+v", row)
			}
			if row.FirstAttempts != 3 || row.FirstDone != 1 || row.Done != 2 {
				t.Errorf("mistral execution-ordinal stats wrong: %+v", row)
			}
		}
	}
	if stats.Summary.Retries != 1 || stats.Summary.RetryWins != 1 {
		t.Errorf("summary retries=%d retry_wins=%d, want 1/1 (clean-retarget must not count as retry)",
			stats.Summary.Retries, stats.Summary.RetryWins)
	}

	// 7. Sleeping (auto-wakeable) models must NOT emit an offline declaration warning.
	n.pollInference([]api.InferenceModel{
		{Model: "qwen4-local/qwen4-35b", State: api.ModelSleeping, Slots: 2},
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 4, Busy: 0},
	})
	reqSleep := agentReq("sleepy")
	reqSleep.Harness = "pi"
	reqSleep.Model = "qwen4"
	reqSleep.Hold = true
	if sleepResp, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{reqSleep}}); err != nil {
		t.Fatalf("Declare sleepy: %v", err)
	} else if len(sleepResp.Warnings) != 0 {
		t.Fatalf("sleeping model emitted offline warning: %v", sleepResp.Warnings)
	}
}

// TestNodeViewTypedActiveModelsAndCapacityDetails verifies WP4 typed
// ActiveModels (local/cloud/unknown) and exact load-derived capacity reasons.
func TestNodeViewTypedActiveModelsAndCapacityDetails(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 16, 32768, 2)
	info.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true}
	info.Harnesses["pi"] = api.HarnessStatus{
		Installed: true,
		Ready:     true,
		Models:    []string{"mistral5-local/mistral5-nano", "custom-bare"},
	}
	n := h.node("anton", info)
	inf := []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 6, Busy: 0},
	}
	n.pollInference(inf)

	run := h.run(testSpec())
	r1 := agentReq("local-w")
	r1.Harness = "pi"
	r1.Model = "mistral5-local/mistral5-nano"
	r2 := agentReq("cloud-w")
	r2.Harness = "codex"
	r2.Model = "gpt-6.2-sol"
	r3 := agentReq("blocked-w")
	r3.Harness = "pi"
	r3.Model = "mistral5-local/mistral5-nano"
	h.declare(run, Caller{}, r1, r2, r3)

	// Two placed (pi + codex), third pending with exact max_tasks + harness breakdown.
	if why := h.view(run).Pending["blocked-w"]; why != "waiting for capacity on anton (max_tasks 2/2: pi×1, codex×1)" {
		t.Fatalf("pending capacity reason = %q", why)
	}

	nodes := h.e.Nodes()
	if len(nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(nodes))
	}
	want := []api.ActiveModel{
		{Harness: "codex", Model: "gpt-6.2-sol", Locality: api.LocalityCloud, Count: 1},
		{Harness: "pi", Model: "mistral5-local/mistral5-nano", Locality: api.LocalityLocal, Count: 1},
	}
	if !slices.Equal(nodes[0].ActiveModels, want) {
		t.Fatalf("ActiveModels = %+v, want %+v", nodes[0].ActiveModels, want)
	}

	// Verify bare unprobed Pi selector classifies as LocalityUnknown, never local.
	if got := api.ModelLocality("pi", "custom-bare", inf); got != api.LocalityUnknown {
		t.Fatalf("ModelLocality(pi, bare) = %q, want %q", got, api.LocalityUnknown)
	}
	if got := api.ModelLocality("pi", "openai/gpt-5", inf); got != api.LocalityCloud {
		t.Fatalf("ModelLocality(pi, openai/gpt-5) = %q, want %q", got, api.LocalityCloud)
	}
}

// Helper extensions on fakeNode for WP3 test coverage.
func (n *fakeNode) pollInference(inf []api.InferenceModel) {
	n.h.t.Helper()
	n.inference = inf
	n.poll()
}
func (n *fakeNode) failReportOnly(aid model.AttemptID) {
	n.h.t.Helper()
	n.record(aid, api.Record{Finished: &model.AttemptFinished{
		Attempt: aid,
		Outcome: model.OutcomeFailed,
		Result:  dg("report only"),
		Error:   &model.Failure{Code: model.FailExit, Message: "failed with report"},
	}})
}

func (n *fakeNode) failInfra(aid model.AttemptID) {
	n.h.t.Helper()
	n.record(aid, api.Record{Finished: &model.AttemptFinished{
		Attempt: aid,
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailInfra, Message: "transient infra error", Infra: true},
	}})
}
