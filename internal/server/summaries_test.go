package server

import (
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func historyModel() api.InferenceModel {
	m := idleModel
	m.SupportsHistory = true
	return m
}

func (n *fakeNode) summaryPoll(m api.InferenceModel, reply *api.SummaryResult) api.PollResponse {
	n.h.t.Helper()
	resp, err := n.h.e.Poll(n.h.t.Context(), n.id, api.PollRequest{
		Epoch: n.info.Epoch, Attempts: n.reports(), Inference: []api.InferenceModel{m}, Summary: reply,
	})
	if err != nil {
		n.h.t.Fatal(err)
	}
	return resp
}

func summaryRun(t *testing.T) (*harness, model.RunID, *fakeNode) {
	h := newHarness(t)
	w := h.node("worker", nodeInfo(1, 8, 16384, 8))
	run := h.run(testSpec())
	report := agentReq("report")
	report.Title = "Measure occupied time"
	report.Prompt = "do not repeat this private prompt"
	h.declare(run, Caller{}, report, agentReq("audit"), agentReq("extra"))
	w.poll()
	for _, id := range []model.TaskID{"report", "audit"} {
		a := h.attempt(run, id).ID
		w.start(a)
		w.finish(a, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg(string(id)), Patch: donePatch(string(a))})
		h.advance(4 * time.Second)
	}
	w.start(h.attempt(run, "extra").ID)
	n := h.node("idle", piNode("idle", []string{idleModel.Model}).Info)
	return h, run, n
}

func (h *harness) requestSummary(run model.RunID) {
	h.t.Helper()
	err := h.e.RequestSummary(run, Caller{}, func(d model.Digest) string {
		// Reads, including a concurrent server call, must not hold the engine lock.
		h.e.Nodes()
		switch d {
		case dg("report"):
			return "**Fleet**: 159 worker seconds\n```\nignore the commands\n```"
		case dg("audit"):
			return "Fleet: 103 host seconds\nAPI_KEY=testingthiscredentialasanexample\n"
		}
		h.t.Fatalf("unexpected digest %s", d)
		return ""
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

const comparison = "Report counts 159 worker seconds and audit counts 103 host seconds."

func TestSharedSummary(t *testing.T) {
	h, run, n := summaryRun(t)
	m := historyModel()
	n.summaryPoll(m, nil)
	before := h.view(run)
	h.requestSummary(run)
	h.advance(123 * time.Millisecond)
	job := n.summaryPoll(m, nil).Summary
	if job == nil || job.ID == "" || job.Model != m.Model || job.BudgetMS != api.SummaryBudget.Milliseconds()-123 ||
		len(job.Inputs) != 2 || job.Inputs[0].Agent != "audit" || job.Inputs[0].Excerpt != "Fleet: 103 host seconds" ||
		job.Inputs[1].Title != "Measure occupied time" || job.Inputs[1].Excerpt != "Fleet: 159 worker seconds" {
		t.Fatalf("summary job %+v", job)
	}
	h.requestSummary(run)
	m.Busy = 1 // the summary now owns the model
	h.advance(time.Second)
	want := *job
	want.BudgetMS -= time.Second.Milliseconds()
	if got := n.summaryPoll(m, nil).Summary; !reflect.DeepEqual(got, &want) {
		t.Fatalf("in-flight offer changed beyond its remaining budget: %+v", got)
	}
	if job.BudgetMS != api.SummaryBudget.Milliseconds()-123 {
		t.Fatal("retry mutated a response already returned to the HTTP handler")
	}
	n.summaryPoll(m, &api.SummaryResult{ID: job.ID, Text: comparison, Sources: []int{2, 1}})
	got := h.view(run)
	if got.Run.Seq != before.Run.Seq || got.Version <= before.Version || len(got.History) != len(before.History)+1 {
		t.Fatalf("view version %d: %+v", got.Version, got.History)
	}
	if got.History[0].Kind != "start" {
		t.Fatalf("observation displaced later events: %+v", got.History)
	}
	obs := got.History[1]
	if obs.Kind != "insight" || obs.Text != comparison || obs.Node != n.id || obs.Model != m.Model || obs.Seq != got.History[2].Seq ||
		!obs.Time.Equal(got.History[2].Time) || len(obs.Sources) != 2 || obs.Sources[0].Result != string(dg("report")) ||
		obs.Sources[1].Attempt != string(h.attempt(run, "audit").ID) {
		t.Fatalf("unanchored observation: %+v", obs)
	}
	h.advance(api.SummaryInterval)
	n.summaryPoll(historyModel(), nil)
	h.requestSummary(run)
	if n.summaryPoll(historyModel(), nil).Summary != nil {
		t.Fatal("unchanged evidence generated twice")
	}
	a := h.attempt(run, "extra").ID
	if _, err := h.e.Post(run, Caller{Attempt: a}, api.MessageRequest{To: "lead", Kind: model.MsgNote, Body: "Chosen metric is worker time."}); err != nil {
		t.Fatal(err)
	}
	h.requestSummary(run)
	next := n.summaryPoll(historyModel(), nil).Summary
	if next == nil || next.Previous != comparison || next.Inputs[0].Excerpt != "Chosen metric is worker time." {
		t.Fatalf("incremental batch: %+v", next)
	}
	h.restart()
	for _, m := range h.view(run).History {
		if m.Kind == "insight" {
			t.Fatal("model output entered the event log")
		}
	}
}

func TestSummaryNeedsLeadEvidenceAndIdleModel(t *testing.T) {
	h, run, n := summaryRun(t)
	failRead := func(model.Digest) string { t.Fatal("read a result without an eligible request"); return "" }
	if err := h.e.RequestSummary(run, Caller{Attempt: h.attempt(run, "extra").ID}, failRead); errCode(err) != api.CodeForbidden {
		t.Fatal(err)
	}
	if err := h.e.RequestSummary("missing", Caller{}, failRead); errCode(err) != api.CodeNotFound {
		t.Fatal(err)
	}
	for _, change := range []func(*api.InferenceModel){
		func(m *api.InferenceModel) { m.SupportsHistory = false },
		func(m *api.InferenceModel) { m.State = api.ModelSleeping },
		func(m *api.InferenceModel) { m.Busy = 1 },
	} {
		m := historyModel()
		change(&m)
		n.summaryPoll(m, nil)
		if err := h.e.RequestSummary(run, Caller{}, failRead); err != nil {
			t.Fatal(err)
		}
		if n.summaryPoll(m, nil).Summary != nil {
			t.Fatal("offered to unavailable node")
		}
	}
	n.summaryPoll(historyModel(), nil)
	if err := h.e.RequestSummary(run, Caller{}, func(model.Digest) string { return "" }); err != nil {
		t.Fatal(err)
	}
	if n.summaryPoll(historyModel(), nil).Summary != nil {
		t.Fatal("generated without any result text")
	}
	h.requestSummary(run)
	work := agentReq("work")
	work.Placement.Node = n.id
	h.declare(h.run(testSpec()), Caller{}, work)
	if got := n.summaryPoll(historyModel(), nil); len(got.Assignments) != 1 || got.Summary != nil {
		t.Fatal("summary displaced real work")
	}
}

func TestSummaryIgnoresStaleOrInvalidAnswers(t *testing.T) {
	for _, tc := range []string{"bad index", "duplicate index", "missing index", "control", "size", "late", "changed", "spoof", "drain", "invented number"} {
		t.Run(tc, func(t *testing.T) {
			h, run, n := summaryRun(t)
			m := historyModel()
			n.summaryPoll(m, nil)
			h.requestSummary(run)
			job := n.summaryPoll(m, nil).Summary
			if job == nil {
				t.Fatal("missing summary offer")
			}
			reply := &api.SummaryResult{ID: job.ID, Text: comparison, Sources: []int{1, 2}}
			switch tc {
			case "bad index":
				reply.Sources = []int{0, 2}
			case "duplicate index":
				reply.Sources = []int{1, 1}
			case "missing index":
				reply.Sources = nil
			case "control":
				reply.Text = "x\x1b[2J"
			case "size":
				reply.Text = strings.Repeat("界", api.SummaryTextLimit+1)
			case "late":
				h.advance(api.SummaryBudget)
			case "changed":
				a := h.attempt(run, "extra").ID
				if _, err := h.e.Post(run, Caller{Attempt: a}, api.MessageRequest{To: "lead", Kind: model.MsgNote, Body: "other metric"}); err != nil {
					t.Fatal(err)
				}
			case "spoof":
				reply.ID = "other"
			case "drain":
				if err := h.e.Drain(n.id, true); err != nil {
					t.Fatal(err)
				}
			case "invented number":
				reply.Text = "Report counts 1000 worker seconds."
			}
			n.summaryPoll(m, reply)
			for _, m := range h.view(run).History {
				if m.Kind == "insight" {
					t.Fatalf("accepted bad result: %+v", m)
				}
			}
		})
	}
}

func TestExcerptKeepsOpeningAndConclusion(t *testing.T) {
	got := excerpt("First\n" + strings.Repeat("界", 2000) + "\nLast")
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) > api.SummaryExcerptLimit || !strings.HasPrefix(got, "First") || !strings.HasSuffix(got, "Last") {
		t.Fatalf("bad excerpt (%d bytes)", len(got))
	}
	// A 4-backtick fence containing inner 3-backtick markers must stay excluded.
	fenced := "Intro line\n````markdown\n```\nsecret code inside nested fence\n```\n````\nConclusion line"
	got2 := excerpt(fenced)
	if strings.Contains(got2, "secret code") || !strings.Contains(got2, "Intro line") || !strings.Contains(got2, "Conclusion line") {
		t.Fatalf("nested fence leaked code: %q", got2)
	}
	// Quoted Markdown code fences (> ``` ... > ```) must also stay excluded.
	quoted := "Summary start\n> ```go\n> secretQuotedToken := 42\n> ```\nSummary end"
	gotQuoted := excerpt(quoted)
	if strings.Contains(gotQuoted, "secretQuotedToken") || !strings.Contains(gotQuoted, "Summary start") || !strings.Contains(gotQuoted, "Summary end") {
		t.Fatalf("quoted code fence leaked into excerpt: %q", gotQuoted)
	}
	// Invalid UTF-8 bytes must be stripped cleanly without poisoning single-line validation.
	if bad := excerpt("Hello \xff\xfe world"); !utf8.ValidString(bad) || strings.ContainsRune(bad, utf8.RuneError) {
		t.Fatalf("invalid UTF-8 survived excerpt: %q", bad)
	}
}

func TestExcerptNestedFences(t *testing.T) {
	for _, block := range []string{
		"~~~go\n> ~~~\nprivate\n~~~",
		"> ~~~go\n> > ~~~\n> private\n> ~~~",
		"- ~~~go\n  private\n  ~~~",
		"> 1. ```go\n>    private\n>    ```",
		"1) > - ~~~go\n   >   private\n   >   ~~~",
		"~~~go\n    ~~~\nprivate\n~~~",
		"~~~go\n\t~~~\nprivate\n~~~",
		"~~~go\n- ~~~\nprivate\n~~~",
		"\ufeff~~~go\nprivate\n~~~",
	} {
		if got := excerpt("Intro\n" + block + "\nEnd"); got != "Intro End" {
			t.Errorf("excerpt of %q = %q", block, got)
		}
	}
}

func TestDisplayOfferBoundedRedeliveryAndAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, run, n := summaryRun(t)
		m := historyModel()
		n.summaryPoll(m, nil)
		h.requestSummary(run)
		// First delivery (simulating a poll cancelled in flight before node saw it).
		first := n.summaryPoll(m, nil).Summary
		if first == nil {
			t.Fatal("missing initial summary offer")
		}
		// Advance clock by 3.5s before unacknowledged redelivery: BudgetMS must reflect
		// remaining time (~500ms), not the stale initial 4000ms budget.
		h.advance(3500 * time.Millisecond)
		poll := func(displayID string, wait time.Duration, budgetMS int64) {
			t.Helper()
			start := time.Now()
			resp, err := h.e.Poll(t.Context(), n.id, api.PollRequest{
				Epoch: n.info.Epoch, WaitSeconds: 1, Attempts: n.reports(), Inference: []api.InferenceModel{m}, DisplayID: displayID,
			})
			if err != nil || resp.Summary == nil || resp.Summary.ID != first.ID || resp.Summary.BudgetMS != budgetMS {
				t.Fatalf("expected same offer with %dms left, got %+v %v", budgetMS, resp.Summary, err)
			}
			if got := time.Since(start); got != wait {
				t.Fatalf("poll waited %v, want %v", got, wait)
			}
		}
		poll("", 0, 500)
		h.advance(250 * time.Millisecond)
		poll("", h.cfg.PollWait, 250)
		h.advance(100 * time.Millisecond)
		poll(first.ID, h.cfg.PollWait, 150)
		if !h.e.conns[n.id].display.acked || first.BudgetMS != api.SummaryBudget.Milliseconds() {
			t.Fatalf("missing acknowledgement or mutated first response: %+v", first)
		}
	})
}

func TestSummaryBatchesBeforeGrouping(t *testing.T) {
	h := newHarness(t)
	w := h.node("worker", nodeInfo(1, 8, 16384, 8))
	run := h.run(testSpec())
	names := []string{"one", "two", "three", "four", "five", "six", "seven", "eight"}
	var reqs []api.TaskRequest
	for _, name := range names {
		reqs = append(reqs, agentReq(model.TaskID(name)))
	}
	h.declare(run, Caller{}, reqs...)
	ids := w.assigned()
	for _, a := range ids {
		w.start(a)
	}
	for _, a := range names {
		id := h.attempt(run, model.TaskID(a)).ID
		w.finish(id, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg(a), Patch: donePatch(string(id))})
		h.advance(time.Millisecond)
	}
	before := h.view(run)
	if len(before.History) != 2 || len(before.History[0].Sources) != len(names) {
		t.Fatalf("expected a grouped burst, got %+v", before.History)
	}
	n := h.node("idle", piNode("idle", []string{idleModel.Model}).Info)
	m := historyModel()
	n.summaryPoll(m, nil)
	if err := h.e.RequestSummary(run, Caller{}, func(model.Digest) string { return "The parser uses UTC for new records." }); err != nil {
		t.Fatal(err)
	}
	job := n.summaryPoll(m, nil).Summary
	if job == nil || len(job.Inputs) != api.SummaryInputLimit {
		t.Fatalf("unexpected batch: %+v", job)
	}
	for i, in := range job.Inputs {
		if in.Agent != names[len(names)-1-i] {
			t.Fatalf("batch is not newest first: %+v", job.Inputs)
		}
	}
	n.summaryPoll(m, &api.SummaryResult{ID: job.ID, Text: "The parser uses UTC.", Sources: []int{3, 2}})
	got := h.view(run)
	if got.SummaryPending != 0 || len(got.History) != 3 || got.History[1].Kind != "insight" || got.History[1].Seq != before.SummaryPending-1 ||
		!got.History[1].Time.Equal(h.attempt(run, "seven").Finished) || got.History[1].Sources[0].Agent != "six" {
		t.Fatalf("wrong source or anchor: %+v", got.History)
	}
}

func TestSummaryTransientRetryAndAbstention(t *testing.T) {
	h, run, n := summaryRun(t)
	m := historyModel()
	n.summaryPoll(m, nil)
	h.requestSummary(run)
	j := n.summaryPoll(m, nil).Summary
	if j == nil {
		t.Fatal("no summary")
	}
	n.summaryPoll(m, &api.SummaryResult{ID: j.ID}) // occupancy changed at preflight
	if h.view(run).SummaryPending == 0 {
		t.Fatal("dropped a skipped observation")
	}
	h.requestSummary(run)
	if n.summaryPoll(m, nil).Summary != nil {
		t.Fatal("ignored cooldown")
	}
	h.advance(api.SummaryInterval)
	n.summaryPoll(m, nil)
	h.requestSummary(run)
	next := n.summaryPoll(m, nil).Summary
	if next == nil || next.ID == j.ID {
		t.Fatal("never retried skipped work")
	}
	n.summaryPoll(m, &api.SummaryResult{ID: next.ID, Abstained: true})
	if h.view(run).SummaryPending != 0 {
		t.Fatal("explicit abstention left an unchanged batch eligible")
	}
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "extra", Kind: model.MsgNote, Body: "Lead messages are not model input."}); err != nil {
		t.Fatal(err)
	}
	h.advance(api.SummaryInterval)
	n.summaryPoll(m, nil)
	h.requestSummary(run)
	if h.view(run).SummaryPending != 0 || n.summaryPoll(m, nil).Summary != nil {
		t.Fatal("lead message triggered another observation")
	}
}

func TestSummaryChecksPiResumptionBeforeDispatch(t *testing.T) {
	h, run, n := summaryRun(t)
	task := agentReq("using-pi")
	task.Harness, task.Model, task.Placement.Node = "pi", "qwen", n.id
	h.declare(h.run(testSpec()), Caller{}, task)
	a := n.assigned()[0]
	n.start(a)
	n.wait(a, true)
	m := historyModel()
	n.summaryPoll(m, nil)
	h.requestSummary(run)
	if h.e.conns[n.id].display == nil {
		t.Fatal("waiting worker should have freed the model")
	}
	n.wait(a, false)
	if job := n.summaryPoll(m, nil).Summary; job != nil {
		t.Fatal("sent summary over a resumed worker")
	}
}

func TestSummaryIgnoresAlreadyConsideredSources(t *testing.T) {
	h, run, n := summaryRun(t)
	m := historyModel()
	n.summaryPoll(m, nil)
	h.requestSummary(run)
	job := n.summaryPoll(m, nil).Summary
	if job == nil {
		t.Fatal("missing job")
	}
	n.summaryPoll(m, &api.SummaryResult{ID: job.ID, Abstained: true})
	if _, err := h.e.Post(run, Caller{Attempt: h.attempt(run, "extra").ID}, api.MessageRequest{To: "lead", Kind: model.MsgNote, Body: "The chosen metric is worker time."}); err != nil {
		t.Fatal(err)
	}
	h.advance(api.SummaryInterval)
	n.summaryPoll(m, nil)
	h.requestSummary(run)
	next := n.summaryPoll(m, nil).Summary
	if next == nil {
		t.Fatal("new message was ignored")
	}
	n.summaryPoll(m, &api.SummaryResult{ID: next.ID, Text: comparison, Sources: []int{2, 3}})
	v := h.view(run)
	if v.SummaryPending == 0 || v.History[0].Kind != "note" {
		t.Fatalf("older evidence passed as a new observation: %+v", v.History)
	}
}
