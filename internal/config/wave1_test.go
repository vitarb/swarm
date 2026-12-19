package config

import (
	"os"
	"strings"
	"testing"
)

func TestBuiltInFlowRegistryAndPresetStepValidation(t *testing.T) {
	spec, ok := BuiltInFlowByName("implement-accept")
	if !ok {
		t.Fatal("implement-accept missing from BuiltInFlowSpecs")
	}
	if spec.DefaultGate {
		t.Fatalf("implement-accept DefaultGate = true, want false")
	}
	if spec.ScratchOK {
		t.Fatalf("implement-accept ScratchOK = true, want false")
	}

	// Reject unknown step keys inside [flows.<name>].roles.
	dir := t.TempDir()
	proj := dir + "/swarm.toml"
	if err := os.WriteFile(proj, []byte(`
[flows.bad-accept]
flow = "implement-accept"
roles = { review = "reviewer" }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(Options{ProjectFile: proj})
	if err == nil || !strings.Contains(err.Error(), `has no step "review"`) {
		t.Fatalf("expected invalid step error for implement-accept preset, got: %v", err)
	}

	// Accept valid implement-accept preset step keys.
	if err := os.WriteFile(proj, []byte(`
[flows.fast-accept]
flow = "implement-accept"
gate = false
roles = { impl = "worker", integrate = "worker", accept = "architect" }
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
	if cspec.DefaultGate || cspec.ScratchOK {
		t.Fatalf("implement-concurrent flags = (gate=%v, scratch=%v), want (false, false)", cspec.DefaultGate, cspec.ScratchOK)
	}
}
