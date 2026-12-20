package model

import (
	"testing"
)

func TestApplyChildDefaultsAndValidation(t *testing.T) {
	roTrue := true
	maxCh := 4
	runSpec := RunSpec{
		Defaults: Defaults{
			Harness:   "codex",
			Harnesses: map[string]HarnessDefaults{"codex": {Model: "gpt-6.2-sol", Effort: "high"}, "pi": {Effort: "high"}},
			Resources: Resources{CPU: 2, MemoryMiB: 2048, PIDs: 256, TimeoutSeconds: 300},
		},
		Roles: map[string]RoleSpec{
			"worker": {
				Harness:   "pi",
				Models:    []string{"mistral", "qwen4"},
				Effort:    "high",
				Resources: Resources{CPU: 4, MemoryMiB: 8192, TimeoutSeconds: 900},
			},
			"architect": {
				Harness:   "codex",
				Model:     "gpt-6.2-sol",
				Effort:    "high",
				Resources: Resources{CPU: 4, MemoryMiB: 16384, TimeoutSeconds: 1800},
			},
			"scout": {
				Harness:  "pi",
				Model:    "mistral",
				ReadOnly: &roTrue,
			},
		},
		Policy: Policy{MaxParallel: 4, MaxTasks: 10, MaxDepth: 2, MaxAttempts: 1, PendingTimeoutSeconds: 60},
	}
	parent := TaskSpec{
		ID:             "own-1-owner",
		Kind:           KindAgent,
		Harness:        "agy",
		Model:          "gemini-4-neon-high",
		MaxChildren:    maxCh,
		ChildRole:      "worker",
		ChildResources: Resources{CPU: 6, TimeoutSeconds: 1200},
		Resources:      Resources{CPU: 12, MemoryMiB: 32768, PIDs: 512, TimeoutSeconds: 2400},
	}

	// 1. CPU-only override inherits ChildRole ("worker") and remaining ChildResources + role + run defaults.
	raw := ApplyChildDefaults(&parent, TaskSpec{
		ID:        "c-cpu",
		Resources: Resources{CPU: 8},
	})
	got := ResolveTaskWith(&runSpec, raw, ResolveOptions{})
	if got.Role != "worker" || got.Harness != "pi" || len(got.Models) != 2 {
		t.Fatalf("CPU-only child lost ChildRole: %+v", got)
	}
	if got.Resources.CPU != 8 || got.Resources.TimeoutSeconds != 1200 || got.Resources.MemoryMiB != 8192 || got.Resources.PIDs != 256 {
		t.Fatalf("CPU-only child resources = %+v, want {8 8192 256 1200}", got.Resources)
	}
	if got.MaxChildren != 0 {
		t.Fatalf("child must not inherit parent MaxChildren: %d", got.MaxChildren)
	}

	// 2. Bare model without role/harness inherits ChildRole's harness ("pi"), not global default ("codex").
	rawBare := ApplyChildDefaults(&parent, TaskSpec{
		ID:    "c-bare",
		Model: "muse",
	})
	gotBare := ResolveTaskWith(&runSpec, rawBare, ResolveOptions{})
	if gotBare.Harness != "pi" || gotBare.Model != "muse" || len(gotBare.Models) != 0 {
		t.Fatalf("bare model leaked harness or dropped model: %+v", gotBare)
	}

	// 3. Explicit harness overrides ChildRole cleanly while field-level ChildResources still fill omitted fields.
	rawExplicitHarness := ApplyChildDefaults(&parent, TaskSpec{
		ID:      "c-codex",
		Harness: "codex",
		Model:   "gpt-6.2-sol",
	})
	gotCodex := ResolveTaskWith(&runSpec, rawExplicitHarness, ResolveOptions{})
	if gotCodex.Role != "" || gotCodex.Harness != "codex" || gotCodex.Model != "gpt-6.2-sol" {
		t.Fatalf("explicit harness child = %+v", gotCodex)
	}
	if gotCodex.Resources.CPU != 6 || gotCodex.Resources.TimeoutSeconds != 1200 {
		t.Fatalf("explicit harness child resources = %+v, want CPU=6 Timeout=1200", gotCodex.Resources)
	}

	// 4. Explicit role + explicit ReadOnly=false override via ResolveOptions.
	roFalse := false
	rawScout := ApplyChildDefaults(&parent, TaskSpec{ID: "c-ro", Role: "scout"})
	gotScout := ResolveTaskWith(&runSpec, rawScout, ResolveOptions{ReadOnly: &roFalse})
	if gotScout.Role != "scout" || gotScout.ReadOnly {
		t.Fatalf("explicit ReadOnly=false not preserved: %+v", gotScout)
	}

	// 5. Check task ignores ChildRole and ChildResources.
	rawCheck := ApplyChildDefaults(&parent, TaskSpec{ID: "chk", Kind: KindCheck, Command: "true"})
	if rawCheck.Role != "" || rawCheck.Resources != (Resources{}) {
		t.Fatalf("check task inherited child defaults: %+v", rawCheck)
	}

	// 6. Validation rejects ChildRole/ChildResources on checks and invalid partial child resources on agents.
	badCheck := TaskSpec{ID: "chk-bad", Kind: KindCheck, Command: "true", ChildRole: "worker", Resources: runSpec.Defaults.Resources}
	if err := badCheck.Validate(); err == nil {
		t.Fatalf("expected error for ChildRole on KindCheck")
	}
	badAgent := TaskSpec{
		ID: "ag-bad", Kind: KindAgent, Harness: "pi", Prompt: dg("x"),
		ChildResources: Resources{CPU: -1}, Resources: runSpec.Defaults.Resources,
	}
	if err := badAgent.Validate(); err == nil {
		t.Fatalf("expected error for negative ChildResources.CPU")
	}
}

func TestBudgetQueriesMatchFoldInvariants(t *testing.T) {
	spec := RunSpec{
		Defaults: Defaults{
			Harness:   "pi",
			Resources: testResources(),
		},
		Workspace: Workspace{Deps: DepsNone},
		Policy:    Policy{MaxParallel: 4, MaxTasks: 5, MaxDepth: 2, MaxAttempts: 1, PendingTimeoutSeconds: 60},
	}
	sc := newScript(t)
	sc.do(ActorLead, &RunCreated{Run: "r1", Spec: spec, Base: testBase()})
	sc.do(ActorLead, &TaskDeclared{Spec: ResolveTask(&spec, TaskSpec{ID: "mgr", Kind: KindAgent, Prompt: dg("m"), MaxChildren: 2})})
	sc.do(ActorTask("mgr"), &TaskDeclared{Spec: ResolveTask(&spec, TaskSpec{ID: "c1", Kind: KindAgent, Parent: "mgr", Prompt: dg("1")})})
	sc.do(ActorTask("mgr"), &TaskDeclared{Spec: ResolveTask(&spec, TaskSpec{ID: "c2", Kind: KindAgent, Parent: "mgr", Prompt: dg("2")})})
	sc.do(ActorLead, &TaskCancelled{Task: "c1", Reason: "no longer needed"})

	r := sc.run
	if got := r.TaskDepth("mgr"); got != 1 {
		t.Fatalf("TaskDepth(mgr) = %d, want 1", got)
	}
	if got := r.TaskDepth("c2"); got != 2 {
		t.Fatalf("TaskDepth(c2) = %d, want 2", got)
	}
	// c1 was cancelled -> ActiveChildCount is 1, while AgentTasks is 3 (RemainingRunBudget = 2).
	if got := r.ActiveChildCount("mgr"); got != 1 {
		t.Fatalf("ActiveChildCount(mgr) = %d, want 1", got)
	}
	if got := r.RemainingRunBudget(); got != 2 {
		t.Fatalf("RemainingRunBudget() = %d, want 2", got)
	}
	// Parent has 1 remaining child slot and run has 2 -> allowance is 1.
	if got := r.EffectiveChildAllowance("mgr"); got != 1 {
		t.Fatalf("EffectiveChildAllowance(mgr) = %d, want 1", got)
	}
	// c2 is at MaxDepth (2) -> allowance is 0.
	if got := r.EffectiveChildAllowance("c2"); got != 0 {
		t.Fatalf("EffectiveChildAllowance(c2) = %d, want 0", got)
	}
}
