package client

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

// Advertise real harness names without starting any provider processes.
// Leave defaults.harness unset to exercise the built-in policy.
func autoWorkerEnv(t *testing.T, harnesses ...string) *testEnv {
	t.Helper()
	e := newEnv(t, map[string]string{"swarm.toml": `
[workspace]
deps = "none"
[roles.reviewer]
harness = "claude"
`})
	if len(harnesses) != 0 {
		if err := registerAutoWorker(e, harnesses...); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func registerAutoWorker(e *testEnv, harnesses ...string) error {
	info := api.NodeInfo{
		Protocol: api.ProtocolVersion, Epoch: 1, OS: "linux", Arch: "amd64",
		CPU: 8, CPUOvercommit: 1, MemoryMiB: 16384, MaxTasks: 4,
		Harnesses: make(map[string]api.HarnessStatus),
	}
	for _, h := range harnesses {
		info.Harnesses[h] = api.HarnessStatus{Installed: true, Ready: true}
	}
	_, err := e.api.Register(e.ctx, "worker", info)
	return err
}

func autoLead(e *testEnv, dir, lead string) *Session {
	e.t.Helper()
	s, err := Open(e.ctx, Options{Dir: dir, API: e.api, Getenv: e.getenv, LeadHarness: lead})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { s.Close() })
	return s
}

func TestAutoWorkerSingleEligibleAssignment(t *testing.T) {
	e := autoWorkerEnv(t, "agy")
	s := autoLead(e, e.repo, "")
	a, err := s.Spawn(e.ctx, SpawnRequest{Task: "inspect the checkout"})
	if err != nil || a.Harness != "agy" {
		t.Fatalf("spawn = %+v, %v", a, err)
	}
	p, err := e.api.Poll(e.ctx, "worker", api.PollRequest{Epoch: 1})
	if err != nil || len(p.Assignments) != 1 || p.Assignments[0].Task.Harness != a.Harness {
		t.Fatalf("poll = %+v, %v", p, err)
	}
}

func TestAutoWorkerWaitForNode(t *testing.T) {
	for _, action := range []string{"register", "cancel"} {
		t.Run(action, func(t *testing.T) {
			e := autoWorkerEnv(t)
			ctx, cancel := context.WithCancel(e.ctx)
			defer cancel()

			// Wait for a retry to prove the first empty fleet was transient.
			// Trigger the change after the second response, without sleeps.
			var probes atomic.Int32
			e.wrap = func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					next.ServeHTTP(w, r)
					if r.URL.Path != api.RouteResolveWorker.Expand() || probes.Add(1) != 2 {
						return
					}
					if action == "cancel" {
						cancel()
					} else if err := registerAutoWorker(e, "codex"); err != nil {
						t.Errorf("register: %v", err)
						cancel()
					}
				})
			}
			e.restartServer()
			s := autoLead(e, e.repo, "")
			a, err := s.Spawn(ctx, SpawnRequest{Task: "wait for a worker"})
			if action == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled spawn: %v", err)
				}
				if runs, err := e.api.Runs(e.ctx, ""); err != nil || len(runs) != 0 || s.store != nil {
					t.Fatalf("canceled spawn: runs=%v store=%t err=%v", runs, s.store != nil, err)
				}
			} else if err != nil || a.Harness != "codex" {
				t.Fatalf("spawn after registration = %+v, %v", a, err)
			}
		})
	}
}

func TestAutoWorkerAmbiguityBeforeSnapshot(t *testing.T) {
	e := autoWorkerEnv(t, "codex", "claude")
	s := autoLead(e, e.repo, "")
	_, err := s.Spawn(e.ctx, SpawnRequest{Task: "ambiguous"})
	mustErr(t, err, "harness", "claude", "codex")

	_, err = s.SpawnBatch(e.ctx, SpawnBatchRequest{Tasks: []BatchTaskSpec{
		{Task: "pinned", Harness: "claude"}, {Task: "ambiguous"},
	}})
	mustErr(t, err, "harness", "claude", "codex")
	for _, preview := range []bool{true, false} {
		_, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Task: "ambiguous", Preview: preview})
		var selection *WorkerSelectionError
		if !errors.As(err, &selection) || selection.Worker == nil ||
			!slices.Contains(selection.Worker.Eligible, "codex") || !slices.Contains(selection.Worker.Eligible, "claude") {
			t.Fatalf("flow preview=%t: expected eligible worker choices, got %v", preview, err)
		}
	}
	if runs, err := e.api.Runs(e.ctx, ""); err != nil || len(runs) != 0 || s.store != nil {
		t.Fatalf("ambiguous requests should precede snapshots and run creation: runs=%v store=%t err=%v", runs, s.store != nil, err)
	}
}

func TestAutoWorkerFirstImplicitBatch(t *testing.T) {
	e := autoWorkerEnv(t, "codex", "claude")
	s := autoLead(e, e.repo, "")

	// A fully pinned graph can run now without choosing a default for peers.
	first, err := s.SpawnBatch(e.ctx, SpawnBatchRequest{Tasks: []BatchTaskSpec{
		{ID: "build", Task: "build", Harness: "claude", Hold: true},
		{ID: "review", Task: "review", Role: "reviewer", From: []string{"build"}},
	}})
	if err != nil || len(first.Agents) != 2 || first.Agents[1].Harness != "claude" {
		t.Fatalf("pinned batch = %+v, %v", first, err)
	}

	peer := autoLead(e, addWorktree(t, e.repo, "peer"), "codex")
	mixed := SpawnBatchRequest{Tasks: []BatchTaskSpec{
		{ID: "docs", Task: "document", Harness: "claude", Hold: true},
		{ID: "tests", Task: "test", Hold: true},
	}}
	next, err := peer.SpawnBatch(e.ctx, mixed)
	if err != nil || next.Run != first.Run || len(next.Agents) != 2 ||
		next.Agents[0].Harness != "claude" || next.Agents[1].Harness != "codex" {
		t.Fatalf("first implicit batch = %+v, %v", next, err)
	}
}

func TestAutoWorkerFlowHarness(t *testing.T) {
	e := autoWorkerEnv(t, "codex", "claude")
	s := autoLead(e, e.repo, "")
	req := SpawnFlowRequest{
		Flow: "implement-accept", Task: "build feature", Prefix: "trial", Preview: true, Harness: "unknown",
		Slices: []FlowSlice{
			{ID: "docs", Task: "write docs", Harness: "claude"},
			{ID: "code", Task: "build feature"},
			{ID: "tests", Task: "write tests", Role: "reviewer"},
		},
	}
	_, err := s.SpawnFlow(e.ctx, req)
	mustErr(t, err, "harness", "unknown")

	req.Harness = "codex"
	plan, err := s.SpawnFlow(e.ctx, req)
	want := []string{"claude", "codex", "claude", "codex"}
	if err != nil || plan.Worker != nil || len(plan.Tasks) != len(want) {
		t.Fatalf("explicit flow preview = %+v, %v", plan, err)
	}
	req.Preview = false
	got, err := s.SpawnFlow(e.ctx, req)
	if err != nil || len(got.Agents) != len(want) {
		t.Fatalf("explicit flow = %+v, %v", got, err)
	}
	for i, harness := range want {
		if plan.Tasks[i].Harness != harness || got.Agents[i].Harness != harness {
			t.Fatalf("task %d: preview %q, declared %q, want %q", i, plan.Tasks[i].Harness, got.Agents[i].Harness, harness)
		}
	}
	// An explicit choice for one flow must not bind the shared run's default.
	_, err = s.Spawn(e.ctx, SpawnRequest{Task: "ambiguous"})
	mustErr(t, err, "harness", "claude", "codex")
}

func TestAutoWorkerFlowPreviewAndSharedRun(t *testing.T) {
	e := autoWorkerEnv(t, "codex", "claude")
	s := autoLead(e, e.repo, "codex")
	req := SpawnFlowRequest{
		Flow: "implement-accept", Task: "build feature", Prefix: "trial", Preview: true,
		Slices: []FlowSlice{
			{ID: "docs", Task: "write docs", Harness: "claude"},
			{ID: "code", Task: "build feature"},
		},
	}
	plan, err := s.SpawnFlow(e.ctx, req)
	if err != nil || plan.Worker == nil || plan.Worker.Harness != "codex" || plan.Worker.Reason == "" ||
		len(plan.Tasks) != 3 || plan.Tasks[0].Harness != "claude" || plan.Tasks[1].Harness != "codex" || plan.Tasks[2].Harness != "codex" {
		t.Fatalf("preview = %+v, %v", plan, err)
	}
	if runs, err := e.api.Runs(e.ctx, ""); err != nil || len(runs) != 0 || s.store != nil {
		t.Fatalf("preview should be read-only: runs=%v store=%t err=%v", runs, s.store != nil, err)
	}
	req.Preview = false
	got, err := s.SpawnFlow(e.ctx, req)
	if err != nil || len(got.Agents) != len(plan.Tasks) {
		t.Fatalf("flow = %+v, %v", got, err)
	}
	for i, a := range got.Agents {
		if want := plan.Tasks[i]; a.ID != want.ID || a.Harness != want.Harness || a.Model != want.Model {
			t.Errorf("agent %+v differs from preview %+v", a, want)
		}
	}

	peer := autoLead(e, addWorktree(t, e.repo, "peer"), "claude")
	req.Preview, req.Prefix = true, "peer"
	preview, err := peer.SpawnFlow(e.ctx, req)
	if err != nil || preview.Worker == nil || preview.Worker.Harness != "codex" || len(preview.Tasks) != 3 || preview.Tasks[1].Harness != "codex" {
		t.Fatalf("peer preview = %+v, %v", preview, err)
	}
	a, err := peer.Spawn(e.ctx, SpawnRequest{Task: "follow up", Hold: true})
	if err != nil || a.Run != got.Run || a.Harness != "codex" {
		t.Fatalf("peer spawn = %+v, %v", a, err)
	}
}

func TestAutoWorkerPiBatchCapacity(t *testing.T) {
	e := autoWorkerEnv(t)
	const selector = "local/demo"
	_, err := e.api.Register(e.ctx, "worker", api.NodeInfo{
		Protocol: api.ProtocolVersion, Epoch: 1, CPU: 8, CPUOvercommit: 1, MemoryMiB: 16384, MaxTasks: 4,
		Harnesses: map[string]api.HarnessStatus{"pi": {Installed: true, Ready: true, Models: []string{"local/*"}, DefaultModel: selector}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.api.Poll(e.ctx, "worker", api.PollRequest{Epoch: 1, Inference: []api.InferenceModel{{Model: selector, State: api.ModelReady, Slots: 1}}}); err != nil {
		t.Fatal(err)
	}
	s := autoLead(e, e.repo, "pi")
	b, err := s.SpawnBatch(e.ctx, SpawnBatchRequest{Tasks: []BatchTaskSpec{{Task: "first"}, {Task: "second"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(b.Warnings, " "), "2 concurrent ready task(s) exceed 1 bounded warm local free slot") {
		t.Fatalf("missing capacity warning for default Pi model: %v", b.Warnings)
	}
}

func TestAutoWorkerColdStartWait(t *testing.T) {
	t.Run("status waits after auto-start", func(t *testing.T) {
		e := autoWorkerEnv(t)
		var probes atomic.Int32
		e.wrap = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r)
				if r.URL.Path == api.RouteResolveWorker.Expand() && probes.Add(1) == 2 {
					if err := registerAutoWorker(e, "codex"); err != nil {
						t.Errorf("register: %v", err)
					}
				}
			})
		}
		e.restartServer()
		s := autoLead(e, e.repo, "")
		s.autoStarted = true
		res, err := s.Status(e.ctx, StatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Worker == nil || res.Worker.Harness != "codex" {
			t.Fatalf("cold-start Status worker = %+v, want codex", res.Worker)
		}
		if len(res.Fleet) != 1 {
			t.Fatalf("cold-start Status fleet = %+v, want 1 registered node", res.Fleet)
		}
	})

	t.Run("flow preview waits after auto-start", func(t *testing.T) {
		e := autoWorkerEnv(t)
		var probes atomic.Int32
		e.wrap = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r)
				if r.URL.Path == api.RouteResolveWorker.Expand() && probes.Add(1) == 2 {
					if err := registerAutoWorker(e, "codex"); err != nil {
						t.Errorf("register: %v", err)
					}
				}
			})
		}
		e.restartServer()
		s := autoLead(e, e.repo, "")
		s.autoStarted = true
		plan, err := s.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Task: "build it", Preview: true})
		if err != nil || plan.Worker == nil || plan.Worker.Harness != "codex" {
			t.Fatalf("cold-start SpawnFlow preview = %+v, %v", plan, err)
		}
	})

	t.Run("empty already-running fleet returns immediately without waiting", func(t *testing.T) {
		e := autoWorkerEnv(t)
		var probes atomic.Int32
		e.wrap = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == api.RouteResolveWorker.Expand() {
					probes.Add(1)
				}
				next.ServeHTTP(w, r)
			})
		}
		e.restartServer()
		s := autoLead(e, e.repo, "")
		res, err := s.Status(e.ctx, StatusRequest{})
		if err != nil || res.Worker == nil || !res.Worker.Waiting {
			t.Fatalf("status on empty fleet = %+v, %v", res, err)
		}
		if got := probes.Load(); got != 1 {
			t.Fatalf("Status polled ResolveWorker %d times, want 1", got)
		}
		_, err = s.SpawnFlow(e.ctx, SpawnFlowRequest{Flow: "implement-accept", Task: "build it", Preview: true})
		var sel *WorkerSelectionError
		if !errors.As(err, &sel) || sel.Worker == nil || !sel.Worker.Waiting {
			t.Fatalf("preview on empty fleet = %v, want Waiting WorkerSelectionError", err)
		}
		if got := probes.Load(); got != 2 {
			t.Fatalf("SpawnFlow preview polled ResolveWorker %d total times, want 2", got)
		}
	})
}
