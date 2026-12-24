package server

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func offer(id model.NodeID, cpu float64, mib, maxTasks int) Offer {
	return Offer{ID: id, Info: nodeInfo(1, cpu, mib, maxTasks), Live: true}
}

func with(o Offer, f func(*Offer)) Offer { f(&o); return o }

// claudeCap sets the node's own max_concurrent for the claude harness.
func claudeCap(o Offer, n int) Offer {
	h := o.Info.Harnesses["claude"]
	h.MaxConcurrent = n
	o.Info.Harnesses["claude"] = h
	return o
}

func want(a model.AttemptID, cpu float64, mib int) Want {
	return Want{Run: "r1", Task: model.TaskID(a), Attempt: a, Declared: t0, Harness: "claude",
		Res: res(cpu, mib), MaxParallel: 8}
}

func wantWith(a model.AttemptID, f func(*Want)) Want { w := want(a, 1, 1024); f(&w); return w }

func hold(a model.AttemptID, node model.NodeID, cpu float64, mib int) Holding {
	return Holding{Run: "r1", Node: node, Harness: "claude", Res: res(cpu, mib)}
}

func waitingHold(a model.AttemptID, node model.NodeID, cpu float64, mib int) Holding {
	h := hold(a, node, cpu, mib)
	h.Waiting = true
	return h
}

func TestPlacePiInference(t *testing.T) {
	const selector = "local/qwen"
	// Without a verified free slot on b, both locality and load favor a.
	a := piNode("a", []string{selector})
	b := piNode("b", []string{selector})
	w := modelWant("task", selector)
	w.Near = a.ID
	pinned, retry, bare, other := w, w, w, w
	pinned.Placement.Node = a.ID
	retry.Avoid = map[model.NodeID]bool{b.ID: true}
	bare.Model = "qwen"
	other.Harness = "claude"
	ready := api.InferenceModel{Model: selector, State: api.ModelReady, Slots: 2, Busy: 1}
	for _, tt := range []struct {
		name   string
		task   Want
		report api.InferenceModel
		want   model.NodeID
	}{
		{"one free slot beats locality and load", w, ready, "b"},
		{"pin beats the warm node", pinned, ready, "a"},
		{"retry avoids the warm node", retry, ready, "a"},
		{"bare ID canonicalizes to unique provider/id", bare, ready, "b"},
		{"other harness", other, ready, "a"},
		{"different provider", w, api.InferenceModel{Model: "other/qwen", State: api.ModelReady, Slots: 1}, "a"},
		{"inventory wildcard", w, api.InferenceModel{Model: "local/*", State: api.ModelReady, Slots: 1}, "a"},
		{"loading", w, api.InferenceModel{Model: selector, State: api.ModelLoading, Slots: 1}, "a"},
		{"unknown slots", w, api.InferenceModel{Model: selector, State: api.ModelReady}, "a"},
		{"unknown occupancy", w, api.InferenceModel{Model: selector, State: api.ModelReady, Slots: 1, Busy: -1}, "a"},
		{"full", w, api.InferenceModel{Model: selector, State: api.ModelReady, Slots: 1, Busy: 1}, "a"},
		{"queued", w, api.InferenceModel{Model: selector, State: api.ModelReady, Slots: 1, Queued: 1}, "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b.Inference = []api.InferenceModel{tt.report}
			plan := Place([]Want{tt.task}, []Holding{hold("x", "b", 1, 1024)}, []Offer{a, b}, nil)
			if len(plan.Placed) != 1 || plan.Placed[0].Node != tt.want {
				t.Fatalf("placed %v, missed %v, want %s", plan.Placed, plan.Missed, tt.want)
			}
		})
	}
}

func TestPlace(t *testing.T) {
	big := offer("n1", 4, 8192, 4)
	tests := []struct {
		name   string
		wants  []Want
		holds  []Holding
		nodes  []Offer
		limits map[string]int
		placed []string          // attempt@node in placement order
		missed map[string]string // attempt -> reason
		starve map[string]bool   // attempt -> starved, for missed ones
	}{
		// Filter.
		{
			name: "no node at all", wants: []Want{want("a", 1, 1024)},
			missed: map[string]string{"a": "no node is registered"}, starve: map[string]bool{"a": true},
		},
		{
			name:  "task pinned to an unknown node",
			wants: []Want{wantWith("a", func(w *Want) { w.Placement.Node = "n9" })}, nodes: []Offer{big},
			missed: map[string]string{"a": "pinned to node n9, which is not registered"},
			starve: map[string]bool{"a": true},
		},
		{
			name:  "task pin beats load",
			wants: []Want{wantWith("a", func(w *Want) { w.Placement.Node = "n2" })},
			holds: []Holding{hold("x", "n2", 3, 4096)}, nodes: []Offer{big, offer("n2", 4, 8192, 4)},
			placed: []string{"a@n2"},
		},
		{
			name:  "deps = bind pins to the origin node",
			wants: []Want{wantWith("a", func(w *Want) { w.Pin = "n2" })},
			nodes: []Offer{big, offer("n2", 4, 8192, 4)}, placed: []string{"a@n2"},
		},
		{
			name:   "explicit node conflicts with checkout bind",
			wants:  []Want{wantWith("a", func(w *Want) { w.Pin, w.Placement.Node = "n1", "n2" })},
			nodes:  []Offer{big, offer("n2", 4, 8192, 4)},
			missed: map[string]string{"a": "requested node n2 conflicts with deps = bind on node n1"},
			starve: map[string]bool{"a": true},
		},
		{
			name:  "origin node missing",
			wants: []Want{wantWith("a", func(w *Want) { w.Pin = "home" })}, nodes: []Offer{big},
			missed: map[string]string{"a": "deps = bind pins the run to node home, which is not registered"},
			starve: map[string]bool{"a": true},
		},
		{
			name:  "only node offline",
			wants: []Want{want("a", 1, 1024)}, nodes: []Offer{with(big, func(o *Offer) { o.Live = false })},
			missed: map[string]string{"a": "node n1 is offline"}, starve: map[string]bool{"a": true},
		},
		{
			name:  "every node offline",
			wants: []Want{want("a", 1, 1024)},
			nodes: []Offer{
				with(big, func(o *Offer) { o.Live = false }),
				with(offer("n2", 4, 8192, 4), func(o *Offer) { o.Live = false }),
			},
			missed: map[string]string{"a": "no node is online"}, starve: map[string]bool{"a": true},
		},
		{
			name:   "draining node takes nothing new",
			wants:  []Want{want("a", 1, 1024)},
			nodes:  []Offer{with(big, func(o *Offer) { o.Draining = true }), offer("n2", 1, 2048, 1)},
			placed: []string{"a@n2"},
		},
		{
			name:  "only node draining",
			wants: []Want{want("a", 1, 1024)}, nodes: []Offer{with(big, func(o *Offer) { o.Draining = true })},
			missed: map[string]string{"a": "node n1 is draining"}, starve: map[string]bool{"a": true},
		},
		{
			name:   "host prerequisites failed despite a ready harness",
			wants:  []Want{want("a", 1, 1024)},
			nodes:  []Offer{with(big, func(o *Offer) { o.Info.Problems = []string{"systemd unavailable"} }), offer("n2", 4, 8192, 4)},
			placed: []string{"a@n2"},
		},
		{
			name:   "checks also require a working host",
			wants:  []Want{wantWith("a", func(w *Want) { w.Harness = "" })},
			nodes:  []Offer{with(big, func(o *Offer) { o.Info.Problems = []string{"systemd unavailable"} })},
			missed: map[string]string{"a": "node n1 failed host checks (systemd unavailable)"}, starve: map[string]bool{"a": true},
		},
		{
			name:  "harness not installed",
			wants: []Want{wantWith("a", func(w *Want) { w.Harness = "codex" })}, nodes: []Offer{big},
			missed: map[string]string{"a": "no machine can run codex (n1: not installed)"}, starve: map[string]bool{"a": true},
		},
		{
			name:  "harness installed but not logged in",
			wants: []Want{want("a", 1, 1024)},
			nodes: []Offer{with(big, func(o *Offer) {
				o.Info.Harnesses = map[string]api.HarnessStatus{"claude": {Installed: true}}
			})},
			missed: map[string]string{"a": "no machine can run claude (n1: not logged in)"}, starve: map[string]bool{"a": true},
		},
		{
			name:  "checks need no harness",
			wants: []Want{wantWith("a", func(w *Want) { w.Harness = "" })},
			nodes: []Offer{with(big, func(o *Offer) { o.Info.Harnesses = nil })}, placed: []string{"a@n1"},
		},
		{
			name: "labels must all match",
			wants: []Want{wantWith("a", func(w *Want) {
				w.Placement.Labels = map[string]string{"gpu": "true", "zone": "b"}
			})},
			nodes: []Offer{
				with(big, func(o *Offer) { o.Info.Labels = map[string]string{"gpu": "true", "zone": "a"} }),
				with(offer("n2", 4, 8192, 4), func(o *Offer) { o.Info.Labels = map[string]string{"gpu": "true", "zone": "b"} }),
			},
			placed: []string{"a@n2"},
		},
		{
			name:  "no node has the label",
			wants: []Want{wantWith("a", func(w *Want) { w.Placement.Labels = map[string]string{"gpu": "true"} })},
			nodes: []Offer{big}, missed: map[string]string{"a": "no machine has label gpu=true"},
			starve: map[string]bool{"a": true},
		},
		{
			name: "labels exist but never together",
			wants: []Want{wantWith("a", func(w *Want) {
				w.Placement.Labels = map[string]string{"gpu": "true", "zone": "b"}
			})},
			nodes: []Offer{
				with(big, func(o *Offer) { o.Info.Labels = map[string]string{"gpu": "true"} }),
				with(offer("n2", 4, 8192, 4), func(o *Offer) { o.Info.Labels = map[string]string{"zone": "b"} }),
			},
			missed: map[string]string{"a": "no machine has labels gpu=true, zone=b"}, starve: map[string]bool{"a": true},
		},
		{
			name: "request larger than any node", wants: []Want{want("a", 8, 1024)}, nodes: []Offer{big},
			missed: map[string]string{"a": "asks for 8 CPUs; the largest machine has 4"},
			starve: map[string]bool{"a": true},
		},
		// Capacity.
		{
			name:  "memory is never overcommitted",
			wants: []Want{want("a", 1, 2048)}, holds: []Holding{hold("x", "n1", 1, 7000)}, nodes: []Offer{big},
			missed: map[string]string{"a": "waiting for capacity on n1 (memory 7000+2048/8192 MiB)"}, starve: map[string]bool{"a": false},
		},
		{
			name:  "cpu may be overcommitted up to the node's factor",
			wants: []Want{want("a", 2, 1024), want("b", 2, 1024)}, holds: []Holding{hold("x", "n1", 2, 1024)},
			nodes:  []Offer{with(offer("n1", 2, 8192, 8), func(o *Offer) { o.Info.CPUOvercommit = 2 })},
			placed: []string{"a@n1"}, missed: map[string]string{"b": "waiting for capacity on n1 (cpu 4+2/4)"},
			starve: map[string]bool{"b": false},
		},
		{
			name:  "node max_tasks",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes:  []Offer{offer("n1", 4, 8192, 1)},
			missed: map[string]string{"a": "waiting for capacity on n1 (max_tasks 1/1: claude×1)"}, starve: map[string]bool{"a": false},
		},
		{
			name: "run max_parallel",
			wants: []Want{
				wantWith("a", func(w *Want) { w.MaxParallel = 1 }),
				wantWith("b", func(w *Want) { w.Run, w.MaxParallel = "r2", 1 }),
			},
			holds: []Holding{hold("x", "n1", 1, 1024)}, nodes: []Offer{big},
			placed: []string{"b@n1"}, missed: map[string]string{"a": "run is at policy.max_parallel = 1"},
			starve: map[string]bool{"a": false},
		},
		{
			name:  "harness max_concurrent, checks exempt",
			wants: []Want{want("a", 1, 1024), wantWith("k", func(w *Want) { w.Harness = "" })},
			holds: []Holding{hold("x", "n1", 1, 1024)}, nodes: []Offer{big}, limits: map[string]int{"claude": 1},
			placed: []string{"k@n1"}, missed: map[string]string{"a": "claude is at max_concurrent = 1"},
			starve: map[string]bool{"a": false},
		},
		{
			name:  "max_concurrent 0 is unlimited",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes: []Offer{big}, limits: map[string]int{"claude": 0}, placed: []string{"a@n1"},
		},
		{
			name:  "node max_concurrent holds the harness on that node",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes:  []Offer{claudeCap(offer("n1", 4, 8192, 4), 1)},
			missed: map[string]string{"a": "waiting for capacity on n1 (claude max_concurrent 1/1)"}, starve: map[string]bool{"a": false},
		},
		{
			name:  "node max_concurrent picks a node without the limit",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes: []Offer{
				claudeCap(offer("n1", 4, 8192, 4), 1),
				offer("n2", 4, 8192, 4),
			},
			placed: []string{"a@n2"},
		},
		{
			name:  "global and per-node max_concurrent together",
			wants: []Want{want("a", 1, 1024), want("b", 1, 1024)}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes: []Offer{
				claudeCap(offer("n1", 4, 8192, 4), 1),
				offer("n2", 4, 8192, 4),
			},
			limits: map[string]int{"claude": 2},
			placed: []string{"a@n2"},
			// a avoids n1's full per-node slot and fills the global cap; b waits on the cap.
			missed: map[string]string{"b": "claude is at max_concurrent = 2"}, starve: map[string]bool{"b": false},
		},
		{
			name:  "node max_concurrent 0 is unlimited",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes:  []Offer{offer("n1", 4, 8192, 4)},
			placed: []string{"a@n1"},
		},
		{
			name:  "waiting attempts free the node harness slot",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{waitingHold("x", "n1", 4, 1024)},
			nodes:  []Offer{claudeCap(offer("n1", 4, 8192, 4), 1)},
			placed: []string{"a@n1"},
		},
		{
			name:  "checks ignore the node harness limit",
			wants: []Want{wantWith("k", func(w *Want) { w.Harness = "" })}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes:  []Offer{claudeCap(offer("n1", 4, 8192, 4), 1)},
			placed: []string{"k@n1"},
		},
		{
			name:  "waiting attempts free node, run and harness slots",
			wants: []Want{wantWith("a", func(w *Want) { w.MaxParallel = 1 })},
			holds: []Holding{waitingHold("x", "n1", 4, 1024)}, nodes: []Offer{offer("n1", 4, 8192, 1)},
			limits: map[string]int{"claude": 1}, placed: []string{"a@n1"},
		},
		{
			name:  "waiting attempts keep their memory and starve the task",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{waitingHold("x", "n1", 1, 8000)},
			nodes:  []Offer{big},
			missed: map[string]string{"a": "waiting for capacity on n1 (memory 8000+1024/8192 MiB)"}, starve: map[string]bool{"a": true},
		},
		// Rank.
		{
			name:  "same node as the from predecessor beats load",
			wants: []Want{wantWith("a", func(w *Want) { w.Near = "n2" })},
			holds: []Holding{hold("x", "n2", 2, 4096)}, nodes: []Offer{big, offer("n2", 4, 8192, 4)},
			placed: []string{"a@n2"},
		},
		{
			name:  "least loaded first",
			wants: []Want{want("a", 1, 1024)}, holds: []Holding{hold("x", "n1", 1, 1024)},
			nodes: []Offer{big, offer("n2", 4, 8192, 4)}, placed: []string{"a@n2"},
		},
		{
			name: "node id breaks ties", wants: []Want{want("a", 1, 1024)},
			nodes: []Offer{offer("n2", 4, 8192, 4), big}, placed: []string{"a@n1"},
		},
		{
			name:  "avoid previously failed node ahead of locality and load",
			wants: []Want{wantWith("a", func(w *Want) { w.Near = "n1"; w.Avoid = map[model.NodeID]bool{"n1": true} })},
			holds: []Holding{hold("x", "n2", 2, 4096)}, nodes: []Offer{big, offer("n2", 4, 8192, 4)},
			placed: []string{"a@n2"},
		},
		{
			name:  "falls back to avoided node when it is the only feasible one",
			wants: []Want{wantWith("a", func(w *Want) { w.Avoid = map[model.NodeID]bool{"n1": true} })},
			nodes: []Offer{big}, placed: []string{"a@n1"},
		},
		{
			name:   "a retry waits for a busy untried node rather than go back to the avoided one",
			wants:  []Want{wantWith("a", func(w *Want) { w.Avoid = map[model.NodeID]bool{"n1": true} })},
			holds:  []Holding{hold("x", "n2", 1, 1024)},
			nodes:  []Offer{offer("n1", 4, 8192, 1), offer("n2", 4, 8192, 1)},
			missed: map[string]string{"a": "waiting for capacity on n2 (max_tasks 1/1: claude×1)"},
			starve: map[string]bool{"a": false}, // x on n2 will finish
		},
		{
			name: "a retry uses an avoided node when no untried node passes the filter",
			wants: []Want{wantWith("a", func(w *Want) {
				w.Avoid = map[model.NodeID]bool{"n1": true}
				w.Placement.Labels = map[string]string{"os": "linux"}
			})},
			holds: []Holding{hold("x", "n2", 1, 1024)},
			nodes: []Offer{
				with(offer("n1", 4, 8192, 1), func(o *Offer) { o.Info.Labels = map[string]string{"os": "linux"} }),
				offer("n2", 4, 8192, 1),
			},
			placed: []string{"a@n1"},
		},
		// Fairness.
		{
			name: "oldest declaration first across runs",
			wants: []Want{
				wantWith("young", func(w *Want) { w.Declared = t0.Add(time.Minute) }),
				wantWith("old", func(w *Want) { w.Run = "r2" }),
			},
			nodes: []Offer{offer("n1", 4, 8192, 1)}, placed: []string{"old@n1"},
			missed: map[string]string{"young": "waiting for capacity on n1 (max_tasks 1/1: claude×1)"},
			starve: map[string]bool{"young": false}, // the attempt placed this pass will finish
		},
		{
			name:  "a task that does not fit does not block later ones",
			wants: []Want{want("huge", 4, 8000), wantWith("small", func(w *Want) { w.Declared = t0.Add(time.Second) })},
			holds: []Holding{hold("x", "n1", 1, 1024)}, nodes: []Offer{big},
			placed: []string{"small@n1"}, missed: map[string]string{"huge": "waiting for capacity on n1 (memory 1024+8000/8192 MiB)"},
			starve: map[string]bool{"huge": false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := Place(tt.wants, tt.holds, tt.nodes, tt.limits)
			var placed []string
			for _, p := range plan.Placed {
				placed = append(placed, fmt.Sprintf("%s@%s", p.Attempt, p.Node))
				if p.Epoch != 1 {
					t.Errorf("%s placed at epoch %d, want the node's 1", p.Attempt, p.Epoch)
				}
			}
			if !slices.Equal(placed, tt.placed) {
				t.Errorf("placed %v, want %v", placed, tt.placed)
			}
			missed, starve := map[string]string{}, map[string]bool{}
			for a, m := range plan.Missed {
				missed[string(a)], starve[string(a)] = m.Reason, m.Starved
			}
			if !maps.Equal(missed, orEmpty(tt.missed)) {
				t.Errorf("missed %v, want %v", missed, tt.missed)
			}
			if !maps.Equal(starve, orEmptyB(tt.starve)) {
				t.Errorf("starved %v, want %v", starve, tt.starve)
			}
		})
	}
}

func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func orEmptyB(m map[string]bool) map[string]bool {
	if m == nil {
		return map[string]bool{}
	}
	return m
}

func TestWarmPreferenceAccountsForBatchAndExistingAgents(t *testing.T) {
	const selector = "local/qwen"
	a, b := piNode("a", []string{selector}), piNode("b", []string{selector})
	b.Inference = []api.InferenceModel{{Model: selector, State: api.ModelReady, Slots: 2, Busy: 1}}
	first, second := modelWant("first", selector), modelWant("second", selector)
	first.Near, second.Near = "a", "a"
	nodes := []Offer{a, b}
	p := Place([]Want{first, second}, nil, nodes, nil)
	if len(p.Placed) != 2 || p.Placed[0].Node != "b" || p.Placed[1].Node != "a" {
		t.Fatalf("one available model slot influenced multiple placements: %+v", p)
	}
	held := Holding{Node: "b", Harness: "pi", Model: selector, Res: res(1, 1024)}
	for _, tc := range []struct {
		holds []Holding
		want  model.NodeID
	}{
		{[]Holding{held}, "b"},       // live occupancy can already include this worker
		{[]Holding{held, held}, "a"}, // both are committed, even during tool calls
	} {
		p = Place([]Want{first}, tc.holds, nodes, nil)
		if len(p.Placed) != 1 || p.Placed[0].Node != tc.want {
			t.Fatalf("%d held: %+v, want %s", len(tc.holds), p, tc.want)
		}
	}
}

func TestCriticalPathDependentsPrioritizedWithinBatch(t *testing.T) {
	// Within the same declaration batch (same Declared timestamp), tasks with
	// more downstream dependents must place ahead of earlier-ordered leaf tasks.
	leaf := wantWith("leaf", func(w *Want) { w.Order = 0; w.Dependents = 0 })
	mid := wantWith("mid", func(w *Want) { w.Order = 1; w.Dependents = 1 })
	crit := wantWith("crit", func(w *Want) { w.Order = 2; w.Dependents = 3 })
	p := Place([]Want{leaf, mid, crit}, nil, []Offer{offer("n1", 4, 8192, 2)}, nil)
	if len(p.Placed) != 2 || p.Placed[0].Attempt != "crit" || p.Placed[1].Attempt != "mid" {
		t.Fatalf("expected critical-path tasks placed first, got %+v", p.Placed)
	}
	if _, ok := p.Missed["leaf"]; !ok {
		t.Fatalf("expected leaf task to wait when slots are full, missed=%+v", p.Missed)
	}

	// Cross-run fairness: an older declaration still beats a newer high-dependent task.
	oldRunLeaf := wantWith("old-leaf", func(w *Want) { w.Run = "r1"; w.Declared = t0; w.Dependents = 0 })
	newRunCrit := wantWith("new-crit", func(w *Want) { w.Run = "r2"; w.Declared = t0.Add(time.Second); w.Dependents = 5 })
	p2 := Place([]Want{newRunCrit, oldRunLeaf}, nil, []Offer{offer("n1", 4, 8192, 1)}, nil)
	if len(p2.Placed) != 1 || p2.Placed[0].Attempt != "old-leaf" {
		t.Fatalf("older run must retain cross-run fairness, got %+v", p2.Placed)
	}

	// Verify downstreamDependentCounts computes transitive non-terminal dependents.
	run := &model.Run{
		ID:     "r1",
		Status: model.StatusOpen,
		Order:  []model.TaskID{"leaf", "core", "mid", "final", "done-dep"},
		Tasks: map[model.TaskID]*model.Task{
			"leaf":     {Spec: model.TaskSpec{ID: "leaf"}, State: model.StatePending},
			"core":     {Spec: model.TaskSpec{ID: "core"}, State: model.StatePending},
			"mid":      {Spec: model.TaskSpec{ID: "mid", From: []model.TaskID{"core"}}, State: model.StateBlocked},
			"final":    {Spec: model.TaskSpec{ID: "final", Ref: []model.TaskID{"mid"}}, State: model.StateBlocked},
			"done-dep": {Spec: model.TaskSpec{ID: "done-dep", From: []model.TaskID{"leaf"}}, State: model.StateDone},
		},
	}
	deps := downstreamDependentCounts(run)
	if deps["core"] != 2 || deps["mid"] != 1 || deps["leaf"] != 0 {
		t.Fatalf("downstreamDependentCounts = %+v, want core=2 mid=1 leaf=0", deps)
	}
}

func TestCapacityReportsDiscoveredHarnesses(t *testing.T) {
	ld := newLoad([]Holding{
		{Node: "n", Harness: "custom"},
		{Node: "n"},
		{Node: "n", Harness: "custom", Waiting: true},
		{Node: "other", Harness: "custom"},
	})
	if got := ld.nodeHarnessSummary("n"); got != "custom×1, checks×1" {
		t.Errorf("load breakdown = %q", got)
	}
	h := newHarness(t)
	info := nodeInfo(1, 4, 8192, 4)
	info.Harnesses["custom"] = api.HarnessStatus{Installed: true, Ready: true, Models: []string{"test-model"}}
	h.node("n", info)
	if !slices.ContainsFunc(h.e.Economics("", "").Candidates, func(c api.CandidateEconomics) bool {
		return c.Node == "n" && c.Harness == "custom" && c.Model == "test-model"
	}) {
		t.Error("advertised harness model missing from economics")
	}
}
