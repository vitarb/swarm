package client

import (
	"strings"
	"testing"
)

func TestIter6Wave1FlowsContractsAndPreview(t *testing.T) {
	e := newEnv(t, map[string]string{
		"main.go": "package main\n",
		"swarm.toml": `
[workspace]
deps = "none"

[defaults]
harness = "codex"

[roles.worker]
harness = "pi"
model = "mistral5-local/mistral5-nano"

[roles.owner]
harness = "agy"
model = "gemini-4-neon-high"

[roles.reviewer]
harness = "agy"
model = "gemini-4-neon-high"
read_only = true

[roles.architect]
harness = "codex"
model = "gpt-6.2-sol"
`,
	})
	e.startNode("n1")
	s := openWorktree(e, e.repo, "lead")

	// 1. scout-build is removed cleanly.
	if _, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "scout-build", Task: "old flow", Preview: true}); err == nil {
		t.Fatalf("expected scout-build to be rejected after 6->5 cutover")
	}

	// 2. implement-concurrent rejects unsupported per-slice overrides.
	if _, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "implement-concurrent",
		Task:    "build thing",
		Preview: true,
		Slices:  []FlowSlice{{ID: "s1", Task: "slice 1", Role: "architect"}},
	}); err == nil || !strings.Contains(err.Error(), "roles.impl") {
		t.Fatalf("expected slice override rejection on implement-concurrent, got: %v", err)
	}

	// 3. implement-concurrent defaults accept->owner, propagates ChildRole/ChildResources + flow-wide CPU, and exposes budget fields.
	prev, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:           "implement-concurrent",
		Prefix:         "ic",
		Task:           "build subsystems",
		CPU:            4,
		TimeoutSeconds: 1200,
		MaxTasks:       5,
		Preview:        true,
		Roles:          map[string]string{"finalize": "owner"}, // deliberate same-family overlap with owner!
	})
	if err != nil {
		t.Fatalf("preview implement-concurrent: %v", err)
	}
	if prev.TaskCount != 2 || prev.PotentialFirstGenChildren != 6 || prev.EffectiveChildAllowance != 3 {
		t.Fatalf("unexpected budget preview: count=%d pot=%d eff=%d rem=%d",
			prev.TaskCount, prev.PotentialFirstGenChildren, prev.EffectiveChildAllowance, prev.RemainingBudget)
	}
	own := prev.Tasks[0]
	if own.Role != "owner" || own.Stage != "accept" || own.ChildRole != "worker" {
		t.Fatalf("unexpected owner task preview: %+v", own)
	}
	if own.Harness != "agy" || own.Model != "gemini-4-neon-high" {
		t.Fatalf("preview missing resolved harness/model: %+v", own)
	}
	if own.ChildResources.CPU != 4 || own.ChildResources.TimeoutSeconds != 1200 {
		t.Fatalf("flow-wide resources did not propagate to ChildResources: %+v", own.ChildResources)
	}
	hasFamilyWarn := false
	hasBudgetWarn := false
	for _, w := range prev.Warnings {
		if strings.Contains(w, "cross-family warning") {
			hasFamilyWarn = true
		}
		if strings.Contains(w, "policy.max_tasks") {
			hasBudgetWarn = true
		}
	}
	if !hasFamilyWarn {
		t.Fatalf("expected cross-family overlap warning for owner->owner finalize, got warnings: %v", prev.Warnings)
	}
	if !hasBudgetWarn {
		t.Fatalf("expected max_tasks budget warning when 2+6 > 5, got warnings: %v", prev.Warnings)
	}

	// 4. compare-judge defaults judge role to reviewer (cross-family against architect options).
	cmpPrev, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{
		Flow:    "compare-judge",
		Prefix:  "cj",
		Task:    "compare approaches",
		Preview: true,
	})
	if err != nil {
		t.Fatalf("preview compare-judge: %v", err)
	}
	judge := cmpPrev.Tasks[len(cmpPrev.Tasks)-1]
	if judge.Role != "reviewer" || !judge.ReadOnly {
		t.Fatalf("compare-judge judge = %+v, want role=reviewer read_only=true", judge)
	}
	for _, w := range cmpPrev.Warnings {
		if strings.Contains(w, "cross-family warning") {
			t.Fatalf("unexpected cross-family warning between architect(gpt) and reviewer(gemini): %v", cmpPrev.Warnings)
		}
	}
}
