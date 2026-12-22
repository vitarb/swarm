package server

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestServerDepth3ChildRolePropagationAndUpdateClosureRejection(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 16, 32768, 8))

	spec := testSpec()
	spec.Policy.MaxDepth = 3
	spec.Policy.MaxTasks = 16
	spec.Roles = map[string]model.RoleSpec{
		"sublead": {Harness: "claude", MaxChildren: new(2)},
		"worker":  {Harness: "claude"},
	}
	run := h.run(spec)

	// Root manager declares ChildRole="worker" and ChildResources.
	rootReq := agentReq("root")
	rootReq.MaxChildren = new(2)
	rootReq.ChildRole = "worker"
	rootReq.ChildResources = model.Resources{CPU: 2, MemoryMiB: 2048}
	h.declare(run, Caller{}, rootReq)
	rootAtt := h.attempt(run, "root")
	n.start(rootAtt.ID)

	// Root spawns Depth-2 sub-lead using role "sublead" (which supplies MaxChildren=2
	// during ResolveTaskWith!). Post-resolution PropagateChildDefaults MUST inherit
	// ChildRole="worker" and ChildResources from root!
	subReq := agentReq("sub")
	subReq.Harness = ""
	subReq.Role = "sublead"
	h.declare(run, Caller{Attempt: rootAtt.ID}, subReq)
	subTask := h.task(run, "sub")
	if subTask.Depth != 2 || subTask.Spec.MaxChildren != 2 || subTask.Spec.ChildRole != "worker" {
		t.Fatalf("sub-lead post-resolution propagation failed: depth=%d max_children=%d child_role=%q",
			subTask.Depth, subTask.Spec.MaxChildren, subTask.Spec.ChildRole)
	}
	if subTask.Spec.ChildResources.CPU != 2 || subTask.Spec.ChildResources.MemoryMiB != 2048 {
		t.Fatalf("sub-lead ChildResources = %+v, want {CPU:2 MemoryMiB:2048}", subTask.Spec.ChildResources)
	}
	subAtt := h.attempt(run, "sub")
	n.start(subAtt.ID)

	// Lead declares unstarted x -> y, and sub spawns leaf depending on y.
	xReq := agentReq("x")
	xReq.Hold = true
	h.declare(run, Caller{}, xReq)
	yReq := agentReq("y")
	yReq.Hold = true
	yReq.Ref = []model.TaskID{"x"}
	h.declare(run, Caller{}, yReq)

	leafReq := agentReq("leaf")
	leafReq.Harness = ""
	leafReq.Hold = true
	leafReq.Ref = []model.TaskID{"y"}
	h.declare(run, Caller{Attempt: subAtt.ID}, leafReq)
	leafTask := h.task(run, "leaf")
	if leafTask.Depth != 3 || leafTask.Spec.Role != "worker" {
		t.Fatalf("depth-3 leaf failed to inherit sub-lead's propagated ChildRole: depth=%d role=%q",
			leafTask.Depth, leafTask.Spec.Role)
	}

	// Admission-time transitive live-ancestor check on UpdateTask:
	// Updating x to ref live ancestor `sub` MUST be rejected because
	// downstream `leaf` is a descendant of `sub`!
	refSub := []model.TaskID{"sub"}
	_, err := h.e.UpdateTask(run, Caller{}, "x", api.UpdateTaskRequest{
		ExpectedRev: h.task(run, "x").SpecRev,
		Ref:         &refSub,
	})
	if err == nil || !strings.Contains(err.Error(), "live ancestor") {
		t.Fatalf("UpdateTask creating transitive live-ancestor deadlock succeeded or wrong error: %v", err)
	}

	// Verify Assignment populates EffectiveChildAllowance=0 on Depth-3 leaf even if
	// a role granted MaxChildren > 0!
	deepLeafReq := agentReq("deep-leaf")
	deepLeafReq.Harness = ""
	deepLeafReq.Role = "sublead" // grants MaxChildren=2, but at Depth 3 allowance MUST be 0!
	h.declare(run, Caller{Attempt: subAtt.ID}, deepLeafReq)
	deepAtt := h.attempt(run, "deep-leaf")
	v := h.e.runs[run]
	as := assignment(v.run, deepAtt)
	if as.EffectiveChildAllowance == nil || *as.EffectiveChildAllowance != 0 {
		t.Fatalf("Depth-3 leaf EffectiveChildAllowance = %v, want 0", as.EffectiveChildAllowance)
	}
}
