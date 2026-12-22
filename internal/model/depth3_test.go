package model

import (
	"testing"
)

func TestPropagateChildDefaultsPostResolution(t *testing.T) {
	parent := &TaskSpec{
		ID:             "root",
		MaxChildren:    6,
		ChildRole:      "worker",
		ChildResources: Resources{CPU: 4, MemoryMiB: 8192, TimeoutSeconds: 1200},
	}

	// 1. Leaf child (MaxChildren == 0): must NOT inherit ChildRole, ChildResources, or MaxChildren.
	leaf := PropagateChildDefaults(parent, TaskSpec{ID: "leaf", Role: "worker", MaxChildren: 0})
	if leaf.MaxChildren != 0 || leaf.ChildRole != "" || leaf.ChildResources != (Resources{}) {
		t.Fatalf("leaf unexpectedly inherited child defaults: %+v", leaf)
	}

	// 2. Depth-2 sub-lead (MaxChildren > 0, e.g., role-supplied or explicit):
	// inherits omitted ChildRole and sparse ChildResources without inheriting parent.MaxChildren.
	sub := PropagateChildDefaults(parent, TaskSpec{
		ID:             "sub1",
		Role:           "owner",
		MaxChildren:    2,
		ChildResources: Resources{CPU: 2}, // explicit CPU override kept; omitted MemoryMiB/Timeout filled
	})
	if sub.MaxChildren != 2 {
		t.Fatalf("sub.MaxChildren = %d, want 2 (must not overwrite with parent.MaxChildren=6)", sub.MaxChildren)
	}
	if sub.ChildRole != "worker" {
		t.Fatalf("sub.ChildRole = %q, want inherited worker", sub.ChildRole)
	}
	if sub.ChildResources.CPU != 2 || sub.ChildResources.MemoryMiB != 8192 || sub.ChildResources.TimeoutSeconds != 1200 {
		t.Fatalf("sub.ChildResources = %+v, want {CPU:2 MemoryMiB:8192 TimeoutSeconds:1200}", sub.ChildResources)
	}

	// 3. Explicit ChildRole on sub-lead is preserved (not clobbered by parent.ChildRole).
	subCustom := PropagateChildDefaults(parent, TaskSpec{
		ID:          "sub2",
		MaxChildren: 3,
		ChildRole:   "fast",
	})
	if subCustom.ChildRole != "fast" {
		t.Fatalf("explicit sub.ChildRole clobbered: got %q, want fast", subCustom.ChildRole)
	}
}

func TestUpdateViolatesLiveAncestorDownstreamClosure(t *testing.T) {
	s := newScript(t)
	spec := testRunSpec()
	spec.Policy.MaxDepth = 3
	spec.Policy.MaxTasks = 16
	s.do(ActorLead, &RunCreated{Run: "r1", Spec: spec, Base: testBase()})

	// root (running) -> sub (running) -> leaf (blocked on y -> x, held)
	s.do(ActorLead, &TaskDeclared{Spec: agentSpec("root", 2)})
	s.do(ActorSystem, &AttemptCreated{Attempt: "root-1", Task: "root", Cause: CauseInitial, SpecRev: s.run.Tasks["root"].SpecRev})
	s.do(ActorSystem, &AttemptPlaced{Attempt: "root-1", Node: "n1", Epoch: 1})
	s.do(ActorNode("n1"), &AttemptStarted{Attempt: "root-1", StartTree: gh("base-tree")})

	subSpec := childSpec("sub", "root")
	subSpec.MaxChildren = 2
	s.do(ActorTask("root"), &TaskDeclared{Spec: subSpec})
	s.do(ActorSystem, &AttemptCreated{Attempt: "sub-1", Task: "sub", Cause: CauseInitial, SpecRev: s.run.Tasks["sub"].SpecRev})
	s.do(ActorSystem, &AttemptPlaced{Attempt: "sub-1", Node: "n1", Epoch: 1})
	s.do(ActorNode("n1"), &AttemptStarted{Attempt: "sub-1", StartTree: gh("base-tree")})

	xSpec := agentSpec("x", 0)
	xSpec.Hold = true
	s.do(ActorLead, &TaskDeclared{Spec: xSpec})
	ySpec := agentSpec("y", 0)
	ySpec.Hold = true
	ySpec.Ref = []TaskID{"x"}
	s.do(ActorLead, &TaskDeclared{Spec: ySpec})
	leafSpec := childSpec("leaf", "sub")
	leafSpec.Hold = true
	leafSpec.Ref = []TaskID{"y"}
	s.do(ActorTask("sub"), &TaskDeclared{Spec: leafSpec})

	r := s.run

	// Updating x to depend on running ancestor `sub` creates transitive cycle:
	// leaf (descendant of sub) -> y -> x -> sub (live ancestor of leaf)!
	consumer, anc := r.UpdateViolatesLiveAncestor("x", nil, []TaskID{"sub"}, nil)
	if consumer != "leaf" || anc != "sub" {
		t.Fatalf("UpdateViolatesLiveAncestor(x -> sub) = (%q, %q), want (leaf, sub)", consumer, anc)
	}

	// Same check for grandparent `root` via From edge on x!
	consumer2, anc2 := r.UpdateViolatesLiveAncestor("x", []TaskID{"root"}, nil, nil)
	if consumer2 != "leaf" || anc2 != "root" {
		t.Fatalf("UpdateViolatesLiveAncestor(x -> root) = (%q, %q), want (leaf, root)", consumer2, anc2)
	}

	// Unrelated peer task z does NOT violate live ancestor.
	zSpec := agentSpec("z", 0)
	zSpec.Hold = true
	s.do(ActorLead, &TaskDeclared{Spec: zSpec})
	if c, a := s.run.UpdateViolatesLiveAncestor("x", nil, []TaskID{"z"}, nil); c != "" || a != "" {
		t.Fatalf("UpdateViolatesLiveAncestor(x -> z) = (%q, %q), want empty", c, a)
	}
}
