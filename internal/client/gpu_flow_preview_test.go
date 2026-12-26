package client

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestGPUFlowPreviewSequentialVsParallelAndBusyUnknown(t *testing.T) {
	nodeA := api.NodeView{
		ID:    "node-a",
		State: api.NodeReady,
		Info: api.NodeInfo{
			Harnesses: map[string]api.HarnessStatus{
				"pi": {
					Installed: true,
					Ready:     true,
					Models:    []string{"fast-local/fast-small", "large-local/coder-large"},
					Aliases:   map[string]string{"mistral": "fast-local/fast-small", "deepseek": "large-local/coder-large"},
				},
			},
			ModelTopology: map[string]api.ModelTopology{
				"fast-local/fast-small":   {Slots: []string{"1"}, Source: "local-model"},
				"large-local/coder-large": {Slots: []string{"0", "1"}, Source: "local-model"},
			},
		},
		Inference: []api.InferenceModel{
			{Model: "fast-local/fast-small", State: api.ModelReady, Slots: 16, Busy: -1},
		},
	}

	// 1. Busy == -1 stays distinct from 0 in FleetNode.
	fleet := fleetInfosWithEconomics([]api.NodeView{nodeA}, nil)
	if len(fleet) != 1 || len(fleet[0].Inference) != 1 || fleet[0].Inference[0].Busy != -1 || !fleet[0].Inference[0].BusyUnknown {
		t.Fatalf("Busy==-1 was erased in fleetInfos: %+v", fleet)
	}

	// 2. Sequential stages (worker -> deepseek) warn about model switch + lease blocking, NOT parallel conflict.
	seqSpecs := []model.TaskSpec{
		{ID: "off-impl", Kind: model.KindAgent, Harness: "pi", Model: "mistral"},
		{ID: "off-review", Kind: model.KindAgent, Harness: "pi", Model: "deepseek", From: []model.TaskID{"off-impl"}},
	}
	leases := []api.Lease{{ID: "l-1", Node: "node-a", Model: "fast-local/fast-small", Slots: 4}}
	warns := gpuFlowWarnings(seqSpecs, []api.NodeView{nodeA}, leases, "l-1", "")
	hasSwitch, hasLease := false, false
	for _, w := range warns {
		if strings.Contains(w, "GPU switch required") {
			hasSwitch = true
		}
		if strings.Contains(w, "lease conflict") {
			hasLease = true
		}
		if strings.Contains(w, "parallel tasks") {
			t.Fatalf("sequential stages falsely reported as parallel conflict: %v", warns)
		}
	}
	if !hasSwitch || !hasLease {
		t.Fatalf("expected GPU switch + lease conflict warnings, got: %v", warns)
	}

	// 3. Parallel conflicting tasks confined to nodeA warn about unavoidable GPU conflict.
	parSpecs := []model.TaskSpec{
		{ID: "p1", Kind: model.KindAgent, Harness: "pi", Model: "mistral"},
		{ID: "p2", Kind: model.KindAgent, Harness: "pi", Model: "deepseek"},
	}
	pWarns := gpuFlowWarnings(parSpecs, []api.NodeView{nodeA}, nil, "", "")
	if len(pWarns) != 1 || !strings.Contains(pWarns[0], "GPU conflict: parallel tasks") {
		t.Fatalf("expected parallel GPU conflict warning, got: %v", pWarns)
	}
}

func TestPiDefaultsInFlowAdvice(t *testing.T) {
	const a, b = "local/a", "local/b"
	node := func(id model.NodeID, defaultModel string, models ...string) api.NodeView {
		return api.NodeView{
			ID: id, State: api.NodeReady,
			Info: api.NodeInfo{
				Harnesses: map[string]api.HarnessStatus{
					"pi": {Installed: true, Ready: true, Models: models, DefaultModel: defaultModel},
				},
				ModelTopology: map[string]api.ModelTopology{
					a: {Slots: []string{"0"}}, b: {Slots: []string{"0"}},
				},
			},
		}
	}
	nodes := []api.NodeView{node("x", a, a, b), node("y", b, "local/*"), node("missing", "", a), node("stale", b, a)}
	fleet := fleetInfosWithEconomics(nodes[:2], nil)
	if fleet[0].Harnesses["pi"].DefaultModel != a || fleet[1].Harnesses["pi"].DefaultModel != b {
		t.Errorf("fleet dropped Pi defaults: %+v", fleet)
	}
	task := model.TaskSpec{ID: "one", Kind: model.KindAgent, Harness: "pi", Stage: "build"}
	got := resolveFlowTaskCandidates(task, nodes)
	if len(got) != 2 || got[0].node != "x" || got[0].model != a || got[1].node != "y" || got[1].model != b {
		t.Errorf("expected each node's own usable Pi default, got %+v", got)
	}

	second := task
	second.ID = "two"
	one := 1
	econ := &api.EconomicsResponse{Candidates: []api.CandidateEconomics{{
		Node: "x", Harness: "pi", Model: a, Locality: "local",
		Capacity: api.CandidateCapacity{InferenceState: api.ModelReady, EffectiveFreeSlots: &one},
	}}}
	roles := []RoleInfo{{}, {Harness: "pi", Model: b}}
	enrichRolesWithEconomics(roles, nodes, econ, &api.WorkerChoice{Harness: "pi"})
	if got := roles[0].Candidates; len(got) != 1 || got[0].Node != "x" || got[0].Model != a || len(roles[1].Candidates) != 0 {
		t.Errorf("role economics ignored Pi defaults or overrode the explicit model: %+v", roles)
	}
	builds := []model.TaskSpec{task, second}
	for _, warnings := range [][]string{previewCapacityWarnings(builds, nodes[:1], econ), batchCapacityWarnings(builds, nodes[:1], econ)} {
		if len(warnings) != 1 || !strings.Contains(warnings[0], "exceed 1 bounded warm local free slot(s)") {
			t.Errorf("expected capacity advice for implicit Pi models, got %v", warnings)
		}
	}

	second.Model = b
	if warnings := gpuFlowWarnings([]model.TaskSpec{task, second}, nodes[:1], nil, "", ""); len(warnings) != 1 || !strings.Contains(warnings[0], "GPU conflict") {
		t.Errorf("expected a GPU conflict between implicit %s and explicit %s, got %v", a, b, warnings)
	}
}
