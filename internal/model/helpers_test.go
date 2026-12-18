package model

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

var sentinels = []error{ErrSeq, ErrUnknown, ErrDuplicate, ErrIllegal, ErrBudget, ErrClosed, ErrInvalid}

// dg and gh make well-formed digests and git hashes from a label.
func dg(label string) Digest {
	sum := sha256.Sum256([]byte(label))
	return Digest(hex.EncodeToString(sum[:]))
}

func gh(label string) GitHash { return GitHash(dg(label)[:40]) }

func testResources() Resources {
	return Resources{CPU: 2, MemoryMiB: 2048, PIDs: 512, TimeoutSeconds: 3600}
}

func testRunSpec() RunSpec {
	return RunSpec{
		Goal: "test run",
		Repo: "repo",
		Defaults: Defaults{
			Harness:   "claude",
			Harnesses: map[string]HarnessDefaults{"claude": {Model: "opus", Effort: "high"}, "codex": {Model: "gpt"}},
			Resources: testResources(),
		},
		Checks: []CheckSpec{
			{Name: "lint", Command: "make lint", Resources: Resources{CPU: 1, MemoryMiB: 512, PIDs: 64, TimeoutSeconds: 60}},
			{Name: "test", Command: "go test ./...", Required: true, Offline: true,
				Resources: Resources{CPU: 4, MemoryMiB: 4096, PIDs: 1024, TimeoutSeconds: 900}},
		},
		Workspace: Workspace{Deps: DepsNone},
		Policy: Policy{MaxParallel: 4, MaxTasks: 6, MaxDepth: 2, MaxAttempts: 3,
			PendingTimeoutSeconds: 600},
	}
}

func testBase() Base { return Base{Tree: gh("base-tree"), Commit: gh("base-commit"), Dirty: true} }

// agentSpec is a resolved agent task that may declare up to maxChildren agents.
func agentSpec(id TaskID, maxChildren int) TaskSpec {
	return TaskSpec{ID: id, Kind: KindAgent, Title: "do " + string(id), Harness: "claude", Model: "opus",
		Prompt: dg("prompt " + string(id)), MaxChildren: maxChildren, Resources: testResources()}
}

func childSpec(id, parent TaskID) TaskSpec {
	s := agentSpec(id, 0)
	s.Parent = parent
	return s
}

func checkSpec(id TaskID, from ...TaskID) TaskSpec {
	return TaskSpec{ID: id, Kind: KindCheck, Check: "test", Command: "go test ./...", From: from,
		Resources: testResources()}
}

// script builds a run event by event, stamping seq and time like the server.
type script struct {
	tb     testing.TB
	run    *Run
	events []Event
}

func newScript(tb testing.TB) *script { return &script{tb: tb, run: new(Run)} }

func (s *script) event(actor string, b Body) Event {
	seq := s.run.Seq + 1
	return Event{Seq: seq, Time: t0.Add(time.Duration(seq) * time.Second), Actor: actor, Body: b}
}

// try checks, then applies, an event. Check must never change the run and
// must give exactly Apply's verdict.
func (s *script) try(actor string, b Body) error {
	s.tb.Helper()
	e := s.event(actor, b)
	before := runJSON(s.tb, s.run)
	checkErr := s.run.Check(e)
	if !bytes.Equal(before, runJSON(s.tb, s.run)) {
		s.tb.Fatalf("Check(%s) changed the run", b.EventType())
	}
	err := s.run.Apply(e)
	if fmt.Sprint(err) != fmt.Sprint(checkErr) {
		s.tb.Fatalf("%s: Check says %v, Apply says %v", b.EventType(), checkErr, err)
	}
	if err != nil {
		return err
	}
	s.events = append(s.events, e)
	return nil
}

func (s *script) do(actor string, b Body) {
	s.tb.Helper()
	if err := s.try(actor, b); err != nil {
		s.tb.Fatalf("%s: %v", b.EventType(), err)
	}
}

// reject applies an event that must fail with want and must not change the run.
func (s *script) reject(actor string, b Body, want error) {
	s.tb.Helper()
	before := runJSON(s.tb, s.run)
	if err := s.try(actor, b); !errors.Is(err, want) {
		s.tb.Fatalf("%s: got %v, want %v", b.EventType(), err, want)
	}
	if after := runJSON(s.tb, s.run); string(after) != string(before) {
		s.tb.Fatalf("%s: rejected event changed the run", b.EventType())
	}
}

func (s *script) create() *script {
	s.tb.Helper()
	s.do(ActorLead, &RunCreated{Run: "r1", Spec: testRunSpec(), Base: testBase()})
	return s
}

func (s *script) declare(spec TaskSpec) {
	s.tb.Helper()
	by := ActorLead
	if spec.Parent != "" {
		by = ActorTask(spec.Parent)
	}
	s.do(by, &TaskDeclared{Spec: spec})
}

// attempt creates an attempt pinned to the dependencies' winners.
func (s *script) attempt(task TaskID, id AttemptID, cause string) {
	s.tb.Helper()
	t := s.run.Task(task)
	if t == nil {
		s.tb.Fatalf("attempt %s: unknown task %s", id, task)
	}
	from, ref, ok := s.run.WinningInputs(task)
	if !ok {
		s.tb.Fatalf("attempt %s: task %s has unfinished dependencies", id, task)
	}
	s.do(ActorSystem, &AttemptCreated{Task: task, Attempt: id, Cause: cause, SpecRev: t.SpecRev, From: from, Ref: ref})
}

func (s *script) place(id AttemptID) {
	s.tb.Helper()
	s.do(ActorSystem, &AttemptPlaced{Attempt: id, Node: "node-a", Epoch: 3})
}

func (s *script) start(id AttemptID) {
	s.tb.Helper()
	s.do(ActorNode("node-a"), &AttemptStarted{Attempt: id, StartTree: gh("start " + string(id))})
}

func (s *script) lose(id AttemptID) {
	s.tb.Helper()
	s.do(ActorSystem, &AttemptLost{Attempt: id, Reason: "no heartbeat"})
}

func (s *script) finish(id AttemptID, o Outcome) {
	s.tb.Helper()
	s.do(ActorNode("node-a"), finished(s.run, id, o))
}

// finished is a plausible result: agents that finish done carry a patch,
// checks carry their exit status. r may be nil when the attempt is an agent's.
func finished(r *Run, id AttemptID, o Outcome) *AttemptFinished {
	b := &AttemptFinished{Attempt: id, Outcome: o, Metrics: Metrics{DurationMS: 1500}, Result: dg("result " + string(id))}
	isCheck := false
	if a := attemptIn(r, id); a != nil {
		isCheck = r.Task(a.Task).Spec.Kind == KindCheck
	}
	switch {
	case isCheck:
		exit := 0
		if o != OutcomeDone {
			exit = 1
		}
		b.Exit, b.Check, b.Result = &exit, &CheckResult{Name: "test", Exit: exit, Log: dg("log")}, ""
	case o == OutcomeDone:
		b.Patch = &Patch{Digest: dg("patch " + string(id)), Commit: gh("commit " + string(id)),
			Tree: gh("tree " + string(id)), Bytes: 120, Files: 1, Insertions: 3}
	default:
		b.Error = &Failure{Code: string(o), Message: "it broke"}
	}
	return b
}

func attemptIn(r *Run, id AttemptID) *Attempt {
	if r == nil {
		return nil
	}
	return r.Attempt(id)
}

// runTask takes a task from no attempt to a finished one.
func (s *script) runTask(task TaskID, id AttemptID, o Outcome) {
	s.tb.Helper()
	cause := CauseInitial
	if len(s.run.Task(task).Attempts) > 0 {
		cause = CauseManual
	}
	s.attempt(task, id, cause)
	s.place(id)
	s.start(id)
	s.finish(id, o)
}

func (s *script) cancel(task TaskID) {
	s.tb.Helper()
	s.do(ActorLead, &TaskCancelled{Task: task, Reason: "not needed"})
}

func (s *script) state(task TaskID) TaskState { return s.run.Task(task).State }

func runJSON(tb testing.TB, r *Run) []byte {
	tb.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		tb.Fatalf("marshal run: %v", err)
	}
	return b
}

// matchedSentinels lists the sentinels err wraps; a rejection should wrap one.
func matchedSentinels(err error) []error {
	var out []error
	for _, s := range sentinels {
		if errors.Is(err, s) {
			out = append(out, s)
		}
	}
	return out
}

// checkInvariants asserts the cross-references the fold keeps consistent.
func checkInvariants(tb testing.TB, r *Run) {
	tb.Helper()
	if len(r.Order) != len(r.Tasks) {
		tb.Fatalf("order has %d tasks, map has %d", len(r.Order), len(r.Tasks))
	}
	attempts, children := 0, 0
	for i, id := range r.Order {
		t := r.Tasks[id]
		if t == nil || t.Spec.ID != id {
			tb.Fatalf("order[%d] = %s is not a task", i, id)
		}
		if t.Spec.Parent != "" {
			children++
			if !slices.Contains(r.Tasks[t.Spec.Parent].Children, id) {
				tb.Fatalf("task %s missing from its parent's children", id)
			}
		}
		for _, d := range t.Spec.deps() {
			if r.Tasks[d] == nil {
				tb.Fatalf("task %s depends on unknown %s", id, d)
			}
		}
		attempts += len(t.Attempts)
		checkTask(tb, r, t)
	}
	if r.HasCycle() {
		tb.Fatalf("run %s has a dependency cycle", r.ID)
	}
	if len(r.attempts) != attempts {
		tb.Fatalf("attempt index has %d entries, tasks hold %d", len(r.attempts), attempts)
	}
	total := 0
	for _, t := range r.Tasks {
		total += len(t.Children)
	}
	if total != children {
		tb.Fatalf("children lists hold %d entries, %d tasks have a parent", total, children)
	}
	if len(r.messages) != len(r.Messages) {
		tb.Fatalf("message index has %d entries, run holds %d", len(r.messages), len(r.Messages))
	}
}

func checkTask(tb testing.TB, r *Run, t *Task) {
	tb.Helper()
	id := t.Spec.ID
	holding := 0
	for i, a := range t.Attempts {
		if r.attempts[a.ID] != a || a.Task != id || a.N != i+1 {
			tb.Fatalf("attempt %s of %s is not indexed or numbered right", a.ID, id)
		}
		if a.Active() && a.Lost == nil {
			holding++
		}
		if (a.Phase == PhaseFinished) != (a.Result != nil) {
			tb.Fatalf("attempt %s: phase %s with result %v", a.ID, a.Phase, a.Result != nil)
		}
	}
	if holding > 1 {
		tb.Fatalf("task %s has %d active attempts that are not lost", id, holding)
	}
	if t.SpecRev == 0 {
		tb.Fatalf("task %s has zero SpecRev", id)
	}
	if t.Winner != "" {
		w := r.attempts[t.Winner]
		if w == nil || w.Task != id || w.Result == nil || w.Result.Outcome != OutcomeDone || w.SpecRev != t.SpecRev {
			tb.Fatalf("task %s: winner %s did not finish done on current spec_rev %d", id, t.Winner, t.SpecRev)
		}
	}
	if t.Accepted != nil {
		if t.AcceptedAttempt == "" || t.AcceptedSeq == 0 {
			tb.Fatalf("task %s: accepted without attempt or seq", id)
		}
		if t.State == StateDone || t.State == StateCancelled || !t.State.Terminal() {
			tb.Fatalf("task %s: accepted in invalid state %s", id, t.State)
		}
	}
	if (t.State == StateDone) != (t.Winner != "") {
		tb.Fatalf("task %s is %s with winner %q", id, t.State, t.Winner)
	}
	heldUnstarted := t.GoverningAttempt() == nil && !t.HasStartedAttempt() && t.Spec.Hold && t.Cancelled == nil
	if (t.State == StateBlocked) != (len(t.BlockedOn) > 0 || heldUnstarted) {
		tb.Fatalf("task %s is %s, blocked on %v, hold=%v", id, t.State, t.BlockedOn, t.Spec.Hold)
	}
	if r.ReadyGate(t) != (t.GateReadySeq > 0) {
		tb.Fatalf("task %s: ReadyGate=%v but GateReadySeq=%d", id, r.ReadyGate(t), t.GateReadySeq)
	}
	if t.Applied && t.State != StateDone {
		a := r.Deciding(t)
		hasPatch := t.State.Terminal() && a != nil && a.Result != nil && a.Result.Patch != nil &&
			(t.Accepted != nil || a.Result.Patch.Bytes > 0)
		if !hasPatch {
			tb.Fatalf("task %s is applied but %s with no salvageable patch", id, t.State)
		}
	}
}
