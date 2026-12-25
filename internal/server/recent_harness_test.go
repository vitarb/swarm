package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestRecentHarnessRetainedHistory(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 4, 4096, 4)
	info.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true}
	n := h.node("n1", info)
	spec := testSpec()
	spec.RepoKey = "example.org/owner/project"
	older := h.run(spec)
	spec.Repo, spec.Session = "other-worktree", "s2"
	newer := h.run(spec)
	check := func(key, want string, eligible ...string) {
		t.Helper()
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		if got := h.e.recentHarness(key, eligible); got != want {
			t.Fatalf("recentHarness(%q, %v) = %q, want %q", key, eligible, got, want)
		}
	}

	// The older run finishes last, choosing the same harness as its own
	// configured default. The choice must survive a later gate release.
	h.declare(older, Caller{}, api.TaskRequest{ID: "gate", Prompt: "wait", Harness: "claude", Hold: true})
	h.declare(newer, Caller{}, api.TaskRequest{ID: "first", Prompt: "go", Harness: "codex"})
	n.complete(n.assigned()[0])
	check(spec.RepoKey, "codex", "claude", "codex")
	h.advance(time.Second)
	if _, err := h.e.UpdateTask(older, Caller{}, "gate", api.UpdateTaskRequest{
		ExpectedRev: h.task(older, "gate").SpecRev, Hold: new(false),
	}); err != nil {
		t.Fatal(err)
	}
	n.complete(n.assigned()[0])
	check(spec.RepoKey, "claude", "codex", "claude")
	check(spec.RepoKey, "codex", "codex")
	check(spec.RepoKey, "", "pi")
	check("example.org/other/project", "", "claude", "codex")
	check("", "", "claude", "codex")

	h.closeRun(older)
	h.closeRun(newer)
	h.cfg.Retention = time.Hour
	h.restart()
	check(spec.RepoKey, "claude", "codex", "claude")
	h.tick(2 * time.Hour)
	check(spec.RepoKey, "", "claude", "codex")
}

func TestRecentHarnessExcludesIndirectChoicesAndNonWinners(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 4096, 4))
	spec := testSpec()
	spec.RepoKey = "example.org/owner/project"
	spec.Roles = map[string]model.RoleSpec{"reviewer": {Harness: "claude"}}
	run := h.run(spec)
	// One implicit manager, an explicitly assigned child, and a top-level
	// role with an explicit harness. None expresses a default preference.
	h.declare(run, Caller{}, managerReq("owner", 1))
	manager := n.assigned()[0]
	n.start(manager)
	h.declare(run, Caller{Attempt: manager}, api.TaskRequest{ID: "child", Prompt: "build", Harness: "claude"})
	n.complete(n.assigned()[0])
	n.done(manager)
	h.declare(run, Caller{}, api.TaskRequest{ID: "role", Prompt: "review", Role: "reviewer", Harness: "claude"})
	n.complete(n.assigned()[0])

	h.declare(run, Caller{}, api.TaskRequest{ID: "partial", Prompt: "work", Harness: "claude"})
	a := n.assigned()[0]
	n.start(a)
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeTimedOut, Result: dg("partial")})
	if _, err := h.e.AcceptTask(run, Caller{}, "partial", api.AcceptTaskRequest{Attempt: a, Reason: "useful report"}); err != nil {
		t.Fatal(err)
	}
	h.declare(run, Caller{}, api.TaskRequest{ID: "cancel", Prompt: "work", Harness: "claude"})
	a = n.assigned()[0]
	n.start(a)
	if _, err := h.e.Cancel(run, Caller{}, "cancel", "stop"); err != nil {
		t.Fatal(err)
	}
	n.done(a) // A late successful result cannot win after cancellation.

	spec.Workspace.Scratch = true
	scratch := h.run(spec)
	h.declare(scratch, Caller{}, api.TaskRequest{ID: "scratch", Prompt: "compare", Harness: "claude"})
	n.complete(n.assigned()[0])
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if got := h.e.recentHarness(spec.RepoKey, []string{"claude"}); got != "" {
		t.Fatalf("unexpected preference %q", got)
	}
}

func TestRecentHarnessSpecChanges(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 4096, 4))
	spec := testSpec()
	spec.RepoKey = "example.org/owner/project"
	spec.Roles = map[string]model.RoleSpec{"reviewer": {Harness: "claude"}}
	run := h.run(spec)
	h.declare(run, Caller{}, api.TaskRequest{ID: "work", Prompt: "work", Hold: true})
	update := func(req api.UpdateTaskRequest, explicit bool) {
		t.Helper()
		req.ExpectedRev = h.task(run, "work").SpecRev
		if _, err := h.e.UpdateTask(run, Caller{}, "work", req); err != nil {
			t.Fatal(err)
		}
		if got := h.task(run, "work").Spec.HarnessExplicit; got != explicit {
			t.Fatalf("harness explicit = %v, want %v", got, explicit)
		}
	}
	update(api.UpdateTaskRequest{Harness: new("claude")}, true)
	update(api.UpdateTaskRequest{Harness: new("")}, false)
	update(api.UpdateTaskRequest{Harness: new("claude")}, true)
	update(api.UpdateTaskRequest{Role: new("reviewer")}, false)
	update(api.UpdateTaskRequest{Role: new(""), Hold: new(false)}, false)
	a := n.assigned()[0]
	n.start(a)
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed, Error: &model.Failure{Code: "exit"}})
	if _, err := h.e.Retry(run, Caller{}, "work", api.RetryRequest{
		ExpectedRev: h.task(run, "work").SpecRev, Harness: new("claude"),
	}); err != nil {
		t.Fatal(err)
	}
	n.complete(n.assigned()[0])
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	if got := h.e.recentHarness(spec.RepoKey, []string{"claude"}); got != "claude" {
		t.Fatalf("explicit retry gave preference %q", got)
	}
}

func BenchmarkRecentHarness(b *testing.B) {
	e, err := New(newMemStore(), Config{}, func() time.Time { return t0 })
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(e.Shutdown)
	spec := testSpec()
	spec.Policy.MaxTasks = 100
	for i := range 100 {
		id := model.RunID(fmt.Sprintf("run-%03d", i))
		spec.RepoKey = string(id)
		r := &rb{tb: b, run: new(model.Run), now: t0.Add(time.Duration(i) * time.Minute)}
		r.do(&model.RunCreated{Run: id, Spec: spec, Base: testBase()})
		for j := range spec.Policy.MaxTasks {
			task := agentSpec(model.TaskID(fmt.Sprintf("agent-%d", j)))
			task.HarnessExplicit = true
			a := attemptID(id, j+1)
			r.declare(task)
			r.do(&model.AttemptCreated{Task: task.ID, Attempt: a, SpecRev: r.run.Seq, Cause: model.CauseInitial})
			r.place(a, "n1").start(a).finish(a, model.OutcomeDone)
		}
		e.add(newRunState(id, r.run))
	}
	e.obs.rebuild(e.order)
	for _, key := range []string{"run-099", "run-000", "unknown"} {
		b.Run(key, func(b *testing.B) {
			e.mu.Lock()
			defer e.mu.Unlock()
			b.ReportAllocs()
			for b.Loop() {
				e.recentHarness(key, []string{"codex", "claude"})
			}
		})
	}
}
