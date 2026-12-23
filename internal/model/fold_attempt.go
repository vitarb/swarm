package model

import (
	"slices"
	"strings"
	"unicode"
)

func (r *Run) checkCreateAttempt(b *AttemptCreated) error {
	if err := r.checkOpen(); err != nil {
		return err
	}
	t := r.Tasks[b.Task]
	if t == nil {
		return errf(ErrUnknown, "task %q", b.Task)
	}
	if !ValidName(string(b.Attempt)) {
		return invalid("attempt id %q is not a valid name", b.Attempt)
	}
	if r.attempts[b.Attempt] != nil {
		return errf(ErrDuplicate, "attempt %s", b.Attempt)
	}
	switch b.Cause {
	case CauseInitial, CauseRetry, CauseLost, CauseManual:
	default:
		return invalid("attempt %s: cause %q", b.Attempt, b.Cause)
	}
	if t.State == StateDone || t.State == StateCancelled {
		return errf(ErrIllegal, "task %s is %s", t.Spec.ID, t.State)
	}
	if t.Accepted != nil {
		return errf(ErrIllegal, "task %s is accepted", t.Spec.ID)
	}
	if t.Applied {
		return errf(ErrIllegal, "task %s is already applied", t.Spec.ID)
	}
	if t.Spec.Hold {
		return errf(ErrIllegal, "task %s is held", t.Spec.ID)
	}
	for p := t.Spec.Parent; p != ""; {
		pt := r.Tasks[p]
		if pt == nil {
			break
		}
		if pt.State.Terminal() {
			return errf(ErrIllegal, "task %s: ancestor %s is %s", t.Spec.ID, p, pt.State)
		}
		p = pt.Spec.Parent
	}
	if b.SpecRev != t.SpecRev {
		return invalid("attempt %s: spec_rev %d does not match task %s spec_rev %d", b.Attempt, b.SpecRev, t.Spec.ID, t.SpecRev)
	}
	from, ref, opt, ok := r.ResolveAttemptInputs(t.Spec.ID, b.Cause)
	if !ok {
		return errf(ErrIllegal, "task %s is blocked on %v", t.Spec.ID, t.BlockedOn)
	}
	if !slices.Equal(from, b.From) || !slices.Equal(ref, b.Ref) || !slices.Equal(opt, b.OptionalRef) {
		return invalid("attempt %s: inputs %v %v %v are not the resolved inputs %v %v %v",
			b.Attempt, b.From, b.Ref, b.OptionalRef, from, ref, opt)
	}
	// A lost attempt may still be running somewhere, but it no longer holds
	// the task: that is what lets the server replace it.
	for _, a := range t.Attempts {
		if a.Active() && a.Lost == nil {
			return errf(ErrIllegal, "task %s: attempt %s is still %s", t.Spec.ID, a.ID, a.Phase)
		}
	}
	return nil
}

func (r *Run) createAttempt(e Event, b *AttemptCreated) {
	t := r.Tasks[b.Task]
	a := &Attempt{
		ID:          b.Attempt,
		Task:        b.Task,
		N:           len(t.Attempts) + 1,
		Cause:       b.Cause,
		SpecRev:     b.SpecRev,
		From:        slices.Clone(b.From),
		Ref:         slices.Clone(b.Ref),
		OptionalRef: slices.Clone(b.OptionalRef),
		Phase:       PhaseCreated,
		Created:     e.Time,
	}
	t.Attempts = append(t.Attempts, a)
	r.attempts[a.ID] = a
}

func (r *Run) findAttempt(id AttemptID) (*Attempt, error) {
	if a := r.attempts[id]; a != nil {
		return a, nil
	}
	return nil, errf(ErrUnknown, "attempt %q", id)
}

func (r *Run) checkPlace(b *AttemptPlaced) error {
	a, err := r.findAttempt(b.Attempt)
	if err != nil {
		return err
	}
	if a.Phase != PhaseCreated {
		return errf(ErrIllegal, "attempt %s is %s", a.ID, a.Phase)
	}
	if !ValidName(string(b.Node)) {
		return invalid("attempt %s: node %q is not a valid name", a.ID, b.Node)
	}
	if b.Model != "" {
		if strings.IndexFunc(b.Model, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return invalid("attempt %s: model %q contains whitespace or control characters", a.ID, b.Model)
		}
	}
	return nil
}

func (r *Run) checkStart(b *AttemptStarted) error {
	a, err := r.findAttempt(b.Attempt)
	if err != nil {
		return err
	}
	if a.Phase != PhasePlaced {
		return errf(ErrIllegal, "attempt %s is %s", a.ID, a.Phase)
	}
	if !b.StartTree.Valid() {
		return invalid("attempt %s: start tree %q is not a git hash", a.ID, b.StartTree)
	}
	for i, id := range b.Demoted {
		if slices.Contains(b.Demoted[:i], id) {
			return invalid("attempt %s: demoted names %s twice", a.ID, id)
		}
		if !slices.ContainsFunc(a.From, func(in Input) bool { return in.Task == id }) {
			return invalid("attempt %s: demoted task %s is not in attempt from inputs", a.ID, id)
		}
	}
	if b.Board != nil {
		if b.Board.Bytes < 0 || b.Board.Omitted < 0 {
			return invalid("attempt %s: negative board exposure counts", a.ID)
		}
		t := r.Tasks[a.Task]
		if t != nil && t.SpecAt(a.SpecRev).Isolated && (len(b.Board.IDs) > 0 || b.Board.Bytes > 0) {
			return errf(ErrIllegal, "attempt %s: isolated task %s cannot record board exposure", a.ID, a.Task)
		}
		for i, id := range b.Board.IDs {
			if slices.Contains(b.Board.IDs[:i], id) {
				return invalid("attempt %s: board exposure names %s twice", a.ID, id)
			}
			idx, ok := r.messages[id]
			if !ok || r.Messages[idx].To != AddrBoard {
				return errf(ErrUnknown, "attempt %s: board exposure references unknown board entry %q", a.ID, id)
			}
		}
	}
	return nil
}

func (r *Run) checkLose(b *AttemptLost) error {
	a, err := r.findAttempt(b.Attempt)
	if err != nil {
		return err
	}
	if a.Phase != PhasePlaced && a.Phase != PhaseRunning {
		return errf(ErrIllegal, "attempt %s is %s", a.ID, a.Phase)
	}
	if a.Lost != nil {
		return errf(ErrIllegal, "attempt %s is already lost", a.ID)
	}
	return nil
}

// checkFinish accepts a result in any phase, lost or not, so that a late
// result is never dropped.
func (r *Run) checkFinish(b *AttemptFinished) error {
	a, err := r.findAttempt(b.Attempt)
	if err != nil {
		return err
	}
	if a.Phase == PhaseFinished {
		return errf(ErrIllegal, "attempt %s is already finished", a.ID)
	}
	switch {
	case outcomeState(b.Outcome) == "":
		return invalid("attempt %s: outcome %q", a.ID, b.Outcome)
	case b.Result != "" && !b.Result.Valid():
		return invalid("attempt %s: result %q is not a sha256 digest", a.ID, b.Result)
	case b.Patch != nil && (!b.Patch.Digest.Valid() || !b.Patch.Commit.Valid() || !b.Patch.Tree.Valid()):
		return invalid("attempt %s: patch digest, commit or tree is malformed", a.ID)
	}
	// A check is done exactly when its command exited 0.
	if r.Tasks[a.Task].Spec.Kind == KindCheck && b.Outcome == OutcomeDone &&
		(b.Exit != nil && *b.Exit != 0 || b.Check != nil && b.Check.Exit != 0) {
		return invalid("check attempt %s: outcome done with a non-zero exit", a.ID)
	}
	return nil
}

// finish records the result. Only a done result on the task's current SpecRev
// when neither cancelled nor accepted can win, and only the first one does.
func (r *Run) finish(e Event, b *AttemptFinished) {
	a := r.attempts[b.Attempt]
	res := *b
	a.Phase, a.Finished, a.FinishedSeq, a.Result = PhaseFinished, e.Time, e.Seq, &res
	t := r.Tasks[a.Task]
	if b.Outcome == OutcomeDone && t.Winner == "" && t.Accepted == nil && t.Cancelled == nil && a.SpecRev == t.SpecRev {
		t.Winner = a.ID
	}
}
