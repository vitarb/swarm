package model

// BoardValidity classifies a Run Blackboard publication's current standing,
// derived purely from folded run state.
type BoardValidity string

const (
	BoardCurrent     BoardValidity = "current"     // winning worker attempt or active Lead entry
	BoardProvisional BoardValidity = "provisional" // active, unsettled worker attempt
	BoardPartial     BoardValidity = "partial"     // explicitly accepted partial attempt
	BoardSuperseded  BoardValidity = "superseded"  // replaced by a newer board post
	BoardRetracted   BoardValidity = "retracted"   // explicitly retracted
	BoardInvalidated BoardValidity = "invalidated" // originating worker attempt failed/cancelled/lost/superseded
)

// BoardEntry is one Run Blackboard message enriched with derived validity.
type BoardEntry struct {
	Message
	Validity     BoardValidity `json:"validity"`
	SupersededBy string        `json:"superseded_by,omitempty"`
	ChangeSeq    uint64        `json:"change_seq,omitempty"` // seq of publication or latest validity/supersession transition
}

// Active reports whether the entry is still live (not superseded, retracted,
// or invalidated by a failed/cancelled/superseded attempt).
func (e BoardEntry) Active() bool {
	return e.Validity == BoardCurrent || e.Validity == BoardProvisional || e.Validity == BoardPartial
}

// BoardEntry looks up one non-retraction post using the standing recorded
// by the fold, without reconstructing the entire board for each recipient.
func (r *Run) BoardEntry(id string) (BoardEntry, bool) {
	standing, ok := r.boardState[id]
	if !ok {
		return BoardEntry{}, false
	}
	m := r.Messages[r.messages[id]]
	return BoardEntry{
		Message:      m,
		Validity:     standing.validity,
		SupersededBy: standing.supersededBy,
		ChangeSeq:    max(m.Seq, r.BoardChangeSeq[id]),
	}, true
}

// BoardEntries returns all non-retraction Run Blackboard entries in
// chronological Seq order, each tagged with derived validity and SupersededBy.
func (r *Run) BoardEntries() []BoardEntry {
	if r == nil || len(r.Messages) == 0 {
		return nil
	}
	replacedBy := map[string]Message{}
	for _, m := range r.Messages {
		if m.To == AddrBoard && m.Supersedes != "" {
			replacedBy[m.Supersedes] = m
		}
	}
	var out []BoardEntry
	for _, m := range r.Messages {
		if m.To != AddrBoard || m.Kind == MsgRetraction {
			continue
		}
		entry := BoardEntry{Message: m}
		if rep, ok := replacedBy[m.ID]; ok {
			entry.SupersededBy = rep.ID
			if rep.Kind == MsgRetraction {
				entry.Validity = BoardRetracted
			} else {
				entry.Validity = BoardSuperseded
			}
		} else {
			entry.Validity = r.boardAttemptValidity(m)
		}
		entry.ChangeSeq = max(entry.Seq, r.BoardChangeSeq[entry.ID])
		out = append(out, entry)
	}
	return out
}

// trackBoardChanges records the exact event seq on which each board entry was
// created or transitioned validity/supersession during event folding.
func (r *Run) trackBoardChanges(seq uint64) {
	if !r.hasBoard {
		return
	}
	if r.BoardChangeSeq == nil {
		r.BoardChangeSeq = map[string]uint64{}
	}
	if r.boardState == nil {
		r.boardState = map[string]boardStanding{}
	}
	for _, e := range r.BoardEntries() {
		cur := boardStanding{validity: e.Validity, supersededBy: e.SupersededBy}
		prev, ok := r.boardState[e.ID]
		if !ok {
			// The first observation can be a restored snapshot with a
			// transition later than the entry's original publication.
			r.BoardChangeSeq[e.ID] = e.ChangeSeq
			r.boardState[e.ID] = cur
			continue
		}
		if prev != cur {
			r.BoardChangeSeq[e.ID] = seq
			r.boardState[e.ID] = cur
		}
	}
}

// boardAttemptValidity derives the standing of an un-superseded board post
// from its originating actor and attempt state.
func (r *Run) boardAttemptValidity(m Message) BoardValidity {
	if IsLeadActor(m.From) {
		return BoardCurrent
	}
	t := r.Tasks[TaskID(m.From)]
	if t == nil || t.Cancelled != nil {
		return BoardInvalidated
	}
	a := r.Attempt(m.Attempt)
	if a == nil || a.Task != t.Spec.ID {
		return BoardInvalidated
	}
	if t.Winner != "" {
		if t.Winner == a.ID {
			return BoardCurrent
		}
		return BoardInvalidated
	}
	if t.AcceptedAttempt != "" {
		if t.AcceptedAttempt == a.ID {
			return BoardPartial
		}
		return BoardInvalidated
	}
	// Superseded task spec revision or lost attempt cannot stand.
	if a.SpecRev != t.SpecRev || a.Lost != nil {
		return BoardInvalidated
	}
	if a.Phase == PhaseFinished {
		if a.Result != nil && a.Result.Outcome == OutcomeDone {
			return BoardCurrent
		}
		return BoardInvalidated
	}
	// Still active (created, placed, running) as the current governing attempt.
	if g := t.GoverningAttempt(); g != nil && g.ID == a.ID {
		return BoardProvisional
	}
	return BoardInvalidated
}

// EligibleBoard returns the board entries a consumer attempt is authorized to
// materialize into /inputs/_board.md, in chronological Seq order.
//
// Invariants:
//   - Isolated tasks receive nothing.
//   - Empty consumer Track never acts as a cross-track wildcard.
//   - Failed, cancelled, lost, superseded, and retracted entries are excluded.
//   - Provisional entries (running attempts) are shared only within an exact
//     non-empty track match (same-wave coordination).
//   - Accepted partial entries are shared only with explicit from/ref consumers
//     that pin that accepted attempt.
func (r *Run) EligibleBoard(consumer *Task, from, ref []Input) []BoardEntry {
	if r == nil || consumer == nil || consumer.Spec.Isolated {
		return nil
	}
	entries := r.BoardEntries()
	if len(entries) == 0 {
		return nil
	}
	pinnedAttempts := make(map[AttemptID]bool, len(from)+len(ref))
	for _, in := range from {
		if in.Attempt != "" {
			pinnedAttempts[in.Attempt] = true
		}
	}
	for _, in := range ref {
		if in.Attempt != "" {
			pinnedAttempts[in.Attempt] = true
		}
	}
	cTrack := consumer.Spec.Track
	var out []BoardEntry
	for _, e := range entries {
		if !e.Active() {
			continue
		}
		if e.From == string(consumer.Spec.ID) {
			// A task retry does not inherit invalidated prior attempts (already
			// filtered above), and a task doesn't need its own active notes back.
			continue
		}
		leadRunWide := IsLeadActor(e.From) && e.Track == ""
		sameTrack := cTrack != "" && e.Track == cTrack
		pinnedUpstream := e.Attempt != "" && pinnedAttempts[e.Attempt]

		switch e.Validity {
		case BoardCurrent:
			if leadRunWide || sameTrack || pinnedUpstream {
				out = append(out, e)
			}
		case BoardProvisional:
			if sameTrack {
				out = append(out, e)
			}
		case BoardPartial:
			if pinnedUpstream {
				out = append(out, e)
			}
		}
	}
	return out
}

// ActiveBoardSummary returns the count of active (non-superseded, non-retracted,
// non-invalidated) board entries and the highest sequence among all board events
// and board validity transitions (so fingerprints advance on retractions and
// attempt-driven invalidations).
func (r *Run) ActiveBoardSummary() (count int, lastSeq uint64) {
	if r == nil {
		return 0, 0
	}
	for _, m := range r.Messages {
		if m.To == AddrBoard && m.Seq > lastSeq {
			lastSeq = m.Seq
		}
	}
	for _, e := range r.BoardEntries() {
		if e.ChangeSeq > lastSeq {
			lastSeq = e.ChangeSeq
		}
		if e.Active() {
			count++
		}
	}
	return count, lastSeq
}
