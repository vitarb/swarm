package server

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func piNode(id model.NodeID, models []string) Offer {
	return with(offer(id, 4, 8192, 4), func(o *Offer) {
		o.Info.Harnesses["pi"] = api.HarnessStatus{Installed: true, Ready: true, Models: models}
	})
}

func modelWant(a model.AttemptID, model string) Want {
	w := want(a, 1, 1024)
	w.Harness, w.Model = "pi", model
	return w
}

func TestHarnessHasModel(t *testing.T) {
	models := []string{"openai/gpt-5", "openai/o3", "ollama/*"}
	tests := []struct {
		models []string
		want   string
		ok     bool
	}{
		{nil, "anything", true}, // nothing advertised restricts nothing
		{[]string{}, "anything", true},
		{models, "openai/gpt-5", true}, // provider/id exact
		{models, "openai/o3", true},
		{models, "openai/gpt-4", false},
		{models, "ollama/llama3", true}, // provider/* wildcard
		{models, "anthropic/claude-x", false},
		{models, "gpt-5", true}, // bare id as the suffix of provider/id
		{models, "o3", true},
		{models, "llama3", false}, // a wildcard covers provider/id, not bare ids
		{models, "5", false},      // the suffix must be a whole segment
		{[]string{"gpt-5"}, "gpt-5", true},
	}
	for _, tt := range tests {
		if got := harnessHasModel(tt.models, tt.want); got != tt.ok {
			t.Errorf("harnessHasModel(%q, %q) = %v, want %v", tt.models, tt.want, got, tt.ok)
		}
	}
}

func TestFilterModel(t *testing.T) {
	tests := []struct {
		name   string
		nodes  []Offer
		model  string
		placed []string
		missed string
	}{
		{
			name:   "explicit provider/id routes to the node advertising it",
			nodes:  []Offer{piNode("n1", []string{"openai/gpt-5"}), piNode("n2", []string{"ollama/*"})},
			model:  "openai/gpt-5",
			placed: []string{"a@n1"},
		},
		{
			name:   "provider/* wildcard covers any id of the provider",
			nodes:  []Offer{piNode("n1", []string{"openai/gpt-5"}), piNode("n2", []string{"ollama/*"})},
			model:  "ollama/llama3",
			placed: []string{"a@n2"},
		},
		{
			name:   "bare id matches a provider/id suffix",
			nodes:  []Offer{piNode("n1", []string{"openai/gpt-5"}), piNode("n2", []string{"ollama/*"})},
			model:  "gpt-5",
			placed: []string{"a@n1"},
		},
		{
			name:   "no model request ignores advertised models",
			nodes:  []Offer{piNode("n1", []string{"openai/gpt-5"})},
			model:  "",
			placed: []string{"a@n1"},
		},
		{
			name:  "unadvertised model is refused with the models on offer",
			nodes: []Offer{piNode("n1", []string{"openai/gpt-5", "ollama/*"})},
			model: "anthropic/claude-x",
			missed: "no machine can run pi with model anthropic/claude-x; advertised: ollama/*, " +
				"openai/gpt-5",
		},
		{
			name: "all distinct advertised models are listed, more than five, with overlap",
			nodes: []Offer{
				piNode("n1", []string{"openai/o4-mini", "openai/gpt-5", "openai/gpt-4", "google/gemini", "openai/o3", "ollama/*"}),
				piNode("n2", []string{"meta/llama", "openai/o3", "xai/grok", "google/gemini", "openai/gpt-5", "ollama/*"}),
			},
			model: "anthropic/claude-x",
			missed: "no machine can run pi with model anthropic/claude-x; advertised: google/gemini, " +
				"meta/llama, ollama/*, openai/gpt-4, openai/gpt-5, openai/o3, openai/o4-mini, xai/grok",
		},
		{
			name:   "a node advertising nothing in particular passes any model",
			nodes:  []Offer{piNode("n1", nil)},
			model:  "anthropic/claude-x",
			placed: []string{"a@n1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := modelWant("a", tt.model)
			plan := Place([]Want{w}, nil, tt.nodes, nil)
			if len(plan.Placed) != len(tt.placed) {
				t.Fatalf("placed %v, missed %v; want placed %v", plan.Placed, plan.Missed, tt.placed)
			}
			for i, p := range plan.Placed {
				if got := string(p.Attempt) + "@" + string(p.Node); got != tt.placed[i] {
					t.Errorf("placed %v, want %v", plan.Placed, tt.placed)
				}
			}
			if tt.missed != "" {
				m := plan.Missed["a"]
				if m.Reason != tt.missed {
					t.Errorf("missed reason %q, want %q", m.Reason, tt.missed)
				}
				if !m.Starved {
					t.Error("missed reason for an unadvertised model must be starved")
				}
			}
		})
	}
}

// TestModelRefusedAtDeclaration: with a node online advertising pi models,
// a task asking for one pi does not advertise is refused at declaration;
// one it does advertise is placed.
func TestModelRefusedAtDeclaration(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 4, 8192, 4)
	info.Harnesses = map[string]api.HarnessStatus{
		"pi": {Installed: true, Ready: true, Models: []string{"openai/gpt-5", "ollama/*"}},
	}
	h.node("n1", info)
	run := h.run(testSpec())

	req := agentReq("x")
	req.Harness, req.Model = "pi", "anthropic/claude-x"
	_, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{req}})
	if errCode(err) != api.CodeInvalid {
		t.Fatalf("Declare refused with %v, want an invalid error", err)
	}
	for _, want := range []string{"anthropic/claude-x", "openai/gpt-5", "ollama/*"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}

	ok := agentReq("y")
	ok.Harness, ok.Model = "pi", "openai/gpt-5"
	h.declare(run, Caller{}, ok)
	h.wantStates(run, map[model.TaskID]model.TaskState{"y": model.StatePlaced})
}

func TestPiPlacementUsesLatestPoll(t *testing.T) {
	const selector = "local/qwen"
	h := newHarness(t)
	info := piNode("a", []string{"local/*"}).Info
	h.node("a", info)
	info.MaxTasks = 1
	h.node("b", info)
	poll := func(id model.NodeID, state string) {
		t.Helper()
		_, err := h.e.Poll(t.Context(), id, api.PollRequest{
			Epoch: info.Epoch, Inference: []api.InferenceModel{{Model: selector, State: state, Slots: 2}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	poll("a", api.ModelReady)
	poll("a", api.ModelSleeping)
	poll("b", api.ModelReady)
	run := h.run(testSpec())
	task := agentReq("first")
	task.Harness, task.Model = "pi", selector
	h.declare(run, Caller{}, task)
	if got := h.attempt(run, task.ID).Node; got != "b" {
		t.Fatalf("placed on %s, want b with the ready model", got)
	}
	// Node b has reached max_tasks. Node a remains eligible even while asleep.
	task.ID = "second"
	h.declare(run, Caller{}, task)
	if got := h.attempt(run, task.ID).Node; got != "a" {
		t.Fatalf("placed on %s, want a while b has no agent slots", got)
	}
	if got := h.task(run, task.ID).Spec.Model; got != selector {
		t.Fatalf("model changed to %q, want %q", got, selector)
	}
}
