package model

import (
	"reflect"
	"testing"
)

func TestResolveTask(t *testing.T) {
	run := testRunSpec()
	run.Placement = Placement{Labels: map[string]string{"gpu": "no"}}
	def := run.Defaults.Resources
	runPlacement := Placement{Labels: map[string]string{"gpu": "no"}}
	prompt := dg("p")

	cases := []struct {
		name string
		in   TaskSpec
		want TaskSpec
	}{
		{"bare agent",
			TaskSpec{ID: "a", Prompt: prompt},
			TaskSpec{ID: "a", Kind: KindAgent, Prompt: prompt, Harness: "claude", Model: "opus", Effort: "high",
				Resources: def, Placement: runPlacement}},
		{"other harness takes its own model",
			TaskSpec{ID: "a", Prompt: prompt, Harness: "codex"},
			TaskSpec{ID: "a", Kind: KindAgent, Prompt: prompt, Harness: "codex", Model: "gpt",
				Resources: def, Placement: runPlacement}},
		{"explicit model and effort win",
			TaskSpec{ID: "a", Prompt: prompt, Model: "sonnet", Effort: "low"},
			TaskSpec{ID: "a", Kind: KindAgent, Prompt: prompt, Harness: "claude", Model: "sonnet", Effort: "low",
				Resources: def, Placement: runPlacement}},
		{"harness without defaults",
			TaskSpec{ID: "a", Prompt: prompt, Harness: "pi"},
			TaskSpec{ID: "a", Kind: KindAgent, Prompt: prompt, Harness: "pi", Resources: def, Placement: runPlacement}},
		{"resources filled field by field",
			TaskSpec{ID: "a", Prompt: prompt, Resources: Resources{CPU: 8, TimeoutSeconds: 60}},
			TaskSpec{ID: "a", Kind: KindAgent, Prompt: prompt, Harness: "claude", Model: "opus", Effort: "high",
				Resources: Resources{CPU: 8, MemoryMiB: def.MemoryMiB, PIDs: def.PIDs, TimeoutSeconds: 60},
				Placement: runPlacement}},
		{"own placement kept",
			TaskSpec{ID: "a", Prompt: prompt, Placement: Placement{Node: "box"}},
			TaskSpec{ID: "a", Kind: KindAgent, Prompt: prompt, Harness: "claude", Model: "opus", Effort: "high",
				Resources: def, Placement: Placement{Node: "box"}}},
		{"named check fills command, offline and resources",
			TaskSpec{ID: "c", Kind: KindCheck, Check: "test", From: []TaskID{"a"}, Resources: Resources{PIDs: 99}},
			TaskSpec{ID: "c", Kind: KindCheck, Check: "test", From: []TaskID{"a"}, Command: "go test ./...", Offline: true,
				Resources: Resources{CPU: 4, MemoryMiB: 4096, PIDs: 99, TimeoutSeconds: 900},
				Placement: runPlacement}},
		{"check with its own command ignores the named check",
			TaskSpec{ID: "c", Kind: KindCheck, Check: "test", Command: "go vet ./..."},
			TaskSpec{ID: "c", Kind: KindCheck, Check: "test", Command: "go vet ./...", Resources: def, Placement: runPlacement}},
		{"unknown check stays without a command",
			TaskSpec{ID: "c", Kind: KindCheck, Check: "fuzz"},
			TaskSpec{ID: "c", Kind: KindCheck, Check: "fuzz", Resources: def, Placement: runPlacement}},
	}
	for _, c := range cases {
		got := ResolveTask(&run, c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}
}

func TestResolvedTasksValidate(t *testing.T) {
	run := testRunSpec()
	for _, in := range []TaskSpec{
		{ID: "a", Prompt: dg("p")},
		{ID: "c", Kind: KindCheck, Check: "lint"},
	} {
		got := ResolveTask(&run, in)
		if err := got.Validate(); err != nil {
			t.Errorf("%s: %v", in.ID, err)
		}
	}
}

func TestResolveTaskDoesNotShareRunPlacement(t *testing.T) {
	run := testRunSpec()
	run.Placement.Labels = map[string]string{"zone": "a"}
	got := ResolveTask(&run, TaskSpec{ID: "a", Prompt: dg("p")})
	got.Placement.Labels["zone"] = "b"
	if run.Placement.Labels["zone"] != "a" {
		t.Fatal("resolved task shares the run's label map")
	}
}

func TestResolveTaskWithRolesAndExplicitZeros(t *testing.T) {
	run := testRunSpec()
	run.Placement = Placement{Labels: map[string]string{"tier": "default"}}
	run.Roles = map[string]RoleSpec{
		"scout": {
			Harness:     "codex",
			Model:       "gpt-scout",
			Effort:      "low",
			ReadOnly:    ptr(true),
			MaxChildren: ptr(2),
			Resources:   Resources{CPU: 1, MemoryMiB: 1024},
			Placement:   Placement{Node: "worker-b"},
		},
	}

	// Inherits role defaults.
	got := ResolveTaskWith(&run, TaskSpec{ID: "s1", Role: "scout", Prompt: dg("p")}, ResolveOptions{})
	if got.Harness != "codex" || got.Model != "gpt-scout" || got.Effort != "low" ||
		!got.ReadOnly || got.MaxChildren != 2 || got.Resources.CPU != 1 || got.Resources.MemoryMiB != 1024 ||
		got.Resources.PIDs != run.Defaults.Resources.PIDs || got.Placement.Node != "worker-b" {
		t.Fatalf("role inheritance mismatch: %+v", got)
	}

	// Explicit false / 0 overrides role defaults.
	got = ResolveTaskWith(&run, TaskSpec{ID: "s2", Role: "scout", Prompt: dg("p")}, ResolveOptions{
		ReadOnly:    ptr(false),
		MaxChildren: ptr(0),
	})
	if got.ReadOnly || got.MaxChildren != 0 {
		t.Fatalf("explicit zero overrides lost: read_only=%v max_children=%d", got.ReadOnly, got.MaxChildren)
	}

	// Switching harness away from role's harness must not inherit role's model/effort.
	got = ResolveTaskWith(&run, TaskSpec{ID: "s3", Role: "scout", Harness: "claude", Prompt: dg("p")}, ResolveOptions{})
	if got.Harness != "claude" || got.Model != "opus" || got.Effort != "high" {
		t.Fatalf("cross-harness override leaked role model/effort: %+v", got)
	}
}
