package model

import "slices"

func (r *Run) checkPost(b *MessagePosted) error {
	switch {
	case b.ID == "":
		return invalid("message has no id")
	case b.To == "":
		return invalid("message %s has no address", b.ID)
	}
	if _, dup := r.messages[b.ID]; dup {
		return errf(ErrDuplicate, "message %s", b.ID)
	}
	if !r.addressable(b.From) {
		return errf(ErrUnknown, "message %s: sender %q", b.ID, b.From)
	}
	if b.To == AddrBoard || b.Kind.IsBoard() {
		return r.checkBoardPost(b)
	}
	if len(b.Recipients) == 0 {
		return invalid("message %s has no recipients", b.ID)
	}
	if b.Attempt != "" || b.Track != "" || b.Supersedes != "" || len(b.NotifyAttempts) > 0 {
		return invalid("message %s: attempt, track, supersedes, and notify_attempts are board-only fields", b.ID)
	}
	switch b.Kind {
	case MsgNote, MsgQuestion, MsgAnswer:
	default:
		return invalid("message %s: kind %q", b.ID, b.Kind)
	}
	for _, to := range b.Recipients {
		if !r.addressable(to) {
			return errf(ErrUnknown, "message %s: recipient %q", b.ID, to)
		}
	}
	if b.Kind == MsgQuestion {
		if len(b.Recipients) != 1 {
			return invalid("message %s: question must have exactly one recipient", b.ID)
		}
		if b.Recipients[0] == b.From {
			return invalid("message %s: question cannot be addressed to its sender", b.ID)
		}
	}
	if b.ReplyTo != "" {
		idx, ok := r.messages[b.ReplyTo]
		if !ok {
			return errf(ErrUnknown, "message %s: reply_to %q", b.ID, b.ReplyTo)
		}
		if b.Kind == MsgAnswer {
			q := r.Messages[idx]
			if q.Kind != MsgQuestion {
				return invalid("message %s: reply_to %q is not a question", b.ID, b.ReplyTo)
			}
			if r.Answered(b.ReplyTo) {
				return errf(ErrIllegal, "message %s: question %q is already answered", b.ID, b.ReplyTo)
			}
		}
	} else if b.Kind == MsgAnswer {
		return invalid("message %s: answer requires reply_to", b.ID)
	}
	return nil
}

func (r *Run) checkBoardPost(b *MessagePosted) error {
	if b.To != AddrBoard {
		return invalid("message %s: board kind %q must target %q", b.ID, b.Kind, AddrBoard)
	}
	if !b.Kind.IsBoard() {
		return invalid("message %s: board target requires finding, warning, decision, or retraction kind (got %q)", b.ID, b.Kind)
	}
	if len(b.Recipients) != 0 {
		return invalid("message %s: board post must not carry deliverable recipients", b.ID)
	}
	for _, aid := range b.NotifyAttempts {
		if r.Attempt(aid) == nil {
			return errf(ErrUnknown, "message %s: notify attempt %q", b.ID, aid)
		}
	}
	if b.ReplyTo != "" {
		return invalid("message %s: board post cannot set reply_to (use supersedes)", b.ID)
	}
	if len(b.Artifacts) != 0 {
		return invalid("message %s: board post does not support arbitrary attachments", b.ID)
	}
	if b.Track != "" && !ValidName(b.Track) {
		return invalid("message %s: invalid board track %q", b.ID, b.Track)
	}
	isLead := IsLeadActor(b.From)
	if !isLead {
		if b.Kind == MsgDecision {
			return errf(ErrIllegal, "message %s: only leads may post board decisions", b.ID)
		}
		if b.Attempt == "" {
			return invalid("message %s: worker board post requires originating attempt", b.ID)
		}
		a := r.Attempt(b.Attempt)
		if a == nil || a.Task != TaskID(b.From) {
			return errf(ErrUnknown, "message %s: attempt %q does not belong to %s", b.ID, b.Attempt, b.From)
		}
		t := r.Tasks[TaskID(b.From)]
		if t == nil {
			return errf(ErrUnknown, "message %s: sender %q", b.ID, b.From)
		}
		if t.Spec.Isolated {
			return errf(ErrIllegal, "message %s: isolated task %s may not post to the board", b.ID, b.From)
		}
		if b.Track == "" {
			return invalid("message %s: worker board post requires non-empty track", b.ID)
		}
	} else if b.Attempt != "" {
		return invalid("message %s: lead board post cannot set attempt", b.ID)
	}
	if b.Kind == MsgRetraction && b.Supersedes == "" {
		return invalid("message %s: retraction requires supersedes", b.ID)
	}
	if b.Supersedes != "" {
		idx, ok := r.messages[b.Supersedes]
		if !ok {
			return errf(ErrUnknown, "message %s: supersedes %q", b.ID, b.Supersedes)
		}
		prev := r.Messages[idx]
		if prev.To != AddrBoard || prev.Kind == MsgRetraction {
			return invalid("message %s: supersedes %q is not a replaceable board entry", b.ID, b.Supersedes)
		}
		if prev.Track != b.Track {
			return invalid("message %s: supersedes %q belongs to track %q, not %q", b.ID, b.Supersedes, prev.Track, b.Track)
		}
		if !isLead && prev.From != b.From {
			return errf(ErrIllegal, "message %s: %s may not supersede %s authored by %s", b.ID, b.From, b.Supersedes, prev.From)
		}
		for _, m := range r.Messages {
			if m.To == AddrBoard && m.Supersedes == b.Supersedes {
				return errf(ErrIllegal, "message %s: board entry %q was already superseded by %s", b.ID, b.Supersedes, m.ID)
			}
		}
	}
	return nil
}

// addressable reports whether s is the legacy Lead, a registered member
// ("lead:<id>"), or a task of this run.
func (r *Run) addressable(s string) bool {
	if s == AddrLead || r.Tasks[TaskID(s)] != nil {
		return true
	}
	if id, ok := MemberFromAddr(s); ok {
		return r.Members[id] != nil
	}
	return false
}

func (r *Run) checkIntegrate(b *IntegrationApplied) error {
	switch {
	case len(b.Tasks) == 0:
		return invalid("integration names no tasks")
	case !b.Patch.Valid():
		return invalid("integration patch %q is not a sha256 digest", b.Patch)
	case b.Head != "" && !b.Head.Valid():
		return invalid("integration head %q is not a git hash", b.Head)
	}
	targetID := b.Tasks[len(b.Tasks)-1]
	if b.Attempt != "" {
		a := r.Attempt(b.Attempt)
		if a == nil {
			return errf(ErrUnknown, "attempt %q", b.Attempt)
		}
		if a.Task != targetID {
			return invalid("integration attempt %s belongs to %s, not target %s", b.Attempt, a.Task, targetID)
		}
		if a.Result == nil || a.Result.Patch == nil || a.Result.Patch.Digest != b.Patch {
			return invalid("integration attempt %s patch does not match %s", b.Attempt, b.Patch)
		}
	}
	for i, id := range b.Tasks {
		if slices.Contains(b.Tasks[:i], id) {
			return invalid("integration names task %s twice", id)
		}
		t := r.Tasks[id]
		if t == nil {
			return errf(ErrUnknown, "task %q", id)
		}
		if t.State != StateDone {
			a := r.Deciding(t)
			if b.Attempt != "" && id == targetID {
				a = r.Attempt(b.Attempt)
			}
			acceptedPatch := t.Accepted != nil && a != nil && a.Result != nil && a.Result.Patch != nil
			salvage := t.State.Terminal() && a != nil && a.Result != nil && a.Result.Patch != nil &&
				a.Result.Patch.Bytes > 0 && a.Result.Patch.Digest == b.Patch
			if !acceptedPatch && !salvage {
				return errf(ErrIllegal, "task %s is %s, not done", id, t.State)
			}
		}
	}
	return nil
}
