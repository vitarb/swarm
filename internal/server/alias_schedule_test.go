package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func piAliasNode(id model.NodeID, priority, maxTasks int, models []string, aliases map[string]string) Offer {
	return with(offer(id, 16, 32768, maxTasks), func(o *Offer) {
		o.Info.Priority = priority
		o.Info.Harnesses["pi"] = api.HarnessStatus{
			Installed: true, Ready: true, Models: models, Aliases: aliases,
		}
	})
}

func TestPlaceAliasesPriorityAndResidency(t *testing.T) {
	gpuA := piAliasNode("gpu-a", 10, 4,
		[]string{"qwen4-local/qwen4-35b-mxfp8"},
		map[string]string{"qwen4": "qwen4-local/qwen4-35b-mxfp8"},
	)
	gpuB := piAliasNode("gpu-b", 0, 2,
		[]string{"qwen4-local/qwen4-35b"},
		map[string]string{"qwen4": "qwen4-local/qwen4-35b"},
	)

	// 1. Both warm: higher priority packs gpuA (1..4) before overflowing to gpuB (5..6),
	//    and each placement records that node's concrete model selector.
	gpuA.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 16, Busy: 0}}
	gpuB.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b", State: api.ModelReady, Slots: 4, Busy: 0}}

	wants := make([]Want, 6)
	for i := range 6 {
		wants[i] = modelWant(model.AttemptID(string('a'+byte(i))), "qwen4")
	}
	plan := Place(wants, nil, []Offer{gpuB, gpuA}, nil)
	if len(plan.Placed) != 6 {
		t.Fatalf("placed %d, missed %+v", len(plan.Placed), plan.Missed)
	}
	for i := range 4 {
		p := plan.Placed[i]
		if p.Node != "gpu-a" || p.Model != "qwen4-local/qwen4-35b-mxfp8" {
			t.Errorf("placement %d = %+v, want gpuA + mxfp8", i, p)
		}
	}
	for i := 4; i < 6; i++ {
		p := plan.Placed[i]
		if p.Node != "gpu-b" || p.Model != "qwen4-local/qwen4-35b" {
			t.Errorf("placement %d = %+v, want gpuB + q4", i, p)
		}
	}

	// 2. Residency beats priority: warm gpuB beats sleeping gpuA.
	gpuA.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelSleeping}}
	gpuB.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b", State: api.ModelReady, Slots: 4, Busy: 0}}
	pWarm := Place([]Want{modelWant("w1", "qwen4")}, nil, []Offer{gpuA, gpuB}, nil)
	if len(pWarm.Placed) != 1 || pWarm.Placed[0].Node != "gpu-b" {
		t.Fatalf("warm secondary should beat sleeping primary: %+v", pWarm)
	}

	// 3. Ready (even unpolled llama.cpp Busy == -1) beats sleeping.
	gpuA.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 4, Busy: -1}}
	gpuB.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b", State: api.ModelSleeping}}
	pUnpolled := Place([]Want{modelWant("w2", "qwen4")}, nil, []Offer{gpuB, gpuA}, nil)
	if len(pUnpolled.Placed) != 1 || pUnpolled.Placed[0].Node != "gpu-a" {
		t.Fatalf("ready Busy=-1 should beat sleeping: %+v", pUnpolled)
	}

	// 4. Broken alias target (not in Models) never matches and is excluded from modelReason aliases.
	broken := piAliasNode("broken", 100, 4,
		[]string{"qwen4-local/qwen4-35b"},
		map[string]string{"qwen4": "qwen4-local/typo"},
	)
	pBroken := Place([]Want{modelWant("w3", "qwen4")}, nil, []Offer{broken}, nil)
	if len(pBroken.Placed) != 0 {
		t.Fatalf("broken alias unexpectedly placed: %+v", pBroken.Placed)
	}
	if strings.Contains(pBroken.Missed["w3"].Reason, "aliases:") {
		t.Fatalf("broken alias leaked into refusal reason: %q", pBroken.Missed["w3"].Reason)
	}
}

func TestPlaceModelOfflineGatingAndStarvation(t *testing.T) {
	gpuA := piAliasNode("gpu-a", 10, 1,
		[]string{"qwen4-local/qwen4-35b-mxfp8"},
		map[string]string{"qwen4": "qwen4-local/qwen4-35b-mxfp8"},
	)
	gpuB := piAliasNode("gpu-b", 0, 2,
		[]string{"qwen4-local/qwen4-35b"},
		map[string]string{"qwen4": "qwen4-local/qwen4-35b"},
	)

	// 1. gpuA is ready (1 slot), gpuB is offline: second task queues on gpuA (not starved)
	//    instead of crashing on gpuB's closed port.
	gpuA.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 4, Busy: 0}}
	gpuB.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b", State: api.ModelOffline}}
	plan := Place([]Want{modelWant("w1", "qwen4"), modelWant("w2", "qwen4")}, nil, []Offer{gpuA, gpuB}, nil)
	if len(plan.Placed) != 1 || plan.Placed[0].Node != "gpu-a" {
		t.Fatalf("expected only w1 on gpuA, got placed=%+v missed=%+v", plan.Placed, plan.Missed)
	}
	m2 := plan.Missed["w2"]
	if m2.Starved {
		t.Fatalf("w2 should wait for busy gpuA, not starve: %+v", m2)
	}
	if !strings.Contains(m2.Reason, "model offline on gpu-b") {
		t.Fatalf("unexpected miss reason: %q", m2.Reason)
	}

	// 2. Both nodes offline: starved immediately even if one offline node runs another task.
	gpuA.Inference = []api.InferenceModel{{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelOffline}}
	planOff := Place(
		[]Want{modelWant("w3", "qwen4")},
		[]Holding{hold("unrelated", "gpu-a", 1, 1024)},
		[]Offer{gpuA, gpuB},
		nil,
	)
	if len(planOff.Placed) != 0 {
		t.Fatalf("offline nodes should not accept placement: %+v", planOff.Placed)
	}
	m3 := planOff.Missed["w3"]
	if !m3.Starved || !strings.Contains(m3.Reason, "is offline on gpu-a, gpu-b") {
		t.Fatalf("expected starved offline reason, got %+v", m3)
	}
}

func TestPlaceSharedConcreteModelLimitAcrossAliasAndExact(t *testing.T) {
	const concrete = "deepseek-local/deepseek-v4.1-flash-1214"
	gpuA := piAliasNode("gpu-a", 10, 4,
		[]string{concrete},
		map[string]string{"deepseek": concrete},
	)
	gpuA.Info.ModelLimits = map[string]int{concrete: 1}
	gpuA.Inference = []api.InferenceModel{{Model: concrete, State: api.ModelReady, Slots: 2, Busy: 0}}

	// Exact request and alias request resolve to the same concrete selector and
	// must share the single max_concurrent = 1 cap.
	plan := Place(
		[]Want{modelWant("exact", concrete), modelWant("aliased", "deepseek")},
		nil,
		[]Offer{gpuA},
		nil,
	)
	if len(plan.Placed) != 1 || plan.Placed[0].Attempt != "exact" {
		t.Fatalf("expected only exact placed, got placed=%+v missed=%+v", plan.Placed, plan.Missed)
	}
	m := plan.Missed["aliased"]
	if m.Starved || !strings.Contains(m.Reason, "max_concurrent = 1") {
		t.Fatalf("expected model-cap wait on aliased task, got %+v", m)
	}
}

func TestEngineAliasAssignmentHoldingsAndStats(t *testing.T) {
	h := newHarness(t)
	gpuAInfo := piAliasNode("gpu-a", 10, 1,
		[]string{"qwen4-local/qwen4-35b-mxfp8"},
		map[string]string{"qwen4": "qwen4-local/qwen4-35b-mxfp8"},
	).Info
	gpuBInfo := piAliasNode("gpu-b", 0, 1,
		[]string{"qwen4-local/qwen4-35b"},
		map[string]string{"qwen4": "qwen4-local/qwen4-35b"},
	).Info
	nGpuA := h.node("gpu-a", gpuAInfo)
	nGpuB := h.node("gpu-b", gpuBInfo)

	run := h.run(testSpec())
	req1, req2 := agentReq("w1"), agentReq("w2")
	req1.Harness, req1.Model = "pi", "qwen4"
	req2.Harness, req2.Model = "pi", "qwen4"
	h.declare(run, Caller{}, req1, req2)

	// Poll both nodes and confirm Assignment.Task.Model carries concrete local selector.
	p1 := nGpuA.poll()
	p2 := nGpuB.poll()
	if len(p1.Assignments) != 1 || p1.Assignments[0].Task.Model != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("gpuA assignment = %+v", p1.Assignments)
	}
	if len(p2.Assignments) != 1 || p2.Assignments[0].Task.Model != "qwen4-local/qwen4-35b" {
		t.Fatalf("gpuB assignment = %+v", p2.Assignments)
	}

	// ActiveModels on Nodes() reflects the concrete resolved models with locality.
	nodes := h.e.Nodes()
	byID := map[model.NodeID]api.NodeView{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	wantA := []api.ActiveModel{{Harness: "pi", Model: "qwen4-local/qwen4-35b-mxfp8", Locality: api.LocalityLocal, Count: 1}}
	if !slices.Equal(byID["gpu-a"].ActiveModels, wantA) {
		t.Fatalf("gpuA active_models = %+v, want %+v", byID["gpu-a"].ActiveModels, wantA)
	}
	wantB := []api.ActiveModel{{Harness: "pi", Model: "qwen4-local/qwen4-35b", Locality: api.LocalityLocal, Count: 1}}
	if !slices.Equal(byID["gpu-b"].ActiveModels, wantB) {
		t.Fatalf("gpuB active_models = %+v, want %+v", byID["gpu-b"].ActiveModels, wantB)
	}

	// Finish both attempts and confirm Stats separates concrete models honestly.
	for _, pair := range []struct {
		node *fakeNode
		aid  model.AttemptID
	}{
		{nGpuA, p1.Assignments[0].Attempt},
		{nGpuB, p2.Assignments[0].Attempt},
	} {
		pair.node.start(pair.aid)
		pair.node.record(pair.aid, api.Record{
			Finished: &model.AttemptFinished{
				Attempt: pair.aid,
				Outcome: model.OutcomeDone,
				Metrics: model.Metrics{DurationMS: 5000},
			},
		})
	}
	stats := h.e.Stats("", time.Time{})
	seenModels := map[string]int{}
	for _, row := range stats.Rows {
		seenModels[row.Model] = row.Done
		if row.Tier != "local" || row.FirstAttempts != 1 || row.FirstDone != 1 {
			t.Fatalf("unexpected stats row tier/first-pass: %+v", row)
		}
	}
	if seenModels["qwen4-local/qwen4-35b-mxfp8"] != 1 || seenModels["qwen4-local/qwen4-35b"] != 1 {
		t.Fatalf("stats did not separate concrete models: %+v", stats.Rows)
	}
}

func TestPlaceModelFallbackResidencyAndSpill(t *testing.T) {
	gpuA := piAliasNode("gpu-a", 10, 2,
		[]string{"mistral5-local/mistral5-nano", "qwen4-local/qwen4-35b-mxfp8"},
		map[string]string{
			"mistral": "mistral5-local/mistral5-nano",
			"qwen4":   "qwen4-local/qwen4-35b-mxfp8",
		},
	)
	gpuB := piAliasNode("gpu-b", 0, 2,
		[]string{"qwen4-local/qwen4-35b"},
		map[string]string{
			"qwen4": "qwen4-local/qwen4-35b",
		},
	)
	multiWant := func(id model.AttemptID) Want {
		w := want(id, 1, 1024)
		w.Harness = "pi"
		w.Models = []string{"mistral", "qwen4"}
		return w
	}

	// 1. Single-GPU swap resilience: mistral offline on gpu-a, qwen4 ready on gpu-a -> picks gpu-a+qwen4 instead of starving.
	gpuA.Inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelOffline},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 16, Busy: 0},
	}
	gpuB.Inference = []api.InferenceModel{
		{Model: "qwen4-local/qwen4-35b", State: api.ModelOffline},
	}
	pSwap := Place([]Want{multiWant("a1")}, nil, []Offer{gpuA, gpuB}, nil)
	if len(pSwap.Placed) != 1 || pSwap.Placed[0].Node != "gpu-a" || pSwap.Placed[0].Model != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("GPU swap fallback failed: placed=%+v missed=%+v", pSwap.Placed, pSwap.Missed)
	}

	// 2. Preference + cross-node spill: gpu-a ready with mistral (max_tasks=2), gpu-b ready with qwen4 (max_tasks=2).
	//    First 2 tasks land on gpu-a+mistral (rank 0); tasks 3..4 spill to gpu-b+qwen4 (rank 1).
	gpuA.Inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Busy: 0},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelOffline},
	}
	gpuB.Inference = []api.InferenceModel{
		{Model: "qwen4-local/qwen4-35b", State: api.ModelReady, Slots: 4, Busy: 0},
	}
	pSpill := Place([]Want{multiWant("w1"), multiWant("w2"), multiWant("w3"), multiWant("w4")}, nil, []Offer{gpuB, gpuA}, nil)
	if len(pSpill.Placed) != 4 {
		t.Fatalf("spill placed %d, missed %+v", len(pSpill.Placed), pSpill.Missed)
	}
	for i := range 2 {
		if pSpill.Placed[i].Node != "gpu-a" || pSpill.Placed[i].Model != "mistral5-local/mistral5-nano" {
			t.Errorf("placement %d = %+v, want gpu-a+mistral", i, pSpill.Placed[i])
		}
	}
	for i := 2; i < 4; i++ {
		if pSpill.Placed[i].Node != "gpu-b" || pSpill.Placed[i].Model != "qwen4-local/qwen4-35b" {
			t.Errorf("placement %d = %+v, want gpu-b+qwen4", i, pSpill.Placed[i])
		}
	}

	// 3. Warm residency beats sleeping higher-rank candidate.
	gpuA.Inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelSleeping},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelOffline},
	}
	pWarm := Place([]Want{multiWant("w5")}, nil, []Offer{gpuA, gpuB}, nil)
	if len(pWarm.Placed) != 1 || pWarm.Placed[0].Node != "gpu-b" || pWarm.Placed[0].Model != "qwen4-local/qwen4-35b" {
		t.Fatalf("warm gpu-b should beat sleeping gpu-a: placed=%+v missed=%+v", pWarm.Placed, pWarm.Missed)
	}

	// 4. All candidates offline -> starved with clear multi-model message.
	gpuA.Inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelOffline},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelOffline},
	}
	gpuB.Inference = []api.InferenceModel{
		{Model: "qwen4-local/qwen4-35b", State: api.ModelOffline},
	}
	pOff := Place([]Want{multiWant("w6")}, nil, []Offer{gpuA, gpuB}, nil)
	if len(pOff.Placed) != 0 || !pOff.Missed["w6"].Starved || !strings.Contains(pOff.Missed["w6"].Reason, "models [mistral, qwen4] are offline") {
		t.Fatalf("expected multi-model offline starvation, got placed=%+v missed=%+v", pOff.Placed, pOff.Missed)
	}
}

func TestEngineRoleModelsRetryEscalationAndStats(t *testing.T) {
	h := newHarness(t)
	nodeInfo := piAliasNode("gpu-a", 10, 4,
		[]string{"mistral5-local/mistral5-nano", "qwen4-local/qwen4-35b-mxfp8"},
		map[string]string{
			"mistral": "mistral5-local/mistral5-nano",
			"qwen4":   "qwen4-local/qwen4-35b-mxfp8",
		},
	).Info
	nodeInfo.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true}
	n := h.node("gpu-a", nodeInfo)
	inf := []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelOffline},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 16, Busy: 0},
	}
	pollInf := func() api.PollResponse {
		t.Helper()
		resp, err := h.e.Poll(t.Context(), "gpu-a", api.PollRequest{Epoch: nodeInfo.Epoch, Inference: inf})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// Report mistral offline and qwen4 ready so worker falls back to qwen4.
	pollInf()

	spec := testSpec()
	spec.Roles = map[string]model.RoleSpec{
		"worker":    {Harness: "pi", Models: []string{"mistral", "qwen4"}, Effort: "high"},
		"architect": {Harness: "codex", Model: "gpt-6.2-sol", Effort: "high"},
	}
	run := h.run(spec)

	req := agentReq("t1")
	req.Role = "worker"
	h.declare(run, Caller{}, req)

	p1 := pollInf()
	if len(p1.Assignments) != 1 || p1.Assignments[0].Task.Model != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("attempt 1 assignment = %+v, want qwen4 fallback", p1.Assignments)
	}
	a1 := p1.Assignments[0].Attempt
	n.start(a1)
	n.finish(a1, model.AttemptFinished{
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: model.FailExit, Message: "tests failed"},
	})

	// Retry escalating directly via role="architect" clears Models cleanly and runs on codex.
	archRole := "architect"
	if _, err := h.e.Retry(run, Caller{}, "t1", api.RetryRequest{
		ExpectedRev: h.task(run, "t1").SpecRev,
		Role:        &archRole,
	}); err != nil {
		t.Fatalf("retry with architect role: %v", err)
	}
	if tk := h.task(run, "t1"); tk.Spec.Harness != "codex" || tk.Spec.Model != "gpt-6.2-sol" || len(tk.Spec.Models) != 0 {
		t.Fatalf("retried spec = %+v", tk.Spec)
	}
	p2 := n.poll()
	if len(p2.Assignments) != 1 || p2.Assignments[0].Task.Harness != "codex" || p2.Assignments[0].Task.Model != "gpt-6.2-sol" {
		t.Fatalf("attempt 2 assignment = %+v, want codex/gpt-6.2-sol", p2.Assignments)
	}
	n.complete(p2.Assignments[0].Attempt)

	stats := h.e.Stats(spec.Repo, time.Time{})
	var sawLocalFail, sawCloudRetryWin bool
	for _, row := range stats.Rows {
		if row.Role == "worker" && row.Tier == "local" && row.Model == "qwen4-local/qwen4-35b-mxfp8" &&
			row.Attempts == 1 && row.Failed == 1 && row.FirstAttempts == 1 && row.FirstDone == 0 {
			sawLocalFail = true
		}
		if row.Role == "architect" && row.Tier == "cloud" && row.Model == "gpt-6.2-sol" &&
			row.Attempts == 1 && row.Done == 1 && row.FirstAttempts == 0 && row.FirstDone == 0 {
			sawCloudRetryWin = true
		}
	}
	if !sawLocalFail || !sawCloudRetryWin {
		t.Fatalf("unexpected tier/first-pass stats rows: %+v", stats.Rows)
	}
}
