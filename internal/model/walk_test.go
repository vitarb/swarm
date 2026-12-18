package model

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

// walker proposes a mix of legal and illegal events against an evolving run.
// It leans towards ids that exist so that a good share of events apply.
type walker struct {
	rng  *rand.Rand
	r    *Run
	n    int
	late bool // closing is allowed only late, so that it cannot starve the walk
}

func (w *walker) chance(pct int) bool { return w.rng.IntN(100) < pct }

func pick[T any](w *walker, xs ...T) T { return xs[w.rng.IntN(len(xs))] }

func (w *walker) task() TaskID {
	if len(w.r.Order) == 0 || w.chance(5) {
		return "ghost"
	}
	return pick(w, w.r.Order...)
}

func (w *walker) tasks(max int) []TaskID {
	var out []TaskID
	for range w.rng.IntN(max + 1) {
		out = append(out, w.task())
	}
	return out
}

func (w *walker) attempt() AttemptID {
	var all, active []AttemptID
	for _, id := range w.r.Order {
		for _, a := range w.r.Tasks[id].Attempts {
			all = append(all, a.ID)
			if a.Active() {
				active = append(active, a.ID)
			}
		}
	}
	switch {
	case len(all) == 0 || w.chance(5):
		return "ghost"
	case len(active) > 0 && w.chance(80): // they have somewhere left to go
		return pick(w, active...)
	}
	return pick(w, all...)
}

// taskWhere prefers tasks that satisfy ok, falling back to any id.
func (w *walker) taskWhere(ok func(*Task) bool) TaskID {
	var match []TaskID
	for _, id := range w.r.Order {
		if ok(w.r.Tasks[id]) {
			match = append(match, id)
		}
	}
	if len(match) == 0 || w.chance(20) {
		return w.task()
	}
	return pick(w, match...)
}

// readyTask prefers tasks that can take a new attempt.
func (w *walker) readyTask() TaskID {
	return w.taskWhere(func(t *Task) bool {
		return t.State != StateBlocked && t.State != StateDone && t.State != StateCancelled &&
			t.Accepted == nil && !t.Applied && !t.Spec.Hold && len(t.ActiveAttempts()) == 0
	})
}

func (w *walker) doneTask() TaskID {
	return w.taskWhere(func(t *Task) bool { return t.State == StateDone })
}

func (w *walker) addr() string {
	if w.chance(25) {
		return AddrLead
	}
	return string(w.task())
}

func (w *walker) propose() (actor string, b Body) {
	switch pick(w, EvTaskDeclared, EvTaskDeclared, EvTaskUpdated, EvTaskAccepted, EvTaskCancelled,
		EvMemberJoined, EvMemberLeft,
		EvAttemptCreated, EvAttemptCreated, EvAttemptCreated,
		EvAttemptPlaced, EvAttemptPlaced, EvAttemptStarted, EvAttemptStarted, EvAttemptLost,
		EvAttemptFinished, EvAttemptFinished, EvAttemptFinished, EvMessagePosted, EvMessagePosted,
		EvIntegrationApplied, EvIntegrationApplied, EvRunCreated, EvRunClosed, EvRunClosed) {
	case EvRunCreated:
		return ActorLead, &RunCreated{Run: "again", Spec: testRunSpec(), Base: testBase()}
	case EvMemberJoined:
		id := pick(w, "m1", "m2", "Bad ID")
		status := pick(w, MemberPlanning, MemberActive, "", "invalid")
		return ActorMember(id), &MemberJoined{ID: id, ClientID: "cli-" + id, Status: status, Primary: w.chance(25)}
	case EvMemberLeft:
		id := pick(w, "m1", "m2", "ghost")
		return ActorMember(id), &MemberLeft{ID: id}
	case EvRunClosed:
		if w.r.Status != StatusClosed && (!w.late || !w.chance(15)) {
			return ActorLead, w.message()
		}
		return ActorLead, &RunClosed{}
	case EvTaskDeclared:
		return w.declare()
	case EvTaskUpdated:
		return w.update()
	case EvTaskAccepted:
		return w.accept()
	case EvTaskCancelled:
		return ActorSystem, &TaskCancelled{Task: w.task()}
	case EvAttemptCreated:
		return ActorSystem, w.createAttempt()
	case EvAttemptPlaced:
		return ActorSystem, &AttemptPlaced{Attempt: w.attempt(), Node: pick[NodeID](w, "node-1", "node-2", "node-2", "Bad Node")}
	case EvAttemptStarted:
		return ActorNode("node-1"), &AttemptStarted{Attempt: w.attempt(), StartTree: pick[GitHash](w, gh("s"), gh("s"), "bad")}
	case EvAttemptLost:
		return ActorSystem, &AttemptLost{Attempt: w.attempt()}
	case EvAttemptFinished:
		return ActorNode("node-1"), w.finish()
	case EvMessagePosted:
		return ActorLead, w.message()
	}
	tasks := []TaskID{w.doneTask()}
	if w.chance(30) {
		tasks = append(tasks, w.doneTask())
	}
	return ActorLead, &IntegrationApplied{Tasks: tasks, Patch: pick[Digest](w, dg("p"), dg("p"), dg("p"), "")}
}

func (w *walker) update() (string, Body) {
	id := w.taskWhere(func(t *Task) bool {
		return t.Spec.Kind == KindAgent && t.State != StateDone && t.State != StateCancelled &&
			t.Accepted == nil && !t.Applied && len(t.ActiveAttempts()) == 0
	})
	t := w.r.Tasks[id]
	if t == nil {
		return ActorLead, &TaskUpdated{Task: id, Spec: agentSpec(id, 0)}
	}
	sp := t.Spec.Clone()
	sp.Hold = false
	sp.Resources.MemoryMiB = pick(w, 2048, 4096, 8192)
	if w.chance(25) {
		sp.Ref = w.tasks(1)
	}
	if w.chance(10) {
		sp.ReadOnly = !sp.ReadOnly
	}
	return ActorLead, &TaskUpdated{Task: id, Spec: sp}
}

func (w *walker) accept() (string, Body) {
	id := w.taskWhere(func(t *Task) bool {
		return t.Spec.Kind == KindAgent && t.State.Terminal() && t.State != StateDone &&
			t.State != StateCancelled && t.Accepted == nil && UsableOutput(w.r.Deciding(t))
	})
	var aid AttemptID = "ghost"
	if t := w.r.Tasks[id]; t != nil {
		if a := w.r.Deciding(t); a != nil && !w.chance(20) {
			aid = a.ID
		}
	}
	return ActorLead, &TaskAccepted{Task: id, Attempt: aid, Reason: "walk"}
}

func (w *walker) declare() (string, Body) {
	id := TaskID(fmt.Sprintf("t%d", w.rng.IntN(16)))
	spec := agentSpec(id, w.rng.IntN(3))
	if w.chance(15) {
		spec.Hold = true
	}
	if w.chance(30) {
		spec = checkSpec(id)
	}
	if w.chance(40) {
		spec.Parent = w.taskWhere(func(t *Task) bool { return !t.State.Terminal() && t.Spec.MaxChildren > 0 })
	}
	if w.chance(30) {
		if len(w.r.Order) > 0 {
			spec.From = []TaskID{w.taskWhere(func(t *Task) bool { return t.Spec.Kind == KindAgent && !t.Spec.ReadOnly })}
		}
		if w.chance(50) {
			spec.Ref = w.tasks(1)
		}
	}
	if w.chance(5) {
		spec.Resources.CPU = 0
	}
	if spec.Parent != "" {
		return ActorTask(spec.Parent), &TaskDeclared{Spec: spec}
	}
	return ActorLead, &TaskDeclared{Spec: spec}
}

func (w *walker) createAttempt() *AttemptCreated {
	task := w.readyTask()
	w.n++
	var rev uint64
	if t := w.r.Tasks[task]; t != nil && !w.chance(5) {
		rev = t.SpecRev
	}
	b := &AttemptCreated{Task: task, Attempt: AttemptID(fmt.Sprintf("x%d", w.n)), SpecRev: rev,
		Cause: pick(w, CauseInitial, CauseRetry, CauseLost, CauseManual, "bogus")}
	if from, ref, ok := w.r.WinningInputs(task); ok && !w.chance(10) {
		b.From, b.Ref = from, ref
	} else {
		b.From = []Input{{Task: w.task(), Attempt: w.attempt()}}
	}
	if w.chance(5) {
		b.Attempt = w.attempt()
	}
	return b
}

func (w *walker) finish() *AttemptFinished {
	b := finished(w.r, w.attempt(), pick(w, append(AllOutcomes, OutcomeDone, OutcomeDone, "weird")...))
	if w.chance(5) {
		b.Exit = ptr(1)
		b.Check = &CheckResult{Name: "test", Exit: 1}
	}
	return b
}

func (w *walker) message() *MessagePosted {
	m := &MessagePosted{ID: fmt.Sprintf("m%d", w.rng.IntN(60)), From: w.addr(), To: "someone",
		Kind: pick[MessageKind](w, MsgNote, MsgQuestion, MsgAnswer, "wake")}
	for range pick(w, 0, 1, 1, 1, 2) {
		m.Recipients = append(m.Recipients, w.addr())
	}
	if w.chance(30) {
		m.ReplyTo = fmt.Sprintf("m%d", w.rng.IntN(60))
	}
	return m
}

func TestRandomWalk(t *testing.T) {
	seen := map[string]int{}
	for seed := range uint64(10) {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) { walk(t, seed, 300, seen) })
	}
	// Exploration: every event type must have gone both ways somewhere.
	for _, typ := range AllEventTypes {
		for _, verdict := range []string{"accepted", "rejected"} {
			if typ != EvRunCreated && seen[string(typ)+" "+verdict] == 0 {
				t.Errorf("no %s event was %s", typ, verdict)
			}
		}
	}
}

// walk proposes steps events, asserting that Apply agrees with Check and that
// neither changes the run for a rejected event. (script.try asserts that Check
// alone never changes the run.) It counts verdicts per event type into seen.
func walk(t *testing.T, seed uint64, steps int, seen map[string]int) {
	s := newScript(t)
	spec := testRunSpec()
	spec.Policy.MaxTasks, spec.Policy.MaxDepth = 10, 3
	s.do(ActorLead, &RunCreated{Run: "walk", Spec: spec, Base: testBase()})
	w := &walker{rng: rand.New(rand.NewPCG(seed, 0x5eed)), r: s.run}
	accepted := 0
	// A rejected event must leave the run as the last accepted one left it.
	cur := runJSON(t, s.run)
	for i := range steps {
		w.late = i >= steps*3/4
		actor, body := w.propose()
		e := Event{Seq: s.run.Seq + 1, Time: t0.Add(time.Duration(i) * time.Second), Actor: actor, Body: body}
		if w.chance(2) {
			e.Seq = pick(w, s.run.Seq, s.run.Seq+2)
		}
		checkErr := s.run.Check(e)
		err := s.run.Apply(e)
		if (err == nil) != (checkErr == nil) {
			t.Fatalf("step %d %s: Check says %v, Apply says %v", i, body.EventType(), checkErr, err)
		}
		after := runJSON(t, s.run)
		if err != nil {
			seen[string(body.EventType())+" rejected"]++
			if m := matchedSentinels(err); len(m) != 1 {
				t.Fatalf("step %d %s: error %v wraps sentinels %v", i, body.EventType(), err, m)
			}
			if !bytes.Equal(cur, after) {
				t.Fatalf("step %d: rejected %s changed the run: %v", i, body.EventType(), err)
			}
			continue
		}
		accepted++
		seen[string(body.EventType())+" accepted"]++
		cur = after
		s.events = append(s.events, e)
		checkInvariants(t, s.run)
	}
	if accepted < steps/8 || accepted == steps {
		t.Fatalf("walk accepted %d of %d events; it is not exploring both sides", accepted, steps)
	}
	folded, err := Fold(s.events)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(runJSON(t, folded), runJSON(t, s.run)) {
		t.Fatal("refolding the accepted events gives a different run")
	}
	t.Logf("accepted %d of %d, %d tasks, %d attempts", accepted, steps, len(s.run.Tasks), len(s.run.attempts))
}
