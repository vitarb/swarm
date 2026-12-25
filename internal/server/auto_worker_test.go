package server

import (
	"errors"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func autoWorkerFixture(t *testing.T) (*harness, *fakeNode, model.RunSpec) {
	t.Helper()
	h := newHarness(t)
	info := nodeInfo(1, 4, 4096, 4)
	info.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true}
	spec := testSpec()
	spec.RepoKey = "example.org/owner/project"
	spec.Defaults.Harness = model.AutoHarness
	spec.Defaults.Harnesses = map[string]model.HarnessDefaults{
		"claude": {Model: "opus", Effort: "medium"},
		"codex":  {Model: "gpt", Effort: "high"},
	}
	return h, h.node("n1", info), spec
}

func TestAutoWorkerPinnedGraphThenChild(t *testing.T) {
	h, n, spec := autoWorkerFixture(t)
	// A prior successful explicit choice is eligible for this repository.
	h.declare(h.run(spec), Caller{}, api.TaskRequest{ID: "seed", Prompt: "work", Harness: "codex"})
	n.complete(n.assigned()[0])
	spec.Roles = map[string]model.RoleSpec{"reviewer": {Harness: "codex"}}
	run := h.run(spec)
	owner := managerReq("owner", 1)
	owner.Harness = "claude"
	review := agentReq("review", "owner")
	review.Role = "reviewer"
	h.declare(run, Caller{}, owner, review)
	if d := h.view(run).Run.Spec.Defaults; d.Harness != model.AutoHarness || d.HarnessReason != "" {
		t.Fatalf("fully pinned graph bound a default: %+v", d)
	}

	parent := n.assigned()[0]
	n.start(parent)
	// A worker cannot supply a lead hint for its own unpinned child.
	if _, err := h.e.Declare(run, Caller{Attempt: parent}, api.DeclareRequest{
		LeadHarness: "claude", Tasks: []api.TaskRequest{agentReq("child")},
	}); err != nil {
		t.Fatal(err)
	}
	v := h.view(run).Run
	if d := v.Spec.Defaults; d.Harness != "codex" || d.HarnessReason == "" {
		t.Fatalf("child did not bind the repository choice: %+v", d)
	}
	if c := v.Task("child").Spec; c.Harness != "codex" || c.Model != "gpt" || c.HarnessExplicit {
		t.Fatalf("child choice = %+v", c)
	}
}

func TestAutoWorkerConcurrentFirstUse(t *testing.T) {
	h, _, spec := autoWorkerFixture(t)
	run := h.run(spec)
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, name := range []string{"claude", "codex"} {
		c := Caller{Member: name, ClientID: "client-" + name}
		if _, err := h.e.JoinMember(run, Caller{}, api.JoinMemberRequest{ID: c.Member, ClientID: c.ClientID}); err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			_, err := h.e.Declare(run, c, api.DeclareRequest{
				LeadHarness: name, Tasks: []api.TaskRequest{agentReq(model.TaskID(name))},
			})
			errs <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	v := h.view(run).Run
	if len(v.Order) != 2 {
		t.Fatalf("committed tasks = %v", v.Order)
	}
	// Task IDs name the submitting harness. Whichever caller committed
	// first must have selected the worker for both tasks.
	first := string(v.Order[0])
	d := v.Spec.Defaults
	if d.Harness != first || d.HarnessReason == "" {
		t.Fatalf("first caller %q, defaults %+v", first, d)
	}
	for _, id := range v.Order {
		s := v.Task(id).Spec
		if s.Harness != first || s.HarnessExplicit || s.Model != d.Harnesses[first].Model {
			t.Fatalf("task %q inherited %+v", id, s)
		}
	}
	h.restart()
	if restored := h.view(run).Run.Spec.Defaults; restored.Harness != first || restored.HarnessReason != d.HarnessReason {
		t.Fatalf("replayed defaults = %+v, original %+v", restored, d)
	}
}

func TestAutoWorkerBatchRollback(t *testing.T) {
	h, _, spec := autoWorkerFixture(t)
	run := h.run(spec)
	preview, err := h.e.ResolveWorker(api.WorkerRequest{Run: run, LeadHarness: "claude"})
	if err != nil || preview.Harness != "claude" || preview.Problem != "" {
		t.Fatalf("preview = %+v, err = %v", preview, err)
	}
	req := api.DeclareRequest{
		Key: "work", LeadHarness: "claude",
		Tasks: []api.TaskRequest{agentReq("build"), agentReq("verify", "build")},
	}
	h.st.fail = errors.New("disk full")
	if _, err := h.e.Declare(run, Caller{}, req); errCode(err) != api.CodeInternal {
		t.Fatalf("declare error = %v, want store failure", err)
	}
	h.st.fail = nil
	v := h.view(run).Run
	if len(v.Tasks) != 0 || v.Spec.Defaults.Harness != model.AutoHarness || v.Spec.Defaults.HarnessReason != "" {
		t.Fatalf("preview or failed declaration changed run: %+v", v)
	}
	req.LeadHarness = "codex"
	if _, err := h.e.Declare(run, Caller{}, req); err != nil {
		t.Fatal(err)
	}
	// The first successful batch chose a different worker. Retrying with
	// the earlier hint must leave both tasks and the recorded default intact.
	req.LeadHarness = "claude"
	count := h.st.count(run)
	if _, err := h.e.Declare(run, Caller{}, req); err != nil || h.st.count(run) != count {
		t.Fatalf("repeated declaration changed the run, err = %v", err)
	}
	v = h.view(run).Run
	if v.Spec.Defaults.Harness != "codex" || v.Task("build").Spec.Harness != "codex" || v.Task("verify").Spec.Harness != "codex" {
		t.Fatalf("committed batch did not share the selected default: %+v", v)
	}
}

func TestAutoWorkerFirstUseOnEdit(t *testing.T) {
	for _, op := range []string{"update", "retry"} {
		t.Run(op, func(t *testing.T) {
			h, n, spec := autoWorkerFixture(t)
			run := h.run(spec)
			h.declare(run, Caller{}, api.TaskRequest{ID: "work", Prompt: "work", Harness: "claude", Hold: op == "update"})
			rev := h.task(run, "work").SpecRev
			var err error
			if op == "retry" {
				a := n.assigned()[0]
				n.start(a)
				n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed, Error: &model.Failure{Code: "exit"}})
				_, err = h.e.Retry(run, Caller{}, "work", api.RetryRequest{
					ExpectedRev: rev, LeadHarness: "codex", Harness: new(""),
				})
			} else {
				_, err = h.e.UpdateTask(run, Caller{}, "work", api.UpdateTaskRequest{
					ExpectedRev: rev, LeadHarness: "codex", Harness: new(""), Hold: new(false),
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			v := h.view(run).Run
			d, s := v.Spec.Defaults, v.Task("work").Spec
			if d.Harness != "codex" || d.HarnessReason == "" || s.Harness != "codex" || s.HarnessExplicit || s.Model != "gpt" || s.Effort != "high" {
				t.Fatalf("defaults %+v, task %+v", d, s)
			}
			h.restart()
			if restored := h.view(run).Run.Spec.Defaults; restored.Harness != d.Harness || restored.HarnessReason != d.HarnessReason {
				t.Fatalf("replayed defaults = %+v, original %+v", restored, d)
			}
		})
	}
}

func TestAutoWorkerEligibilityAndPrecedence(t *testing.T) {
	h, n, spec := autoWorkerFixture(t)
	h.declare(h.run(spec), Caller{}, api.TaskRequest{ID: "seed", Prompt: "work", Harness: "codex"})
	n.complete(n.assigned()[0])
	// A second, larger node can only run Codex.
	info := nodeInfo(1, 8, 8192, 1)
	info.Harnesses = map[string]api.HarnessStatus{"codex": {Installed: true, Ready: true}}
	h.node("n2", info)
	resolve := func(lead string, tasks ...model.TaskSpec) api.WorkerChoice {
		t.Helper()
		c, err := h.e.ResolveWorker(api.WorkerRequest{Spec: spec, LeadHarness: lead, Tasks: tasks})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := resolve("claude"); c.Harness != "claude" || len(c.Eligible) != 2 {
		t.Fatalf("lead must take precedence over history: %+v", c)
	}
	if c := resolve("opencode"); c.Harness != "codex" || len(c.Eligible) != 2 {
		t.Fatalf("lead-only client should use history: %+v", c)
	}
	small := model.TaskSpec{Placement: model.Placement{Node: "n1"}}
	large := model.TaskSpec{Resources: model.Resources{MemoryMiB: 6144}}
	if c := resolve("claude", small, large); c.Harness != "codex" || len(c.Eligible) != 1 || len(c.Nodes) != 2 {
		t.Fatalf("one harness must work across the entire batch: %+v", c)
	}
	large.Placement.Node = "n1"
	if c := resolve("claude", small, large); c.Harness != "" || c.Problem == "" || c.Waiting {
		t.Fatalf("impossible placement: %+v", c)
	}
	spec.Defaults.Harness = "claude"
	if c := resolve("codex", large); c.Harness != "claude" || c.Problem == "" {
		t.Fatalf("configured worker must not silently switch: %+v", c)
	}
}
