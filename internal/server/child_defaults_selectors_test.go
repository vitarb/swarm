package server

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestChildDefaultsServerInheritanceAndParentImmutability(t *testing.T) {
	h := newHarness(t)
	info := piNodeInfo(1, 6)
	info.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true}
	n := h.node("anton", info)
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 8},
	}
	n.poll()

	spec := testSpec()
	spec.Defaults.Harness = "codex"
	spec.Defaults.Harnesses = map[string]model.HarnessDefaults{
		"codex": {Model: "gpt-6.2-sol", Effort: "high"},
		"pi":    {Effort: "high"},
	}
	spec.Roles = map[string]model.RoleSpec{
		"owner":  {Harness: "codex", Model: "gpt-6.2-sol", Effort: "high"},
		"worker": {Harness: "pi", Models: []string{"mistral", "qwen4"}, Effort: "high", Resources: model.Resources{CPU: 4, MemoryMiB: 4096, TimeoutSeconds: 900}},
	}
	spec.Policy.MaxDepth = 2
	spec.Policy.MaxTasks = 16
	run := h.run(spec)

	// Declare parent owner with ChildRole="worker" and partial ChildResources.
	maxCh := 4
	h.declare(run, Caller{}, api.TaskRequest{
		ID:             "own",
		Role:           "owner",
		Prompt:         "own task",
		MaxChildren:    &maxCh,
		ChildRole:      "worker",
		ChildResources: model.Resources{CPU: 6, TimeoutSeconds: 1200},
	})
	assigned := n.assigned()
	if len(assigned) != 1 {
		t.Fatalf("expected owner placed, got %v", assigned)
	}
	ownAtt := assigned[0]
	n.start(ownAtt)

	// Child omits role/harness/model and overrides only CPU -> must inherit worker (pi) and Timeout=1200!
	h.declare(run, Caller{Attempt: ownAtt}, api.TaskRequest{
		ID:        "child-1",
		Prompt:    "slice 1",
		Resources: model.Resources{CPU: 8},
	})
	v := h.view(run)
	c1 := v.Run.Tasks["child-1"].Spec
	if c1.Role != "worker" || c1.Harness != "pi" || len(c1.Models) != 2 {
		t.Fatalf("child-1 did not inherit worker role: %+v", c1)
	}
	if c1.Resources.CPU != 8 || c1.Resources.TimeoutSeconds != 1200 || c1.Resources.MemoryMiB != 4096 {
		t.Fatalf("child-1 resources = %+v, want CPU=8 Mem=4096 Timeout=1200", c1.Resources)
	}

	// Child specifies bare model "qwen4" without harness/role -> must resolve under inherited worker harness ("pi"), not codex.
	h.declare(run, Caller{Attempt: ownAtt}, api.TaskRequest{
		ID:     "child-2",
		Model:  "qwen4",
		Prompt: "slice 2",
	})
	c2 := h.view(run).Run.Tasks["child-2"].Spec
	if c2.Harness != "pi" || c2.Model != "qwen4" {
		t.Fatalf("child-2 bare model resolution = %+v", c2)
	}

	// Held parent whose MaxChildren is updated to 0 clears ChildRole and ChildResources.
	h.declare(run, Caller{}, api.TaskRequest{
		ID:          "held-own",
		Role:        "owner",
		Hold:        true,
		Prompt:      "held",
		MaxChildren: &maxCh,
		ChildRole:   "worker",
	})
	heldTask := h.view(run).Run.Tasks["held-own"]
	zero := 0
	if _, err := h.e.UpdateTask(run, Caller{}, "held-own", api.UpdateTaskRequest{
		ExpectedRev: heldTask.SpecRev,
		MaxChildren: &zero,
	}); err != nil {
		t.Fatalf("UpdateTask max_children=0: %v", err)
	}
	updated := h.view(run).Run.Tasks["held-own"].Spec
	if updated.ChildRole != "" || updated.ChildResources != (model.Resources{}) {
		t.Fatalf("disabling delegation left stale child defaults: %+v", updated)
	}
}

func TestCanonicalSelectorResolutionAndAmbiguityRejection(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 32, 65536, 12)
	info.Harnesses["pi"] = api.HarnessStatus{
		Installed: true,
		Ready:     true,
		Models: []string{
			"mistral5-local/mistral5-nano",
			"deepseek-local/deepseek-v4",
			"deepseek-api/deepseek-v4",
		},
		Aliases: map[string]string{
			"mistral": "mistral5-local/mistral5-nano",
		},
	}
	info.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true} // empty Models list
	info.ModelLimits = map[string]int{"mistral5-local/mistral5-nano": 4}
	n := h.node("anton", info)
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16},
		{Model: "deepseek-local/deepseek-v4", State: api.ModelReady, Slots: 2},
	}
	n.poll()

	// 1. Unique bare suffix canonicalizes on placement and dispatch.
	spec := piSpec(4)
	run := h.run(spec)
	h.declare(run, Caller{}, piTask("t-bare", "mistral5-nano"))
	asgs := n.poll().Assignments
	if len(asgs) != 1 || asgs[0].Task.Model != "mistral5-local/mistral5-nano" {
		t.Fatalf("unique bare suffix was not canonicalized on dispatch: %+v", asgs)
	}
	att := h.view(run).Run.Tasks["t-bare"].Current()
	if att.Model != "mistral5-local/mistral5-nano" {
		t.Fatalf("AttemptPlaced.Model = %q, want mistral5-local/mistral5-nano", att.Model)
	}

	// 2. Ambiguous bare suffix ("deepseek-v4" matches both local and api) is rejected cleanly.
	_, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{piTask("t-ambig", "deepseek-v4")}})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error for bare deepseek-v4, got: %v", err)
	}

	// 3. Lease resolution rejects ambiguous bare suffix and rejects unadvertised cloud garbage.
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "deepseek-v4", Slots: 1, TTLSeconds: 60,
	}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error on lease, got: %v", err)
	}
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "nonexistent-garbage-model", Slots: 1, TTLSeconds: 60,
	}); err == nil {
		t.Fatalf("expected rejection for unadvertised lease model")
	}

	// 4. Stats modelTier agrees with api.ModelLocality on bare Pi selectors.
	if got := modelTier("pi", "mistral5-nano"); got != api.LocalityUnknown {
		t.Fatalf("modelTier(pi, bare) = %q, want %q", got, api.LocalityUnknown)
	}
}
