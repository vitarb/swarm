package client

import (
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestFleetInfosAndResolvedModelProjection(t *testing.T) {
	nodes := []api.NodeView{
		{
			ID:       "gpu-a",
			State:    api.NodeReady,
			Attempts: 3,
			Waiting:  1,
			Info: api.NodeInfo{
				Priority:  10,
				MaxTasks:  4,
				CPU:       128,
				MemoryMiB: 256000,
				Harnesses: map[string]api.HarnessStatus{
					"pi": {
						Installed: true, Ready: true,
						Models:  []string{"qwen4-local/qwen4-35b-mxfp8"},
						Aliases: map[string]string{"qwen4": "qwen4-local/qwen4-35b-mxfp8"},
					},
				},
			},
			Inference: []api.InferenceModel{
				{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 16, Busy: 2},
				{Model: "deepseek-local/deepseek-v4.1-flash-1214", State: api.ModelOffline},
			},
		},
		{
			ID:       "broken",
			State:    api.NodeReady,
			Attempts: 0,
			Info: api.NodeInfo{
				MaxTasks: 2,
				Problems: []string{"pasta: missing"},
			},
		},
	}

	fleet := fleetInfos(nodes)
	if len(fleet) != 2 {
		t.Fatalf("fleet len = %d, want 2", len(fleet))
	}
	b := fleet[0]
	if b.ID != "broken" || b.FreeTasks != 0 || len(b.Problems) != 1 || b.Problems[0] != "pasta: missing" {
		t.Fatalf("broken node = %+v", b)
	}
	a := fleet[1]
	if a.ID != "gpu-a" || a.Priority != 10 || a.FreeTasks != 2 {
		t.Fatalf("gpu-a fleet node = %+v", a)
	}
	if a.Harnesses["pi"].Aliases["qwen4"] != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("gpu-a pi aliases = %+v", a.Harnesses["pi"].Aliases)
	}
	if len(a.Inference) != 2 || a.Inference[0].State != api.ModelReady || a.Inference[0].Busy != 2 || a.Inference[1].State != api.ModelOffline {
		t.Fatalf("gpu-a inference = %+v", a.Inference)
	}

	// Agent & Attempt projections expose requested vs concrete resolved model.
	run := &model.Run{
		ID:    "r1",
		Order: []model.TaskID{"w1"},
		Tasks: map[model.TaskID]*model.Task{
			"w1": {
				Spec: model.TaskSpec{
					ID: "w1", Kind: model.KindAgent, Harness: "pi", Model: "qwen4", Effort: "high",
				},
				SpecRev: 2,
				State:   model.StateRunning,
				Attempts: []*model.Attempt{
					{ID: "a1", Task: "w1", N: 1, SpecRev: 2, Phase: model.PhaseRunning, Node: "gpu-a", Model: "qwen4-local/qwen4-35b-mxfp8"},
				},
			},
		},
	}
	ag := projectAgent(&api.RunView{Run: run}, run.Tasks["w1"], nil, model.AddrLead, "", run.Created, HintsCLI)
	if ag.Model != "qwen4" || ag.ResolvedModel != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("projected agent model=%q resolved=%q", ag.Model, ag.ResolvedModel)
	}
	ats := attempts(&api.RunView{Run: run}, run.Tasks["w1"], run.Created)
	if len(ats) != 1 || ats[0].Model != "qwen4-local/qwen4-35b-mxfp8" || ats[0].RequestedModel != "qwen4" {
		t.Fatalf("projected attempts = %+v", ats)
	}
}
