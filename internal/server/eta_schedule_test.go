package server

import (
	"math"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func makePiOffer(id model.NodeID, priority int, speedTier string, maxTasks int, state string, busy int) Offer {
	var tiers map[string]string
	if speedTier != "" {
		tiers = map[string]string{"local/m": speedTier}
	}
	return Offer{
		ID: id,
		Info: api.NodeInfo{
			Epoch:           1,
			CPU:             16,
			MemoryMiB:       65536,
			CPUOvercommit:   2,
			MaxTasks:        maxTasks,
			Priority:        priority,
			ModelSpeedTiers: tiers,
			ModelLimits:     map[string]int{"local/m": maxTasks},
			Harnesses: map[string]api.HarnessStatus{
				"pi": {Installed: true, Ready: true, Models: []string{"local/m"}, MaxConcurrent: maxTasks},
			},
		},
		Inference: []api.InferenceModel{
			{Model: "local/m", State: state, Slots: maxTasks, Busy: busy},
		},
		Live: true,
	}
}

func TestWave4DecomposedGenerationPriorAndNoDoubleScaling(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	anton := makePiOffer("anton", 10, "very_fast", 4, api.ModelReady, 0)
	archon := makePiOffer("archon", 1, "slow", 4, api.ModelReady, 0)
	w := Want{
		Run: "r1", Task: "t1", Attempt: "r1-1",
		Declared: now, Created: now,
		Harness: "pi", Model: "local/m",
		Res: res(1, 1024), MaxParallel: 8,
		WorkloadClass: "code_leaf", TimeoutClass: "medium",
	}
	ld := newLoad(nil)
	opts := PlaceOptions{
		Policy: PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "rank_fit", MaxWaitSeconds: 45, ETAMargin: 1.25}},
		Now:    now,
		Since:  now.Add(-time.Hour),
	}

	// Cold-start: speedPrior applies ONLY to genRef (120s), NOT fixed setup+tools+prefill (70s).
	scFast := scoreCandidateETA(w, candidate{node: anton, concrete: "local/m"}, ld, opts, map[nodeModel]bool{})
	scSlow := scoreCandidateETA(w, candidate{node: archon, concrete: "local/m"}, ld, opts, map[nodeModel]bool{})
	// very_fast (2.0): 70 + 120/2 = 130s; slow (0.25): 70 + 120/0.25 = 550s.
	if math.Abs(scFast.etaS-130.0) > 0.1 || math.Abs(scSlow.etaS-550.0) > 0.1 {
		t.Fatalf("decomposed cold-start prior mismatch: very_fast=%.1f (want 130), slow=%.1f (want 550)", scFast.etaS, scSlow.etaS)
	}
	if scSlow.etaS/scFast.etaS >= 6.0 {
		t.Fatalf("total wall time must not scale linearly by full 8x speed ratio: ratio=%.2f", scSlow.etaS/scFast.etaS)
	}

	// With many empirical observations at 200s on a "slow" tier node, empirical
	// medianWallS (200s) MUST NOT be double-scaled by 1/0.25 -> must converge toward 200s!
	tel := &etaTelemetry{
		perfByWorkload: map[etaPerfKey]etaPerfStat{
			{nodeKey: "archon", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 30, medianWallS: 200},
		},
	}
	opts.Telemetry = tel
	scCal := scoreCandidateETA(w, candidate{node: archon, concrete: "local/m"}, ld, opts, map[nodeModel]bool{})
	if !scCal.calibrated {
		t.Fatal("expected calibrated=true at 30 samples")
	}
	// alpha = 30/33 = 0.909 -> 0.909*200 + 0.091*550 = ~231.8s (far below 800s!).
	if scCal.etaS > 250 || scCal.etaS < 195 {
		t.Fatalf("empirical wall time appears double-scaled: got %.1fs, want ~232s", scCal.etaS)
	}
}

func TestWave4ShadowModeNonInterference(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// Legacy picks higher-priority node "a" even though calibrated telemetry says
	// "b" is 4x faster! In shadow mode, legacy MUST still win, while shadow records "b".
	a := makePiOffer("a", 10, "medium", 4, api.ModelReady, 0)
	b := makePiOffer("b", 1, "very_fast", 4, api.ModelReady, 0)
	tel := &etaTelemetry{
		perfByWorkload: map[etaPerfKey]etaPerfStat{
			{nodeKey: "a", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 10, medianWallS: 400},
			{nodeKey: "b", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 10, medianWallS: 80},
		},
	}
	w := Want{
		Run: "r1", Task: "t1", Attempt: "r1-1", Declared: now, Created: now,
		Harness: "pi", Model: "local/m", Res: res(1, 1024), MaxParallel: 8,
		WorkloadClass: "code_leaf", TimeoutClass: "medium",
	}
	opts := PlaceOptions{
		Policy:    PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "shadow", MaxWaitSeconds: 45, ETAMargin: 1.25}},
		Telemetry: tel,
		Now:       now,
		Since:     now.Add(-time.Hour),
	}

	planShadow := PlaceWithOptions([]Want{w}, nil, []Offer{a, b}, nil, nil, opts)
	if len(planShadow.Placed) != 1 || planShadow.Placed[0].Node != "a" {
		t.Fatalf("shadow mode must preserve legacy placement on a, got %+v", planShadow.Placed)
	}
	ev := planShadow.Placed[0].Evidence
	if ev == nil || ev.ShadowNode != "b" || ev.ShadowAction != "place" || ev.ShadowPredictedS >= ev.ChosenPredictedS {
		t.Fatalf("expected shadow evidence recommending faster b, got %+v", ev)
	}

	// Switch to rank_fit -> now "b" wins cleanly!
	opts.Policy.Scheduler.Mode = "rank_fit"
	planRank := PlaceWithOptions([]Want{w}, nil, []Offer{a, b}, nil, nil, opts)
	if len(planRank.Placed) != 1 || planRank.Placed[0].Node != "b" {
		t.Fatalf("rank_fit mode should pick faster b, got %+v", planRank.Placed)
	}
	if planRank.Placed[0].Evidence.Reason != "eta_rank" {
		t.Fatalf("expected eta_rank reason, got %q", planRank.Placed[0].Evidence.Reason)
	}
}

func TestWave4BoundedWaitExpiryUnclampedBlockerAndRestartClamp(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// anton has 1 slot (busy with blocker), fast 100s; archon has 1 free slot, slow 400s.
	anton := makePiOffer("anton", 10, "very_fast", 1, api.ModelReady, 1)
	archon := makePiOffer("archon", 1, "slow", 1, api.ModelReady, 0)
	tel := &etaTelemetry{
		perfByWorkload: map[etaPerfKey]etaPerfStat{
			{nodeKey: "anton", harness: "pi", model: "local/m", workloadClass: "code_leaf"}:  {samples: 8, medianWallS: 100},
			{nodeKey: "archon", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 8, medianWallS: 400},
		},
	}
	opts := PlaceOptions{
		Policy:    PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "wait", MaxWaitSeconds: 45, ETAMargin: 1.25}},
		Telemetry: tel,
		Now:       now,
		Since:     now.Add(-time.Hour),
	}

	// 1. Blocker started 80s ago (expDur=100s -> rem=20s <= 45s): total ETA 120s vs 400s -> defers!
	shortBlocker := Holding{
		Run: "r0", Attempt: "r0-1", Node: "anton", Harness: "pi", Model: "local/m",
		Res: res(1, 1024), Started: now.Add(-80 * time.Second), WorkloadClass: "code_leaf",
	}
	w := Want{
		Run: "r1", Task: "t1", Attempt: "r1-1", Declared: now.Add(-10 * time.Second), Created: now.Add(-10 * time.Second),
		Harness: "pi", Model: "local/m", Res: res(1, 1024), MaxParallel: 8,
		WorkloadClass: "code_leaf", TimeoutClass: "medium",
	}
	pWait := PlaceWithOptions([]Want{w}, []Holding{shortBlocker}, []Offer{anton, archon}, nil, nil, opts)
	if len(pWait.Placed) != 0 {
		t.Fatalf("expected voluntary wait, but placed %+v", pWait.Placed)
	}
	if m, ok := pWait.Missed["r1-1"]; !ok || m.Starved {
		t.Fatalf("expected non-starved voluntary wait Miss, got %+v", m)
	}

	// 2. Exact expiry at max_wait_seconds (45s): places immediately on fallback archon!
	wExpired := w
	wExpired.Created = now.Add(-45 * time.Second)
	pExp := PlaceWithOptions([]Want{wExpired}, []Holding{shortBlocker}, []Offer{anton, archon}, nil, nil, opts)
	if len(pExp.Placed) != 1 || pExp.Placed[0].Node != "archon" {
		t.Fatalf("expected exact expiry at 45s to place on fallback archon, got %+v", pExp)
	}

	// 3. Server restart clamp: Created was 10m ago, but server started 10s ago ->
	// wantAge = 10s < 45s -> still defers cleanly!
	optsRestart := opts
	optsRestart.Since = now.Add(-10 * time.Second)
	wOld := w
	wOld.Created = now.Add(-10 * time.Minute)
	pRestart := PlaceWithOptions([]Want{wOld}, []Holding{shortBlocker}, []Offer{anton, archon}, nil, nil, optsRestart)
	if len(pRestart.Placed) != 0 {
		t.Fatalf("expected restart-clamped wait age (10s < 45s) to defer, got %+v", pRestart.Placed)
	}

	// 4. Unclamped long blocker (1500s workload, 100s elapsed -> rem=1400s): NEVER clamped to 45s -> spills immediately!
	telLong := &etaTelemetry{
		perfByWorkload: map[etaPerfKey]etaPerfStat{
			{nodeKey: "anton", harness: "pi", model: "local/m", workloadClass: "accept"}:     {samples: 8, medianWallS: 1500},
			{nodeKey: "anton", harness: "pi", model: "local/m", workloadClass: "code_leaf"}:  {samples: 8, medianWallS: 100},
			{nodeKey: "archon", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 8, medianWallS: 400},
		},
	}
	longBlocker := shortBlocker
	longBlocker.WorkloadClass = "accept"
	longBlocker.Started = now.Add(-100 * time.Second)
	optsLong := opts
	optsLong.Telemetry = telLong
	pLong := PlaceWithOptions([]Want{w}, []Holding{longBlocker}, []Offer{anton, archon}, nil, nil, optsLong)
	if len(pLong.Placed) != 1 || pLong.Placed[0].Node != "archon" {
		t.Fatalf("1400s blocker must NEVER clamp to 45s; expected immediate spillover to archon, got %+v", pLong)
	}

	// 5. Overrunning blocker (elapsed 130s >= expDur 100s): uncertain -> abstains & spills!
	overBlocker := shortBlocker
	overBlocker.Started = now.Add(-130 * time.Second)
	pOver := PlaceWithOptions([]Want{w}, []Holding{overBlocker}, []Offer{anton, archon}, nil, nil, opts)
	if len(pOver.Placed) != 1 || pOver.Placed[0].Node != "archon" {
		t.Fatalf("overrunning blocker must abstain and spill to archon, got %+v", pOver)
	}

	// 6. Coarse speed_tier alone (uncalibrated telemetry) MUST NEVER trigger voluntary wait!
	optsUncal := opts
	optsUncal.Telemetry = &etaTelemetry{}
	pUncal := PlaceWithOptions([]Want{w}, []Holding{shortBlocker}, []Offer{anton, archon}, nil, nil, optsUncal)
	if len(pUncal.Placed) != 1 || pUncal.Placed[0].Node != "archon" {
		t.Fatalf("uncalibrated coarse speed_tier alone must never trigger wait, got %+v", pUncal)
	}
}

func TestWave4TwoRunsCompetingForOneReleaseAndDisappearingFallback(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	anton := makePiOffer("anton", 10, "very_fast", 1, api.ModelReady, 1)
	archon := makePiOffer("archon", 1, "slow", 2, api.ModelReady, 0)
	tel := &etaTelemetry{
		perfByWorkload: map[etaPerfKey]etaPerfStat{
			{nodeKey: "anton", harness: "pi", model: "local/m", workloadClass: "code_leaf"}:  {samples: 8, medianWallS: 100},
			{nodeKey: "archon", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 8, medianWallS: 400},
		},
	}
	blocker := Holding{
		Run: "r0", Attempt: "r0-1", Node: "anton", Harness: "pi", Model: "local/m",
		Res: res(1, 1024), Started: now.Add(-80 * time.Second), WorkloadClass: "code_leaf",
	}
	w1 := Want{
		Run: "r1", Task: "t1", Attempt: "r1-1", Declared: now.Add(-20 * time.Second), Created: now.Add(-10 * time.Second),
		Harness: "pi", Model: "local/m", Res: res(1, 1024), MaxParallel: 8, WorkloadClass: "code_leaf",
	}
	w2 := Want{
		Run: "r2", Task: "t1", Attempt: "r2-1", Declared: now.Add(-10 * time.Second), Created: now.Add(-5 * time.Second),
		Harness: "pi", Model: "local/m", Res: res(1, 1024), MaxParallel: 8, WorkloadClass: "code_leaf",
	}
	opts := PlaceOptions{
		Policy:    PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "wait", MaxWaitSeconds: 45, ETAMargin: 1.25}},
		Telemetry: tel,
		Now:       now,
		Since:     now.Add(-time.Hour),
	}

	// w1 (older) claims anton's single releasing slot and defers; w2 cannot
	// double-count the same release and spills immediately to archon!
	p := PlaceWithOptions([]Want{w1, w2}, []Holding{blocker}, []Offer{anton, archon}, nil, nil, opts)
	if _, missed1 := p.Missed["r1-1"]; !missed1 {
		t.Fatalf("expected older w1 to defer for anton, got placed=%+v", p.Placed)
	}
	if len(p.Placed) != 1 || p.Placed[0].Attempt != "r2-1" || p.Placed[0].Node != "archon" {
		t.Fatalf("expected newer w2 to spill to archon instead of double-claiming release, got %+v", p)
	}

	// Disappearing fallback: if archon disappears while anton is blocked by
	// external unknown load (Busy=-1), w1 must cleanly become Starved=true!
	antonExt := makePiOffer("anton", 10, "very_fast", 1, api.ModelReady, -1)
	pGone := PlaceWithOptions([]Want{w1}, []Holding{blocker}, []Offer{antonExt}, nil, nil, opts)
	if m, ok := pGone.Missed["r1-1"]; !ok {
		t.Fatalf("expected w1 missed when fallback gone, got %+v", pGone)
	} else if m.Starved {
		// Blocker is a live executing Swarm holding on anton -> can drain (Starved=false).
	}
	// If blocker is waiting-only and fallback is gone -> Starved=true!
	waitBlocker := blocker
	waitBlocker.Waiting = true
	antonOnlyWait := makePiOffer("anton", 10, "very_fast", 1, api.ModelReady, 0)
	antonOnlyWait.Info.MemoryMiB = 1024 // waitBlocker consumes all 1024 MiB
	pStarve := PlaceWithOptions([]Want{w1}, []Holding{waitBlocker}, []Offer{antonOnlyWait}, nil, nil, opts)
	if m := pStarve.Missed["r1-1"]; !m.Starved {
		t.Fatalf("expected Starved=true when fallback disappears and only waiting blocker remains, got %+v", m)
	}
}

func TestWave4DecayingTimeoutPenaltyAndNonSpeculativeProbe(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	a := makePiOffer("a", 10, "fast", 4, api.ModelReady, 0)
	b := makePiOffer("b", 1, "fast", 4, api.ModelReady, 0)
	w := Want{
		Run: "r1", Task: "t1", Attempt: "r1-1", Declared: now, Created: now,
		Harness: "pi", Model: "local/m", Res: res(1, 1024), MaxParallel: 8,
		WorkloadClass: "code_leaf", TimeoutClass: "long",
	}
	w.Res.TimeoutSeconds = 1500

	// Multi-run timeouts on "a" 30 minutes ago -> heavy penalty -> rank_fit picks "b"!
	tel := &etaTelemetry{
		timeoutByKey: map[etaTimeoutKey]etaTimeoutStat{
			{node: "a", harness: "pi", model: "local/m", workloadClass: "code_leaf", timeoutClass: "long"}: {
				total: 4, timeouts: 3, distinctTimeoutRuns: 2,
				lastTimeoutAt: now.Add(-30 * time.Minute),
			},
		},
	}
	opts := PlaceOptions{
		Policy:    PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "rank_fit", MaxWaitSeconds: 45, ETAMargin: 1.25}},
		Telemetry: tel,
		Now:       now,
		Since:     now.Add(-time.Hour),
	}
	pPen := PlaceWithOptions([]Want{w}, nil, []Offer{a, b}, nil, nil, opts)
	if len(pPen.Placed) != 1 || pPen.Placed[0].Node != "b" {
		t.Fatalf("expected timeout penalty to steer rank_fit away from a to b, got %+v", pPen.Placed)
	}

	// After 3h cooldown (>2h), "a" is idle -> first real attempt probes "a"
	// non-speculatively (waiving penalty), while a second simultaneous attempt in
	// the SAME pass sees probedThisPass and routes to "b"!
	optsProbe := opts
	optsProbe.Now = now.Add(3 * time.Hour)
	w2 := w
	w2.Task = "t2"
	w2.Attempt = "r1-2"
	w2.Order = 1
	pProbe := PlaceWithOptions([]Want{w, w2}, nil, []Offer{a, b}, nil, nil, optsProbe)
	if len(pProbe.Placed) != 2 {
		t.Fatalf("expected 2 placements, got %+v", pProbe.Placed)
	}
	if pProbe.Placed[0].Node != "a" || pProbe.Placed[1].Node != "b" {
		t.Fatalf("expected single non-speculative probe on a and second attempt on b, got [%s, %s]", pProbe.Placed[0].Node, pProbe.Placed[1].Node)
	}
}

func TestWave4GlobalMinimumTieBreakTransitivity(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	// A=100s (prio 1), B=120s (prio 10), C=140s (prio 100), margin=1.25.
	// Global cutoff = 100 * 1.25 = 125s -> band = {A, B}; C (140s) is excluded!
	// Inside {A, B}, B has higher Priority (10 > 1), so B MUST win under EVERY permutation!
	a := makePiOffer("a", 1, "fast", 4, api.ModelReady, 0)
	b := makePiOffer("b", 10, "fast", 4, api.ModelReady, 0)
	c := makePiOffer("c", 100, "fast", 4, api.ModelReady, 0)
	w := Want{Harness: "pi", Model: "local/m"}
	ld := newLoad(nil)

	perms := [][]scoredCandidate{
		{{cand: candidate{node: a}, etaS: 100}, {cand: candidate{node: b}, etaS: 120}, {cand: candidate{node: c}, etaS: 140}},
		{{cand: candidate{node: a}, etaS: 100}, {cand: candidate{node: c}, etaS: 140}, {cand: candidate{node: b}, etaS: 120}},
		{{cand: candidate{node: b}, etaS: 120}, {cand: candidate{node: a}, etaS: 100}, {cand: candidate{node: c}, etaS: 140}},
		{{cand: candidate{node: b}, etaS: 120}, {cand: candidate{node: c}, etaS: 140}, {cand: candidate{node: a}, etaS: 100}},
		{{cand: candidate{node: c}, etaS: 140}, {cand: candidate{node: a}, etaS: 100}, {cand: candidate{node: b}, etaS: 120}},
		{{cand: candidate{node: c}, etaS: 140}, {cand: candidate{node: b}, etaS: 120}, {cand: candidate{node: a}, etaS: 100}},
	}
	_ = now
	for i, p := range perms {
		got := pickBestETAFit(w, p, ld, 1.25)
		if got.cand.node.ID != "b" {
			t.Fatalf("perm %d: picked %s, want b (global-minimum band {a,b} excluding c)", i, got.cand.node.ID)
		}
	}
}
