package model

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestAttemptPlacedResolvedModel(t *testing.T) {
	s := newScript(t).create()
	spec := agentSpec("w1", 0)
	spec.Harness = "pi"
	spec.Model = "qwen4"
	s.do(AddrLead, &TaskDeclared{Spec: spec})
	s.do(ActorSystem, &AttemptCreated{
		Task: "w1", Attempt: "a1", Cause: CauseInitial, SpecRev: s.run.Tasks["w1"].SpecRev,
	})

	// Invalid whitespace in resolved model must be rejected.
	if err := s.run.Apply(Event{
		Seq: s.run.Seq + 1, Time: t0, Actor: ActorSystem,
		Body: &AttemptPlaced{Attempt: "a1", Node: "gpu-a", Epoch: 1, Model: "bad model"},
	}); err == nil || !strings.Contains(err.Error(), "whitespace") {
		t.Fatalf("expected invalid model error, got %v", err)
	}

	// Valid resolved model folds onto Attempt.Model while TaskSpec.Model stays logical.
	s.do(ActorSystem, &AttemptPlaced{
		Attempt: "a1", Node: "gpu-a", Epoch: 1, Model: "qwen4-local/qwen4-35b-mxfp8",
	})
	a := s.run.Attempt("a1")
	if a.Model != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("Attempt.Model = %q, want concrete selector", a.Model)
	}
	if got := a.ResolvedModel(s.run.Tasks["w1"].Spec); got != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("ResolvedModel = %q", got)
	}
	if s.run.Tasks["w1"].Spec.Model != "qwen4" {
		t.Fatalf("TaskSpec.Model mutated to %q", s.run.Tasks["w1"].Spec.Model)
	}

	// JSON round-trip preserves AttemptPlaced.Model and Attempt.Model.
	raw, err := json.Marshal(s.run)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Run
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Tasks["w1"].Attempts[0].Model; got != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("round-tripped Attempt.Model = %q", got)
	}

	// Legacy / non-aliased attempt falls back cleanly to TaskSpec.Model.
	bare := &Attempt{ID: "a0"}
	if got := bare.ResolvedModel(spec); got != "qwen4" {
		t.Fatalf("fallback ResolvedModel = %q, want qwen4", got)
	}
}

func TestRoleModelsResolveAndValidate(t *testing.T) {
	runSpec := testRunSpec()
	runSpec.Defaults.Harnesses = map[string]HarnessDefaults{
		"pi": {Model: "default-local", Effort: "high"},
	}
	runSpec.Roles = map[string]RoleSpec{
		"worker": {
			Harness: "pi",
			Models:  []string{"mistral", "qwen4"},
			Effort:  "high",
		},
	}
	if err := runSpec.Validate(); err != nil {
		t.Fatalf("valid role with models failed: %v", err)
	}

	// Inherit role models list without overwriting with harness default model.
	resolved := ResolveTask(&runSpec, TaskSpec{ID: "t1", Kind: KindAgent, Role: "worker", Prompt: dg("p")})
	if resolved.Model != "" || !slices.Equal(resolved.Models, []string{"mistral", "qwen4"}) {
		t.Fatalf("resolved = (Model=%q, Models=%v), want empty Model and [mistral qwen4]", resolved.Model, resolved.Models)
	}
	if err := resolved.Validate(); err != nil {
		t.Fatalf("resolved task invalid: %v", err)
	}
	// Unplaced attempt falls back to first candidate model.
	if got := (&Attempt{ID: "a1"}).ResolvedModel(resolved); got != "mistral" {
		t.Fatalf("unplaced ResolvedModel = %q, want mistral", got)
	}
	// Explicit single model overrides and clears Models.
	override := ResolveTask(&runSpec, TaskSpec{ID: "t2", Kind: KindAgent, Role: "worker", Model: "deepseek", Prompt: dg("p")})
	if override.Model != "deepseek" || len(override.Models) != 0 {
		t.Fatalf("explicit override = (Model=%q, Models=%v)", override.Model, override.Models)
	}

	// Reject invalid role/task combinations.
	badSpec := testRunSpec()
	badSpec.Roles = map[string]RoleSpec{
		"both": {Harness: "pi", Model: "mistral", Models: []string{"qwen4"}},
	}
	if err := badSpec.Validate(); err == nil || !strings.Contains(err.Error(), "cannot set both model and models") {
		t.Fatalf("expected mutual-exclusion error, got %v", err)
	}
	badSpec.Roles = map[string]RoleSpec{
		"dup": {Harness: "pi", Models: []string{"mistral", "mistral"}},
	}
	if err := badSpec.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate error, got %v", err)
	}
}
