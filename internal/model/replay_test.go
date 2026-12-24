package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"testing"
)

// replayScenario is a realistic run touching every part of the fold: a
// two-level org under budgets, a from chain and a ref, a run-owned check, an
// infrastructure retry, a lost attempt whose late result wins, a cancel,
// messages with a reply, an integration of several results, and close.
func replayScenario(tb testing.TB) *script {
	s := newScript(tb).create()
	spec := &s.run.Spec

	s.declare(agentSpec("mgr", 2))
	s.declare(ResolveTask(spec, TaskSpec{ID: "base", Title: "groundwork", Prompt: dg("base prompt")}))
	s.declare(ResolveTask(spec, TaskSpec{ID: "check-base", Kind: KindCheck, Check: "test", From: []TaskID{"base"}}))

	s.attempt("mgr", "m1", CauseInitial)
	s.place("m1")
	s.start("m1")

	// An infrastructure failure, retried automatically.
	s.attempt("base", "b1", CauseInitial)
	s.place("b1")
	s.do(ActorNode("node-a"), &AttemptFinished{Attempt: "b1", Outcome: OutcomeFailed,
		Error: &Failure{Code: FailInfra, Message: "materialize failed", Infra: true}})
	s.attempt("base", "b2", CauseRetry)
	s.place("b2")
	s.start("b2")
	s.finish("b2", OutcomeDone)
	s.runTask("check-base", "c1", OutcomeDone)

	// The manager delegates within its budget.
	s.declare(childSpec("kid1", "mgr"))
	kid2 := childSpec("kid2", "mgr")
	kid2.From = []TaskID{"kid1"}
	s.declare(kid2)
	s.reject(ActorTask("mgr"), &TaskDeclared{Spec: childSpec("kid3", "mgr")}, ErrBudget)
	s.reject(ActorTask("kid1"), &TaskDeclared{Spec: childSpec("grandkid", "kid1")}, ErrBudget)

	feature := agentSpec("feature", 0)
	feature.From, feature.Ref = []TaskID{"base"}, []TaskID{"kid1"}
	s.declare(feature)

	s.do(ActorTask("kid1"), &MessagePosted{ID: "q1", From: "kid1", To: AddrLead, Recipients: []string{AddrLead},
		Kind: MsgQuestion, Body: "which API?"})
	s.do(ActorLead, &MessagePosted{ID: "a1", From: AddrLead, To: "kid1", Recipients: []string{"kid1"},
		Kind: MsgAnswer, ReplyTo: "q1", Body: "the new one"})
	s.runTask("kid1", "k1", OutcomeDone)

	// kid2's first attempt goes silent and is replaced; its result arrives
	// late and wins, and the replacement is stopped.
	s.attempt("kid2", "k2", CauseInitial)
	s.place("k2")
	s.start("k2")
	s.lose("k2")
	s.attempt("kid2", "k2b", CauseLost)
	s.place("k2b")
	s.finish("k2", OutcomeDone)
	s.finish("k2b", OutcomeStopped)

	s.do(ActorTask("mgr"), &MessagePosted{ID: "n1", From: "mgr", To: AddrChildren,
		Recipients: []string{"kid1", "kid2"}, Kind: MsgNote, Body: "thanks"})
	mgrDone := finished(s.run, "m1", OutcomeDone)
	mgrDone.Pulled = []Pull{{Task: "kid1", Attempt: "k1", Tree: gh("tree k1")}, {Task: "kid2", Attempt: "k2", Tree: gh("tree k2")}}
	s.do(ActorNode("node-a"), mgrDone)

	s.runTask("feature", "f1", OutcomeDone)

	s.declare(agentSpec("doomed", 0))
	s.reject(ActorLead, &TaskDeclared{Spec: agentSpec("extra", 0)}, ErrBudget)
	s.attempt("doomed", "d1", CauseInitial)
	s.place("d1")
	s.cancel("doomed")

	// The doomed task cannot be applied; the other results go in as one patch.
	s.reject(ActorLead, &IntegrationApplied{Tasks: []TaskID{"base", "doomed"}, Patch: dg("x")}, ErrIllegal)
	s.do(ActorLead, &IntegrationApplied{Tasks: []TaskID{"base", "mgr", "feature"}, Patch: dg("merged"), Head: gh("head")})
	s.do(ActorLead, &RunClosed{Reason: "done"})
	s.reject(ActorLead, &RunClosed{Reason: "again"}, ErrClosed)

	// After close: no new work, but late results and messages still land.
	s.reject(ActorLead, &TaskDeclared{Spec: checkSpec("late-check", "feature")}, ErrClosed)
	s.reject(ActorSystem, &AttemptCreated{Task: "doomed", Attempt: "d2", Cause: CauseManual}, ErrClosed)
	s.finish("d1", OutcomeStopped)
	s.do(ActorTask("kid2"), &MessagePosted{ID: "late", From: "kid2", To: AddrLead, Recipients: []string{AddrLead}, Kind: MsgNote})
	return s
}

func TestReplayScenarioState(t *testing.T) {
	checkReplayScenario(t, replayScenario(t).run)
}

// Keep this synthetic log fixed across releases. A round trip using only the
// current encoder cannot detect incompatibility with previously stored events.
func TestReplayPreviewLog(t *testing.T) {
	f, err := os.Open("testdata/preview.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var events []Event
	for {
		var ev Event
		if err := dec.Decode(&ev); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("event %d: %v", len(events)+1, err)
		}
		events = append(events, ev)
	}
	r, err := Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	checkReplayScenario(t, r)
}

func checkReplayScenario(t *testing.T, r *Run) {
	t.Helper()
	checkInvariants(t, r)
	want := map[TaskID]struct {
		state  TaskState
		winner AttemptID
	}{
		"mgr": {StateDone, "m1"}, "base": {StateDone, "b2"}, "check-base": {StateDone, "c1"},
		"kid1": {StateDone, "k1"}, "kid2": {StateDone, "k2"}, "feature": {StateDone, "f1"},
		"doomed": {StateCancelled, ""},
	}
	for id, w := range want {
		if tk := r.Task(id); tk.State != w.state || tk.Winner != w.winner {
			t.Errorf("%s: %s winner %q, want %s %q", id, tk.State, tk.Winner, w.state, w.winner)
		}
	}
	if !slices.Equal(r.Task("mgr").Children, []TaskID{"kid1", "kid2"}) || r.Task("kid2").Depth != 2 {
		t.Errorf("org tree: children %v, kid2 depth %d", r.Task("mgr").Children, r.Task("kid2").Depth)
	}
	if r.Status != StatusClosed || r.Closed.Reason != "done" || !r.Task("feature").Applied || r.Task("kid1").Applied {
		t.Errorf("status %s %+v, applied %+v", r.Status, r.Closed, r.Applied)
	}
	if got := r.Attempt("f1").From; !slices.Equal(got, []Input{{Task: "base", Attempt: "b2", Patch: dg("patch b2")}}) {
		t.Errorf("f1 inputs %v", got)
	}
	if d1 := r.Attempt("d1"); d1.Phase != PhaseFinished || d1.Result.Outcome != OutcomeStopped {
		t.Errorf("late result after close not recorded: %+v", d1)
	}
	if spec := r.Task("check-base").Spec; spec.Command != "go test ./..." || !spec.Offline {
		t.Errorf("check spec not resolved from the run's check: %+v", spec)
	}
}

func TestReplayFeatureBlockedOnRef(t *testing.T) {
	events := replayScenario(t).events
	r := new(Run)
	for _, e := range events {
		if err := r.Apply(e); err != nil {
			t.Fatal(err)
		}
		if f := r.Task("feature"); f != nil && r.Task("kid1").Winner == "" {
			if f.State != StateBlocked || !slices.Equal(f.BlockedOn, []TaskID{"kid1"}) {
				t.Fatalf("after event %d feature is %s blocked on %v", e.Seq, f.State, f.BlockedOn)
			}
		}
	}
}

func TestReplayFoldEqualsStepwise(t *testing.T) {
	s := replayScenario(t)
	folded, err := Fold(s.events)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(runJSON(t, folded), runJSON(t, s.run)) {
		t.Fatal("Fold differs from applying one by one")
	}
}

func TestFoldStopsAtABadEvent(t *testing.T) {
	events := replayScenario(t).events
	events[5].Seq = 99
	if r, err := Fold(events); r != nil || !errors.Is(err, ErrSeq) {
		t.Fatalf("got %v, %v; want nil, ErrSeq", r, err)
	}
	if r, err := Fold(nil); err != nil || r.Seq != 0 {
		t.Fatalf("empty log: %+v, %v", r, err)
	}
}

func TestReplayFromJSONEvents(t *testing.T) {
	s := replayScenario(t)
	data, err := json.Marshal(s.events)
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	if err := json.Unmarshal(data, &events); err != nil {
		t.Fatal(err)
	}
	folded, err := Fold(events)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(runJSON(t, folded), runJSON(t, s.run)) {
		t.Fatal("folding decoded events gives a different run")
	}
}

func TestRunJSONContinuesBoardHistory(t *testing.T) {
	s := newScript(t).create()
	spec := agentSpec("worker", 0)
	spec.Track = "build"
	s.declare(spec)
	s.attempt("worker", "a", CauseInitial)
	s.place("a")
	s.start("a")
	s.do(ActorTask("worker"), &MessagePosted{ID: "finding", From: "worker", To: AddrBoard, Track: spec.Track, Attempt: "a", Kind: MsgFinding})
	s.do(ActorLead, &MessagePosted{ID: "warning", From: AddrLead, To: AddrBoard, Kind: MsgWarning})
	s.do(ActorLead, &MessagePosted{ID: "retract", From: AddrLead, To: AddrBoard, Kind: MsgRetraction, Supersedes: "warning"})

	var resumed Run
	if err := json.Unmarshal(runJSON(t, s.run), &resumed); err != nil {
		t.Fatal(err)
	}
	prefix := len(s.events)
	s.finish("a", OutcomeFailed)
	s.do(ActorLead, &MessagePosted{ID: "decision", From: AddrLead, To: AddrBoard, Kind: MsgDecision})
	for _, ev := range s.events[prefix:] {
		if err := resumed.Apply(ev); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(runJSON(t, &resumed), runJSON(t, s.run)) {
		t.Fatalf("resumed board changes %v, uninterrupted %v", resumed.BoardChangeSeq, s.run.BoardChangeSeq)
	}
}

func TestRunJSONRoundTrip(t *testing.T) {
	s := replayScenario(t)
	first := runJSON(t, s.run)
	var back Run
	if err := json.Unmarshal(first, &back); err != nil {
		t.Fatal(err)
	}
	if second := runJSON(t, &back); !bytes.Equal(first, second) {
		t.Fatalf("round trip changed the run:\n%s\n%s", first, second)
	}
	checkInvariants(t, &back)
	if a := back.Attempt("k2b"); a == nil || a.Task != "kid2" {
		t.Fatalf("attempt lookup after unmarshal: %+v", a)
	}
	f1, r1, ok1 := s.run.WinningInputs("feature")
	f2, r2, ok2 := back.WinningInputs("feature")
	if !ok1 || !ok2 || !slices.Equal(f1, f2) || !slices.Equal(r1, r2) {
		t.Fatalf("winning inputs differ after unmarshal")
	}

	// The decoded run keeps folding exactly like the original.
	for _, r := range []*Run{s.run, &back} {
		e := Event{Seq: r.Seq + 1, Time: t0, Actor: ActorLead, Body: &MessagePosted{ID: "after", From: AddrLead,
			To: "kid1", Recipients: []string{"kid1"}, Kind: MsgNote, ReplyTo: "late"}}
		if err := r.Apply(e); err != nil {
			t.Fatal(err)
		}
		dup := Event{Seq: r.Seq + 1, Body: &MessagePosted{ID: "q1", From: AddrLead, To: "kid1", Recipients: []string{"kid1"}, Kind: MsgNote}}
		if err := r.Apply(dup); err == nil {
			t.Fatal("duplicate message id accepted after unmarshal")
		}
	}
	if !bytes.Equal(runJSON(t, s.run), runJSON(t, &back)) {
		t.Fatal("decoded run diverged after a further event")
	}
}

func TestRunJSONIsDeterministic(t *testing.T) {
	a := runJSON(t, replayScenario(t).run)
	for range 5 {
		if b := runJSON(t, replayScenario(t).run); !bytes.Equal(a, b) {
			t.Fatal("marshalled run differs between identical folds")
		}
	}
}

func TestRunQueryIndexes(t *testing.T) {
	s := replayScenario(t)
	var resumed Run
	if err := json.Unmarshal(runJSON(t, s.run), &resumed); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*Run{s.run, &resumed} {
		if r.CheckTask("test", "base") != r.Task("check-base") || r.CheckTask("test", "mgr") != nil {
			t.Fatal("check lookup does not identify the checked agent")
		}
		qs := slices.Collect(r.QuestionsFrom("kid1"))
		if len(qs) != 1 || qs[0].ID != "q1" || !r.Answered("q1") || r.Answered("n1") {
			t.Fatalf("incorrect question index: %+v", qs)
		}
		for range r.QuestionsFrom("kid2") {
			t.Fatal("included a non-question in the sender's questions")
		}
	}
}
