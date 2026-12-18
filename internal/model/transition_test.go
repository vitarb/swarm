package model

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

// transition is one event applied to a run built by setup. A nil err means the
// event is legal and check, if set, inspects the result.
type transition struct {
	name  string
	setup func(*script)
	actor string // ActorLead if empty
	body  Body
	err   error
	check func(*testing.T, *Run)
}

// Fixtures, each building on the last.
func opened(s *script)   { s.create() }
func withA(s *script)    { s.create(); s.declare(agentSpec("a", 1)) }
func aCreated(s *script) { withA(s); s.attempt("a", "a1", CauseInitial) }
func aPlaced(s *script)  { aCreated(s); s.place("a1") }
func aRunning(s *script) { aPlaced(s); s.start("a1") }
func aDone(s *script)    { withA(s); s.runTask("a", "a1", OutcomeDone) }
func aFailed(s *script)  { withA(s); s.runTask("a", "a1", OutcomeFailed) }

func closed(setup func(*script)) func(*script) {
	return func(s *script) { setup(s); s.do(ActorLead, &RunClosed{Reason: "finished"}) }
}

func then(setup func(*script), more func(*script)) func(*script) {
	return func(s *script) { setup(s); more(s) }
}

func ptr[T any](v T) *T { return &v }

func wantState(id TaskID, want TaskState) func(*testing.T, *Run) {
	return func(t *testing.T, r *Run) {
		t.Helper()
		if got := r.Task(id).State; got != want {
			t.Errorf("task %s is %s, want %s", id, got, want)
		}
	}
}

func transitions() map[EventType][]transition {
	m := map[EventType][]transition{}
	for _, part := range []map[EventType][]transition{
		runTransitions(), taskTransitions(), attemptCreatedTransitions(),
		attemptPhaseTransitions(), finishTransitions(), actionTransitions(),
	} {
		for k, v := range part {
			m[k] = append(m[k], v...)
		}
	}
	return m
}

func runTransitions() map[EventType][]transition {
	created := func(edit func(*RunCreated)) *RunCreated {
		b := &RunCreated{Run: "r1", Spec: testRunSpec(), Base: testBase()}
		edit(b)
		return b
	}
	keep := func(*RunCreated) {}
	return map[EventType][]transition{
		EvRunCreated: {
			{name: "first event", body: created(keep), check: func(t *testing.T, r *Run) {
				if r.ID != "r1" || r.Status != StatusOpen || r.Seq != 1 || r.Tasks == nil || !r.Created.Equal(t0.Add(1e9)) {
					t.Errorf("unexpected run %+v", r)
				}
			}},
			{name: "second time", setup: opened, body: created(keep), err: ErrDuplicate},
			{name: "bad run id", body: created(func(b *RunCreated) { b.Run = "R 1" }), err: ErrInvalid},
			{name: "invalid spec", body: created(func(b *RunCreated) { b.Spec.Policy.MaxTasks = 0 }), err: ErrInvalid},
			{name: "bad base tree", body: created(func(b *RunCreated) { b.Base.Tree = "abc" }), err: ErrInvalid},
			{name: "bad base commit", body: created(func(b *RunCreated) { b.Base.Commit = "" }), err: ErrInvalid},
			{name: "bad base head", body: created(func(b *RunCreated) { b.Base.Head = "HEAD" }), err: ErrInvalid},
		},
		EvRunClosed: {
			{name: "open run", setup: withA, body: &RunClosed{Reason: "done"}, check: func(t *testing.T, r *Run) {
				if r.Status != StatusClosed || r.Closed == nil || r.Closed.Reason != "done" || r.Closed.By != ActorLead {
					t.Errorf("closed = %v %+v", r.Status, r.Closed)
				}
			}},
			{name: "already closed", setup: closed(opened), body: &RunClosed{}, err: ErrClosed},
		},
	}
}

func taskTransitions() map[EventType][]transition {
	declared := func(s TaskSpec) *TaskDeclared { return &TaskDeclared{Spec: s} }
	with := func(s TaskSpec, edit func(*TaskSpec)) *TaskDeclared { edit(&s); return declared(s) }
	sixAgents := func(s *script) {
		s.create()
		for _, id := range []TaskID{"t1", "t2", "t3", "t4", "t5", "t6"} {
			s.declare(agentSpec(id, 0))
		}
	}
	return map[EventType][]transition{
		EvTaskDeclared: {
			{name: "top level", setup: opened, body: declared(agentSpec("a", 1)), check: func(t *testing.T, r *Run) {
				a := r.Task("a")
				if a.Depth != 1 || a.State != StatePending || a.By != ActorLead || !slices.Equal(r.Order, []TaskID{"a"}) {
					t.Errorf("unexpected task %+v", a)
				}
			}},
			{name: "child", setup: aRunning, actor: ActorTask("a"), body: declared(childSpec("k", "a")),
				check: func(t *testing.T, r *Run) {
					if r.Task("k").Depth != 2 || !slices.Equal(r.Task("a").Children, []TaskID{"k"}) {
						t.Errorf("depth %d, children %v", r.Task("k").Depth, r.Task("a").Children)
					}
				}},
			{name: "blocked on from", setup: withA,
				body: with(agentSpec("b", 0), func(s *TaskSpec) { s.From = []TaskID{"a"} }),
				check: func(t *testing.T, r *Run) {
					if b := r.Task("b"); b.State != StateBlocked || !slices.Equal(b.BlockedOn, []TaskID{"a"}) {
						t.Errorf("b is %s blocked on %v", b.State, b.BlockedOn)
					}
				}},
			{name: "pending when ref is done", setup: aDone,
				body: with(agentSpec("b", 0), func(s *TaskSpec) { s.Ref = []TaskID{"a"} }), check: wantState("b", StatePending)},
			{name: "check beyond max_tasks", setup: sixAgents, body: declared(checkSpec("c", "t1")),
				check: wantState("c", StateBlocked)},
			{name: "check child of a task that may not delegate",
				setup: then(opened, func(s *script) { s.declare(agentSpec("a", 0)) }),
				actor: ActorTask("a"), body: with(checkSpec("c"), func(s *TaskSpec) { s.Parent = "a" }),
				check: wantState("c", StatePending)},
			{name: "run closed", setup: closed(opened), body: declared(agentSpec("a", 0)), err: ErrClosed},
			{name: "invalid spec", setup: opened, body: with(agentSpec("a", 0), func(s *TaskSpec) { s.Prompt = "" }), err: ErrInvalid},
			{name: "reserved id", setup: opened, body: declared(agentSpec("children", 0)), err: ErrInvalid},
			{name: "id taken", setup: withA, body: declared(agentSpec("a", 0)), err: ErrDuplicate},
			{name: "unknown parent", setup: withA, body: declared(childSpec("k", "ghost")), err: ErrUnknown},
			{name: "unknown from", setup: withA,
				body: with(agentSpec("b", 0), func(s *TaskSpec) { s.From = []TaskID{"a", "ghost"} }), err: ErrUnknown},
			{name: "unknown ref", setup: withA,
				body: with(agentSpec("b", 0), func(s *TaskSpec) { s.Ref = []TaskID{"ghost"} }), err: ErrUnknown},
			{name: "depth", setup: then(withA, func(s *script) {
				k := childSpec("k", "a")
				k.MaxChildren = 1
				s.declare(k)
			}), actor: ActorTask("k"), body: declared(childSpec("g", "k")), err: ErrBudget},
			{name: "max_tasks", setup: sixAgents, body: declared(agentSpec("t7", 0)), err: ErrBudget},
			{name: "parent max_children", setup: then(withA, func(s *script) { s.declare(childSpec("k1", "a")) }),
				actor: ActorTask("a"), body: declared(childSpec("k2", "a")), err: ErrBudget},
			{name: "parent max_children: a cancelled child does not count",
				setup: then(withA, func(s *script) { s.declare(childSpec("k1", "a")); s.cancel("k1") }),
				actor: ActorTask("a"), body: declared(childSpec("k2", "a")), check: wantState("k2", StatePending)},
			{name: "max_tasks counts cancelled agents",
				setup: then(sixAgents, func(s *script) { s.cancel("t5"); s.cancel("t6") }),
				body:  declared(agentSpec("t7", 0)), err: ErrBudget},
			{name: "parent may not delegate", setup: then(opened, func(s *script) { s.declare(agentSpec("a", 0)) }),
				actor: ActorTask("a"), body: declared(childSpec("k", "a")), err: ErrBudget},
			{name: "child max_children above parent's", setup: withA, actor: ActorTask("a"),
				body: with(childSpec("k", "a"), func(s *TaskSpec) { s.MaxChildren = 2 }), err: ErrBudget},
			{name: "parent done", setup: aDone, actor: ActorTask("a"), body: declared(childSpec("k", "a")), err: ErrIllegal},
			{name: "parent failed", setup: aFailed, actor: ActorTask("a"), body: declared(childSpec("k", "a")), err: ErrIllegal},
			{name: "parent cancelled", setup: then(withA, func(s *script) { s.cancel("a") }), actor: ActorTask("a"),
				body: declared(childSpec("k", "a")), err: ErrIllegal},
			{name: "check under a terminal parent", setup: aDone, body: with(checkSpec("c"), func(s *TaskSpec) { s.Parent = "a" }),
				err: ErrIllegal},
			{name: "parent retried after failure", setup: then(aFailed, func(s *script) { s.attempt("a", "a2", CauseManual) }),
				actor: ActorTask("a"), body: declared(childSpec("k", "a")), check: wantState("k", StatePending)},
			{name: "held task starts blocked as ready gate", setup: opened,
				body: with(agentSpec("g", 0), func(s *TaskSpec) { s.Hold = true; s.Stage = "plan" }),
				check: func(t *testing.T, r *Run) {
					g := r.Task("g")
					if g.State != StateBlocked || len(g.BlockedOn) != 0 || !r.ReadyGate(g) || g.GateReadySeq != g.SpecRev {
						t.Errorf("gate state=%s blocked=%v ready=%v seq=%d", g.State, g.BlockedOn, r.ReadyGate(g), g.GateReadySeq)
					}
				}},
			{name: "unknown role rejected", setup: opened,
				body: with(agentSpec("a", 0), func(s *TaskSpec) { s.Role = "ghost" }), err: ErrInvalid},
			{name: "from check rejected", setup: then(aDone, func(s *script) { s.declare(checkSpec("c", "a")) }),
				body: with(agentSpec("b", 0), func(s *TaskSpec) { s.From = []TaskID{"c"} }), err: ErrInvalid},
			{name: "from mismatched effective base rejected", setup: then(withA, func(s *script) {
				b := agentSpec("b", 0)
				b.Base = &Base{Tree: gh("t2"), Commit: gh("c2")}
				s.declare(b)
			}), body: with(agentSpec("c", 0), func(s *TaskSpec) { s.From = []TaskID{"a", "b"} }), err: ErrInvalid},
			{name: "from base must match input base", setup: then(opened, func(s *script) {
				a := agentSpec("a", 0)
				a.Base = &Base{Tree: gh("t2"), Commit: gh("c2")}
				s.declare(a)
			}), body: with(agentSpec("b", 0), func(s *TaskSpec) { s.From = []TaskID{"a"} }), err: ErrInvalid},
			{name: "from matching checkpoint base accepted", setup: then(opened, func(s *script) {
				a := agentSpec("a", 0)
				a.Base = &Base{Tree: gh("t2"), Commit: gh("c2")}
				s.declare(a)
			}), body: with(agentSpec("b", 0), func(s *TaskSpec) {
				s.From = []TaskID{"a"}
				s.Base = &Base{Tree: gh("t2"), Commit: gh("c2")}
			}), check: wantState("b", StateBlocked)},
			{name: "child cannot depend on live parent", setup: aRunning, actor: ActorTask("a"),
				body: with(childSpec("k", "a"), func(s *TaskSpec) { s.Ref = []TaskID{"a"} }), err: ErrInvalid},
			{name: "child cannot transitively depend on live parent", setup: then(aRunning, func(s *script) {
				x := agentSpec("x", 0)
				x.Ref = []TaskID{"a"}
				s.declare(x)
			}), actor: ActorTask("a"), body: with(childSpec("k", "a"), func(s *TaskSpec) { s.Ref = []TaskID{"x"} }), err: ErrInvalid},
		},
		EvTaskUpdated: {
			{name: "release held gate", setup: then(opened, func(s *script) {
				g := agentSpec("g", 0)
				g.Hold = true
				s.declare(g)
			}), body: &TaskUpdated{Task: "g", Spec: agentSpec("g", 0)}, check: func(t *testing.T, r *Run) {
				g := r.Task("g")
				if g.State != StatePending || g.Spec.Hold || r.ReadyGate(g) || g.GateReadySeq != 0 || len(g.PriorSpecs) != 1 || g.SpecRev != r.Seq {
					t.Errorf("g = %+v", g)
				}
			}},
			{name: "rewire to later-declared task in single pass", setup: then(withA, func(s *script) {
				b := agentSpec("b", 0)
				b.Ref = []TaskID{"a"}
				s.declare(b)
				s.declare(agentSpec("c", 0))
				s.runTask("c", "c1", OutcomeDone)
			}), body: &TaskUpdated{Task: "b", Spec: func() TaskSpec {
				sp := agentSpec("b", 0)
				sp.Ref = []TaskID{"c"}
				return sp
			}()}, check: wantState("b", StatePending)},
			{name: "update after failure before retry", setup: aFailed, body: &TaskUpdated{Task: "a", Spec: func() TaskSpec {
				sp := agentSpec("a", 1)
				sp.Resources.MemoryMiB = 8192
				return sp
			}()}, check: func(t *testing.T, r *Run) {
				a := r.Task("a")
				if a.Spec.Resources.MemoryMiB != 8192 || len(a.PriorSpecs) != 1 || a.SpecAt(a.PriorSpecs[0].Seq).Resources.MemoryMiB != 2048 {
					t.Errorf("prior/new resources mismatch: %+v", a)
				}
			}},
			{name: "unknown task", setup: withA, body: &TaskUpdated{Task: "ghost", Spec: agentSpec("ghost", 0)}, err: ErrUnknown},
			{name: "run closed", setup: closed(withA), body: &TaskUpdated{Task: "a", Spec: agentSpec("a", 1)}, err: ErrClosed},
			{name: "active attempt rejected", setup: aRunning, body: &TaskUpdated{Task: "a", Spec: agentSpec("a", 1)}, err: ErrIllegal},
			{name: "done task rejected", setup: aDone, body: &TaskUpdated{Task: "a", Spec: agentSpec("a", 1)}, err: ErrIllegal},
			{name: "accepted task rejected", setup: then(aFailed, func(s *script) {
				s.do(ActorLead, &TaskAccepted{Task: "a", Attempt: "a1", Reason: "partial ok"})
			}), body: &TaskUpdated{Task: "a", Spec: agentSpec("a", 1)}, err: ErrIllegal},
			{name: "immutable read_only rejected", setup: withA, body: &TaskUpdated{Task: "a", Spec: func() TaskSpec {
				sp := agentSpec("a", 1)
				sp.ReadOnly = true
				return sp
			}()}, err: ErrInvalid},
			{name: "cycle rejected", setup: then(withA, func(s *script) {
				b := agentSpec("b", 0)
				b.Ref = []TaskID{"a"}
				s.declare(b)
			}), body: &TaskUpdated{Task: "a", Spec: func() TaskSpec {
				sp := agentSpec("a", 1)
				sp.Ref = []TaskID{"b"}
				return sp
			}()}, err: ErrInvalid},
			{name: "cannot change base with from dependent", setup: then(withA, func(s *script) {
				b := agentSpec("b", 0)
				b.From = []TaskID{"a"}
				s.declare(b)
			}), body: &TaskUpdated{Task: "a", Spec: func() TaskSpec {
				sp := agentSpec("a", 1)
				sp.Base = &Base{Tree: gh("t2"), Commit: gh("c2")}
				return sp
			}()}, err: ErrIllegal},
			{name: "cannot hold after run", setup: aFailed, body: &TaskUpdated{Task: "a", Spec: func() TaskSpec {
				sp := agentSpec("a", 1)
				sp.Hold = true
				return sp
			}()}, err: ErrInvalid},
		},
		EvTaskAccepted: {
			{name: "accept failed task with result text", setup: then(aFailed, func(s *script) {
				b := agentSpec("b", 0)
				b.Ref = []TaskID{"a"}
				s.declare(b)
			}), body: &TaskAccepted{Task: "a", Attempt: "a1", Reason: "good report"}, check: func(t *testing.T, r *Run) {
				a := r.Task("a")
				if a.State != StateFailed || a.Accepted == nil || a.AcceptedAttempt != "a1" || r.Task("b").State != StatePending {
					t.Errorf("a=%s accepted=%v b=%s", a.State, a.Accepted, r.Task("b").State)
				}
			}},
			{name: "accept timed_out task with patch unblocks from", setup: then(withA, func(s *script) {
				b := agentSpec("b", 0)
				b.From = []TaskID{"a"}
				s.declare(b)
				s.attempt("a", "a1", CauseInitial)
				s.place("a1")
				s.start("a1")
				s.do(ActorNode("node-a"), &AttemptFinished{
					Attempt: "a1", Outcome: OutcomeTimedOut,
					Patch: &Patch{Digest: dg("p1"), Commit: gh("c1"), Tree: gh("t1"), Bytes: 50, Files: 1},
				})
			}), body: &TaskAccepted{Task: "a", Attempt: "a1", Reason: "partial patch"}, check: wantState("b", StatePending)},
			{name: "unknown task", setup: aFailed, body: &TaskAccepted{Task: "ghost", Attempt: "a1"}, err: ErrUnknown},
			{name: "done task rejected", setup: aDone, body: &TaskAccepted{Task: "a", Attempt: "a1"}, err: ErrIllegal},
			{name: "running task rejected", setup: aRunning, body: &TaskAccepted{Task: "a", Attempt: "a1"}, err: ErrIllegal},
			{name: "wrong attempt rejected", setup: aFailed, body: &TaskAccepted{Task: "a", Attempt: "a9"}, err: ErrIllegal},
			{name: "already accepted rejected", setup: then(aFailed, func(s *script) {
				s.do(ActorLead, &TaskAccepted{Task: "a", Attempt: "a1"})
			}), body: &TaskAccepted{Task: "a", Attempt: "a1"}, err: ErrIllegal},
			{name: "no usable output rejected", setup: then(withA, func(s *script) {
				s.attempt("a", "a1", CauseInitial)
				s.place("a1")
				s.do(ActorNode("node-a"), &AttemptFinished{Attempt: "a1", Outcome: OutcomeFailed, Error: &Failure{Code: "exit"}})
			}), body: &TaskAccepted{Task: "a", Attempt: "a1"}, err: ErrIllegal},
		},
		EvTaskCancelled: {
			{name: "pending", setup: withA, body: &TaskCancelled{Task: "a", Reason: "why"}, check: func(t *testing.T, r *Run) {
				if a := r.Task("a"); a.State != StateCancelled || a.Cancelled.By != ActorLead || a.Cancelled.Reason != "why" {
					t.Errorf("a = %s %+v", a.State, a.Cancelled)
				}
			}},
			{name: "running", setup: aRunning, body: &TaskCancelled{Task: "a"}, check: func(t *testing.T, r *Run) {
				if r.Task("a").State != StateCancelled || r.Attempt("a1").Phase != PhaseRunning {
					t.Errorf("a is %s, a1 is %s", r.Task("a").State, r.Attempt("a1").Phase)
				}
			}},
			{name: "failed", setup: aFailed, body: &TaskCancelled{Task: "a"}, check: wantState("a", StateCancelled)},
			{name: "after close", setup: closed(withA), body: &TaskCancelled{Task: "a"}, check: wantState("a", StateCancelled)},
			{name: "unknown task", setup: withA, body: &TaskCancelled{Task: "ghost"}, err: ErrUnknown},
			{name: "done", setup: aDone, body: &TaskCancelled{Task: "a"}, err: ErrIllegal},
			{name: "accepted", setup: then(aFailed, func(s *script) {
				s.do(ActorLead, &TaskAccepted{Task: "a", Attempt: "a1"})
			}), body: &TaskCancelled{Task: "a"}, err: ErrIllegal},
			{name: "already cancelled", setup: then(withA, func(s *script) { s.cancel("a") }),
				body: &TaskCancelled{Task: "a"}, err: ErrIllegal},
		},
	}
}

func attemptCreatedTransitions() map[EventType][]transition {
	created := func(task TaskID, id AttemptID, rev uint64, cause string, from ...Input) *AttemptCreated {
		return &AttemptCreated{Task: task, Attempt: id, SpecRev: rev, Cause: cause, From: from}
	}
	withB := func(from ...TaskID) func(*script) {
		return func(s *script) {
			b := agentSpec("b", 0)
			b.From = from
			s.declare(b)
		}
	}
	a1 := Input{Task: "a", Attempt: "a1", Patch: dg("patch a1")}
	return map[EventType][]transition{
		EvAttemptCreated: {
			{name: "initial", setup: withA, body: created("a", "a1", 2, CauseInitial), check: func(t *testing.T, r *Run) {
				a := r.Attempt("a1")
				if a.N != 1 || a.SpecRev != 2 || a.Phase != PhaseCreated || a.Task != "a" || r.Task("a").State != StatePending {
					t.Errorf("unexpected attempt %+v", a)
				}
			}},
			{name: "pins winning inputs", setup: then(aDone, func(s *script) {
				s.declare(checkSpec("x", "a"))
				s.runTask("x", "x1", OutcomeDone)
				b := agentSpec("b", 0)
				b.From, b.Ref = []TaskID{"a"}, []TaskID{"x"}
				s.declare(b)
			}), body: &AttemptCreated{Task: "b", Attempt: "b1", SpecRev: 12, Cause: CauseInitial,
				From: []Input{a1}, Ref: []Input{{Task: "x", Attempt: "x1"}}},
				check: func(t *testing.T, r *Run) {
					if b := r.Attempt("b1"); !slices.Equal(b.From, []Input{a1}) || b.Ref[0].Patch != "" {
						t.Errorf("inputs %v %v", b.From, b.Ref)
					}
				}},
			{name: "retry after failure", setup: aFailed, body: created("a", "a2", 2, CauseRetry),
				check: func(t *testing.T, r *Run) {
					if r.Attempt("a2").N != 2 || r.Task("a").State != StatePending {
						t.Errorf("a2 n=%d, a is %s", r.Attempt("a2").N, r.Task("a").State)
					}
				}},
			{name: "replaces a lost attempt", setup: then(aRunning, func(s *script) { s.lose("a1") }),
				body: created("a", "a2", 2, CauseLost), check: func(t *testing.T, r *Run) {
					if r.Task("a").State != StatePending || r.Attempt("a1").Phase != PhaseRunning {
						t.Errorf("a is %s", r.Task("a").State)
					}
				}},
			{name: "manual retry past max_attempts", setup: then(aFailed, func(s *script) {
				s.runTask("a", "a2", OutcomeFailed)
				s.runTask("a", "a3", OutcomeOOM)
			}), body: created("a", "a4", 2, CauseManual), check: func(t *testing.T, r *Run) {
				if r.Attempt("a4").N != 4 {
					t.Errorf("a4 n=%d", r.Attempt("a4").N)
				}
			}},
			{name: "run closed", setup: closed(withA), body: created("a", "a1", 2, CauseInitial), err: ErrClosed},
			{name: "unknown task", setup: withA, body: created("ghost", "g1", 2, CauseInitial), err: ErrUnknown},
			{name: "bad attempt id", setup: withA, body: created("a", "A 1", 2, CauseInitial), err: ErrInvalid},
			{name: "attempt id used by another task", setup: then(aCreated, withB()),
				body: created("b", "a1", 4, CauseInitial), err: ErrDuplicate},
			{name: "unknown cause", setup: withA, body: created("a", "a1", 2, "whim"), err: ErrInvalid},
			{name: "stale spec_rev", setup: withA, body: created("a", "a1", 1, CauseInitial), err: ErrInvalid},
			{name: "held task", setup: then(opened, func(s *script) {
				g := agentSpec("g", 0)
				g.Hold = true
				s.declare(g)
			}), body: created("g", "g1", 2, CauseInitial), err: ErrIllegal},
			{name: "accepted task", setup: then(aFailed, func(s *script) {
				s.do(ActorLead, &TaskAccepted{Task: "a", Attempt: "a1"})
			}), body: created("a", "a2", 2, CauseManual), err: ErrIllegal},
			{name: "applied task", setup: then(withA, func(s *script) {
				s.attempt("a", "a1", CauseInitial)
				s.place("a1")
				s.start("a1")
				s.do(ActorNode("n1"), &AttemptFinished{
					Attempt: "a1", Outcome: OutcomeTimedOut,
					Patch: &Patch{Digest: dg("salvage"), Commit: gh("c1"), Tree: gh("t1"), Bytes: 80, Files: 1},
				})
				s.do(ActorLead, &IntegrationApplied{Tasks: []TaskID{"a"}, Patch: dg("salvage")})
			}), body: created("a", "a2", 2, CauseManual), err: ErrIllegal},
			{name: "task done", setup: aDone, body: created("a", "a2", 2, CauseManual), err: ErrIllegal},
			{name: "task cancelled", setup: then(withA, func(s *script) { s.cancel("a") }),
				body: created("a", "a1", 2, CauseInitial), err: ErrIllegal},
			{name: "dependency not done", setup: then(aRunning, withB("a")),
				body: created("b", "b1", 6, CauseInitial, a1), err: ErrIllegal},
			{name: "inputs omitted", setup: then(aDone, withB("a")), body: created("b", "b1", 7, CauseInitial), err: ErrInvalid},
			{name: "input pins a losing attempt", setup: then(aFailed, func(s *script) {
				s.runTask("a", "a2", OutcomeDone)
				withB("a")(s)
			}), body: created("b", "b1", 11, CauseInitial, Input{Task: "a", Attempt: "a1"}), err: ErrInvalid},
			{name: "input with another patch", setup: then(aDone, withB("a")),
				body: created("b", "b1", 7, CauseInitial, Input{Task: "a", Attempt: "a1", Patch: dg("other")}), err: ErrInvalid},
			{name: "inputs out of order", setup: then(aDone, func(s *script) {
				s.declare(agentSpec("c", 0))
				s.runTask("c", "c1", OutcomeDone)
				withB("a", "c")(s)
			}), body: created("b", "b1", 12, CauseInitial, Input{Task: "c", Attempt: "c1", Patch: dg("patch c1")}, a1),
				err: ErrInvalid},
			{name: "active attempt", setup: aRunning, body: created("a", "a2", 2, CauseManual), err: ErrIllegal},
		},
	}
}

func attemptPhaseTransitions() map[EventType][]transition {
	placed := func(id AttemptID) *AttemptPlaced { return &AttemptPlaced{Attempt: id, Node: "node-b", Epoch: 9} }
	started := func(id AttemptID) *AttemptStarted { return &AttemptStarted{Attempt: id, StartTree: gh("t")} }
	lost := func(id AttemptID) *AttemptLost { return &AttemptLost{Attempt: id, Reason: "silent"} }
	aLost := then(aRunning, func(s *script) { s.lose("a1") })
	return map[EventType][]transition{
		EvAttemptPlaced: {
			{name: "created", setup: aCreated, body: placed("a1"), check: func(t *testing.T, r *Run) {
				a := r.Attempt("a1")
				if a.Phase != PhasePlaced || a.Node != "node-b" || a.Epoch != 9 || a.Placed.IsZero() || r.Task("a").State != StatePlaced {
					t.Errorf("unexpected attempt %+v", a)
				}
			}},
			{name: "after close", setup: closed(aCreated), body: placed("a1"), check: wantState("a", StatePlaced)},
			{name: "unknown attempt", setup: aCreated, body: placed("ghost"), err: ErrUnknown},
			{name: "already placed", setup: aPlaced, body: placed("a1"), err: ErrIllegal},
			{name: "running", setup: aRunning, body: placed("a1"), err: ErrIllegal},
			{name: "finished", setup: aFailed, body: placed("a1"), err: ErrIllegal},
			{name: "bad node", setup: aCreated, body: &AttemptPlaced{Attempt: "a1", Node: "Node B"}, err: ErrInvalid},
		},
		EvAttemptStarted: {
			{name: "placed", setup: aPlaced, body: started("a1"), check: func(t *testing.T, r *Run) {
				if a := r.Attempt("a1"); a.Phase != PhaseRunning || a.StartTree != gh("t") || r.Task("a").State != StateRunning {
					t.Errorf("unexpected attempt %+v", a)
				}
			}},
			{name: "placed and lost", setup: then(aPlaced, func(s *script) { s.lose("a1") }), body: started("a1"),
				check: func(t *testing.T, r *Run) {
					if a := r.Attempt("a1"); a.Phase != PhaseRunning || a.Lost == nil {
						t.Errorf("unexpected attempt %+v", a)
					}
				}},
			{name: "unknown attempt", setup: aPlaced, body: started("ghost"), err: ErrUnknown},
			{name: "created", setup: aCreated, body: started("a1"), err: ErrIllegal},
			{name: "running", setup: aRunning, body: started("a1"), err: ErrIllegal},
			{name: "bad start tree", setup: aPlaced, body: &AttemptStarted{Attempt: "a1", StartTree: "nope"}, err: ErrInvalid},
			{name: "demoted from input recorded", setup: then(aDone, func(s *script) {
				b := agentSpec("b", 0)
				b.From = []TaskID{"a"}
				b.FromConflict = "ref"
				s.declare(b)
				s.attempt("b", "b1", CauseInitial)
				s.place("b1")
			}), body: &AttemptStarted{Attempt: "b1", StartTree: gh("tb"), Demoted: []TaskID{"a"}}, check: func(t *testing.T, r *Run) {
				if !slices.Equal(r.Attempt("b1").Demoted, []TaskID{"a"}) {
					t.Errorf("demoted = %v", r.Attempt("b1").Demoted)
				}
			}},
			{name: "demoted non-from input rejected", setup: aPlaced,
				body: &AttemptStarted{Attempt: "a1", StartTree: gh("t"), Demoted: []TaskID{"ghost"}}, err: ErrInvalid},
		},
		EvAttemptLost: {
			{name: "placed", setup: aPlaced, body: lost("a1"), check: func(t *testing.T, r *Run) {
				if a := r.Attempt("a1"); a.Lost == nil || a.Lost.Reason != "silent" || a.Phase != PhasePlaced {
					t.Errorf("unexpected attempt %+v", a)
				}
			}},
			{name: "running", setup: aRunning, body: lost("a1"), check: wantState("a", StateRunning)},
			{name: "unknown attempt", setup: aRunning, body: lost("ghost"), err: ErrUnknown},
			{name: "created", setup: aCreated, body: lost("a1"), err: ErrIllegal},
			{name: "finished", setup: aFailed, body: lost("a1"), err: ErrIllegal},
			{name: "already lost", setup: aLost, body: lost("a1"), err: ErrIllegal},
		},
	}
}

func finishTransitions() map[EventType][]transition {
	done := func(id AttemptID) *AttemptFinished { return finished(nil, id, OutcomeDone) }
	edited := func(edit func(*AttemptFinished)) *AttemptFinished { b := done("a1"); edit(b); return b }
	withCheck := then(aDone, func(s *script) {
		s.declare(checkSpec("c", "a"))
		s.attempt("c", "c1", CauseInitial)
	})
	cases := []transition{
		{name: "done", setup: aRunning, body: done("a1"), check: func(t *testing.T, r *Run) {
			if a := r.Task("a"); a.State != StateDone || a.Winner != "a1" || r.Attempt("a1").Result.Patch == nil {
				t.Errorf("a is %s, winner %q", a.State, a.Winner)
			}
		}},
		{name: "never started", setup: aCreated, body: finished(nil, "a1", OutcomeStopped), check: wantState("a", StateStopped)},
		{name: "late done from a lost attempt wins", setup: then(aRunning, func(s *script) {
			s.lose("a1")
			s.attempt("a", "a2", CauseLost)
			s.place("a2")
		}), body: done("a1"), check: func(t *testing.T, r *Run) {
			if a := r.Task("a"); a.State != StateDone || a.Winner != "a1" || !r.Attempt("a2").Active() {
				t.Errorf("a is %s, winner %q", a.State, a.Winner)
			}
		}},
		{name: "second done keeps the first winner", setup: then(aRunning, func(s *script) {
			s.lose("a1")
			s.attempt("a", "a2", CauseLost)
			s.place("a2")
			s.start("a2")
			s.finish("a2", OutcomeDone)
		}), body: done("a1"), check: func(t *testing.T, r *Run) {
			if a := r.Task("a"); a.Winner != "a2" {
				t.Errorf("winner %q", a.Winner)
			}
		}},
		{name: "done after cancel", setup: then(aRunning, func(s *script) { s.cancel("a") }), body: done("a1"),
			check: func(t *testing.T, r *Run) {
				if a := r.Task("a"); a.State != StateCancelled || a.Winner != "" || r.Attempt("a1").Result == nil {
					t.Errorf("a is %s, winner %q", a.State, a.Winner)
				}
			}},
		{name: "late done from superseded spec_rev cannot win", setup: then(aRunning, func(s *script) {
			s.lose("a1")
			sp := agentSpec("a", 1)
			sp.Resources.MemoryMiB = 4096
			s.do(ActorLead, &TaskUpdated{Task: "a", Spec: sp})
			s.attempt("a", "a2", CauseManual)
			s.place("a2")
		}), body: done("a1"), check: func(t *testing.T, r *Run) {
			a := r.Task("a")
			if a.Winner != "" || a.State != StatePlaced || r.Attempt("a1").Phase != PhaseFinished {
				t.Errorf("obsolete attempt won: state=%s winner=%q", a.State, a.Winner)
			}
		}},
		{name: "done after accept cannot win", setup: then(aRunning, func(s *script) {
			s.lose("a1")
			s.runTask("a", "a2", OutcomeFailed)
			s.do(ActorLead, &TaskAccepted{Task: "a", Attempt: "a2", Reason: "salvage"})
		}), body: done("a1"), check: func(t *testing.T, r *Run) {
			a := r.Task("a")
			if a.Winner != "" || a.State != StateFailed || a.Accepted == nil {
				t.Errorf("accepted task overwritten by late done: state=%s winner=%q", a.State, a.Winner)
			}
		}},
		{name: "after close", setup: closed(aRunning), body: done("a1"), check: wantState("a", StateDone)},
		{name: "check exit 0", setup: withCheck, body: &AttemptFinished{Attempt: "c1", Outcome: OutcomeDone,
			Exit: ptr(0), Check: &CheckResult{Name: "test"}}, check: wantState("c", StateDone)},
		{name: "unknown attempt", setup: aRunning, body: done("ghost"), err: ErrUnknown},
		{name: "already finished", setup: aFailed, body: done("a1"), err: ErrIllegal},
		{name: "unknown outcome", setup: aRunning, body: edited(func(b *AttemptFinished) { b.Outcome = "meh" }), err: ErrInvalid},
		{name: "bad patch digest", setup: aRunning, body: edited(func(b *AttemptFinished) { b.Patch.Digest = "x" }), err: ErrInvalid},
		{name: "bad patch commit", setup: aRunning, body: edited(func(b *AttemptFinished) { b.Patch.Commit = "x" }), err: ErrInvalid},
		{name: "patch without commit", setup: aRunning, body: edited(func(b *AttemptFinished) { b.Patch.Commit = "" }), err: ErrInvalid},
		{name: "bad patch tree", setup: aRunning, body: edited(func(b *AttemptFinished) { b.Patch.Tree = "" }), err: ErrInvalid},
		{name: "bad result digest", setup: aRunning, body: edited(func(b *AttemptFinished) { b.Result = "x" }), err: ErrInvalid},
		{name: "check done with non-zero exit", setup: withCheck, body: &AttemptFinished{Attempt: "c1", Outcome: OutcomeDone,
			Check: &CheckResult{Name: "test", Exit: 2}}, err: ErrInvalid},
	}
	for _, o := range AllOutcomes[1:] {
		cases = append(cases, transition{name: "outcome " + string(o), setup: aRunning,
			body: finished(nil, "a1", o), check: wantState("a", outcomeState(o))})
	}
	return map[EventType][]transition{EvAttemptFinished: cases}
}

func actionTransitions() map[EventType][]transition {
	msg := func(edit func(*MessagePosted)) *MessagePosted {
		m := &MessagePosted{ID: "m1", From: AddrLead, To: "a", Recipients: []string{"a"}, Kind: MsgNote, Body: "hi"}
		edit(m)
		return m
	}
	keep := func(*MessagePosted) {}
	asked := then(withA, func(s *script) {
		s.do(ActorTask("a"), &MessagePosted{ID: "q1", From: "a", To: AddrLead, Recipients: []string{AddrLead}, Kind: MsgQuestion})
	})
	applied := func(edit func(*IntegrationApplied)) *IntegrationApplied {
		b := &IntegrationApplied{Tasks: []TaskID{"a"}, Patch: dg("applied"), Head: gh("head")}
		edit(b)
		return b
	}
	keepApplied := func(*IntegrationApplied) {}
	return map[EventType][]transition{
		EvMessagePosted: {
			{name: "lead to task", setup: withA, body: msg(keep), check: func(t *testing.T, r *Run) {
				if len(r.Messages) != 1 || r.Messages[0].Seq != r.Seq || r.Messages[0].ID != "m1" {
					t.Errorf("messages %+v", r.Messages)
				}
			}},
			{name: "reply", setup: asked, body: msg(func(m *MessagePosted) { m.Kind, m.ReplyTo = MsgAnswer, "q1" })},
			{name: "task to its children", setup: then(withA, func(s *script) { s.declare(childSpec("k", "a")) }),
				actor: ActorTask("a"), body: msg(func(m *MessagePosted) { m.From, m.To, m.Recipients = "a", AddrChildren, []string{"k"} })},
			{name: "after close", setup: closed(withA), body: msg(keep)},
			{name: "no id", setup: withA, body: msg(func(m *MessagePosted) { m.ID = "" }), err: ErrInvalid},
			{name: "no address", setup: withA, body: msg(func(m *MessagePosted) { m.To = "" }), err: ErrInvalid},
			{name: "no recipients", setup: withA, body: msg(func(m *MessagePosted) { m.Recipients = nil }), err: ErrInvalid},
			{name: "unknown kind", setup: withA, body: msg(func(m *MessagePosted) { m.Kind = "shout" }), err: ErrInvalid},
			{name: "duplicate id", setup: asked, body: msg(func(m *MessagePosted) { m.ID = "q1" }), err: ErrDuplicate},
			{name: "unknown sender", setup: withA, body: msg(func(m *MessagePosted) { m.From = "ghost" }), err: ErrUnknown},
			{name: "unresolved sender", setup: withA, body: msg(func(m *MessagePosted) { m.From = AddrParent }), err: ErrUnknown},
			{name: "unknown recipient", setup: withA,
				body: msg(func(m *MessagePosted) { m.Recipients = []string{"a", "ghost"} }), err: ErrUnknown},
			{name: "unknown reply_to", setup: withA, body: msg(func(m *MessagePosted) { m.ReplyTo = "q9" }), err: ErrUnknown},
		},
		EvIntegrationApplied: {
			{name: "done task", setup: aDone, body: applied(keepApplied), check: func(t *testing.T, r *Run) {
				if !r.Task("a").Applied || len(r.Applied) != 1 || r.Applied[0].Patch != dg("applied") {
					t.Errorf("applied %v %+v", r.Task("a").Applied, r.Applied)
				}
			}},
			{name: "several tasks in order", setup: then(aDone, func(s *script) {
				s.declare(agentSpec("b", 0))
				s.runTask("b", "b1", OutcomeDone)
			}), body: applied(func(b *IntegrationApplied) { b.Tasks = []TaskID{"b", "a"} }), check: func(t *testing.T, r *Run) {
				if !r.Task("a").Applied || !r.Task("b").Applied || !slices.Equal(r.Applied[0].Tasks, []TaskID{"b", "a"}) {
					t.Errorf("applied %+v", r.Applied)
				}
			}},
			{name: "again", setup: then(aDone, func(s *script) { s.do(ActorLead, applied(keepApplied)) }),
				body: applied(keepApplied), check: func(t *testing.T, r *Run) {
					if len(r.Applied) != 2 {
						t.Errorf("applied %+v", r.Applied)
					}
				}},
			{name: "after close", setup: closed(aDone), body: applied(keepApplied)},
			{name: "no tasks", setup: aDone, body: applied(func(b *IntegrationApplied) { b.Tasks = nil }), err: ErrInvalid},
			{name: "bad patch", setup: aDone, body: applied(func(b *IntegrationApplied) { b.Patch = "" }), err: ErrInvalid},
			{name: "bad head", setup: aDone, body: applied(func(b *IntegrationApplied) { b.Head = "main" }), err: ErrInvalid},
			{name: "task twice", setup: aDone, body: applied(func(b *IntegrationApplied) { b.Tasks = []TaskID{"a", "a"} }), err: ErrInvalid},
			{name: "unknown task", setup: aDone, body: applied(func(b *IntegrationApplied) { b.Tasks = []TaskID{"a", "ghost"} }), err: ErrUnknown},
			{name: "not done", setup: aRunning, body: applied(keepApplied), err: ErrIllegal},
			{name: "timed out salvage with matching patch", setup: then(withA, func(s *script) {
				s.attempt("a", "a1", CauseInitial)
				s.place("a1")
				s.start("a1")
				s.do(ActorNode("n1"), &AttemptFinished{
					Attempt: "a1", Outcome: OutcomeTimedOut,
					Error: &Failure{Code: "timed_out", Message: "hit timeout"},
					Patch: &Patch{Digest: dg("applied"), Commit: gh("commit a1"), Tree: gh("tree a1"), Bytes: 80, Files: 1, Insertions: 2},
				})
			}), body: applied(keepApplied), check: func(t *testing.T, r *Run) {
				if !r.Task("a").Applied || len(r.Applied) != 1 {
					t.Errorf("salvage applied %v %+v", r.Task("a").Applied, r.Applied)
				}
			}},
			{name: "cumulative apply including accepted ancestor", setup: then(withA, func(s *script) {
				s.attempt("a", "a1", CauseInitial)
				s.place("a1")
				s.start("a1")
				s.do(ActorNode("n1"), &AttemptFinished{
					Attempt: "a1", Outcome: OutcomeTimedOut,
					Patch: &Patch{Digest: dg("p-a1"), Commit: gh("c-a1"), Tree: gh("t-a1"), Bytes: 40, Files: 1},
				})
				s.do(ActorLead, &TaskAccepted{Task: "a", Attempt: "a1", Reason: "partial"})
				b := agentSpec("b", 0)
				b.From = []TaskID{"a"}
				s.declare(b)
				s.runTask("b", "b1", OutcomeDone)
			}), body: applied(func(b *IntegrationApplied) { b.Tasks = []TaskID{"a", "b"}; b.Patch = dg("patch b1") }),
				check: func(t *testing.T, r *Run) {
					if !r.Task("a").Applied || !r.Task("b").Applied {
						t.Errorf("applied a=%v b=%v", r.Task("a").Applied, r.Task("b").Applied)
					}
				}},
		},
		EvMemberJoined: {
			{name: "planning member joins", setup: func(s *script) { s.create() },
				body: &MemberJoined{ID: "metrics", ClientID: "cli-2", Status: MemberPlanning, Focus: "latency", Scope: []string{"internal/api/metrics.go"}},
				check: func(t *testing.T, r *Run) {
					m := r.Members["metrics"]
					if m == nil || !m.Active() || m.Status != MemberPlanning || len(r.PeerUpdates) != 1 || r.PeerUpdates[0].Action != "joined" {
						t.Fatalf("member = %+v, peer_updates = %+v", m, r.PeerUpdates)
					}
				}},
			{name: "transfer primary to a planning member", setup: func(s *script) {
				s.create()
				s.do(ActorMember("main"), &MemberJoined{ID: "main", ClientID: "cli-1"})
				s.do(ActorMember("metrics"), &MemberJoined{ID: "metrics", ClientID: "cli-2", Status: MemberPlanning})
			},
				body: &MemberJoined{ID: "metrics", ClientID: "cli-2", Status: MemberPlanning, Primary: true},
				check: func(t *testing.T, r *Run) {
					if r.Primary != "metrics" || r.Members["metrics"].Status != MemberPlanning || r.PeerUpdates[2].Action != "primary" {
						t.Fatalf("primary=%q member=%+v", r.Primary, r.Members["metrics"])
					}
				}},
			{name: "bad member id", setup: func(s *script) { s.create() },
				body: &MemberJoined{ID: "Bad ID", ClientID: "cli-1", Status: MemberActive}, err: ErrInvalid},
			{name: "reserved member id", setup: func(s *script) { s.create() },
				body: &MemberJoined{ID: AddrPeers, ClientID: "cli-1", Status: MemberActive}, err: ErrInvalid},
			{name: "default status is active", setup: func(s *script) { s.create() },
				body: &MemberJoined{ID: "p1", ClientID: "cli-1"},
				check: func(t *testing.T, r *Run) {
					if r.Members["p1"].Status != MemberActive || r.PeerUpdates[0].Status != MemberActive {
						t.Fatalf("default member=%+v peer_update=%+v", r.Members["p1"], r.PeerUpdates[0])
					}
				}},
			{name: "unknown member status", setup: func(s *script) { s.create() },
				body: &MemberJoined{ID: "p1", ClientID: "cli-1", Status: "invalid"}, err: ErrInvalid},
			{name: "glob scope rejected", setup: func(s *script) { s.create() },
				body: &MemberJoined{ID: "p1", ClientID: "cli-1", Status: MemberPlanning, Scope: []string{"internal/*.go"}}, err: ErrInvalid},
			{name: "closed run", setup: func(s *script) { s.create().do(ActorLead, &RunClosed{}) },
				body: &MemberJoined{ID: "p1", ClientID: "cli-1", Status: MemberPlanning}, err: ErrClosed},
		},
		EvMemberLeft: {
			{name: "member leaves and primary fails over", setup: func(s *script) {
				s.create()
				s.do(ActorMember("main"), &MemberJoined{ID: "main", ClientID: "cli-1", Status: MemberActive, Primary: true})
				s.do(ActorMember("second"), &MemberJoined{ID: "second", ClientID: "cli-2", Status: MemberPlanning})
			},
				body: &MemberLeft{ID: "main", Reason: "done"},
				check: func(t *testing.T, r *Run) {
					if r.Members["main"].Active() || r.Primary != "second" {
						t.Fatalf("main active=%v primary=%q", r.Members["main"].Active(), r.Primary)
					}
				}},
			{name: "unknown member", setup: func(s *script) { s.create() },
				body: &MemberLeft{ID: "ghost"}, err: ErrUnknown},
			{name: "already left", setup: func(s *script) {
				s.create()
				s.do(ActorMember("m1"), &MemberJoined{ID: "m1", ClientID: "cli-1", Status: MemberActive})
				s.do(ActorMember("m1"), &MemberLeft{ID: "m1"})
			},
				body: &MemberLeft{ID: "m1"}, err: ErrIllegal},
			{name: "closed run", setup: func(s *script) {
				s.create()
				s.do(ActorMember("m1"), &MemberJoined{ID: "m1", ClientID: "cli-1", Status: MemberActive})
				s.do(ActorLead, &RunClosed{})
			},
				body: &MemberLeft{ID: "m1"}, err: ErrClosed},
		},
	}
}

// runTransition sets the case up and applies its event, returning the error
// and the run's JSON before and after.
func runTransition(t *testing.T, c transition) (s *script, err error, before, after []byte) {
	t.Helper()
	s = newScript(t)
	if c.setup != nil {
		c.setup(s)
	}
	actor := c.actor
	if actor == "" {
		actor = ActorLead
	}
	before = runJSON(t, s.run)
	err = s.try(actor, c.body)
	return s, err, before, runJSON(t, s.run)
}

func TestTransitions(t *testing.T) {
	table := transitions()
	for _, typ := range AllEventTypes {
		for _, c := range table[typ] {
			t.Run(string(typ)+"/"+c.name, func(t *testing.T) {
				if got := c.body.EventType(); got != typ {
					t.Fatalf("case body is %s, filed under %s", got, typ)
				}
				s, err, before, after := runTransition(t, c)
				if c.err == nil {
					if err != nil {
						t.Fatalf("rejected: %v", err)
					}
					checkInvariants(t, s.run)
					if c.check != nil {
						c.check(t, s.run)
					}
					return
				}
				if m := matchedSentinels(err); len(m) != 1 || m[0] != c.err {
					t.Fatalf("got %v (sentinels %v), want %v", err, m, c.err)
				}
				if !bytes.Equal(before, after) {
					t.Fatalf("rejected event changed the run:\n%s\n%s", before, after)
				}
			})
		}
	}
}

// firstLegal returns the first legal case for an event type.
func firstLegal(t *testing.T, cases []transition) transition {
	t.Helper()
	for _, c := range cases {
		if c.err == nil {
			return c
		}
	}
	t.Fatalf("no legal case")
	return transition{}
}

func TestOutOfSequence(t *testing.T) {
	table := transitions()
	for _, typ := range AllEventTypes {
		c := firstLegal(t, table[typ])
		for _, delta := range []int{0, 2} {
			s := newScript(t)
			if c.setup != nil {
				c.setup(s)
			}
			before := runJSON(t, s.run)
			e := s.event(ActorLead, c.body)
			e.Seq = uint64(int(s.run.Seq) + delta)
			if err := s.run.Apply(e); !errors.Is(err, ErrSeq) {
				t.Errorf("%s at seq %d: got %v, want ErrSeq", typ, e.Seq, err)
			}
			if !bytes.Equal(before, runJSON(t, s.run)) {
				t.Errorf("%s: rejected event changed the run", typ)
			}
		}
	}
}

func TestZeroRunAcceptsOnlyRunCreated(t *testing.T) {
	table := transitions()
	for _, typ := range AllEventTypes {
		if typ == EvRunCreated {
			continue
		}
		r := new(Run)
		before := runJSON(t, r)
		err := r.Apply(Event{Seq: 1, Time: t0, Actor: ActorLead, Body: firstLegal(t, table[typ]).body})
		if !errors.Is(err, ErrIllegal) {
			t.Errorf("%s on a zero run: got %v, want ErrIllegal", typ, err)
		}
		if !bytes.Equal(before, runJSON(t, r)) {
			t.Errorf("%s: rejected event changed the zero run", typ)
		}
	}
}

type alienBody struct{}

func (*alienBody) EventType() EventType { return "alien" }

func TestMalformedBody(t *testing.T) {
	s := newScript(t).create()
	for _, b := range []Body{nil, (*RunClosed)(nil), &alienBody{}} {
		before := runJSON(t, s.run)
		if err := s.run.Apply(Event{Seq: 2, Body: b}); !errors.Is(err, ErrInvalid) {
			t.Errorf("body %#v: got %v, want ErrInvalid", b, err)
		}
		if !bytes.Equal(before, runJSON(t, s.run)) {
			t.Errorf("body %#v changed the run", b)
		}
	}
}
