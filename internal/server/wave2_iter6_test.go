package server

import (
	"errors"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func gpuNodeInfo(epoch uint64) api.NodeInfo {
	info := nodeInfo(epoch, 64, 131072, 12)
	info.Harnesses["pi"] = api.HarnessStatus{
		Installed: true,
		Ready:     true,
		Models: []string{
			"mistral5-local/mistral5-nano",
			"qwen4-local/qwen4-35b-mxfp8",
			"deepseek-local/deepseek-v4",
			"embed-local/aux",
		},
		Aliases: map[string]string{
			"mistral":  "mistral5-local/mistral5-nano",
			"qwen4":    "qwen4-local/qwen4-35b-mxfp8",
			"deepseek": "deepseek-local/deepseek-v4",
		},
	}
	info.Harnesses["agy"] = api.HarnessStatus{Installed: true, Ready: true}
	info.ModelLimits = map[string]int{
		"mistral5-local/mistral5-nano": 6,
		"qwen4-local/qwen4-35b-mxfp8":  4,
		"deepseek-local/deepseek-v4":   1,
	}
	info.ModelTopology = map[string]api.ModelTopology{
		"mistral5-local/mistral5-nano": {Slots: []string{"1"}, Source: "local-model"},
		"qwen4-local/qwen4-35b-mxfp8":  {Slots: []string{"1"}, Source: "local-model"},
		"deepseek-local/deepseek-v4":   {Slots: []string{"0", "1"}, Source: "local-model"},
		"embed-local/aux":              {Slots: []string{"0"}, Source: "local-model"},
	}
	return info
}

func TestGPUExclusivityWaitingParentAndExternalStarvation(t *testing.T) {
	h := newHarness(t)
	n := h.node("anton", gpuNodeInfo(1))
	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Busy: 0},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelSleeping, Slots: 8, Busy: 0},
		{Model: "embed-local/aux", State: api.ModelReady, Slots: 4, Busy: 0},
	}
	n.poll()

	spec := piSpec(8)
	spec.Policy.MaxDepth = 2
	run := h.run(spec)

	// 1. Active Mistral blocks Qwen4 on GPU 1 (Starved=false), while disjoint GPU 0 ("embed-local/aux") runs concurrently!
	maxCh := 2
	h.declare(run, Caller{}, api.TaskRequest{ID: "m-parent", Harness: "pi", Model: "mistral", Prompt: "parent", MaxChildren: &maxCh})
	placed := n.assigned()
	if len(placed) != 1 {
		t.Fatalf("expected m-parent placed, got %v", placed)
	}
	parentAtt := placed[0]
	n.start(parentAtt)

	h.declare(run, Caller{}, piTask("q-conflict", "qwen4"), piTask("aux-ok", "embed-local/aux"))
	next := n.assigned()
	if len(next) != 1 {
		t.Fatalf("expected only disjoint-GPU aux-ok placed, got %v", next)
	}
	if h.state(run, "q-conflict") != model.StatePending {
		t.Fatalf("q-conflict should stay pending while Mistral holds GPU 1")
	}
	// While Mistral parent is executing, q-conflict is NOT starved (canDrain=true).
	h.clock.Advance(45 * time.Second)
	n.poll()
	h.e.Tick()
	if h.state(run, "q-conflict") != model.StatePending {
		t.Fatalf("q-conflict falsely starved while executing Mistral holds GPU 1: %s", h.state(run, "q-conflict"))
	}

	// 2. Waiting parent retains GPU affinity against conflicting Qwen4 (waiting-only deadlock -> Starved=true),
	// while still allowing same-model Mistral child!
	n.done(next[0]) // finish aux-ok
	rep := n.held[parentAtt]
	rep.Waiting = true
	n.held[parentAtt] = rep
	n.poll()

	h.declare(run, Caller{Attempt: parentAtt}, piTask("m-child", "mistral"))
	childPlaced := n.assigned()
	if len(childPlaced) != 1 {
		t.Fatalf("same-model child should place while Mistral parent waits: %v", childPlaced)
	}
	if h.state(run, "q-conflict") != model.StatePending {
		t.Fatalf("conflicting q-conflict bypassed waiting parent GPU affinity")
	}
	n.done(childPlaced[0])
	// Only waiting parent remains -> waiting-only deadlock -> q-conflict starves after pending_timeout_seconds (30s).
	for range 4 {
		h.clock.Advance(10 * time.Second)
		n.poll()
		h.e.Tick()
	}
	if h.state(run, "q-conflict") != model.StateFailed {
		t.Fatalf("expected waiting-only GPU deadlock to fail unschedulable, got %s", h.state(run, "q-conflict"))
	}
	n.done(parentAtt)

	// 3. External Busy > 0 on Mistral + unrelated cloud AgY task running on anton MUST still starve Qwen4!
	h.declare(run, Caller{}, api.TaskRequest{ID: "cloud-agy", Harness: "agy", Model: "gemini-4-neon-high", Prompt: "cloud"})
	cloudPlaced := n.assigned()
	if len(cloudPlaced) != 1 {
		t.Fatalf("expected cloud task placed on anton, got %v", cloudPlaced)
	}
	n.start(cloudPlaced[0])

	n.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Busy: 2},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelSleeping, Slots: 8, Busy: 0},
	}
	n.poll()

	h.declare(run, Caller{}, piTask("q-ext", "qwen4"))
	for range 4 {
		h.clock.Advance(10 * time.Second)
		n.poll()
		h.e.Tick()
	}
	if h.state(run, "q-ext") != model.StateFailed {
		t.Fatalf("external GPU busy + unrelated cloud task must still starve q-ext after timeout, got %s", h.state(run, "q-ext"))
	}
}

func TestGPUAwareLeasesAndUntriedOfflineFallback(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("anton", gpuNodeInfo(1))
	n1.inference = []api.InferenceModel{
		{Model: "mistral5-local/mistral5-nano", State: api.ModelReady, Slots: 16, Busy: 0},
		{Model: "qwen4-local/qwen4-35b-mxfp8", State: api.ModelOffline},
	}
	n1.poll()

	// Acquire Mistral lease on GPU 1.
	l, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "mistral", Slots: 6, Holder: "sf", TTLSeconds: 180,
	})
	if err != nil {
		t.Fatalf("AcquireLease mistral: %v", err)
	}
	// Conflicting Qwen4 lease on GPU 1 must be rejected!
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "qwen4", Slots: 1, Holder: "other", TTLSeconds: 60,
	}); errCode(err) != api.CodeConflict {
		t.Fatalf("expected GPU conflict on qwen4 lease, got %v", err)
	}
	// Disjoint GPU 0 lease ("embed-local/aux") is allowed!
	if _, err := h.e.AcquireLease(api.AcquireLeaseRequest{
		Node: "anton", Model: "embed-local/aux", Slots: 1, Holder: "aux", TTLSeconds: 60,
	}); err != nil {
		t.Fatalf("disjoint GPU 0 lease should succeed: %v", err)
	}
	// Server-computed Economics must show 0/6 effective free Mistral slots to an unrelated run!
	econ := h.e.Economics("", "")
	foundMistral := false
	for _, c := range econ.Candidates {
		if c.Node == "anton" && c.Model == "mistral5-local/mistral5-nano" {
			foundMistral = true
			if c.Capacity.EffectiveFreeSlots == nil || *c.Capacity.EffectiveFreeSlots != 0 {
				t.Fatalf("expected 0 effective free Mistral slots under 6/6 external lease, got %+v", c.Capacity)
			}
		}
	}
	if !foundMistral {
		t.Fatalf("expected anton mistral candidate in Economics")
	}

	// RenewLease stays self-conflict-free!
	if _, err := h.e.RenewLease(l.ID, api.RenewLeaseRequest{TTLSeconds: 120}); err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	// Cloud task on anton is NOT blocked by Mistral GPU lease!
	run := h.run(piSpec(4))
	h.declare(run, Caller{}, api.TaskRequest{ID: "cloud-ok", Harness: "agy", Model: "gemini-4-neon-high", Prompt: "cloud"})
	if got := n1.assigned(); len(got) != 1 {
		t.Fatalf("model lease blocked unrelated cloud task on anton: %v", got)
	}

	// Untried-vs-offline fix: node b is untried but ModelOffline; retry MUST fall back to online node a!
	a := piNode("a", []string{"local/m"})
	b := piNode("b", []string{"local/m"})
	a.Inference = []api.InferenceModel{{Model: "local/m", State: api.ModelReady, Slots: 4, Busy: 0}}
	b.Inference = []api.InferenceModel{{Model: "local/m", State: api.ModelOffline}}
	w := modelWant("retry-t", "local/m")
	w.Avoid = map[model.NodeID]bool{"a": true}
	plan := Place([]Want{w}, nil, []Offer{a, b}, nil)
	if len(plan.Placed) != 1 || plan.Placed[0].Node != "a" {
		t.Fatalf("retry trapped by untried offline node b: placed=%+v missed=%+v", plan.Placed, plan.Missed)
	}
}

func TestReloadPolicyRetainsLastKnownGood(t *testing.T) {
	failReload := false
	cfg := Config{
		Models: map[string]api.ModelProfile{
			"codex:gpt-6.3-astra": {QualityTier: "apex", SpeedTier: "medium", Billing: "subscription", CostTier: "apex"},
		},
		Scheduler: api.SchedulerPolicy{Mode: "shadow", MaxWaitSeconds: 45, ETAMargin: 1.25},
		ReloadPolicy: func() (PolicySnapshot, error) {
			if failReload {
				return PolicySnapshot{}, errors.New("bad toml")
			}
			return PolicySnapshot{
				Models: map[string]api.ModelProfile{
					"codex:gpt-6.3-astra": {QualityTier: "apex", SpeedTier: "fast", Billing: "subscription", CostTier: "apex"},
				},
				Scheduler: api.SchedulerPolicy{Mode: "rank_fit", MaxWaitSeconds: 30, ETAMargin: 1.20},
			}, nil
		},
	}
	e, err := New(newMemStore(), cfg, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.ReloadPolicy()
	if err != nil || res.PolicyRev != 2 || res.Scheduler.Mode != "rank_fit" {
		t.Fatalf("ReloadPolicy success = (%+v, %v)", res, err)
	}
	failReload = true
	if _, err := e.ReloadPolicy(); err == nil {
		t.Fatalf("expected reload error")
	}
	ec := e.Economics("", "")
	if ec.PolicyRev != 2 || ec.Scheduler.Mode != "rank_fit" || ec.Profiles["codex:gpt-6.3-astra"].SpeedTier != "fast" {
		t.Fatalf("failed reload corrupted last-known-good policy: %+v", ec)
	}
}
