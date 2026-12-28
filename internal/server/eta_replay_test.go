package server

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func makeMultiModelPiOffer(id model.NodeID, priority int, maxTasks int, memMiB int, models []string, tiers map[string]string, topo map[string]api.ModelTopology, inf []api.InferenceModel) Offer {
	limits := make(map[string]int, len(models))
	for _, m := range models {
		limits[m] = maxTasks
	}
	return Offer{
		ID: id,
		Info: api.NodeInfo{
			Epoch:           1,
			CPU:             16,
			MemoryMiB:       memMiB,
			CPUOvercommit:   2,
			MaxTasks:        maxTasks,
			Priority:        priority,
			ModelSpeedTiers: tiers,
			ModelLimits:     limits,
			ModelTopology:   topo,
			Harnesses: map[string]api.HarnessStatus{
				"pi": {Installed: true, Ready: true, Models: models, MaxConcurrent: maxTasks},
			},
		},
		Inference: inf,
		Live:      true,
	}
}

// TestETAReplayFixtures exercises the 5 placement diagnostic fixtures plus
// calibrated-only models[] preference crossing.
func TestETAReplayFixtures(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	t.Run("fixture1_cold_speed_tier_same_model_routing", func(t *testing.T) {
		nodeA := makePiOffer("node-a", 10, "slow", 4, api.ModelReady, 0)
		nodeB := makePiOffer("node-b", 1, "fast", 4, api.ModelReady, 0)
		w := Want{
			Run: "r1", Task: "t1", Attempt: "r1-1",
			Declared: now, Created: now,
			Harness: "pi", Model: "local/m",
			Res: res(1, 1024), MaxParallel: 8,
			WorkloadClass: "code_leaf", TimeoutClass: "medium",
		}
		shadowOpts := PlaceOptions{
			Policy: PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "shadow", MaxWaitSeconds: 45, ETAMargin: 1.25}},
			Now:    now,
			Since:  now.Add(-time.Hour),
		}
		pShadow := PlaceWithOptions([]Want{w}, nil, []Offer{nodeA, nodeB}, nil, nil, shadowOpts)
		if len(pShadow.Placed) != 1 || pShadow.Placed[0].Node != "node-a" {
			t.Fatalf("shadow mode must preserve legacy priority on node-a, got %+v", pShadow.Placed)
		}
		ev := pShadow.Placed[0].Evidence
		if ev == nil || ev.FitCount != 2 || ev.ShadowFitNode != "node-b" || ev.ShadowNode != "node-b" {
			t.Fatalf("expected FitCount=2 and ShadowFitNode=node-b, got %+v", ev)
		}

		rankOpts := shadowOpts
		rankOpts.Policy.Scheduler.Mode = "rank_fit"
		pRank := PlaceWithOptions([]Want{w}, nil, []Offer{nodeA, nodeB}, nil, nil, rankOpts)
		if len(pRank.Placed) != 1 || pRank.Placed[0].Node != "node-b" {
			t.Fatalf("rank_fit must route same-model task to faster nodeB, got %+v", pRank.Placed)
		}
		if pRank.Placed[0].Evidence.FitCount != 2 {
			t.Fatalf("expected FitCount=2, got %d", pRank.Placed[0].Evidence.FitCount)
		}
	})

	t.Run("fixture2_residency_tiebreak_inside_eta_margin", func(t *testing.T) {
		// Reproduces TestPiPlacementUsesLatestPoll under rank_fit:
		// a is sleeping (wake 45s + exec 190s = 235s, tier 1, lexicographically first),
		// b is ready with free slot (exec 190s, tier 3). 235 <= 190 * 1.25 (237.5),
		// so BOTH are inside the eta_margin band. Residency tier MUST beat node ID.
		a := makePiOffer("a", 10, "fast", 4, api.ModelSleeping, 0)
		b := makePiOffer("b", 10, "fast", 4, api.ModelReady, 0)
		w := Want{
			Run: "r1", Task: "t1", Attempt: "r1-1",
			Declared: now, Created: now,
			Harness: "pi", Model: "local/m",
			Res: res(1, 1024), MaxParallel: 8,
			WorkloadClass: "code_leaf", TimeoutClass: "medium",
		}
		opts := PlaceOptions{
			Policy: PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "rank_fit", MaxWaitSeconds: 45, ETAMargin: 1.25}},
			Now:    now,
			Since:  now.Add(-time.Hour),
		}
		p := PlaceWithOptions([]Want{w}, nil, []Offer{a, b}, nil, nil, opts)
		if len(p.Placed) != 1 || p.Placed[0].Node != "b" {
			t.Fatalf("rank_fit must prefer ready node b over sleeping node a inside eta_margin, got %+v", p.Placed)
		}

		// Also verify ready-with-free-slot (tier 3) beats ready-unknown-busy (Busy=-1, tier 2)
		// at identical ETA even when tier-2 node has higher Priority.
		aUnknown := makePiOffer("a", 100, "fast", 4, api.ModelReady, -1)
		p2 := PlaceWithOptions([]Want{w}, nil, []Offer{aUnknown, b}, nil, nil, opts)
		if len(p2.Placed) != 1 || p2.Placed[0].Node != "b" {
			t.Fatalf("rank_fit must prefer ready free-slot tier-3 node b over Busy=-1 tier-2 node a, got %+v", p2.Placed)
		}
	})

	t.Run("fixture3_cooldown_probe_requires_verified_idle_ready_pi", func(t *testing.T) {
		w := Want{
			Run: "r1", Task: "t1", Attempt: "r1-1",
			Declared: now, Created: now,
			Harness: "pi", Model: "local/m",
			Res: res(1, 1024), MaxParallel: 8,
			WorkloadClass: "code_leaf", TimeoutClass: "long",
		}
		w.Res.TimeoutSeconds = 1500
		tel := &etaTelemetry{
			timeoutByKey: map[etaTimeoutKey]etaTimeoutStat{
				{node: "a", harness: "pi", model: "local/m", workloadClass: "code_leaf", timeoutClass: "long"}: {
					total: 4, timeouts: 3, distinctTimeoutRuns: 2,
					lastTimeoutAt: now.Add(-3 * time.Hour), // past 2h cooldown
				},
			},
		}
		opts := PlaceOptions{
			Policy:    PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "rank_fit", MaxWaitSeconds: 45, ETAMargin: 1.25}},
			Telemetry: tel,
			Now:       now,
			Since:     now.Add(-4 * time.Hour),
		}
		b := makePiOffer("b", 1, "fast", 4, api.ModelReady, 0)

		cases := []struct {
			name      string
			a         Offer
			wantNode  model.NodeID
			wantProbe bool
		}{
			{
				name:      "unknown_busy_blocks_probe",
				a:         makePiOffer("a", 10, "fast", 4, api.ModelReady, -1),
				wantNode:  "b",
				wantProbe: false,
			},
			{
				name:      "external_busy_blocks_probe",
				a:         makePiOffer("a", 10, "fast", 4, api.ModelReady, 1),
				wantNode:  "b",
				wantProbe: false,
			},
			{
				name: "queued_blocks_probe",
				a: func() Offer {
					o := makePiOffer("a", 10, "fast", 4, api.ModelReady, 0)
					o.Inference[0].Queued = 1
					return o
				}(),
				wantNode:  "b",
				wantProbe: false,
			},
			{
				name:      "sleeping_blocks_probe",
				a:         makePiOffer("a", 10, "fast", 4, api.ModelSleeping, 0),
				wantNode:  "b",
				wantProbe: false,
			},
			{
				name: "unprobed_pi_blocks_probe",
				a: func() Offer {
					o := makePiOffer("a", 10, "fast", 4, api.ModelReady, 0)
					o.Inference = nil
					return o
				}(),
				wantNode:  "b",
				wantProbe: false,
			},
			{
				name:      "ready_idle_allows_probe",
				a:         makePiOffer("a", 10, "fast", 4, api.ModelReady, 0),
				wantNode:  "a",
				wantProbe: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := PlaceWithOptions([]Want{w}, nil, []Offer{tc.a, b}, nil, nil, opts)
				if len(p.Placed) != 1 || p.Placed[0].Node != tc.wantNode {
					t.Fatalf("%s: placed on %+v, want %s", tc.name, p.Placed, tc.wantNode)
				}
				sc := scoreCandidateETA(w, candidate{node: tc.a, concrete: "local/m"}, newLoad(nil), opts, map[nodeModel]bool{})
				if sc.probed != tc.wantProbe {
					t.Fatalf("%s: probed=%v, want %v (penalty=%.1f)", tc.name, sc.probed, tc.wantProbe, sc.penaltyS)
				}
			})
		}
	})

	t.Run("fixture4_shadow_wait_records_fit_count_and_shadow_fit_separately", func(t *testing.T) {
		// nodeA is full (1 busy blocker, 20s left, fast 100s) -> online but NOT fit!
		// nodeB (400s) and backup (450s) fit -> FitCount MUST be 2 (not 3).
		nodeA := makePiOffer("node-a", 10, "very_fast", 1, api.ModelReady, 1)
		nodeB := makePiOffer("node-b", 5, "slow", 2, api.ModelReady, 0)
		backup := makePiOffer("backup", 1, "slow", 2, api.ModelReady, 0)
		tel := &etaTelemetry{
			perfByWorkload: map[etaPerfKey]etaPerfStat{
				{nodeKey: "node-a", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 8, medianWallS: 100},
				{nodeKey: "node-b", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 8, medianWallS: 400},
				{nodeKey: "backup", harness: "pi", model: "local/m", workloadClass: "code_leaf"}: {samples: 8, medianWallS: 450},
			},
		}
		blocker := Holding{
			Run: "r0", Attempt: "r0-1", Node: "node-a", Harness: "pi", Model: "local/m",
			Res: res(1, 1024), Started: now.Add(-80 * time.Second), WorkloadClass: "code_leaf",
		}
		w := Want{
			Run: "r1", Task: "t1", Attempt: "r1-1",
			Declared: now.Add(-5 * time.Second), Created: now.Add(-5 * time.Second),
			Harness: "pi", Model: "local/m", Res: res(1, 1024), MaxParallel: 8,
			WorkloadClass: "code_leaf", TimeoutClass: "medium",
		}
		shadowOpts := PlaceOptions{
			Policy:    PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "shadow", MaxWaitSeconds: 45, ETAMargin: 1.25}},
			Telemetry: tel,
			Now:       now,
			Since:     now.Add(-time.Hour),
		}
		pShadow := PlaceWithOptions([]Want{w}, []Holding{blocker}, []Offer{nodeA, nodeB, backup}, nil, nil, shadowOpts)
		if len(pShadow.Placed) != 1 || pShadow.Placed[0].Node != "node-b" {
			t.Fatalf("shadow must place immediately on node-b, got %+v", pShadow.Placed)
		}
		ev := pShadow.Placed[0].Evidence
		if ev == nil {
			t.Fatal("expected placement evidence")
		}
		if ev.FitCount != 2 {
			t.Fatalf("FitCount = %d, want 2 (only nodeB + backup fit, nodeA is busy)", ev.FitCount)
		}
		if ev.ShadowAction != "wait" || ev.ShadowNode != "node-a" {
			t.Fatalf("expected ShadowAction=wait targeting nodeA, got action=%q node=%q", ev.ShadowAction, ev.ShadowNode)
		}
		if ev.ShadowFitNode != "node-b" || ev.ShadowFitModel != "local/m" || ev.ShadowFitS <= 0 {
			t.Fatalf("expected independent ShadowFitNode=node-b even when ShadowAction=wait, got %+v", ev)
		}

		// In rank_fit mode, evaluateETA short-circuits before wait simulation:
		// places immediately on node-b with shouldWait=false and ShadowAction="place".
		rankOpts := shadowOpts
		rankOpts.Policy.Scheduler.Mode = "rank_fit"
		pRank := PlaceWithOptions([]Want{w}, []Holding{blocker}, []Offer{nodeA, nodeB, backup}, nil, nil, rankOpts)
		if len(pRank.Placed) != 1 || pRank.Placed[0].Node != "node-b" {
			t.Fatalf("rank_fit must place immediately without waiting, got %+v", pRank.Placed)
		}
		if pRank.Placed[0].Evidence.ShadowAction != "place" || pRank.Placed[0].Evidence.ShadowFitNode != "node-b" {
			t.Fatalf("expected rank_fit ShadowAction=place, got %+v", pRank.Placed[0].Evidence)
		}
	})

	t.Run("fixture5_calibrated_only_model_preference_crossing", func(t *testing.T) {
		// Role specifies models = ["local/preferred", "local/fast-fallback"].
		// local/preferred is cold "medium" (310s), local/fast-fallback is cold "very_fast" (130s).
		// Both are ready (tier 3).
		n1 := makeMultiModelPiOffer("node-a", 10, 4, 65536,
			[]string{"local/preferred"},
			map[string]string{"local/preferred": "medium"},
			nil,
			[]api.InferenceModel{{Model: "local/preferred", State: api.ModelReady, Slots: 4, Busy: 0}},
		)
		n2 := makeMultiModelPiOffer("node-b", 10, 4, 65536,
			[]string{"local/fast-fallback"},
			map[string]string{"local/fast-fallback": "very_fast"},
			nil,
			[]api.InferenceModel{{Model: "local/fast-fallback", State: api.ModelReady, Slots: 4, Busy: 0}},
		)
		w := Want{
			Run: "r1", Task: "t1", Attempt: "r1-1",
			Declared: now, Created: now,
			Harness: "pi", Models: []string{"local/preferred", "local/fast-fallback"},
			Res: res(1, 1024), MaxParallel: 8,
			WorkloadClass: "code_leaf", TimeoutClass: "medium",
		}
		opts := PlaceOptions{
			Policy: PolicySnapshot{Scheduler: api.SchedulerPolicy{Mode: "rank_fit", MaxWaitSeconds: 45, ETAMargin: 1.25}},
			Now:    now,
			Since:  now.Add(-time.Hour),
		}

		// 1. Uncalibrated: cold speed_tier alone MUST NOT let rank-1 fast-fallback
		// eject rank-0 preferred!
		pUncal := PlaceWithOptions([]Want{w}, nil, []Offer{n1, n2}, nil, nil, opts)
		if len(pUncal.Placed) != 1 || pUncal.Placed[0].Node != "node-a" || pUncal.Placed[0].Model != "local/preferred" {
			t.Fatalf("uncalibrated cold speed prior must NOT cross models[] rank; got %+v", pUncal.Placed)
		}

		// 2. Partially calibrated (only fallback calibrated): STILL must not cross!
		optsOneSide := opts
		optsOneSide.Telemetry = &etaTelemetry{
			perfByWorkload: map[etaPerfKey]etaPerfStat{
				{nodeKey: "node-b", harness: "pi", model: "local/fast-fallback", workloadClass: "code_leaf"}: {samples: 6, medianWallS: 90},
			},
		}
		pHalf := PlaceWithOptions([]Want{w}, nil, []Offer{n1, n2}, nil, nil, optsOneSide)
		if len(pHalf.Placed) != 1 || pHalf.Placed[0].Node != "node-a" {
			t.Fatalf("one-sided calibration must NOT cross models[] rank; got %+v", pHalf.Placed)
		}

		// 3. Comparable calibrated evidence on BOTH ranks (350s vs 90s): crossing IS allowed!
		optsBoth := opts
		optsBoth.Telemetry = &etaTelemetry{
			perfByWorkload: map[etaPerfKey]etaPerfStat{
				{nodeKey: "node-a", harness: "pi", model: "local/preferred", workloadClass: "code_leaf"}:     {samples: 6, medianWallS: 350},
				{nodeKey: "node-b", harness: "pi", model: "local/fast-fallback", workloadClass: "code_leaf"}: {samples: 6, medianWallS: 90},
			},
		}
		pBoth := PlaceWithOptions([]Want{w}, nil, []Offer{n1, n2}, nil, nil, optsBoth)
		if len(pBoth.Placed) != 1 || pBoth.Placed[0].Node != "node-b" || pBoth.Placed[0].Model != "local/fast-fallback" {
			t.Fatalf("comparable calibrated evidence should allow faster fallback to win, got %+v", pBoth.Placed)
		}

		// 4. Active empirical timeout penalty on uncalibrated rank-0 allows failing over
		// to healthy rank-1 fallback.
		optsPen := opts
		wPen := w
		wPen.Res.TimeoutSeconds = 1500
		wPen.TimeoutClass = "long"
		optsPen.Telemetry = &etaTelemetry{
			timeoutByKey: map[etaTimeoutKey]etaTimeoutStat{
				{node: "node-a", harness: "pi", model: "local/preferred", workloadClass: "code_leaf", timeoutClass: "long"}: {
					total: 4, timeouts: 3, distinctTimeoutRuns: 2,
					lastTimeoutAt: now.Add(-20 * time.Minute),
				},
			},
		}
		pPen := PlaceWithOptions([]Want{wPen}, nil, []Offer{n1, n2}, nil, nil, optsPen)
		if len(pPen.Placed) != 1 || pPen.Placed[0].Node != "node-b" {
			t.Fatalf("empirical timeout penalty on rank-0 should permit healthy fallback, got %+v", pPen.Placed)
		}
	})
}

// TestDepth3TwoWaitingParentsScheduling verifies resource accounting and GPU
// residency conflict rules when both a Depth-1 root manager and Depth-2 sub-lead
// are waiting on a Depth-3 leaf worker.
func TestDepth3TwoWaitingParentsScheduling(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	sharedTopo := map[string]api.ModelTopology{
		"local/model-a": {Slots: []string{"gpu0"}},
		"local/model-b": {Slots: []string{"gpu0"}},
	}
	inf := []api.InferenceModel{
		{Model: "local/model-a", State: api.ModelReady, Slots: 2, Busy: 0},
		{Model: "local/model-b", State: api.ModelReady, Slots: 2, Busy: 0},
	}

	rootWait := Holding{
		Run: "r1", Attempt: "r1-root-1", Node: "node-a", Harness: "pi", Model: "local/model-a",
		Res: res(2, 2048), Waiting: true,
	}
	subLeadWait := Holding{
		Run: "r1", Attempt: "r1-sub-1", Node: "node-a", Harness: "pi", Model: "local/model-a",
		Res: res(2, 2048), Waiting: true,
	}
	leafWant := Want{
		Run: "r1", Task: "leaf", Attempt: "r1-leaf-1",
		Declared: now, Created: now,
		Harness: "pi", Model: "local/model-a",
		Res: res(2, 2048), MaxParallel: 1, // Waiting parents do NOT consume MaxParallel or CPU/slot!
	}

	t.Run("sufficient_memory_places_leaf", func(t *testing.T) {
		node := makeMultiModelPiOffer("node-a", 10, 1, 8192, []string{"local/model-a", "local/model-b"}, nil, sharedTopo, inf)
		p := Place([]Want{leafWant}, []Holding{rootWait, subLeadWait}, []Offer{node}, nil)
		if len(p.Placed) != 1 || p.Placed[0].Node != "node-a" {
			t.Fatalf("depth-3 leaf should place with 2 waiting parents and sufficient RAM (6144 <= 8192), got placed=%+v missed=%+v", p.Placed, p.Missed)
		}
	})

	t.Run("insufficient_memory_starves_cleanly", func(t *testing.T) {
		// Node has 5120 MiB: two waiting parents reserve 4096 MiB, leaving 1024 MiB < 2048 MiB.
		// Nothing executing will free RAM -> Starved must be true!
		node := makeMultiModelPiOffer("node-a", 10, 1, 5120, []string{"local/model-a", "local/model-b"}, nil, sharedTopo, inf)
		p := Place([]Want{leafWant}, []Holding{rootWait, subLeadWait}, []Offer{node}, nil)
		if len(p.Placed) != 0 {
			t.Fatalf("expected leaf not to place when RAM exhausted, got %+v", p.Placed)
		}
		m, ok := p.Missed[leafWant.Attempt]
		if !ok || !m.Starved {
			t.Fatalf("expected Starved=true when only waiting parents exhaust RAM, got %+v", m)
		}
	})

	t.Run("gpu_residency_conflict_blocks_displacing_model", func(t *testing.T) {
		// Waiting parents hold local/model-a on gpu0. A leaf wanting conflicting
		// local/model-b on gpu0 must be blocked from displacing model-a.
		node := makeMultiModelPiOffer("node-a", 10, 2, 16384, []string{"local/model-a", "local/model-b"}, nil, sharedTopo, inf)
		conflictLeaf := leafWant
		conflictLeaf.Attempt = "r1-leaf-b-1"
		conflictLeaf.Model = "local/model-b"
		p := Place([]Want{conflictLeaf}, []Holding{rootWait, subLeadWait}, []Offer{node}, nil)
		if len(p.Placed) != 0 {
			t.Fatalf("conflicting GPU model-b must not displace waiting parents' model-a, got %+v", p.Placed)
		}
		if _, ok := p.Missed[conflictLeaf.Attempt]; !ok {
			t.Fatalf("expected conflictLeaf to be recorded as missed")
		}
	})
}

// TestETAReplaySnapshotDB is an optional offline audit against a copied
// events.db snapshot (set SWARM_REPLAY_DB=/path/to/copy.db). It strictly opens
// bbolt read-only so it never mutates live state.
func TestETAReplaySnapshotDB(t *testing.T) {
	dbPath := os.Getenv("SWARM_REPLAY_DB")
	if dbPath == "" {
		t.Skip("set SWARM_REPLAY_DB=/path/to/snapshot.db to run read-only snapshot audit")
	}
	db, err := bolt.Open(dbPath, 0o400, &bolt.Options{ReadOnly: true, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("read-only bolt open %s: %v", dbPath, err)
	}
	defer db.Close()

	var (
		placements     []api.PlacementRecord
		runsLoaded     int
		runsSkipped    int
		obs            = newObsStore()
		loadedStates   []*runState
		multiFitCount  int
		disagreements  int
		shadowWaits    int
		explicitPins   int
		absErrors      []float64
		censoredCount  int
		evaluatedCount int
	)

	err = db.View(func(tx *bolt.Tx) error {
		if pb := tx.Bucket([]byte("_placements")); pb != nil {
			_ = pb.ForEach(func(_, v []byte) error {
				var rec api.PlacementRecord
				if json.Unmarshal(v, &rec) == nil {
					placements = append(placements, rec)
				}
				return nil
			})
		}
		return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
			if bytes.HasPrefix(name, []byte("_")) {
				return nil
			}
			eb := b.Bucket([]byte("events"))
			if eb == nil {
				return nil
			}
			var events []model.Event
			err := eb.ForEach(func(_, v []byte) error {
				var ev model.Event
				if err := json.Unmarshal(v, &ev); err != nil {
					return err
				}
				events = append(events, ev)
				return nil
			})
			if err != nil || len(events) == 0 {
				runsSkipped++
				return nil
			}
			run, err := model.Fold(events)
			if err != nil {
				runsSkipped++
				return nil
			}
			runsLoaded++
			loadedStates = append(loadedStates, &runState{id: run.ID, run: run, events: events})
			return nil
		})
	})
	if err != nil {
		t.Fatalf("read-only scan failed: %v", err)
	}

	obs.rebuild(loadedStates)
	byAttempt := make(map[model.AttemptID]*attemptObs, len(obs.order))
	for _, o := range obs.order {
		byAttempt[o.key.attempt] = o
	}

	for _, rec := range placements {
		if rec.ExplicitPin {
			explicitPins++
		}
		fitCount := rec.FitCount
		if fitCount == 0 {
			fitCount = 1
			for _, alt := range rec.Alternatives {
				if alt.Availability == "fits_now" || alt.Availability == "sleeping" {
					fitCount++
				}
			}
		}
		if fitCount >= 2 {
			multiFitCount++
		}
		if rec.ShadowAction == "wait" {
			shadowWaits++
		}
		if rec.ShadowNode != "" && rec.ShadowNode != rec.Node {
			disagreements++
		}
		if rec.ChosenPredictedS > 0 {
			if o := byAttempt[rec.Attempt]; o != nil {
				if o.outcome == model.OutcomeTimedOut {
					censoredCount++
				} else if o.outcome == model.OutcomeDone && o.wallS > 0 {
					evaluatedCount++
					absErrors = append(absErrors, math.Abs(o.wallS-rec.ChosenPredictedS))
				}
			}
		}
	}

	// Chronological walk-forward ETA error (no future leakage) over non-manager done/timed-out attempts.
	var chronoErrs []float64
	var chronoCensored int
	walkObs := newObsStore()
	for _, o := range obs.order {
		if o.scratch || o.canary || o.isManager {
			continue
		}
		if o.outcome == model.OutcomeTimedOut {
			chronoCensored++
		} else if o.outcome == model.OutcomeDone && !o.partial && o.wallS > 0 {
			tel := buildETATelemetry(walkObs)
			setupS, toolsS, prefillS, genRefS := coldDecomposedComponents(o.workloadClass)
			pred := setupS + toolsS + prefillS + genRefS
			if tel != nil {
				if stat, _ := tel.perfFor(o.node, o.harness, o.model, o.workloadClass); stat.samples > 0 && stat.medianWallS > 0 {
					alpha := float64(stat.samples) / (float64(stat.samples) + etaShrinkagePriorK)
					pred = alpha*stat.medianWallS + (1.0-alpha)*pred
				}
			}
			chronoErrs = append(chronoErrs, math.Abs(o.wallS-pred))
		}
		walkObs.upsert(o)
	}

	medianAE := 0.0
	if len(absErrors) > 0 {
		slices.Sort(absErrors)
		medianAE = percentileFloat(absErrors, 0.50)
	}
	chronoMedAE := 0.0
	if len(chronoErrs) > 0 {
		slices.Sort(chronoErrs)
		chronoMedAE = percentileFloat(chronoErrs, 0.50)
	}
	t.Logf("Replay audit (%s): runs=%d (skipped=%d) placements=%d multi_fit=%d explicit_pin=%d shadow_disagree=%d shadow_wait=%d | logged_eta_eval=%d (censored_to=%d, med_abs_err=%.1fs) | chrono_eval=%d (censored_to=%d, med_abs_err=%.1fs)",
		dbPath, runsLoaded, runsSkipped, len(placements), multiFitCount, explicitPins, disagreements, shadowWaits,
		evaluatedCount, censoredCount, medianAE, len(chronoErrs), chronoCensored, chronoMedAE)
}
