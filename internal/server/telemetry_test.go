package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestTelemetryPhaseSpansAndCompaction(t *testing.T) {
	h := newHarness(t)
	n := h.node("alpha", nodeInfo(1, 8, 16384, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("w1"))
	id := n.assigned()[0]
	n.start(id)

	poll := func(stage, phase string, waiting bool) {
		t.Helper()
		_, err := h.e.Poll(context.Background(), n.id, api.PollRequest{
			Epoch: 1,
			Attempts: []api.AttemptReport{{
				Attempt:  id,
				Stage:    stage,
				Waiting:  waiting,
				Progress: api.Progress{Phase: phase},
			}},
		})
		if err != nil {
			t.Fatalf("poll: %v", err)
		}
	}

	poll(api.StageMaterializing, "setup", false)
	h.advance(3 * time.Second)
	poll(api.StageRunning, "thinking", false)
	h.advance(5 * time.Second)
	poll(api.StageRunning, "thinking", false) // repeated phase must coalesce
	h.advance(4 * time.Second)
	poll(api.StageRunning, "tool", false)
	h.advance(6 * time.Second)
	poll(api.StageRunning, "running", true) // waiting takes precedence
	h.advance(2 * time.Second)
	poll(api.StageRunning, "writing", false)
	h.advance(4 * time.Second)
	n.finish(id, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("ok"), Patch: donePatch("ok")})

	raw, _, err := h.e.View(context.Background(), run, 0, 0)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	var view api.RunView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	spans := view.Phases[id]
	wantPhases := []string{"preparing", "thinking", "tool", "waiting", "writing"}
	if len(spans) != len(wantPhases) {
		t.Fatalf("got %d phase spans (%+v), want %d (%v)", len(spans), spans, len(wantPhases), wantPhases)
	}
	for i, want := range wantPhases {
		if spans[i].Phase != want {
			t.Errorf("span[%d].Phase = %q, want %q", i, spans[i].Phase, want)
		}
		if spans[i].End.IsZero() {
			t.Errorf("span[%d] still open after AttemptFinished", i)
		}
		if spans[i].End.Before(spans[i].Start) {
			t.Errorf("span[%d] inverted: %v..%v", i, spans[i].Start, spans[i].End)
		}
	}

	// Compaction must strictly bound spans to maxPhaseSpans.
	rs := &runState{}
	at := t0
	for i := 0; i < maxPhaseSpans*2; i++ {
		ph := "thinking"
		if i%2 == 1 {
			ph = "tool"
		}
		rs.recordPhase("a1", ph, at)
		at = at.Add(time.Duration(1+i%5) * time.Second)
	}
	if got := len(rs.phases["a1"]); got > maxPhaseSpans {
		t.Fatalf("phase spans grew to %d, want <= %d", got, maxPhaseSpans)
	}
}

func TestTelemetryHostSampleRingBuffer(t *testing.T) {
	h := newHarness(t)
	n := h.node("alpha", nodeInfo(1, 16, 32768, 4))

	pollHost := func(cpu float64, mem int, gpu1, gpu2 int) {
		t.Helper()
		_, err := h.e.Poll(context.Background(), n.id, api.PollRequest{
			Epoch: 1,
			Host: &api.HostUsage{
				CPUCores: 16, CPUUsedCores: cpu,
				MemTotalMiB: 32768, MemUsedMiB: mem, MemAvailableMiB: 32768 - mem,
				GPUs: []api.GPUUsage{
					{Index: 0, Name: "GPU0", Utilization: new(gpu1), MemUsedMiB: 10000, MemTotalMiB: 24576},
					{Index: 1, Name: "GPU1", Utilization: new(gpu2), MemUsedMiB: 4000, MemTotalMiB: 16384},
				},
			},
		})
		if err != nil {
			t.Fatalf("poll: %v", err)
		}
	}

	pollHost(4.0, 16384, 30, 80)
	h.advance(500 * time.Millisecond)
	pollHost(8.0, 16384, 90, 90) // throttled (< hostSampleInterval)
	h.advance(hostSampleInterval)
	pollHost(8.0, 24576, 65, 20)

	nodes := h.e.Nodes()
	if len(nodes) != 1 {
		t.Fatalf("got %d nodes, want 1", len(nodes))
	}
	hist := nodes[0].History
	if len(hist) != 2 {
		t.Fatalf("got %d host samples (%+v), want 2", len(hist), hist)
	}
	if hist[0].CPUPct != 25 || hist[0].MemPct != 50 || !hist[0].HasGPU || hist[0].GPUPct != 80 || hist[0].VRAMUsedMiB != 14000 || hist[0].VRAMTotalMiB != 40960 {
		t.Fatalf("sample[0] = %+v, unexpected metrics", hist[0])
	}
	if hist[1].CPUPct != 50 || hist[1].MemPct != 75 || hist[1].GPUPct != 65 {
		t.Fatalf("sample[1] = %+v, unexpected metrics", hist[1])
	}

	// Verify ring buffer cap at maxHostSamples.
	for i := 0; i < maxHostSamples+20; i++ {
		h.advance(hostSampleInterval)
		pollHost(2.0, 8192, 10, 10)
	}
	nodes = h.e.Nodes()
	if len(nodes[0].History) != maxHostSamples {
		t.Fatalf("ring buffer len = %d, want %d", len(nodes[0].History), maxHostSamples)
	}

	// Offline nodes omit ephemeral history.
	h.advance(h.e.cfg.Lease + time.Second)
	nodes = h.e.Nodes()
	if nodes[0].State != api.NodeOffline || len(nodes[0].History) != 0 {
		t.Fatalf("offline node kept history: state=%s len=%d", nodes[0].State, len(nodes[0].History))
	}
}

func TestRetryPendingWithOverridesRetargetsWithoutCancellingDependents(t *testing.T) {
	h := newHarness(t)
	infoA := nodeInfo(1, 8, 16384, 4)
	infoA.Labels = map[string]string{"gpu": "ready"}
	nA := h.node("alpha", infoA)
	infoB := nodeInfo(1, 8, 16384, 4)
	infoB.Labels = map[string]string{"gpu": "offline"}
	h.node("beta", infoB)
	if err := h.e.Drain("beta", true); err != nil {
		t.Fatalf("Drain beta: %v", err)
	}
	run := h.run(testSpec())

	w1 := agentReq("w1")
	w1.Placement = model.Placement{Labels: map[string]string{"gpu": "offline"}}
	w2 := agentReq("w2", "w1")
	h.declare(run, Caller{}, w1, w2)

	if got := h.task(run, "w1").State; got != model.StatePending {
		t.Fatalf("w1 state = %s, want pending", got)
	}
	firstAttempt := h.task(run, "w1").Current()
	if firstAttempt == nil || firstAttempt.Phase != model.PhaseCreated {
		t.Fatalf("w1 current attempt = %+v, want PhaseCreated", firstAttempt)
	}

	readyLabels := map[string]string{"gpu": "ready"}
	if _, err := h.e.Retry(run, Caller{}, "w1", api.RetryRequest{
		ExpectedRev: h.task(run, "w1").SpecRev,
		Placement:   &api.PlacementPatch{Labels: &readyLabels},
	}); err != nil {
		t.Fatalf("Retry pending with overrides: %v", err)
	}
	tk := h.task(run, "w1")
	if tk.State != model.StatePlaced {
		t.Fatalf("w1 state after re-target = %s, want placed", tk.State)
	}
	if len(tk.Attempts) != 2 || tk.Attempts[0].Result == nil || tk.Attempts[0].Result.Outcome != model.OutcomeStopped {
		t.Fatalf("expected attempt 1 stopped and attempt 2 placed, got %+v", tk.Attempts)
	}
	if got := h.task(run, "w2").State; got != model.StateBlocked {
		t.Fatalf("downstream w2 state = %s, want blocked (must not cancel)", got)
	}
	if ids := nA.assigned(); len(ids) != 1 || ids[0] != tk.Attempts[1].ID {
		t.Fatalf("node assigned = %v, want [%s]", ids, tk.Attempts[1].ID)
	}
}
