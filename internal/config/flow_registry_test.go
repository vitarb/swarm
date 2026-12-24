package config

import (
	"os"
	"strings"
	"testing"
)

func TestBuiltInFlowRegistryAndPresetStepValidation(t *testing.T) {
	if len(BuiltInFlowSpecs) != 2 || len(BuiltInFlows) != 2 {
		t.Fatalf("expected 2 built-in flows, got specs=%d names=%v", len(BuiltInFlowSpecs), BuiltInFlows)
	}
	for _, removed := range []string{"plan-review", "implement-review", "compare-judge", "scout-build"} {
		if _, ok := BuiltInFlowByName(removed); ok {
			t.Fatalf("removed flow %q still present in BuiltInFlowSpecs", removed)
		}
	}

	spec, ok := BuiltInFlowByName("implement-accept")
	if !ok {
		t.Fatal("implement-accept missing from BuiltInFlowSpecs")
	}
	if spec.DefaultGate {
		t.Fatalf("implement-accept DefaultGate = true, want false")
	}

	// Reject unknown/obsolete step keys inside [flows.<name>].roles.
	dir := t.TempDir()
	proj := dir + "/swarm.toml"
	for _, badStep := range []string{"review", "integrate"} {
		if err := os.WriteFile(proj, []byte(`
[flows.bad-accept]
flow = "implement-accept"
roles = { `+badStep+` = "worker" }
`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(Options{ProjectFile: proj})
		if err == nil || !strings.Contains(err.Error(), `has no step "`+badStep+`"`) {
			t.Fatalf("expected invalid step error for %q in implement-accept preset, got: %v", badStep, err)
		}
	}

	// Reject obsolete flow names in [flows.<name>].
	for _, badFlow := range []string{"plan-review", "implement-review", "compare-judge"} {
		if err := os.WriteFile(proj, []byte(`
[flows.legacy]
flow = "`+badFlow+`"
`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(Options{ProjectFile: proj}); err == nil {
			t.Fatalf("expected error for obsolete flow %q in preset", badFlow)
		}
	}

	// Accept valid implement-accept preset step keys.
	if err := os.WriteFile(proj, []byte(`
[flows.fast-accept]
flow = "implement-accept"
gate = false
roles = { impl = "worker", accept = "architect" }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{ProjectFile: proj}); err != nil {
		t.Fatalf("valid implement-accept preset failed: %v", err)
	}

	cspec, ok := BuiltInFlowByName("implement-concurrent")
	if !ok {
		t.Fatal("implement-concurrent missing from BuiltInFlowSpecs")
	}
	if cspec.DefaultGate {
		t.Fatalf("implement-concurrent DefaultGate = true, want false")
	}
}
