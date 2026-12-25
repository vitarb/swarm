package client

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestWorkerStatus(t *testing.T) {
	e := newEnv(t, map[string]string{"swarm.toml": "[workspace]\ndeps = \"none\"\n[defaults]\nharness = \"auto\"\nmemory_mib = 256\n"})
	register := func(harness string) {
		t.Helper()
		if _, err := e.api.Register(e.ctx, model.NodeID(harness), api.NodeInfo{
			Protocol: api.ProtocolVersion, Epoch: 1, CPU: 4, MemoryMiB: 8192,
			Harnesses: map[string]api.HarnessStatus{harness: {Installed: true, Ready: true}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	status := func(s *Session) *StatusResult {
		t.Helper()
		st, err := s.Status(e.ctx, StatusRequest{})
		if err != nil || st.Worker == nil {
			t.Fatalf("status: %+v, %v", st, err)
		}
		return st
	}

	s := e.session("lead")
	register("codex")
	st := status(s)
	if st.Run != nil || st.Worker.Harness != "codex" || st.Worker.Reason == "" || !slices.Equal(st.Worker.Eligible, []string{"codex"}) {
		t.Fatalf("idle status: run=%v worker=%+v", st.Run, st.Worker)
	}
	register("claude")
	st = status(s)
	if st.Worker.Harness != "" || st.Worker.Problem == "" || len(st.Worker.Eligible) != 2 || len(st.RepoRuns) != 0 {
		t.Fatalf("ambiguous status: worker=%+v runs=%+v", st.Worker, st.RepoRuns)
	}

	// The first inherited task freezes its lead's preference. A different
	// worktree should see that choice without joining or creating a run.
	peer := autoLead(e, addWorktree(t, e.repo, "worker-status"), "claude")
	if w := status(peer).Worker; w.Harness != "claude" {
		t.Fatalf("lead preference: %+v", w)
	}
	if _, err := peer.Spawn(e.ctx, SpawnRequest{Task: "held", Hold: true}); err != nil {
		t.Fatal(err)
	}
	if w := status(peer).Worker; w.Harness != "claude" || !strings.Contains(w.Reason, "frozen") {
		t.Fatalf("focused worker: %+v", w)
	}
	st = status(s)
	if st.Worker.Harness != "claude" || !strings.Contains(st.Worker.Reason, "frozen") || st.Run != nil || len(st.RepoRuns) != 1 || st.RepoRuns[0].Joined {
		t.Fatalf("other worktree: worker=%+v run=%v repo runs=%+v", st.Worker, st.Run, st.RepoRuns)
	}
}

func TestWorkerStatusResolverUnavailable(t *testing.T) {
	e := newEnv(t, map[string]string{})
	var calls atomic.Int32
	e.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == api.RouteResolveWorker.Expand() {
				calls.Add(1)
				http.Error(w, "denied", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	e.restartServer()
	s := e.session("lead")
	if st, err := s.Status(e.ctx, StatusRequest{View: "progress"}); err != nil || st.Worker != nil || calls.Load() != 0 {
		t.Fatalf("progress requested a worker: %+v, %v", st, err)
	}
	if st, err := s.Status(e.ctx, StatusRequest{}); err != nil || st.Worker != nil || calls.Load() != 1 || !strings.Contains(strings.Join(st.Warnings, " "), "default worker unavailable") {
		t.Fatalf("full status should survive a worker lookup error: %+v, %v", st, err)
	}
}

func TestWorkerStatusRoleEconomics(t *testing.T) {
	roles := []RoleInfo{{Model: "same"}, {Harness: "claude", Model: "same"}}
	econ := &api.EconomicsResponse{Candidates: []api.CandidateEconomics{
		{Node: "cloud", Harness: "claude", Model: "same"},
		{Node: "cloud", Harness: "codex", Model: "same"},
	}}
	enrichRolesWithEconomics(roles, nil, econ, &api.WorkerChoice{Harness: "codex"})
	for i, want := range []string{"codex", "claude"} {
		if got := roles[i].Candidates; len(got) != 1 || got[0].Harness != want {
			t.Errorf("role %d: candidates=%+v, want %q", i, got, want)
		}
	}
}
