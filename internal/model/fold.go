package model

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
)

// Fold replays a run's log from the first event.
func Fold(events []Event) (*Run, error) {
	r := new(Run)
	for _, e := range events {
		if err := r.Apply(e); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Check reports whether Apply would accept the event, without changing the
// run. The server checks an event, persists it, then applies it.
func (r *Run) Check(e Event) error {
	if e.Body == nil || isNilPointer(e.Body) {
		return invalid("event %d has no body", e.Seq)
	}
	if e.Seq != r.Seq+1 {
		return errf(ErrSeq, "event %d %s: next seq is %d", e.Seq, e.Type(), r.Seq+1)
	}
	if err := r.check(e); err != nil {
		return fmt.Errorf("event %d %s: %w", e.Seq, e.Type(), err)
	}
	return nil
}

// Apply applies one event to the run, or returns Check's error and leaves the
// run exactly as it was. Every mutation below runs only after its check has
// passed, so a rejected event needs no rollback.
//
// Apply keeps references to the event's body; the caller must not modify an
// event after applying it.
func (r *Run) Apply(e Event) error {
	if err := r.Check(e); err != nil {
		return err
	}
	r.mutate(e)
	r.Seq = e.Seq
	r.derive()
	r.trackBoardChanges(e.Seq)
	return nil
}

func isNilPointer(b Body) bool {
	v := reflect.ValueOf(b)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func (r *Run) check(e Event) error {
	if r.Seq == 0 {
		b, ok := e.Body.(*RunCreated)
		if !ok {
			return errf(ErrIllegal, "a run starts with %s", EvRunCreated)
		}
		return checkCreate(b)
	}
	switch b := e.Body.(type) {
	case *RunCreated:
		return errf(ErrDuplicate, "run %s is already created", r.ID)
	case *RunClosed:
		return r.checkOpen()
	case *MemberJoined:
		return r.checkMemberJoined(b)
	case *MemberLeft:
		return r.checkMemberLeft(b)
	case *TaskDeclared:
		return r.checkDeclare(b)
	case *TaskUpdated:
		return r.checkUpdate(b)
	case *TaskAccepted:
		return r.checkAccept(b)
	case *TaskCancelled:
		return r.checkCancel(b)
	case *AttemptCreated:
		return r.checkCreateAttempt(b)
	case *AttemptPlaced:
		return r.checkPlace(b)
	case *AttemptStarted:
		return r.checkStart(b)
	case *AttemptLost:
		return r.checkLose(b)
	case *AttemptFinished:
		return r.checkFinish(b)
	case *MessagePosted:
		return r.checkPost(b)
	case *IntegrationApplied:
		return r.checkIntegrate(b)
	}
	return invalid("unknown body type %T", e.Body)
}

// mutate applies an event that check accepted.
func (r *Run) mutate(e Event) {
	switch b := e.Body.(type) {
	case *RunCreated:
		r.create(e, b)
	case *RunClosed:
		r.Status = StatusClosed
		r.Closed = &Mark{Time: e.Time, By: e.Actor, Reason: b.Reason}
	case *MemberJoined:
		r.memberJoined(e, b)
	case *MemberLeft:
		r.memberLeft(e, b)
	case *TaskDeclared:
		r.declare(e, b)
	case *TaskUpdated:
		r.update(e, b)
	case *TaskAccepted:
		r.accept(e, b)
	case *TaskCancelled:
		t := r.Tasks[b.Task]
		t.Cancelled = &Mark{Time: e.Time, By: e.Actor, Reason: b.Reason}
		t.CancelledSeq = e.Seq
	case *AttemptCreated:
		r.createAttempt(e, b)
	case *AttemptPlaced:
		a := r.attempts[b.Attempt]
		a.Phase, a.Node, a.Epoch, a.Model, a.Placed = PhasePlaced, b.Node, b.Epoch, b.Model, e.Time
	case *AttemptStarted:
		a := r.attempts[b.Attempt]
		a.Phase, a.StartTree, a.Demoted, a.Started = PhaseRunning, b.StartTree, slices.Clone(b.Demoted), e.Time
		if b.Board != nil {
			cp := *b.Board
			cp.IDs = slices.Clone(b.Board.IDs)
			a.Board = &cp
		}
	case *AttemptLost:
		r.attempts[b.Attempt].Lost = &Mark{Time: e.Time, By: e.Actor, Reason: b.Reason}
	case *AttemptFinished:
		r.finish(e, b)
	case *MessagePosted:
		r.Messages = append(r.Messages, Message{Seq: e.Seq, Time: e.Time, MessagePosted: *b})
		r.indexMessage(len(r.Messages) - 1)
	case *IntegrationApplied:
		rec := ApplyReceipt{
			Seq:      e.Seq,
			Time:     e.Time,
			By:       e.Actor,
			Attempt:  b.Attempt,
			Patch:    b.Patch,
			Checkout: b.Checkout,
			Head:     b.Head,
		}
		for _, id := range b.Tasks {
			t := r.Tasks[id]
			t.Applied = true
			t.AppliedIn = append(t.AppliedIn, rec)
		}
		r.Applied = append(r.Applied, Applied{Seq: e.Seq, Time: e.Time, By: e.Actor, IntegrationApplied: *b})
	}
}

func checkCreate(b *RunCreated) error {
	if !ValidName(string(b.Run)) {
		return invalid("run id %q is not a valid name", b.Run)
	}
	if b.Spec.Defaults.HarnessReason != "" {
		return invalid("new runs cannot specify an automatic worker selection reason")
	}
	if err := b.Spec.Validate(); err != nil {
		return err
	}
	if err := b.Base.validate(); err != nil {
		return err
	}
	if b.Primary != nil {
		if err := validateMemberJoined(b.Primary); err != nil {
			return err
		}
	}
	return nil
}

func (r *Run) create(e Event, b *RunCreated) {
	*r = Run{
		ID:       b.Run,
		Spec:     b.Spec,
		Base:     b.Base,
		Status:   StatusOpen,
		Created:  e.Time,
		Members:  map[string]*Member{},
		Tasks:    map[TaskID]*Task{},
		attempts: map[AttemptID]*Attempt{},
		messages: map[string]int{},
	}
	if b.Primary != nil {
		scope := NormalizeScope(b.Primary.Scope)
		r.Members[b.Primary.ID] = &Member{
			ID:       b.Primary.ID,
			ClientID: b.Primary.ClientID,
			Status:   cmp.Or(b.Primary.Status, MemberActive),
			Focus:    b.Primary.Focus,
			Scope:    scope,
			Checkout: b.Primary.Checkout,
			Rev:      e.Seq,
			Joined:   e.Time,
			Updated:  e.Time,
		}
		r.MemberOrder = []string{b.Primary.ID}
		r.Primary = b.Primary.ID
	}
}

func (b *Base) validate() error {
	switch {
	case !b.Tree.Valid():
		return invalid("base tree %q is not a git hash", b.Tree)
	case !b.Commit.Valid():
		return invalid("base commit %q is not a git hash", b.Commit)
	case b.Head != "" && !b.Head.Valid():
		return invalid("base head %q is not a git hash", b.Head)
	}
	return nil
}

// checkOpen also rejects a second run.closed: the first close's mark is the
// one that counts.
func (r *Run) checkOpen() error {
	if r.Status == StatusClosed {
		return errf(ErrClosed, "run %s", r.ID)
	}
	return nil
}

// derive recomputes every task's state, BlockedOn, and GateReadySeq in a
// single O(N) pass. taskState inspects raw dependency fields (Winner/Accepted/
// Cancelled) via FromReady and UsableInput rather than d.State, so out-of-order
// rewiring via task.updated never leaves stale states.
func (r *Run) derive() {
	for _, id := range r.Order {
		t := r.Tasks[id]
		t.State, t.BlockedOn, t.GateReadySeq = r.taskState(t)
	}
}

func (r *Run) taskState(t *Task) (TaskState, []TaskID, uint64) {
	switch {
	case t.Cancelled != nil:
		return StateCancelled, nil, 0
	case t.Winner != "":
		return StateDone, nil, 0
	case t.GoverningAttempt() != nil:
		cur := t.GoverningAttempt()
		st := cur.state()
		if st == StateDone && cur.SpecRev != t.SpecRev {
			return StateStopped, nil, 0
		}
		return st, nil, 0
	}
	var missing []TaskID
	maxSeq := t.SpecRev
	for _, d := range t.Spec.From {
		if aid, ok := r.FromReady(d); ok {
			maxSeq = max(maxSeq, r.inputReadySeq(d, aid))
		} else {
			missing = append(missing, d)
		}
	}
	for _, d := range t.Spec.Ref {
		if aid, ok := r.UsableInput(d); ok {
			maxSeq = max(maxSeq, r.inputReadySeq(d, aid))
		} else {
			missing = append(missing, d)
		}
	}
	for _, d := range t.Spec.OptionalRef {
		if _, seq, ok := r.OptionalInputReady(d); ok {
			maxSeq = max(maxSeq, seq)
		} else {
			missing = append(missing, d)
		}
	}
	if len(missing) > 0 {
		return StateBlocked, missing, 0
	}
	if t.Spec.Hold {
		return StateBlocked, nil, maxSeq
	}
	return StatePending, nil, 0
}

func (r *Run) inputReadySeq(id TaskID, aid AttemptID) uint64 {
	dt := r.Tasks[id]
	if dt == nil {
		return 0
	}
	if dt.Accepted != nil && dt.AcceptedAttempt == aid {
		return dt.AcceptedSeq
	}
	if a := r.attempts[aid]; a != nil {
		return a.FinishedSeq
	}
	return 0
}

func (a *Attempt) state() TaskState {
	switch a.Phase {
	case PhaseCreated:
		return StatePending
	case PhasePlaced:
		return StatePlaced
	case PhaseRunning:
		return StateRunning
	}
	return outcomeState(a.Result.Outcome)
}

func outcomeState(o Outcome) TaskState {
	switch o {
	case OutcomeDone:
		return StateDone
	case OutcomeFailed:
		return StateFailed
	case OutcomeTimedOut:
		return StateTimedOut
	case OutcomeOOM:
		return StateOOM
	case OutcomeStopped:
		return StateStopped
	case OutcomeInputConflict:
		return StateInputConflict
	}
	return ""
}
