package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

var idleModel = api.InferenceModel{Model: "local/qwen", State: api.ModelReady, Slots: 2, Summary: true}

// Declare the work before registering the node that can offer spare inference.
func titleRun(t *testing.T, titles ...string) (*harness, model.RunID, *fakeNode) {
	t.Helper()
	h := newHarness(t)
	h.node("worker", nodeInfo(1, 8, 16384, 8))
	spec := testSpec()
	spec.Goal = "Export reports"
	run := h.run(spec)
	if len(titles) == 0 {
		titles = []string{spec.Goal, "Check formatting"}
	}
	var tasks []api.TaskRequest
	for i, title := range titles {
		task := agentReq(model.TaskID(fmt.Sprintf("a%d", i)))
		task.Title = title
		tasks = append(tasks, task)
	}
	h.declare(run, Caller{}, tasks...)
	return h, run, h.node("b", piNodeWithDefault("b", idleModel.Model, []string{idleModel.Model}).Info)
}

func (n *fakeNode) titlePoll(m api.InferenceModel, reply *api.TitleResult) api.PollResponse {
	n.h.t.Helper()
	resp, err := n.h.e.Poll(n.h.t.Context(), n.id, api.PollRequest{
		Epoch: n.info.Epoch, Attempts: n.reports(), Inference: []api.InferenceModel{m}, Title: reply,
	})
	if err != nil {
		n.h.t.Fatal(err)
	}
	return resp
}

func (h *harness) requestTitle(run model.RunID) {
	h.t.Helper()
	if err := h.e.RequestTitle(run, Caller{}); err != nil {
		h.t.Fatal(err)
	}
}

func TestTitleLongPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, run, n := titleRun(t, "Export reports", "Check\nformatting", "Check  formatting",
			strings.Repeat("界", 130), "PDF", "CSV", "JSON", "Docs", "Tests", "Beyond limit")
		before := h.view(run)
		start := time.Now()
		poll := async(func() (api.PollResponse, error) {
			return h.e.Poll(t.Context(), n.id, api.PollRequest{
				Epoch: n.info.Epoch, WaitSeconds: 1, Inference: []api.InferenceModel{idleModel},
			})
		})
		synctest.Wait()
		h.requestTitle(run)
		res := await(t, poll)
		job := res.v.Title
		inputs := []string{"Export reports", strings.Repeat("界", 120), "PDF", "CSV", "JSON", "Docs", "Tests", "Beyond limit"}
		if res.err != nil || job == nil || job.ID == "" || job.Model != idleModel.Model || !slices.Equal(job.Titles, inputs) {
			t.Fatalf("title offer %+v, error %v", job, res.err)
		}
		watch := async(func() (uint64, error) {
			_, version, err := h.e.View(t.Context(), run, before.Version, time.Second)
			return version, err
		})
		synctest.Wait()
		want := api.RunTitle{Text: "Report export and validation", Model: job.Model, Node: n.id}
		n.titlePoll(idleModel, &api.TitleResult{ID: job.ID, Text: "  " + want.Text + "  "})
		if got := await(t, watch); got.err != nil || got.v <= before.Version || time.Since(start) != 0 {
			t.Fatalf("poll or watch failed to wake immediately: %+v after %s", got, time.Since(start))
		}
		view, summary := h.view(run), h.e.Runs("")[0]
		if view.Title == nil || *view.Title != want || summary.Title == nil || *summary.Title != want {
			t.Fatalf("view title %+v, summary title %+v, want %+v", view.Title, summary.Title, want)
		}
		if view.Run.Spec.Goal != before.Run.Spec.Goal || summary.Goal != before.Run.Spec.Goal ||
			view.Run.Seq != before.Run.Seq || summary.Seq != before.Run.Seq {
			t.Fatalf("title changed run goal or event sequence: %+v", summary)
		}
		h.advance(31 * time.Second)
		h.requestTitle(run)
		if got := n.titlePoll(idleModel, nil).Title; got != nil {
			t.Fatalf("requested a second title: %+v", got)
		}
		h.restart()
		if h.view(run).Title != nil {
			t.Fatal("display title persisted in event log")
		}
	})
}

func TestTitleSkipsIneligibleRuns(t *testing.T) {
	for _, titles := range [][]string{{"Export reports"}, {"Export reports", "Export reports"}, {"Write CSV", "Check formatting"}} {
		h, run, n := titleRun(t, titles...)
		n.titlePoll(idleModel, nil)
		h.requestTitle(run)
		if job := n.titlePoll(idleModel, nil).Title; job != nil {
			t.Errorf("single purpose or explicit goal %q produced %+v", titles, job)
		}
	}
	h, run, n := titleRun(t)
	n.titlePoll(idleModel, nil)
	if err := h.e.RequestTitle(run, Caller{Attempt: h.attempt(run, "a0").ID}); errCode(err) != api.CodeForbidden {
		t.Fatalf("attempt requested inference: %v", err)
	}
	if err := h.e.RequestTitle("missing", Caller{}); errCode(err) != api.CodeNotFound {
		t.Fatalf("unknown run: %v", err)
	}
	if job := n.titlePoll(idleModel, nil).Title; job != nil {
		t.Fatalf("unauthorized title job: %+v", job)
	}
}

func TestTitleNeedsAvailableNode(t *testing.T) {
	h, run, n := titleRun(t)
	for _, change := range []func(*api.InferenceModel){
		func(m *api.InferenceModel) { m.State = api.ModelSleeping },
		func(m *api.InferenceModel) { m.Summary = false },
		func(m *api.InferenceModel) { m.Busy = 1 },
		func(m *api.InferenceModel) { m.Queued = 1 },
		func(m *api.InferenceModel) { m.Slots = 0 },
		func(m *api.InferenceModel) { m.Model = "unadvertised/qwen" },
	} {
		m := idleModel
		change(&m)
		n.titlePoll(m, nil)
		h.requestTitle(run)
		if got := n.titlePoll(m, nil).Title; got != nil {
			t.Fatalf("scheduled %+v on unavailable model %+v", got, m)
		}
	}
	n.titlePoll(idleModel, nil)
	h.advance(h.e.cfg.Lease + time.Second)
	h.requestTitle(run)
	if got := n.titlePoll(idleModel, nil).Title; got != nil {
		t.Fatalf("selected expired node: %+v", got)
	}
	// An unavailable node must not put the run on cooldown.
	h.requestTitle(run)
	if got := n.titlePoll(idleModel, nil).Title; got == nil {
		t.Fatal("no title job on the newly available node")
	}
}

func TestTitleYieldsToAssignment(t *testing.T) {
	h, run, n := titleRun(t)
	n.titlePoll(idleModel, nil)
	h.requestTitle(run)
	task := agentReq("work")
	task.Placement.Node = n.id
	h.declare(h.run(testSpec()), Caller{}, task)
	if resp := n.titlePoll(idleModel, nil); len(resp.Assignments) != 1 || resp.Title != nil {
		t.Fatalf("ordinary assignment must go first: %+v", resp)
	}
}

func TestTitleRequiresSpareCapacity(t *testing.T) {
	h, run, n := titleRun(t)
	n.info.MaxTasks = 1
	n.register()
	task := agentReq("work")
	task.Placement.Node = n.id
	h.declare(h.run(testSpec()), Caller{}, task)
	a := n.assigned()[0]
	n.start(a)
	n.titlePoll(idleModel, nil)
	h.requestTitle(run)
	if job := n.titlePoll(idleModel, nil).Title; job != nil {
		t.Fatalf("scheduled on a full node: %+v", job)
	}
	n.wait(a, true)
	n.titlePoll(idleModel, nil)
	h.requestTitle(run)
	if job := n.titlePoll(idleModel, nil).Title; job == nil {
		t.Fatal("waiting agent did not free a node slot")
	}
}

func TestTitleRechecksBeforeDispatch(t *testing.T) {
	h, run, n := titleRun(t)
	n.titlePoll(idleModel, nil)
	h.requestTitle(run)
	busy := idleModel
	busy.Busy = 1
	if job := n.titlePoll(busy, nil).Title; job != nil {
		t.Fatalf("sent job despite model becoming busy before dispatch: %+v", job)
	}
}

func TestTitleDeliveryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, run, n := titleRun(t)
		n.titlePoll(idleModel, nil)
		h.requestTitle(run)
		first := n.titlePoll(idleModel, nil).Title
		if first == nil {
			t.Fatal("missing title offer")
		}
		h.advance(100 * time.Millisecond)
		start := time.Now()
		resp, err := h.e.Poll(t.Context(), n.id, api.PollRequest{
			Epoch: n.info.Epoch, WaitSeconds: 1, Inference: []api.InferenceModel{idleModel}, DisplayID: first.ID,
		})
		if err != nil || resp.Title == nil || resp.Title.ID != first.ID || !slices.Equal(resp.Title.Titles, first.Titles) {
			t.Fatalf("lost title offer: %+v %v", resp.Title, err)
		}
		if wait := time.Since(start); wait != h.cfg.PollWait {
			t.Fatalf("acknowledged offer returned after %v, want %v", wait, h.cfg.PollWait)
		}
		if first.BudgetMS != api.TitleBudget.Milliseconds() || resp.Title.BudgetMS != first.BudgetMS-100 {
			t.Fatalf("wrong dispatch budgets: first %d, second %d", first.BudgetMS, resp.Title.BudgetMS)
		}
	})
}

func TestTitleBoundToNodeAndOffer(t *testing.T) {
	h, run, n := titleRun(t)
	other := h.node("a", n.info)
	unknown := idleModel
	unknown.Busy = -1
	other.titlePoll(unknown, nil)
	n.titlePoll(idleModel, nil)
	h.requestTitle(run)
	h.requestTitle(run)
	if job := other.titlePoll(unknown, nil).Title; job != nil {
		t.Fatalf("dispatched on secondary node despite confirmed idle model: %+v", job)
	}
	job := n.titlePoll(idleModel, nil).Title
	if job == nil {
		t.Fatal("no job on idle node")
	}
	reply := &api.TitleResult{ID: job.ID, Text: "Old answer"}
	other.titlePoll(unknown, reply)
	n.titlePoll(idleModel, &api.TitleResult{ID: "spoof", Text: "Wrong job"})
	h.advance(api.TitleBudget)
	n.titlePoll(idleModel, reply)
	h.requestTitle(run)
	if h.view(run).Title != nil || n.titlePoll(idleModel, nil).Title != nil || other.titlePoll(unknown, nil).Title != nil {
		t.Fatal("accepted a spoofed or expired answer, or retried during cooldown")
	}
	h.advance(30 * time.Second)
	h.requestTitle(run)
	next := n.titlePoll(idleModel, reply).Title
	if next == nil || next.ID == job.ID || h.view(run).Title != nil {
		t.Fatalf("stale answer interfered with retry: %+v", next)
	}
	n.titlePoll(idleModel, &api.TitleResult{ID: next.ID, Text: "New answer"})
	if got := h.view(run).Title; got == nil || got.Text != "New answer" {
		t.Fatalf("retry title %+v", got)
	}
}

func TestTitleRejectsInvalidAnswers(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a", 36)
	for _, text := range []string{"", "  ", "bad\nline", "\x1b[31m", "hidden\u202ebidi", strings.Repeat("界", 73), "Token " + secret, "Outdated"} {
		h, run, n := titleRun(t)
		n.titlePoll(idleModel, nil)
		h.requestTitle(run)
		job := n.titlePoll(idleModel, nil).Title
		if job == nil {
			t.Fatal("missing title offer")
		}
		if text == "Outdated" {
			task := agentReq("new")
			task.Title = "Audit access"
			h.declare(run, Caller{}, task)
		}
		n.titlePoll(idleModel, &api.TitleResult{ID: job.ID, Text: text})
		n.titlePoll(idleModel, &api.TitleResult{ID: job.ID, Text: "Replay"})
		if got := h.view(run).Title; got != nil {
			t.Errorf("accepted invalid or replayed answer for %q: %+v", text, got)
		}
	}
}

func TestTitleWhenWorkChanges(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		h, run, n := titleRun(t)
		n.titlePoll(idleModel, nil)
		h.requestTitle(run)
		first := n.titlePoll(idleModel, nil).Title
		if first == nil {
			t.Fatal("missing initial offer")
		}
		old := &api.TitleResult{ID: first.ID, Text: "Export and format reports"}
		if accepted {
			n.titlePoll(idleModel, old)
		}
		task := agentReq("publish")
		task.Title = "Publish reports"
		task.Placement.Node = "worker"
		h.declare(run, Caller{}, task)
		n.titlePoll(idleModel, old)
		if h.view(run).Title != nil || h.e.Runs("")[0].Title != nil {
			t.Fatal("title survived a new task")
		}
		h.requestTitle(run)
		next := n.titlePoll(idleModel, nil).Title
		if next == nil || next.ID == first.ID || !slices.Contains(next.Titles, task.Title) {
			t.Fatal("new work inherited stale cooldown or inputs")
		}
	}
}

func TestTitleSkipsPiBetweenTurns(t *testing.T) {
	for _, selector := range []string{"", "qwen", "local/qwen"} {
		h, run, n := titleRun(t)
		task := agentReq("using-pi")
		task.Harness, task.Model, task.Placement.Node = "pi", selector, n.id
		h.declare(h.run(testSpec()), Caller{}, task)
		a := n.assigned()[0]
		n.start(a)
		n.titlePoll(idleModel, nil)
		h.requestTitle(run)
		if got := n.titlePoll(idleModel, nil).Title; got != nil {
			t.Errorf("title competed with Pi selector %q between calls", selector)
		}
	}
}

func TestTitleLeavesUnrelatedPiWorkAlone(t *testing.T) {
	h, run, n := titleRun(t)
	n.info.Harnesses["pi"] = api.HarnessStatus{Installed: true, Ready: true, Models: []string{idleModel.Model, "another/fast"}}
	n.register()
	task := agentReq("other")
	task.Harness, task.Model, task.Placement.Node = "pi", "another/fast", n.id
	h.declare(h.run(testSpec()), Caller{}, task)
	n.start(n.assigned()[0])
	n.titlePoll(idleModel, nil)
	h.requestTitle(run)
	h.advance(200 * time.Millisecond)
	got := n.titlePoll(idleModel, nil).Title
	if got == nil || got.Model != idleModel.Model || got.BudgetMS != api.TitleBudget.Milliseconds()-200 {
		t.Fatalf("expected the idle model with only the dispatch budget remaining, got %+v", got)
	}
}

func TestTitleInputsFirstAgentMatchingIDDoesNotHideExplicitGoal(t *testing.T) {
	run := &model.Run{
		Spec:  model.RunSpec{Goal: "Explicit user goal"},
		Order: []model.TaskID{"a1", "a2", "a3"},
		Tasks: map[model.TaskID]*model.Task{
			"a1": {Spec: model.TaskSpec{ID: "a1", Kind: model.KindAgent, Title: "a1"}},
			"a2": {Spec: model.TaskSpec{ID: "a2", Kind: model.KindAgent, Title: "Explicit user goal"}},
			"a3": {Spec: model.TaskSpec{ID: "a3", Kind: model.KindAgent, Title: "Another task"}},
		},
	}
	if got := titleInputs(run); got != nil {
		t.Fatalf("explicit goal overridden when first agent title == id: %v", got)
	}
}

func TestTitleInputsScrubsSecrets(t *testing.T) {
	secret := "ghp_" + strings.Repeat("b", 36)
	run := &model.Run{
		Spec:  model.RunSpec{Goal: "Export reports"},
		Order: []model.TaskID{"a1", "a2", "a3"},
		Tasks: map[model.TaskID]*model.Task{
			"a1": {Spec: model.TaskSpec{ID: "a1", Kind: model.KindAgent, Title: "Export reports"}},
			"a2": {Spec: model.TaskSpec{ID: "a2", Kind: model.KindAgent, Title: "Use token " + secret}},
			"a3": {Spec: model.TaskSpec{ID: "a3", Kind: model.KindAgent, Title: "Format PDF"}},
		},
	}
	got := titleInputs(run)
	want := []string{"Export reports", "Format PDF"}
	if !slices.Equal(got, want) {
		t.Fatalf("titleInputs = %v, want %v (secret title must be dropped)", got, want)
	}
}
