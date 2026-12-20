package main

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/vitarb/swarm/internal/client"
)

func TestCLIOptionalRefSpawnAndUpdate(t *testing.T) {
	e := newLeadEnv(t)
	write(t, filepath.Join(e.repo, "swarm.toml"), `[workspace]
deps = "none"
[defaults]
memory_mib = 256
`)

	// Spawn a held planner and a held worker with --optional-ref planner.
	var p client.Agent
	if err := json.Unmarshal([]byte(e.must("spawn", "--id", "planner", "--harness", "fake", "--hold", "--json", "plan it")), &p); err != nil {
		t.Fatalf("spawn planner: %v", err)
	}
	var w client.Agent
	if err := json.Unmarshal([]byte(e.must("spawn", "--id", "worker", "--harness", "fake", "--hold", "--optional-ref", "planner", "--json", "build it")), &w); err != nil {
		t.Fatalf("spawn worker: %v", err)
	}
	if !slices.Equal(w.OptionalRef, []string{"planner"}) {
		t.Fatalf("worker OptionalRef = %v, want [planner]", w.OptionalRef)
	}
	if w.ReadyGate {
		t.Fatalf("worker gate must not be ready while planner is unstarted")
	}

	// Cancel planner -> worker stays alive (not cancelled) and becomes a ready gate!
	e.must("cancel", "planner")
	var insp client.Inspection
	if err := json.Unmarshal([]byte(e.must("inspect", "worker", "--json")), &insp); err != nil {
		t.Fatalf("inspect worker: %v", err)
	}
	if insp.Agent.State == "cancelled" || !insp.Agent.ReadyGate {
		t.Fatalf("worker after planner cancel = state:%s ready_gate:%v, want blocked+ready_gate", insp.Agent.State, insp.Agent.ReadyGate)
	}

	// Clear optional_ref via swarm update --optional-ref ''.
	var updated client.Agent
	if err := json.Unmarshal([]byte(e.must("update", "worker", "--optional-ref", "", "--json")), &updated); err != nil {
		t.Fatalf("update worker clear optional-ref: %v", err)
	}
	if len(updated.OptionalRef) != 0 {
		t.Fatalf("worker OptionalRef after clear = %v, want empty", updated.OptionalRef)
	}
}
