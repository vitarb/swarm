package server

import (
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestUpdateHarnessClearsIncompatibleRoleAndResetsEffort(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 8, 16384, 4)
	info.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true}
	info.Harnesses["agy"] = api.HarnessStatus{Installed: true, Ready: true}
	h.node("n1", info)

	spec := testSpec()
	spec.Defaults.Harnesses = map[string]model.HarnessDefaults{
		"codex": {Model: "gpt-6.2-sol", Effort: "high"},
		"agy":   {Model: "gemini-4-neon-high", Effort: ""},
	}
	spec.Roles = map[string]model.RoleSpec{
		"architect": {
			Harness: "codex",
			Model:   "gpt-6.2-sol",
			Effort:  "high",
			Resources: model.Resources{
				TimeoutSeconds: 2400,
			},
		},
	}
	run := h.run(spec)

	req := agentReq("accept")
	req.Role = "architect"
	req.Hold = true
	if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{req}}); err != nil {
		t.Fatalf("Declare: %v", err)
	}
	before := h.task(run, "accept")
	if before.Spec.Role != "architect" || before.Spec.Harness != "codex" || before.Spec.Effort != "high" || before.Spec.Resources.TimeoutSeconds != 2400 {
		t.Fatalf("initial spec = %+v", before.Spec)
	}

	// Switching harness from codex -> agy clears incompatible role="architect",
	// resets effort to [defaults.agy].effort (""), and keeps existing resources/read_only.
	agy := "agy"
	if _, err := h.e.UpdateTask(run, Caller{}, "accept", api.UpdateTaskRequest{
		ExpectedRev: before.SpecRev,
		Harness:     &agy,
	}); err != nil {
		t.Fatalf("UpdateTask harness=agy: %v", err)
	}
	after := h.task(run, "accept")
	if after.Spec.Role != "" {
		t.Fatalf("after harness override: role = %q, want empty", after.Spec.Role)
	}
	if after.Spec.Harness != "agy" || after.Spec.Model != "gemini-4-neon-high" || after.Spec.Effort != "" {
		t.Fatalf("after harness override: harness=%q model=%q effort=%q", after.Spec.Harness, after.Spec.Model, after.Spec.Effort)
	}
	if after.Spec.Resources.TimeoutSeconds != 2400 || after.Spec.ReadOnly {
		t.Fatalf("after harness override: resources=%+v read_only=%v, want timeout=2400 writable", after.Spec.Resources, after.Spec.ReadOnly)
	}
}
