package server

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func piNodeInfo(epoch uint64, limit int) api.NodeInfo {
	info := nodeInfo(epoch, 32, 65536, 12)
	info.Harnesses["pi"] = api.HarnessStatus{
		Installed: true,
		Ready:     true,
		Models:    []string{"mistral5-local/mistral5-nano", "qwen4-local/qwen4-35b-mxfp8"},
		Aliases: map[string]string{
			"mistral": "mistral5-local/mistral5-nano",
			"qwen4":   "qwen4-local/qwen4-35b-mxfp8",
		},
	}
	info.ModelLimits = map[string]int{
		"mistral5-local/mistral5-nano": limit,
		"qwen4-local/qwen4-35b-mxfp8":  4,
	}
	return info
}

func piSpec(maxParallel int) model.RunSpec {
	s := testSpec()
	s.Defaults.Harness = "pi"
	s.Roles = map[string]model.RoleSpec{
		"fallback": {Harness: "pi", Models: []string{"mistral", "qwen4"}},
	}
	s.Policy.MaxParallel = maxParallel
	s.Policy.PendingTimeoutSeconds = 30
	return s
}

func piTask(id model.TaskID, modelSel string) api.TaskRequest {
	return api.TaskRequest{ID: id, Harness: "pi", Model: modelSel, Prompt: "do " + string(id)}
}

func TestPlaceReservedCapacityAcrossRuns(t *testing.T) {
	h := newHarness(t)
	n := h.node("anton", piNodeInfo(1, 6))
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Busy: 0},
	}
	n.poll()

	runA := h.run(piSpec(8))
	runB := h.run(piSpec(8))

	// Reserve 4 of 6 Mistral slots for runA using alias "mistral".
	lease, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "mistral", Slots: 4, Run: runA, Holder: "bench-a", TTLSeconds: 180,
	})
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if lease.Model != "mistral5-local/mistral5-nano" {
		t.Fatalf("expected alias resolved to concrete selector, got %q", lease.Model)
	}

	// Competing runB declares 4 tasks; it MUST be capped at <= 2 (6 - 4 = 2).
	h.declare(runB, Caller{}, piTask("b1", "mistral"), piTask("b2", "mistral"), piTask("b3", "mistral"), piTask("b4", "mistral"))
	placedB := n.assigned()
	if len(placedB) != 2 {
		t.Fatalf("runB placed %d tasks with 4/6 slots reserved for runA, want 2", len(placedB))
	}
	for _, aid := range placedB {
		n.start(aid)
	}

	// runA declares 4 tasks: all 4 fit into its 4 reserved slots (total 6/6).
	h.declare(runA, Caller{}, piTask("a1", "mistral"), piTask("a2", "mistral"), piTask("a3", "mistral"), piTask("a4", "mistral"))
	placedA := n.assigned()
	if len(placedA) != 4 {
		t.Fatalf("runA placed %d tasks into its 4 reserved slots, want 4", len(placedA))
	}
	for _, aid := range placedA {
		n.start(aid)
	}

	// Finish one of runB's tasks -> runA can borrow the freed unreserved slot (5th runA task fits!).
	n.done(placedB[0])
	h.declare(runA, Caller{}, piTask("a5", "mistral"))
	if got := n.assigned(); len(got) != 1 {
		t.Fatalf("runA failed to borrow unreserved slot: placed %d, want 1", len(got))
	}

	// Finish all runA tasks and release lease -> remaining runB tasks backfill immediately!
	for _, aid := range placedA {
		n.done(aid)
	}
	if err := h.e.ReleaseLease(lease.ID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	backfill := n.assigned()
	if len(backfill) != 2 {
		t.Fatalf("expected 2 runB tasks to backfill immediately on release, got %d", len(backfill))
	}
}

func TestPlaceLeaseAliasAndFallback(t *testing.T) {
	h := newHarness(t)
	n := h.node("anton", piNodeInfo(1, 2))
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelReady, Slots: 8},
	}
	n.poll()

	// External client reserves all 2 slots of mistral via alias.
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "mistral", Slots: 2, Holder: "direct-pi", TTLSeconds: 180,
	}); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	run := h.run(piSpec(4))
	// Exact concrete selector must be blocked by alias lease.
	h.declare(run, Caller{}, piTask("exact", "mistral5-local/mistral5-nano"))
	if got := n.assigned(); len(got) != 0 {
		t.Fatalf("exact selector bypassed alias lease: placed %v", got)
	}
	// Fallback role with models ["mistral", "qwen4"] must spill cleanly to qwen4!
	h.declare(run, Caller{}, api.TaskRequest{
		ID: "fb", Role: "fallback", Prompt: "fallback",
	})
	resp := n.poll()
	if len(resp.Assignments) != 1 || resp.Assignments[0].Task.Model != "qwen4-local/qwen4-35b-mxfp8" {
		t.Fatalf("expected fallback to qwen4, got %+v", resp.Assignments)
	}
}

func TestLeaseBusyDoesNotDoubleCount(t *testing.T) {
	for _, busy := range []int{-1, 0, 3, 6, 16} {
		offer := Offer{
			ID:   "anton",
			Info: piNodeInfo(1, 6),
			Inference: []api.InferenceModel{
				{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Busy: busy},
			},
			Live: true,
		}
		leases := []api.Lease{{
			ID: "l-1", Node: "anton", Model: "mistral5-local/mistral5-nano", Slots: 4, Run: "rA",
		}}
		wants := []Want{
			{Run: "rB", Task: "b1", Attempt: "rB-1", Declared: t0, Order: 1, Harness: "pi", Model: "mistral", Res: res(1, 1024), MaxParallel: 8},
			{Run: "rB", Task: "b2", Attempt: "rB-2", Declared: t0, Order: 2, Harness: "pi", Model: "mistral", Res: res(1, 1024), MaxParallel: 8},
			{Run: "rB", Task: "b3", Attempt: "rB-3", Declared: t0, Order: 3, Harness: "pi", Model: "mistral", Res: res(1, 1024), MaxParallel: 8},
		}
		plan := PlaceWithLeases(wants, nil, []Offer{offer}, nil, leases)
		if len(plan.Placed) != 2 {
			t.Fatalf("busy=%d: placed %d wants, want 2 (Busy must not subtract from ModelLimits)", busy, len(plan.Placed))
		}
		miss, ok := plan.Missed["rB-3"]
		if !ok || miss.Starved {
			t.Fatalf("busy=%d: rB-3 miss=%+v, want non-starved lease miss", busy, miss)
		}
	}
}

func TestLeaseContentionDoesNotStarve(t *testing.T) {
	h := newHarness(t)
	n := h.node("anton", piNodeInfo(1, 2))
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16},
	}
	n.poll()

	// External lease holds all 2 slots for 180s (> pending_timeout_seconds = 30s).
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "mistral", Slots: 2, Holder: "direct-pi", TTLSeconds: 180,
	}); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	run := h.run(piSpec(4))
	h.declare(run, Caller{}, piTask("w1", "mistral"))

	// Advance past pending_timeout_seconds (30s) while keeping node heartbeat alive.
	for range 6 {
		h.clock.Advance(10 * time.Second)
		n.poll()
		h.e.Tick()
	}
	if st := h.state(run, "w1"); st != model.StatePending {
		t.Fatalf("task falsely failed/starved under active lease: state=%s", st)
	}
	pendingMsg := h.view(run).Pending["w1"]
	if !strings.Contains(pendingMsg, "reserved by lease") {
		t.Fatalf("expected lease pending reason, got %q", pendingMsg)
	}

	// Advance past lease expiry (180s total) -> lease expires and w1 places automatically!
	h.clock.Advance(130 * time.Second)
	n.poll()
	h.e.Tick()
	if st := h.state(run, "w1"); st != model.StatePlaced {
		t.Fatalf("expected w1 placed after lease expiry, got state=%s", st)
	}
}

func TestAcquireRacesPlacementAndExpiry(t *testing.T) {
	h := newHarness(t)
	n := h.node("anton", piNodeInfo(1, 4))
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16},
	}
	n.poll()

	// Pre-acquire unbound lease (protects 3/4 slots before run exists).
	l, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "mistral", Slots: 3, Holder: "pre-run", TTLSeconds: 60,
	})
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	// Server restart must preserve the unexpired lease!
	h.restart()
	n.register()
	n.poll()
	if got := h.e.Leases(); len(got) != 1 || got[0].ID != l.ID {
		t.Fatalf("lease lost across restart: %+v", got)
	}

	// Competing runB sees only 1 free slot while lease is unbound.
	runB := h.run(piSpec(4))
	h.declare(runB, Caller{}, piTask("b1", "mistral"), piTask("b2", "mistral"))
	if placed := n.assigned(); len(placed) != 1 {
		t.Fatalf("runB placed %d under pre-run 3/4 lease, want 1", len(placed))
	}

	// Now create runA, bind the pre-acquired lease BEFORE declaring tasks -> runA gets all 3 slots!
	runA := h.run(piSpec(4))
	bound, err := h.e.BindLease(l.ID, runA)
	if err != nil || bound.Run != runA {
		t.Fatalf("BindLease: %+v err=%v", bound, err)
	}
	h.declare(runA, Caller{}, piTask("a1", "mistral"), piTask("a2", "mistral"), piTask("a3", "mistral"))
	if placed := n.assigned(); len(placed) != 3 {
		t.Fatalf("runA placed %d after BindLease, want 3", len(placed))
	}

	// Renew works while active, and closing runA automatically invalidates its bound lease.
	if _, err := h.e.RenewLease(l.ID, api.RenewLeaseRequest{TTLSeconds: 120}); err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if _, err := h.e.CloseRun(runA, Caller{}, api.CloseRunRequest{Reason: "done", Force: true}); err != nil {
		t.Fatalf("CloseRun: %v", err)
	}
	if got := h.e.Leases(); len(got) != 0 {
		t.Fatalf("closing runA must release bound lease, still have %+v", got)
	}
	// Stale renew and stale release must return not-found.
	if _, err := h.e.RenewLease(l.ID, api.RenewLeaseRequest{TTLSeconds: 60}); errCode(err) != api.CodeNotFound {
		t.Fatalf("stale RenewLease = %v, want not_found", err)
	}
	if err := h.e.ReleaseLease(l.ID); errCode(err) != api.CodeNotFound {
		t.Fatalf("stale ReleaseLease = %v, want not_found", err)
	}

	// Store failure on SaveLease must not mutate in-memory leases.
	h.st.leaseErr = errors.New("disk full")
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "mistral", Slots: 1, TTLSeconds: 60,
	}); err == nil {
		t.Fatalf("expected error when SaveLease fails")
	}
	h.st.leaseErr = nil
	if got := h.e.Leases(); len(got) != 0 {
		t.Fatalf("failed SaveLease leaked in-memory lease: %+v", got)
	}
}

func TestExclusiveLeaseRejectsActiveWork(t *testing.T) {
	h := newHarness(t)
	n := h.node("anton", piNodeInfo(1, 4))
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Summary: true},
	}
	n.poll()

	// Active (placed) attempt must reject exclusive_node.
	run := h.run(piSpec(4))
	h.declare(run, Caller{}, piTask("w1", "mistral"))
	aid := n.assigned()[0]
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", ExclusiveNode: true, Holder: "local-model", TTLSeconds: 60,
	}); errCode(err) != api.CodeConflict {
		t.Fatalf("exclusive_node while placed attempt active = %v, want conflict", err)
	}

	// Waiting manager must STILL reject exclusive_node!
	n.start(aid)
	r := n.held[aid]
	r.Waiting = true
	n.held[aid] = r
	n.poll()
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", ExclusiveNode: true, Holder: "local-model", TTLSeconds: 60,
	}); errCode(err) != api.CodeConflict {
		t.Fatalf("exclusive_node while waiting attempt active = %v, want conflict", err)
	}

	// Once finished, exclusive_node succeeds, blocks new placements, and suppresses idleModel display jobs.
	n.done(aid)
	ex, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", ExclusiveNode: true, Holder: "local-model", TTLSeconds: 60,
	})
	if err != nil {
		t.Fatalf("AcquireLease(exclusive_node) on idle node: %v", err)
	}
	h.declare(run, Caller{}, piTask("w2", "mistral"))
	if got := n.assigned(); len(got) != 0 {
		t.Fatalf("exclusive_node allowed placement of w2: %v", got)
	}
	h.e.mu.Lock()
	conn, _ := h.e.idleModel(h.clock.Now(), false)
	h.e.mu.Unlock()
	if conn != nil {
		t.Fatalf("idleModel selected node under exclusive_node lease")
	}

	// Release exclusive_node -> w2 places immediately!
	if err := h.e.ReleaseLease(ex.ID); err != nil {
		t.Fatalf("ReleaseLease: %v", err)
	}
	if got := n.assigned(); len(got) != 1 {
		t.Fatalf("w2 did not place after releasing exclusive_node: got %d", len(got))
	}
}
