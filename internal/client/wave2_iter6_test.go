package client

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestGPUFlowPreviewSequentialVsParallelAndBusyUnknown(t *testing.T) {
	anton := api.NodeView{
		ID:    "anton",
		State: api.NodeReady,
		Info: api.NodeInfo{
			Harnesses: map[string]api.HarnessStatus{
				"pi": {
					Installed: true,
					Ready:     true,
					Models:    []string{"mistral5-local/mistral5-nano", "deepseek-local/deepseek-v4"},
					Aliases:   map[string]string{"mistral": "mistral5-local/mistral5-nano", "deepseek": "deepseek-local/deepseek-v4"},
				},
			},
			ModelTopology: map[string]api.ModelTopology{
				"mistral5-local/mistral5-nano": {Slots: []string{"1"}, Source: "local-model"},
				"deepseek-local/deepseek-v4":   {Slots: []string{"0", "1"}, Source: "local-model"},
			},
		},
		Inference: []api.InferenceModel{
			{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Busy: -1},
		},
	}

	// 1. Busy == -1 stays distinct from 0 in FleetNode.
	fleet := fleetInfosWithEconomics([]api.NodeView{anton}, nil)
	if len(fleet) != 1 || len(fleet[0].Inference) != 1 || fleet[0].Inference[0].Busy != -1 || !fleet[0].Inference[0].BusyUnknown {
		t.Fatalf("Busy==-1 was erased in fleetInfos: %+v", fleet)
	}

	// 2. Sequential stages (worker -> deepseek) warn about model switch + lease blocking, NOT parallel conflict.
	seqSpecs := []model.TaskSpec{
		{ID: "off-impl", Kind: model.KindAgent, Harness: "pi", Model: "mistral"},
		{ID: "off-review", Kind: model.KindAgent, Harness: "pi", Model: "deepseek", From: []model.TaskID{"off-impl"}},
	}
	leases := []api.Lease{{ID: "l-1", Node: "anton", Model: "mistral5-local/mistral5-nano", Slots: 4}}
	warns := gpuFlowWarnings(seqSpecs, []api.NodeView{anton}, leases, "l-1", "")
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

	// 3. Parallel conflicting tasks confined to anton warn about unavoidable GPU conflict.
	parSpecs := []model.TaskSpec{
		{ID: "p1", Kind: model.KindAgent, Harness: "pi", Model: "mistral"},
		{ID: "p2", Kind: model.KindAgent, Harness: "pi", Model: "deepseek"},
	}
	pWarns := gpuFlowWarnings(parSpecs, []api.NodeView{anton}, nil, "", "")
	if len(pWarns) != 1 || !strings.Contains(pWarns[0], "GPU conflict: parallel tasks") {
		t.Fatalf("expected parallel GPU conflict warning, got: %v", pWarns)
	}
}
