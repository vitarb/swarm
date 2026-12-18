package server

import (
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// TouchMember records ephemeral in-memory presence for a member without
// appending to the event log (so idle run retention stays accurate).
func (e *Engine) TouchMember(run model.RunID, c Caller) {
	if c.Attempt != "" || c.Member == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	rs := e.runs[run]
	if rs == nil {
		return
	}
	m := rs.run.Members[c.Member]
	if !m.Active() || (c.ClientID != "" && m.ClientID != c.ClientID) {
		return
	}
	rs.touchMember(c.Member, e.now())
}

func (rs *runState) touchMember(id string, now time.Time) {
	if id == "" {
		return
	}
	if rs.memberSeen == nil {
		rs.memberSeen = map[string]time.Time{}
	}
	rs.memberSeen[id] = now
}

func (rs *runState) memberLastSeen(m *model.Member) time.Time {
	if m == nil {
		return time.Time{}
	}
	if t, ok := rs.memberSeen[m.ID]; ok && t.After(m.Updated) {
		return t
	}
	return m.Updated
}

func (rs *runState) memberStale(m *model.Member, now time.Time) bool {
	if !m.Active() {
		return false
	}
	seen := rs.memberLastSeen(m)
	return !seen.IsZero() && now.Sub(seen) > memberStaleAfter
}

func (rs *runState) memberSummary(m *model.Member, now time.Time) api.MemberSummary {
	return api.MemberSummary{
		ID:       m.ID,
		Status:   m.Status,
		Primary:  rs.run.Primary == m.ID,
		Focus:    m.Focus,
		Scope:    slices.Clone(m.Scope),
		Checkout: m.Checkout,
		Rev:      m.Rev,
		LastSeen: rs.memberLastSeen(m),
		Stale:    rs.memberStale(m, now),
	}
}

// JoinMember registers a participant on an open run or updates an existing
// membership (focus, scope, status change, primary transfer, or takeover of
// a stale member).
func (e *Engine) JoinMember(run model.RunID, c Caller, req api.JoinMemberRequest) (api.MemberResponse, error) {
	if c.Attempt != "" {
		return api.MemberResponse{}, forbidden("an agent cannot join or manage run membership")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	rs := e.runs[run]
	if rs == nil {
		return api.MemberResponse{}, notFound("no run %s", run)
	}
	if rs.run.Status == model.StatusClosed {
		return api.MemberResponse{}, apiError(model.ErrClosed)
	}
	if req.ID == "" {
		return api.MemberResponse{}, invalidf("member id is required")
	}
	if req.ClientID == "" {
		req.ClientID = c.ClientID
	}
	if req.ClientID == "" {
		return api.MemberResponse{}, invalidf("client_id is required")
	}
	existing := rs.run.Members[req.ID]
	if req.Status == "" {
		req.Status = model.MemberActive
		if existing.Active() {
			req.Status = existing.Status
		}
	}

	now := e.now()
	if existing != nil {
		if req.ExpectedRev != 0 && req.ExpectedRev != existing.Rev {
			return api.MemberResponse{}, conflict("member %q is at rev %d, not %d; refresh and retry", req.ID, existing.Rev, req.ExpectedRev)
		}
		if existing.Active() && existing.ClientID != req.ClientID {
			if !req.Takeover {
				return api.MemberResponse{}, conflict("member name %q is already active in another session; pick another name or pass takeover=true if abandoned", req.ID)
			}
			if !rs.memberStale(existing, now) && req.ExpectedRev == 0 {
				return api.MemberResponse{}, conflict("member %q was recently active; pass expected_rev=%d with takeover=true to confirm", req.ID, existing.Rev)
			}
		}
	}

	actorStr := model.ActorMember(req.ID)
	if c.Member != "" {
		if cm := rs.run.Members[c.Member]; cm.Active() && cm.ClientID == c.ClientID {
			actorStr = model.ActorMember(cm.ID)
			rs.touchMember(cm.ID, now)
		}
	}
	ev := model.Event{
		Actor: actorStr,
		Body: &model.MemberJoined{
			ID:       req.ID,
			ClientID: req.ClientID,
			Status:   req.Status,
			Focus:    req.Focus,
			Scope:    req.Scope,
			Checkout: req.Checkout,
			Primary:  req.Primary,
		},
	}
	seq, err := e.write(rs, ev)
	if err != nil {
		return api.MemberResponse{}, err
	}
	rs.touchMember(req.ID, now)
	m := rs.run.Members[req.ID]
	overlaps, truncated := rs.run.ScopeOverlaps(m.ID, m.Scope)
	return api.MemberResponse{
		Member:            rs.memberSummary(m, now),
		Primary:           rs.run.Primary,
		Overlaps:          overlaps,
		OverlapsTruncated: truncated,
		Seq:               seq,
	}, nil
}

// LeaveMember marks an active member as departed. A member may always leave
// itself. An active member may also remove another member (requiring stale
// presence or explicit expected_rev to avoid races).
func (e *Engine) LeaveMember(run model.RunID, c Caller, memberID string, req api.LeaveMemberRequest) (uint64, error) {
	if c.Attempt != "" {
		return 0, forbidden("an agent cannot manage run membership")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	rs := e.runs[run]
	if rs == nil {
		return 0, notFound("no run %s", run)
	}
	if rs.run.Status == model.StatusClosed {
		return 0, apiError(model.ErrClosed)
	}
	target := rs.run.Members[memberID]
	if target == nil {
		return 0, notFound("no member %q in run %s", memberID, run)
	}
	if !target.Active() {
		return 0, conflict("member %q has already left run %s", memberID, run)
	}
	if req.ExpectedRev != 0 && req.ExpectedRev != target.Rev {
		return 0, conflict("member %q is at rev %d, not %d; refresh and retry", memberID, target.Rev, req.ExpectedRev)
	}

	now := e.now()
	actorStr := model.ActorMember(memberID)
	selfLeave := c.Member == memberID && c.ClientID != "" && target.ClientID == c.ClientID
	if !selfLeave {
		callerMember := rs.run.Members[c.Member]
		if !callerMember.Active() || callerMember.ClientID != c.ClientID {
			return 0, forbidden("only %q or an active member may remove member %q", memberID, memberID)
		}
		if !rs.memberStale(target, now) && req.ExpectedRev == 0 {
			return 0, conflict("member %q is still active (not stale); pass expected_rev=%d to remove them", memberID, target.Rev)
		}
		actorStr = model.ActorMember(callerMember.ID)
		rs.touchMember(callerMember.ID, now)
	}
	delete(rs.memberSeen, memberID)
	return e.write(rs, model.Event{
		Actor: actorStr,
		Body:  &model.MemberLeft{ID: memberID, Reason: req.Reason},
	})
}
