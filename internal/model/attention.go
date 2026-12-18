package model

import "slices"

// LeadItem identifies an action in the folded run. Clients add the
// explanation and presentation. A reconciler fault lives outside the fold.
type LeadItem struct {
	Kind     string
	Agent    TaskID
	Check    string
	Question *Message
}

const (
	AttnQuestion  = "question"
	AttnGate      = "gate"
	AttnFailed    = "failed"
	AttnCheck     = "check"
	AttnUnapplied = "unapplied"
)

// LeadAttention lists unresolved actions in priority order. A child's results
// belong to its parent. A successor that actually carries another task's patch
// (excluding inputs demoted by from_conflict=ref) takes its place in the list,
// except when it is merely a read-only reviewer. Ready gates are evaluated
// before the carried filter so a held downstream task is always surfaced.
func (r *Run) LeadAttention() []LeadItem {
	if r.Status == StatusClosed {
		return nil
	}
	var questions, gates, failures, checks, reviews []LeadItem
	for i := range r.Messages {
		m := &r.Messages[i]
		id := TaskID(m.From)
		if t := r.Tasks[id]; t != nil && t.Spec.Kind == KindAgent && !t.State.Terminal() && r.OpenLeadQuestion(m) {
			questions = append(questions, LeadItem{Kind: AttnQuestion, Agent: id, Question: m})
		}
	}
	carried := map[TaskID]bool{}
	for _, t := range r.Tasks {
		if t.Spec.Kind != KindAgent || t.Spec.ReadOnly || t.Spec.Parent != "" {
			continue
		}
		alive := !t.State.Terminal() && !(t.State == StateBlocked && r.DeadInput(t) != "")
		doneWithPatch := t.State == StateDone && r.Deciding(t).HasPatch()
		acceptedWithPatch := t.Accepted != nil && r.Deciding(t).HasPatch()
		if !alive && !doneWithPatch && !acceptedWithPatch {
			continue
		}
		if a := r.Deciding(t); a != nil && len(a.From) > 0 {
			for _, in := range a.From {
				if slices.Contains(t.Spec.From, in.Task) && !slices.Contains(a.Demoted, in.Task) {
					carried[in.Task] = true
				}
			}
			continue
		}
		// Unstarted held gate (e.g., implement-review's optional fix gate) has not
		// committed to running yet, so its upstream patch and checks stay visible.
		if t.Spec.Hold && !t.HasStartedAttempt() {
			continue
		}
		// Unstarted live unheld successor: carries declared from inputs.
		for _, id := range t.Spec.From {
			carried[id] = true
		}
	}
	// Collect direct actionable failures first so transitive downstream blocked
	// tasks do not emit duplicate alerts for an already-surfaced root failure.
	surfaced := map[TaskID]bool{}
	for _, id := range r.Order {
		t := r.Tasks[id]
		if t.Spec.Kind != KindAgent || t.Spec.Parent != "" || carried[id] || t.Accepted != nil {
			continue
		}
		switch t.State {
		case StateFailed, StateTimedOut, StateOOM, StateStopped, StateInputConflict:
			surfaced[id] = true
		}
	}
	for _, id := range r.Order {
		t := r.Tasks[id]
		if t.Spec.Kind != KindAgent || t.Spec.Parent != "" {
			continue
		}
		// Evaluate ready gates before the carried filter so a held downstream task
		// always alerts the Lead.
		if r.ReadyGate(t) {
			gates = append(gates, LeadItem{Kind: AttnGate, Agent: id})
			continue
		}
		if carried[id] {
			continue
		}
		switch t.State {
		case StateFailed, StateTimedOut, StateOOM, StateStopped, StateInputConflict:
			if t.Accepted != nil {
				continue
			}
			failures = append(failures, LeadItem{Kind: AttnFailed, Agent: id})
		case StateBlocked:
			roots := r.DeadRoots(t)
			// The blocked row explains every root, including child failures
			// which do not have their own alert. Track the roots themselves
			// so a second path to the same failure cannot duplicate the alert.
			if slices.ContainsFunc(roots, func(root TaskID) bool { return !surfaced[root] }) {
				failures = append(failures, LeadItem{Kind: AttnFailed, Agent: id})
				for _, root := range roots {
					surfaced[root] = true
				}
			}
		case StateDone:
			if t.Applied || !r.Deciding(t).HasPatch() {
				continue
			}
			if settled, failed := r.checksSettled(t); settled {
				if failed != "" {
					checks = append(checks, LeadItem{Kind: AttnCheck, Agent: id, Check: failed})
				} else {
					reviews = append(reviews, LeadItem{Kind: AttnUnapplied, Agent: id})
				}
			}
		}
	}
	return slices.Concat(questions, gates, failures, checks, reviews)
}

// An undeclared check is pending. Wait for every check before surfacing
// a patch, but only a required failure blocks review.
func (r *Run) checksSettled(t *Task) (bool, string) {
	var failed string
	if !t.Spec.ReadOnly && !t.Spec.SkipChecks && !r.Spec.Workspace.Scratch {
		for _, c := range r.Spec.Checks {
			task := r.CheckTask(c.Name, t.Spec.ID)
			if task == nil || !task.State.Terminal() {
				return false, ""
			}
			if c.Required && task.State != StateDone && failed == "" {
				failed = c.Name
			}
		}
	}
	return true, failed
}
