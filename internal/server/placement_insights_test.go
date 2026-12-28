package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func int64Ptr(v int64) *int64 { return &v }

func registerPiNode(t *testing.T, e *Engine, id model.NodeID, priority int, models []string, speedTiers map[string]string, topo map[string]api.ModelTopology, inf []api.InferenceModel) {
	t.Helper()
	info := api.NodeInfo{
		Protocol:        api.ProtocolVersion,
		Version:         "test",
		Epoch:           1,
		OS:              "linux",
		Arch:            "amd64",
		CPU:             16,
		MemoryMiB:       65536,
		CPUOvercommit:   2,
		MaxTasks:        8,
		Priority:        priority,
		ModelSpeedTiers: speedTiers,
		ModelTopology:   topo,
		Harnesses: map[string]api.HarnessStatus{
			"pi": {Installed: true, Ready: true, Models: models, MaxConcurrent: 8},
		},
	}
	if _, err := e.Register(id, info); err != nil {
		t.Fatalf("Register(%s): %v", id, err)
	}
	if _, err := e.Poll(context.Background(), id, api.PollRequest{Epoch: 1, Inference: inf}); err != nil {
		t.Fatalf("Poll(%s): %v", id, err)
	}
}

func TestWave3PlacementPersistenceViewAndPruning(t *testing.T) {
	st := newMemStore()
	clk := &clock{t: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)}
	cfg := Config{Retention: 24 * time.Hour}
	e, err := New(st, cfg, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Shutdown()

	registerPiNode(t, e, "node-a", 10, []string{"local/mistral"}, nil, nil, []api.InferenceModel{
		{Model: "local/mistral", State: api.ModelReady, Slots: 4, Busy: 0},
	})
	registerPiNode(t, e, "node-b", 1, []string{"local/mistral"}, nil, nil, []api.InferenceModel{
		{Model: "local/mistral", State: api.ModelReady, Slots: 2, Busy: 0},
	})

	spec := testSpec()
	spec.Goal = "placement evidence"
	spec.Workspace.Scratch = true
	runID, err := e.CreateRun(api.CreateRunRequest{
		Base: testBase(),
		Spec: spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Pin explicitly to node-b while node-a is ready & idle.
	if _, err := e.Declare(runID, Caller{}, api.DeclareRequest{
		Tasks: []api.TaskRequest{{
			ID:        "t1",
			Kind:      model.KindAgent,
			Harness:   "pi",
			Model:     "local/mistral",
			PromptSHA: model.Digest(strings.Repeat("a", 64)),
			Placement: model.Placement{Node: "node-b"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	rawView, _, err := e.View(context.Background(), runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var view api.RunView
	if err := json.Unmarshal(rawView, &view); err != nil {
		t.Fatal(err)
	}
	att := view.Run.Tasks["t1"].Current()
	if att == nil || att.Node != "node-b" {
		t.Fatalf("expected attempt placed on node-b, got %+v", att)
	}
	if view.Placements[att.ID] == "" || !strings.Contains(view.Placements[att.ID], "explicit pin") {
		t.Fatalf("expected RunView.Placements reason, got %q", view.Placements[att.ID])
	}
	rec, ok := e.PlacementRecord(att.ID)
	if !ok {
		t.Fatal("expected PlacementRecord persisted")
	}
	if rec.Reason != "explicit_pin" || !rec.ExplicitPin {
		t.Fatalf("unexpected placement record: %+v", rec)
	}
	// Because buildPlacementEvidence inspects unpinned alternatives, node-a must be recorded fits_now!
	foundNodeAFit := false
	for _, alt := range rec.Alternatives {
		if alt.Node == "node-a" && alt.Availability == "fits_now" {
			foundNodeAFit = true
		}
	}
	if !foundNodeAFit {
		t.Fatalf("expected node-a=fits_now in placement alternatives, got %+v", rec.Alternatives)
	}

	// Finish attempt, restart engine from same store, confirm restored placement record.
	if _, err := e.Records(att.ID, api.RecordsRequest{
		Node: "node-b", Epoch: 1,
		Records: []api.Record{
			{Seq: 1, Started: &model.AttemptStarted{Attempt: att.ID, StartTree: gh("start-tree")}},
			{Seq: 2, Finished: &model.AttemptFinished{
				Attempt: att.ID,
				Outcome: model.OutcomeDone,
				Metrics: model.Metrics{DurationMS: 10_000},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseRun(runID, Caller{}, api.CloseRunRequest{}); err != nil {
		t.Fatal(err)
	}

	e2, err := New(st, cfg, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Shutdown()
	if _, ok := e2.PlacementRecord(att.ID); !ok {
		t.Fatal("expected placement record restored across engine restart")
	}

	// Advance past retention and verify pruning cleans up _placements.
	clk.Advance(25 * time.Hour)
	e2.Tick()
	if _, ok := e2.PlacementRecord(att.ID); ok {
		t.Fatal("expected placement record evicted on retention prune")
	}
	stored, err := st.Placements()
	if err != nil || len(stored) != 0 {
		t.Fatalf("expected store _placements pruned, got %v (%v)", stored, err)
	}
}

func TestWave3SpeedTierCalibrationHysteresisAndIQR(t *testing.T) {
	makeEngine := func(ratesByRun map[model.RunID][]float64, configuredTier string, nodeOverride bool) *Engine {
		st := newMemStore()
		clk := &clock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
		cfg := Config{
			Retention: 168 * time.Hour,
			Models: map[string]api.ModelProfile{
				"pi:local/m": {QualityTier: "strong", SpeedTier: configuredTier, Billing: "local", CostTier: "free"},
			},
		}
		e, err := New(st, cfg, clk.Now)
		if err != nil {
			t.Fatal(err)
		}
		var nodeTiers map[string]string
		if nodeOverride {
			nodeTiers = map[string]string{"local/m": configuredTier}
		}
		registerPiNode(t, e, "node-a", 10, []string{"local/m"}, nodeTiers, nil, nil)

		seq := uint64(1)
		dayOffset := 0
		for rid, rates := range ratesByRun {
			dayOffset++
			for i, r := range rates {
				// Choose residual = 10s (agentS = 12s, toolS = 2s) and output = int64(r * 10).
				outTok := int64(r * 10)
				inTok := int64(500)
				fin := clk.Now().Add(-time.Duration(len(ratesByRun)-dayOffset+1) * time.Hour).Add(time.Duration(i) * time.Minute)
				obs := &attemptObs{
					key:                obsKey{run: rid, attempt: model.AttemptID(string(rid) + "-" + string(rune('a'+i)))},
					seq:                seq,
					finishedAt:         fin,
					startedAt:          fin.Add(-12 * time.Second),
					placedAt:           fin.Add(-12 * time.Second),
					node:               "node-a",
					harness:            "pi",
					model:              "local/m",
					effort:             "high",
					workloadClass:      "code_leaf",
					timeoutClass:       "medium",
					outcome:            model.OutcomeDone,
					wallS:              12,
					agentS:             12,
					hasAgentTiming:     true,
					toolS:              2,
					hasToolTiming:      true,
					toolTimingComplete: true,
					usage:              model.Usage{InputTokens: int64Ptr(inTok), OutputTokens: int64Ptr(outTok)},
					normUsage:          api.TokenUsage{InputTokens: inTok, OutputTokens: outTok},
				}
				seq++
				e.obs.upsert(obs)
			}
		}
		e.obs.sortOrder()
		return e
	}

	// 1. Inside 20% hysteresis band above 100 (median=115 < 120): MUST abstain.
	e1 := makeEngine(map[model.RunID][]float64{
		"r1": {112, 114, 116},
		"r2": {115, 117, 118},
	}, "medium", false)
	defer e1.Shutdown()
	ins1 := e1.Insights(7)
	for _, f := range ins1.Findings {
		if f.Category == "speed_tier_calibration" {
			t.Fatalf("expected hysteresis abstention at 115 tok/s (threshold 120), got %+v", f)
		}
	}

	// 2. Above 120 median (130), but IQR straddles 100 boundary (q25=90 < 100): MUST abstain.
	e2 := makeEngine(map[model.RunID][]float64{
		"r1": {80, 90, 130, 140},
		"r2": {85, 135, 145, 150},
	}, "medium", false)
	defer e2.Shutdown()
	ins2 := e2.Insights(7)
	for _, f := range ins2.Findings {
		if f.Category == "speed_tier_calibration" {
			t.Fatalf("expected IQR-straddling abstention, got %+v", f)
		}
	}

	// 3. Clean promotion across >=2 runs (median=135 >= 120, q25=125 >= 100), node override source!
	e3 := makeEngine(map[model.RunID][]float64{
		"r1": {125, 130, 135},
		"r2": {132, 140, 145},
	}, "medium", true)
	defer e3.Shutdown()
	ins3 := e3.Insights(7)
	var cal *api.InsightFinding
	for i := range ins3.Findings {
		if ins3.Findings[i].Category == "speed_tier_calibration" {
			cal = &ins3.Findings[i]
			break
		}
	}
	if cal == nil {
		t.Fatal("expected clean promotion speed_tier_calibration finding")
	}
	if cal.ConfigSource != "node" || !strings.Contains(cal.Recommendation, "[node.model.") {
		t.Fatalf("expected node config source attribution, got source=%q rec=%q", cal.ConfigSource, cal.Recommendation)
	}
	if cal.Severity == "high" {
		t.Fatalf("calibration must remain advisory (not high), got %q", cal.Severity)
	}

	// 4. Clean demotion below 80 (median=70 <= 80, q75=75 <= 100) from server source.
	e4 := makeEngine(map[model.RunID][]float64{
		"r1": {65, 70, 75},
		"r2": {68, 72, 74},
	}, "fast", false)
	defer e4.Shutdown()
	ins4 := e4.Insights(7)
	foundDemote := false
	for _, f := range ins4.Findings {
		if f.Category == "speed_tier_calibration" && f.ConfigSource == "server" && strings.Contains(f.Summary, `"fast" → "medium"`) {
			foundDemote = true
		}
	}
	if !foundDemote {
		t.Fatalf("expected server-sourced demotion fast->medium, got %+v", ins4.Findings)
	}
}

func TestWave3TimeoutIncidentRegressionCanaryIsolationAndFollowUp(t *testing.T) {
	st := newMemStore()
	clk := &clock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	e, err := New(st, Config{Retention: 168 * time.Hour}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Shutdown()

	now := clk.Now()
	// Single run (timeout-style): 2 concurrent 1500s NodeB Muse audit timeouts + 1.4s scratch canary timeout.
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r-timeout", attempt: "r-timeout-1"}, seq: 1,
		finishedAt: now.Add(-30 * time.Hour), node: "node-b", harness: "pi", model: "local/muse",
		stage: "audit", workloadClass: "review_ro", timeoutClass: "long",
		outcome: model.OutcomeTimedOut, failureCode: model.FailTimeout, wallS: 1500,
	})
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r-timeout", attempt: "r-timeout-2"}, seq: 2,
		finishedAt: now.Add(-30 * time.Hour), node: "node-b", harness: "pi", model: "local/muse",
		stage: "audit", workloadClass: "review_ro", timeoutClass: "long",
		outcome: model.OutcomeTimedOut, failureCode: model.FailTimeout, wallS: 1500,
	})
	// 1.4s scratch canary on a different run MUST NOT trigger timeout_regression!
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r-canary", attempt: "r-canary-1"}, seq: 1,
		finishedAt: now.Add(-2 * time.Hour), node: "node-b", harness: "pi", model: "local/muse",
		stage: "audit", workloadClass: "review_ro", timeoutClass: "long",
		scratch: true, canary: true,
		outcome: model.OutcomeTimedOut, failureCode: model.FailTimeout, wallS: 1.4,
	})
	e.obs.sortOrder()

	ins := e.Insights(7)
	foundIncident := false
	for _, f := range ins.Findings {
		if f.Category == "timeout_incident" && f.Severity == "high" && f.EvidenceAttempts == 2 {
			foundIncident = true
			if f.FollowUpStatus != "insufficient_followup" {
				t.Fatalf("expected insufficient_followup (>24h ago, 0 clean follow-ups), got %q", f.FollowUpStatus)
			}
		}
		if f.Category == "timeout_regression" {
			t.Fatalf("1.4s scratch canary must NOT trigger multi-run timeout_regression: %+v", f)
		}
	}
	if !foundIncident {
		t.Fatalf("expected high-severity timeout_incident from 2 timeouts in 1 run, got %+v", ins.Findings)
	}
	if len(ins.Alerts) != 1 || ins.Alerts[0].Category != "timeout_incident" {
		t.Fatalf("expected timeout_incident surfaced in Alerts, got %+v", ins.Alerts)
	}

	// Add a second independent non-canary run that also times out -> triggers persisting + timeout_regression!
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r-run2", attempt: "r-run2-1"}, seq: 1,
		finishedAt: now.Add(-6 * time.Hour), node: "node-b", harness: "pi", model: "local/muse",
		stage: "audit", workloadClass: "review_ro", timeoutClass: "long",
		outcome: model.OutcomeTimedOut, failureCode: model.FailTimeout, wallS: 1500,
	})
	e.obs.sortOrder()
	ins2 := e.Insights(7)
	var gotReg *api.InsightFinding
	for i := range ins2.Findings {
		if ins2.Findings[i].Category == "timeout_regression" {
			gotReg = &ins2.Findings[i]
		}
	}
	if gotReg == nil || gotReg.FollowUpStatus != "persisting" {
		t.Fatalf("expected persisting timeout_regression across 2 independent runs, got %+v", gotReg)
	}

	// Add a clean follow-up run -> follow_up_status transitions to "improved"!
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r-run3", attempt: "r-run3-1"}, seq: 1,
		finishedAt: now.Add(-1 * time.Hour), node: "node-b", harness: "pi", model: "local/muse",
		stage: "audit", workloadClass: "review_ro", timeoutClass: "long",
		outcome: model.OutcomeDone, wallS: 180,
	})
	e.obs.sortOrder()
	ins3 := e.Insights(7)
	for _, f := range ins3.Findings {
		if f.Category == "timeout_regression" && f.FollowUpStatus != "improved" {
			t.Fatalf("expected follow_up_status=improved after clean run, got %q", f.FollowUpStatus)
		}
	}
}

func TestWave3HygieneDriftHotspotsAndPinningHistorical(t *testing.T) {
	st := newMemStore()
	clk := &clock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	cfg := Config{
		Retention: 168 * time.Hour,
		Models: map[string]api.ModelProfile{
			"codex:gpt-x": {QualityTier: "frontier", SpeedTier: "fast", Billing: "metered", CostTier: "frontier", AsOf: "2026-08-01"},
		},
	}
	e, err := New(st, cfg, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Shutdown()

	registerPiNode(t, e, "node-a", 10, []string{"local/m"}, map[string]string{"local/m": "very_fast"}, map[string]api.ModelTopology{
		"local/m": {Unknown: true, Source: "ambiguous"},
	}, nil)
	registerPiNode(t, e, "node-b", 1, []string{"local/m"}, map[string]string{"local/m": "medium"}, nil, nil)

	// Open run with one ready held gate (stale >2h) and one CANCELLED held gate (must NOT alert).
	spec := testSpec()
	spec.Goal = "gates"
	spec.Workspace.Scratch = true
	runID, err := e.CreateRun(api.CreateRunRequest{
		Base: testBase(),
		Spec: spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Declare(runID, Caller{}, api.DeclareRequest{
		Tasks: []api.TaskRequest{
			{ID: "gate-live", Kind: model.KindAgent, Harness: "pi", Model: "local/m", Hold: true, PromptSHA: model.Digest(strings.Repeat("a", 64))},
			{ID: "gate-cancelled", Kind: model.KindAgent, Harness: "pi", Model: "local/m", Hold: true, PromptSHA: model.Digest(strings.Repeat("b", 64))},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Cancel(runID, Caller{}, "gate-cancelled", "no longer needed"); err != nil {
		t.Fatal(err)
	}
	clk.Advance(3 * time.Hour)
	now := clk.Now()
	if _, err := e.Poll(context.Background(), "node-a", api.PollRequest{Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Poll(context.Background(), "node-b", api.PollRequest{Epoch: 1}); err != nil {
		t.Fatal(err)
	}

	// Historical explicit pin onto node-b (no _placements record) while node-a had zero Swarm overlap.
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r-ddl7", attempt: "r-ddl7-1"}, seq: 1,
		placedAt: now.Add(-2 * time.Hour), startedAt: now.Add(-2 * time.Hour), finishedAt: now.Add(-110 * time.Minute),
		node: "node-b", harness: "pi", model: "local/m", workloadClass: "code_leaf",
		outcome: model.OutcomeDone, wallS: 600, explicitNodePin: true,
	})

	// Throughput drift: prior 6d (3 samples at 200 tok/s) vs recent 24h (3 samples at 80 tok/s = 60% drop).
	for i := range 3 {
		fin := now.Add(-time.Duration(48+i*6) * time.Hour)
		e.obs.upsert(&attemptObs{
			key: obsKey{run: "r-pri", attempt: model.AttemptID("r-pri-" + string(rune('1'+i)))}, seq: uint64(i + 1),
			finishedAt: fin, startedAt: fin.Add(-10 * time.Second), placedAt: fin.Add(-10 * time.Second),
			node: "node-a", harness: "pi", model: "local/m", effort: "high", workloadClass: "code_leaf",
			outcome: model.OutcomeDone, wallS: 10, agentS: 10, hasAgentTiming: true, toolS: 0, hasToolTiming: true, toolTimingComplete: true,
			usage: model.Usage{InputTokens: int64Ptr(100), OutputTokens: int64Ptr(2000)}, normUsage: api.TokenUsage{InputTokens: 100, OutputTokens: 2000},
		})
	}
	for i := range 3 {
		fin := now.Add(-time.Duration(1+i) * time.Hour)
		e.obs.upsert(&attemptObs{
			key: obsKey{run: "r-rec", attempt: model.AttemptID("r-rec-" + string(rune('1'+i)))}, seq: uint64(i + 1),
			finishedAt: fin, startedAt: fin.Add(-10 * time.Second), placedAt: fin.Add(-10 * time.Second),
			node: "node-a", harness: "pi", model: "local/m", effort: "high", workloadClass: "code_leaf",
			outcome: model.OutcomeDone, wallS: 10, agentS: 10, hasAgentTiming: true, toolS: 0, hasToolTiming: true, toolTimingComplete: true,
			usage: model.Usage{InputTokens: int64Ptr(100), OutputTokens: int64Ptr(800)}, normUsage: api.TokenUsage{InputTokens: 100, OutputTokens: 800},
			cause: model.CauseRetry, toolCalls: 10, toolErrors: 3,
		})
	}
	e.obs.sortOrder()

	ins := e.Insights(7)
	found := map[string]bool{}
	for _, f := range ins.Findings {
		found[f.ID] = true
		if strings.Contains(f.ID, "gate-cancelled") {
			t.Fatalf("cancelled gate must never be flagged as stale: %+v", f)
		}
		if f.Category == "pinning_opportunity" && !strings.Contains(f.Caveat, "non-Swarm external load") {
			t.Fatalf("historical pinning finding missing non-Swarm caveat: %+v", f)
		}
	}
	wantIDs := []string{
		"hygiene:unpriced_metered:codex:gpt-x",
		"hygiene:stale_as_of:codex:gpt-x",
		"hygiene:unknown_gpu_topology:node-a:local/m",
		"hygiene:stale_gate:" + string(runID) + ":gate-live",
		"pinning_opportunity:node-b:node-a:pi:local/m",
		"throughput_drift:node-a:pi:local/m:high:code_leaf",
		"retry_hotspot:infra:node-a:pi:local/m",
		"tool_error_hotspot:pi",
	}
	for _, id := range wantIDs {
		if !found[id] {
			t.Errorf("missing expected finding ID %q; got findings: %+v", id, ins.Findings)
		}
	}
	if len(ins.Alerts) > maxInsightsAlerts {
		t.Fatalf("alerts exceeded cap %d: got %d", maxInsightsAlerts, len(ins.Alerts))
	}
}

func TestWave3HealthyFleetHasZeroAlerts(t *testing.T) {
	st := newMemStore()
	clk := &clock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	e, err := New(st, Config{Retention: 168 * time.Hour}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Shutdown()
	ins := e.Insights(7)
	if len(ins.Alerts) != 0 {
		t.Fatalf("expected zero alerts on healthy fleet, got %+v", ins.Alerts)
	}
}

func TestWave3PinningRespectsCloudNonOverlapAndNeverSuggestsSlowerNode(t *testing.T) {
	st := newMemStore()
	clk := &clock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	e, err := New(st, Config{Retention: 168 * time.Hour}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Shutdown()

	registerPiNode(t, e, "node-a", 10, []string{"local/m"}, map[string]string{"local/m": "very_fast"}, nil, nil)
	registerPiNode(t, e, "node-b", 0, []string{"local/m"}, map[string]string{"local/m": "medium"}, nil, nil)

	now := clk.Now()
	// 1. Pinned to slower node-b while node-a ONLY runs a cloud agy task -> MUST flag pinning_opportunity(node-b -> node-a)!
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r1", attempt: "r1-1"}, seq: 1,
		placedAt: now.Add(-30 * time.Minute), startedAt: now.Add(-30 * time.Minute), finishedAt: now.Add(-20 * time.Minute),
		node: "node-a", harness: "agy", model: "gemini-helium-high",
		outcome: model.OutcomeDone, wallS: 600,
	})
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r1", attempt: "r1-2"}, seq: 2,
		placedAt: now.Add(-29 * time.Minute), startedAt: now.Add(-29 * time.Minute), finishedAt: now.Add(-21 * time.Minute),
		node: "node-b", harness: "pi", model: "local/m",
		outcome: model.OutcomeDone, wallS: 480, explicitNodePin: true,
	})
	// 2. Pinned to FASTER node-a with a 20s timeout while slower node-b is idle -> MUST NOT suggest moving to slower node-b!
	e.obs.upsert(&attemptObs{
		key: obsKey{run: "r2", attempt: "r2-1"}, seq: 1,
		placedAt: now.Add(-10 * time.Minute), startedAt: now.Add(-10 * time.Minute), finishedAt: now.Add(-10*time.Minute + 20*time.Second),
		node: "node-a", harness: "pi", model: "local/m",
		outcome: model.OutcomeTimedOut, failureCode: model.FailTimeout, wallS: 20, explicitNodePin: true,
	})
	e.obs.sortOrder()

	ins := e.Insights(7)
	foundGood := false
	for _, f := range ins.Findings {
		if f.ID == "pinning_opportunity:node-b:node-a:pi:local/m" {
			foundGood = true
		}
		if f.ID == "pinning_opportunity:node-a:node-b:pi:local/m" {
			t.Fatalf("must never recommend moving from faster node-a onto slower node-b: %+v", f)
		}
	}
	if !foundGood {
		t.Fatalf("expected pinning_opportunity(node-b->node-a) when node-a only ran cloud agy, got %+v", ins.Findings)
	}
}
