package server

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func milestones(events []model.Event) ([]api.Milestone, []summarySource) {
	var h milestoneLog
	return h.advance(events)
}

func TestMilestonesIncremental(t *testing.T) {
	events := historyEvents(
		&model.TaskDeclared{Spec: model.TaskSpec{ID: "a"}},
		&model.TaskDeclared{Spec: model.TaskSpec{ID: "b"}},
		&model.AttemptCreated{Task: "a", Attempt: "one"},
		&model.AttemptCreated{Task: "b", Attempt: "two"},
		&model.AttemptStarted{Attempt: "one"},
		&model.AttemptStarted{Attempt: "two"},
		&model.AttemptFinished{Attempt: "one", Outcome: model.OutcomeDone, Result: dg("a")},
		&model.AttemptFinished{Attempt: "two", Outcome: model.OutcomeDone, Result: dg("b")},
		&model.IntegrationApplied{Tasks: []model.TaskID{"a", "b"}},
	)
	want, wantSources := milestones(events)
	for i := range len(events) {
		var h milestoneLog
		before, beforeSources := h.advance(events[:i])
		got, sources := h.advance(events[i:])
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(sources, wantSources) {
			t.Fatalf("history at split %d differs from replay: %+v, %+v", i, got, sources)
		}
		rows, src := milestones(events[:i])
		if !reflect.DeepEqual(before, rows) || !reflect.DeepEqual(beforeSources, src) {
			t.Fatalf("published history mutated after split %d", i)
		}
	}
}

func TestMilestonesHandoff(t *testing.T) {
	h := newHarness(t)
	n := h.node("alpha", nodeInfo(1, 8, 16384, 8))
	run := h.run(testSpec())
	report := agentReq("report", "peak", "usage")
	report.Ref = []model.TaskID{"audit"}
	h.declare(run, Caller{}, agentReq("peak"), agentReq("usage"), agentReq("audit"), report)
	ids := n.assigned()
	for _, id := range ids {
		n.start(id)
	}
	for _, id := range ids {
		n.finish(id, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg(string(id)), Patch: donePatch(string(id))})
	}
	receiver := n.assigned()[0]
	n.start(receiver)
	events, err := h.st.Events(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := milestones(events)
	if len(got) != 3 || got[0].Kind != "handoff" || got[0].Text != "peak + usage → report with ref audit on alpha" ||
		got[1].Kind != "done" || got[2].Kind != "start" || len(got[1].Sources) != 3 || len(got[2].Sources) != 3 {
		t.Fatalf("parallel work and handoff = %+v", got)
	}
	want := []api.Evidence{{Agent: "report", Attempt: string(receiver)}}
	for _, name := range []model.TaskID{"peak", "usage", "audit"} {
		id := string(h.task(run, name).Winner)
		want = append(want, api.Evidence{Agent: string(name), Attempt: id, Result: string(dg(id))})
	}
	if !slices.Equal(got[0].Sources, want) || got[0].Node != "alpha" {
		t.Errorf("handoff = %+v, want sources %+v on alpha", got[0], want)
	}
	if again, _ := milestones(events); !reflect.DeepEqual(got, again) {
		t.Fatal("projection changed on replay")
	}
	// Finishing the recipient must not redirect the handoff's start event
	// from its log to its later report. Input citations still open results.
	n.finish(receiver, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("summary"), Patch: donePatch("summary")})
	events, err = h.st.Events(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	if final, _ := milestones(events); len(final) < 2 || !slices.Equal(final[1].Sources, want) {
		t.Fatalf("changed handoff sources: %+v", final)
	}
}

func TestMilestonesCheckEvidence(t *testing.T) {
	h := newHarness(t)
	n := h.node("alpha", nodeInfo(1, 8, 16384, 8))
	run := h.run(withCheck(withCheck(testSpec(), "lint", true), "unit", true))
	h.declare(run, Caller{}, agentReq("report"))
	id := n.assigned()[0]
	n.start(id)
	n.finish(id, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("report"), Patch: donePatch("report")})
	var checks []api.Evidence
	for _, a := range n.poll().Assignments {
		name := a.Task.Check
		n.start(a.Attempt)
		h.advance(time.Second)
		n.finish(a.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone, Check: &model.CheckResult{Name: name, Log: dg(name)}})
		checks = append(checks, api.Evidence{Agent: "report", Check: name, Attempt: string(a.Attempt), Log: string(dg(name))})
	}
	events, err := h.st.Events(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := milestones(events)
	if len(got) != 2 || got[0].Kind != "check" || got[0].Text != "report passed lint + unit checks" ||
		got[0].Seq != events[len(events)-1].Seq || !got[0].Time.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("checks = %+v", got)
	}
	if len(got[0].Sources) != 3 || !slices.Contains(got[0].Sources, api.Evidence{Agent: "report", Attempt: string(id), Result: string(dg("report"))}) {
		t.Errorf("missing agent result in %+v", got[0])
	}
	for _, ref := range checks {
		if !slices.Contains(got[0].Sources, ref) {
			t.Errorf("missing %+v in %+v", ref, got[0])
		}
	}
}

func historyEvents(bodies ...model.Body) []model.Event {
	events := make([]model.Event, len(bodies))
	for i, b := range bodies {
		events[i] = model.Event{Seq: uint64(i + 1), Time: t0.Add(time.Duration(i) * time.Second), Body: b}
	}
	return events
}

func TestMilestonesLateWinner(t *testing.T) {
	got, _ := milestones(historyEvents(
		&model.TaskDeclared{Spec: model.TaskSpec{ID: "audit", Kind: model.KindAgent}},
		&model.AttemptCreated{Task: "audit", Attempt: "one", Cause: model.CauseInitial},
		&model.AttemptPlaced{Attempt: "one", Node: "alpha"},
		&model.AttemptLost{Attempt: "one", Reason: "private detail"},
		&model.AttemptCreated{Task: "audit", Attempt: "two", Cause: model.CauseLost},
		&model.AttemptPlaced{Attempt: "two", Node: "beta"},
		&model.AttemptStarted{Attempt: "two"},
		&model.AttemptFinished{Attempt: "one", Outcome: model.OutcomeDone, Result: dg("won")},
		&model.AttemptFinished{Attempt: "two", Outcome: model.OutcomeStopped},
		&model.IntegrationApplied{Tasks: []model.TaskID{"audit"}},
		&model.RunClosed{},
	))
	if len(got) != 6 || got[0].Kind != "closed" || got[1].Kind != "applied" || got[2].Text != "audit finished" ||
		got[3].Kind != "start" || got[4].Kind != "retry" || got[5].Kind != "lost" {
		t.Fatalf("late winner = %+v", got)
	}
	winner := api.Evidence{Agent: "audit", Attempt: "one", Result: string(dg("won"))}
	if got[1].Sources[0] != winner || got[2].Sources[0] != winner || got[4].Sources[0].Attempt != "two" ||
		got[5].Sources[0] != winner || got[5].Text != "Lost contact with audit on alpha" {
		t.Errorf("wrong evidence or loss reason leaked in %+v", got)
	}
}

func TestMilestonesUnverifiedAndFailedChecks(t *testing.T) {
	got, _ := milestones(historyEvents(
		&model.TaskDeclared{Spec: model.TaskSpec{ID: "test1", Kind: model.KindCheck, Check: "unit", From: []model.TaskID{"report"}}},
		&model.AttemptCreated{Task: "test1", Attempt: "first"},
		&model.AttemptFinished{Attempt: "first", Outcome: model.OutcomeFailed, Error: &model.Failure{Message: "private detail"},
			Check: &model.CheckResult{Name: "unit", Exit: 2, Log: dg("log")}},
		&model.AttemptCreated{Task: "test1", Attempt: "second", Cause: model.CauseManual},
		&model.AttemptFinished{Attempt: "second", Outcome: model.OutcomeDone},
	))
	if len(got) != 3 || strings.Contains(got[0].Text, "passed") || got[1].Kind != "retry" || got[2].Kind != "failed" ||
		got[2].Text != "unit on report failed (exit 2)" || got[2].Sources[0].Log != string(dg("log")) || got[0].Sources[0].Log != "" {
		t.Fatalf("check outcomes = %+v", got)
	}
}

func TestMilestonesWindowAndMessages(t *testing.T) {
	bodies := []model.Body{
		&model.TaskDeclared{Spec: model.TaskSpec{ID: "audit", Kind: model.KindAgent}},
		&model.AttemptCreated{Task: "audit", Attempt: "old"},
		&model.AttemptFinished{Attempt: "old", Outcome: model.OutcomeDone, Result: dg("old")},
	}
	for i := range 3 * api.HistoryLimit {
		bodies = append(bodies, &model.MessagePosted{Kind: model.MsgNote, ID: fmt.Sprint(i), From: "audit", To: "lead", Body: "private detail"})
	}
	bodies = append(bodies,
		&model.TaskDeclared{Spec: model.TaskSpec{ID: "report", Kind: model.KindAgent}},
		&model.AttemptCreated{Task: "report", Attempt: "new", Ref: []model.Input{{Task: "audit", Attempt: "old"}}},
		&model.AttemptStarted{Attempt: "new"},
		&model.MessagePosted{Kind: model.MsgQuestion, ID: "q", From: "report", To: "parent", Recipients: []string{"lead"}, Body: "private detail"},
		&model.MessagePosted{Kind: model.MsgAnswer, ID: "a", From: "lead", To: "report", Recipients: []string{"report"}, Body: "private detail"},
		&model.TaskCancelled{Task: "report", Reason: "private detail"},
		&model.AttemptFinished{Attempt: "new", Outcome: model.OutcomeStopped},
	)
	got, _ := milestones(historyEvents(bodies...))
	if len(got) != api.HistoryLimit || got[0].Kind != "cancelled" || got[1].Kind != "answer" || got[1].Sources[0] != (api.Evidence{Agent: "report", MessageID: "a"}) ||
		got[2].Kind != "question" || got[2].Text != "report asked lead" || got[3].Text != "report references audit" ||
		got[3].Sources[1].Result != string(dg("old")) || got[4].Kind != "note" {
		t.Fatalf("window size %d, latest = %+v", len(got), got[:min(5, len(got))])
	}
	for i, m := range got {
		if m.Model != "" || strings.Contains(m.Text, "private") || utf8.RuneCountInString(m.Text) > 200 || (i > 0 && got[i-1].Seq <= m.Seq) {
			t.Errorf("invalid milestone %d = %+v", i, m)
		}
	}
}

func TestMilestonesLongHandoff(t *testing.T) {
	name := func(s string) model.TaskID { return model.TaskID(strings.Repeat(s, 63)) }
	got, _ := milestones(historyEvents(
		&model.TaskDeclared{Spec: model.TaskSpec{ID: name("r"), Kind: model.KindAgent}},
		&model.AttemptCreated{Task: name("r"), Attempt: "new",
			From: []model.Input{{Task: name("a"), Attempt: "a"}, {Task: name("b"), Attempt: "b"}},
			Ref:  []model.Input{{Task: name("c"), Attempt: "c"}, {Task: name("d"), Attempt: "d"}}},
		&model.AttemptPlaced{Attempt: "new", Node: "alpha"},
		&model.AttemptStarted{Attempt: "new"},
	))
	if len(got) != 1 || len(got[0].Sources) != 5 || utf8.RuneCountInString(got[0].Text) > 200 ||
		!strings.Contains(got[0].Text, " + 1 more → "+string(name("r"))+" with refs ") {
		t.Fatalf("lost handoff destination or evidence in %+v", got)
	}
}

func TestMilestonesCloseAndCancellationBurst(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("peak"), agentReq("usage"))
	h.closeRun(run)
	events, err := h.st.Events(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := milestones(events)
	if len(got) != 2 || got[0].Kind != "cancelled" || len(got[0].Sources) != 2 || got[1].Kind != "closed" {
		t.Fatalf("close and cascade = %+v", got)
	}
}

func TestMilestonesEdgeCases(t *testing.T) {
	// Agent named "test" with check named "test", late AttemptStarted on lost attempt,
	// OutcomeStopped separated from cancelled, error code on failure, and bounded 3s burst window.
	ev := func(seq uint64, sec int, b model.Body) model.Event {
		return model.Event{Seq: seq, Time: t0.Add(time.Duration(sec) * time.Second), Body: b}
	}
	events := []model.Event{
		ev(1, 0, &model.TaskDeclared{Spec: model.TaskSpec{ID: "test", Kind: model.KindAgent}}),
		ev(2, 0, &model.AttemptCreated{Task: "test", Attempt: "t1"}),
		ev(3, 0, &model.AttemptPlaced{Attempt: "t1", Node: "n1"}),
		ev(4, 1, &model.AttemptLost{Attempt: "t1"}),
		ev(5, 2, &model.AttemptStarted{Attempt: "t1"}), // late start on lost attempt must be ignored
		ev(6, 2, &model.AttemptCreated{Task: "test", Attempt: "t2", Cause: model.CauseLost}),
		ev(7, 2, &model.AttemptPlaced{Attempt: "t2", Node: "n1"}),
		ev(8, 2, &model.AttemptStarted{Attempt: "t2"}),
		ev(9, 3, &model.AttemptFinished{Attempt: "t2", Outcome: model.OutcomeDone, Result: dg("test")}),
		ev(10, 3, &model.TaskDeclared{Spec: model.TaskSpec{ID: "chk-test", Kind: model.KindCheck, Check: "test", From: []model.TaskID{"test"}}}),
		ev(11, 3, &model.AttemptCreated{Task: "chk-test", Attempt: "c1"}),
		ev(12, 4, &model.AttemptFinished{Attempt: "c1", Outcome: model.OutcomeFailed, Error: &model.Failure{Code: model.FailUnschedulable}}),
		ev(13, 5, &model.TaskDeclared{Spec: model.TaskSpec{ID: "s1", Kind: model.KindAgent}}),
		ev(14, 5, &model.AttemptCreated{Task: "s1", Attempt: "s1a"}),
		ev(15, 5, &model.AttemptFinished{Attempt: "s1a", Outcome: model.OutcomeStopped}),
		// Slow trickle of 3 starts spaced 2s apart: total span 4s > 3s must split burst.
		ev(16, 10, &model.TaskDeclared{Spec: model.TaskSpec{ID: "b1", Kind: model.KindAgent}}),
		ev(17, 10, &model.AttemptCreated{Task: "b1", Attempt: "b1a"}),
		ev(18, 10, &model.AttemptPlaced{Attempt: "b1a", Node: "n1"}),
		ev(19, 10, &model.AttemptStarted{Attempt: "b1a"}),
		ev(20, 12, &model.TaskDeclared{Spec: model.TaskSpec{ID: "b2", Kind: model.KindAgent}}),
		ev(21, 12, &model.AttemptCreated{Task: "b2", Attempt: "b2a"}),
		ev(22, 12, &model.AttemptPlaced{Attempt: "b2a", Node: "n1"}),
		ev(23, 12, &model.AttemptStarted{Attempt: "b2a"}),
		ev(24, 14, &model.TaskDeclared{Spec: model.TaskSpec{ID: "b3", Kind: model.KindAgent}}),
		ev(25, 14, &model.AttemptCreated{Task: "b3", Attempt: "b3a"}),
		ev(26, 14, &model.AttemptPlaced{Attempt: "b3a", Node: "n1"}),
		ev(27, 14, &model.AttemptStarted{Attempt: "b3a"}),
	}
	got, _ := milestones(events)
	var kinds, texts []string
	for _, m := range got {
		kinds = append(kinds, m.Kind)
		texts = append(texts, m.Text)
	}
	// Newest first: b3 started (split from b1+b2!), b1+b2 started, s1 stopped, test on test failed (unschedulable),
	// test finished, test started (t2 only, NOT t1), test retry, lost test.
	if got[0].Text != "b3 started on n1" || got[1].Text != "b1 + b2 started on n1" {
		t.Fatalf("burst window not bounded from first event: %v", texts)
	}
	if got[2].Kind != "stopped" || got[2].Text != "s1 stopped" {
		t.Fatalf("OutcomeStopped = %+v", got[2])
	}
	if got[3].Kind != "failed" || got[3].Text != "test on test failed (unschedulable)" {
		t.Fatalf("check/agent same name + error code = %+v", got[3])
	}
	starts := 0
	for _, k := range kinds {
		if k == "start" {
			starts++
		}
	}
	if starts != 3 { // b3, b1+b2, t2 (NOT lost t1)
		t.Fatalf("expected 3 start milestones (late lost start ignored), got %v (%v)", kinds, texts)
	}
}

func TestMilestonesV4GateAcceptDemotedAndSuperseded(t *testing.T) {
	ev := func(seq uint64, sec int, b model.Body) model.Event {
		return model.Event{Seq: seq, Time: t0.Add(time.Duration(sec) * time.Second), Body: b}
	}
	events := []model.Event{
		ev(1, 0, &model.TaskDeclared{Spec: model.TaskSpec{ID: "scout", Kind: model.KindAgent}}),
		ev(2, 0, &model.AttemptCreated{Task: "scout", Attempt: "s1", SpecRev: 1}),
		ev(3, 1, &model.AttemptFinished{Attempt: "s1", Outcome: model.OutcomeTimedOut, Result: dg("partial")}),
		ev(4, 2, &model.TaskAccepted{Task: "scout", Attempt: "s1", Reason: "partial ok"}),
		ev(5, 3, &model.TaskDeclared{Spec: model.TaskSpec{ID: "impl", Kind: model.KindAgent, Hold: true, From: []model.TaskID{"scout"}}}),
		ev(6, 4, &model.TaskUpdated{Task: "impl", Spec: model.TaskSpec{ID: "impl", Kind: model.KindAgent, Hold: false, From: []model.TaskID{"scout"}}}),
		ev(7, 5, &model.AttemptCreated{Task: "impl", Attempt: "i1", SpecRev: 6, From: []model.Input{{Task: "scout", Attempt: "s1"}}}),
		ev(8, 5, &model.AttemptPlaced{Attempt: "i1", Node: "n1"}),
		ev(9, 6, &model.AttemptStarted{Attempt: "i1", Demoted: []model.TaskID{"scout"}}),
		// Update task to newer SpecRev 10; late done on SpecRev 6 must NOT settle impl.
		ev(10, 7, &model.TaskUpdated{Task: "impl", Spec: model.TaskSpec{ID: "impl", Kind: model.KindAgent}}),
		ev(11, 8, &model.AttemptFinished{Attempt: "i1", Outcome: model.OutcomeDone, Result: dg("stale")}),
	}
	got, _ := milestones(events)
	var kinds, texts []string
	for _, m := range got {
		kinds = append(kinds, m.Kind)
		texts = append(texts, m.Text)
	}
	if slices.Contains(kinds, "done") {
		t.Fatalf("superseded SpecRev done must be ignored, got %v (%v)", kinds, texts)
	}
	for _, want := range []string{"scout accepted", "impl gate released", "demoted scout", "impl updated"} {
		if !slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(s, want) }) {
			t.Errorf("milestones missing %q in %v", want, texts)
		}
	}
}

func TestAppliedMilestoneKeepsCheckoutInReceiptOnly(t *testing.T) {
	events := historyEvents(
		&model.TaskDeclared{Spec: model.TaskSpec{ID: "report", Kind: model.KindAgent}},
		&model.IntegrationApplied{Tasks: []model.TaskID{"report"}, Checkout: "private-peer:/srv/team/work"},
	)
	events[1].Actor = "lead:reviewer"
	got, _ := milestones(events)
	if len(got) != 1 || got[0].Text != "Applied report by lead:reviewer" {
		t.Fatalf("history should identify the author without copying their checkout: %+v", got)
	}
}
