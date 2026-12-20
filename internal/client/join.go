package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// memberStaleAfter mirrors server-side presence staleness for display.
const memberStaleAfter = 15 * time.Minute

// JoinRun joins an active run, updates focus/scope or status, transfers Primary, removes a stale member, or leaves the run.
func (s *Session) JoinRun(ctx context.Context, r JoinRunRequest) (*JoinRunResult, error) {
	if s.attempt != nil {
		return nil, errors.New("an agent cannot join or leave runs")
	}
	cur := s.loadSessionCursors()

	if r.Leave || r.RemoveMember != "" {
		return s.leaveRun(ctx, r, cur)
	}

	targetID, err := s.resolveJoinTarget(ctx, r.Run, cur)
	if err != nil {
		return nil, err
	}
	v, err := s.api.Run(ctx, targetID, 0, 0)
	if err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeNotFound {
			return nil, fmt.Errorf("no run %q", targetID)
		}
		return nil, s.serverErr(err)
	}
	if v.Run.Status != model.StatusOpen {
		return nil, fmt.Errorf("run %s is closed and cannot be joined", v.Run.ID)
	}

	cid, err := s.ensureClientID()
	if err != nil {
		return nil, err
	}

	// Determine member name: explicit > existing binding on this run > existing
	// active member for this ClientID > collision-free default name.
	memberName := strings.TrimSpace(r.Name)
	var existing *model.Member
	if memberName != "" {
		if !model.ValidName(memberName) {
			return nil, fmt.Errorf("member name %q is not valid: use lowercase letters, digits, '.', '_' and '-'", memberName)
		}
		existing = v.Run.Members[memberName]
	} else {
		if b, ok := cur.RunMembers[v.Run.ID]; ok && b.ID != "" && !r.Takeover {
			memberName = b.ID
			existing = v.Run.Members[memberName]
		}
		if memberName == "" {
			for _, id := range v.Run.MemberOrder {
				if m := v.Run.Members[id]; m != nil && m.Left == nil && m.ClientID == cid {
					memberName = m.ID
					existing = m
					break
				}
			}
		}
		if memberName == "" {
			memberName = uniqueMemberID(v.Run, s.defaultMemberID(), 0)
		}
	}

	status := model.MemberStatus(strings.TrimSpace(r.Status))
	if status != "" && !status.Valid() {
		return nil, fmt.Errorf("status %q must be %q or %q", r.Status, model.MemberActive, model.MemberPlanning)
	}
	// The server defaults new joins to active and preserves existing status on updates.

	// Preserve existing focus/scope when updating status/primary without re-sending them.
	focus := r.Focus
	scope := r.Scope
	if existing != nil && existing.Left == nil && existing.ClientID == cid {
		if focus == "" {
			focus = existing.Focus
		}
		if scope == nil {
			scope = slices.Clone(existing.Scope)
		}
	}
	if err := model.ValidateScope(scope); err != nil {
		return nil, err
	}
	scope = model.NormalizeScope(scope)

	req := api.JoinMemberRequest{
		ID:          memberName,
		ClientID:    cid,
		Status:      status,
		Focus:       focus,
		Scope:       scope,
		Checkout:    s.checkoutID,
		Primary:     r.Primary,
		Takeover:    r.Takeover,
		ExpectedRev: r.ExpectedRev,
	}
	// Carry our existing bound member credentials when calling JoinMember (for
	// primary transfer or self-update); for a brand-new join, bind the requested identity.
	callMember := memberName
	if b, ok := cur.RunMembers[v.Run.ID]; ok && b.ID != "" {
		callMember = b.ID
	}
	resp, err := s.api.WithMember(callMember, cid).JoinMember(ctx, v.Run.ID, req)
	if err != nil {
		return nil, s.serverErr(err)
	}

	_ = s.updateSessionCursors(func(c *cursors) {
		c.JoinedRun = v.Run.ID
		c.ActiveRun = v.Run.ID
		c.setMember(v.Run.ID, MemberBinding{
			ID:       resp.Member.ID,
			ClientID: cid,
			Status:   resp.Member.Status,
		})
		// Initialize peer-update cursor on first join so historical joins prior to
		// our arrival do not fire as new peer updates; future joins will wake us.
		if c.seenPeerSeq(v.Run.ID, resp.Member.ID) == 0 {
			c.seePeerSeq(v.Run.ID, resp.Member.ID, resp.Seq)
		}
	})

	nv, err := s.api.WithMember(resp.Member.ID, cid).Run(ctx, v.Run.ID, 0, 0)
	if err != nil {
		return nil, s.serverErr(err)
	}
	s.setView(nv)

	members := memberInfos(nv, resp.Member.ID, s.now())
	var self *MemberInfo
	for i := range members {
		if members[i].ID == resp.Member.ID {
			m := members[i]
			self = &m
			break
		}
	}
	overlaps, truncated := nv.Run.ScopeOverlaps(resp.Member.ID, resp.Member.Scope)
	return &JoinRunResult{
		Run:               string(nv.Run.ID),
		Primary:           nv.Run.Primary,
		Member:            self,
		Members:           members,
		Overlaps:          overlaps,
		OverlapsTruncated: truncated,
	}, nil
}

func (s *Session) leaveRun(ctx context.Context, r JoinRunRequest, cur cursors) (_ *JoinRunResult, retErr error) {
	runID := model.RunID(r.Run)
	if runID == "" {
		runID = cur.JoinedRun
	}
	if runID == "" {
		runID = cur.ActiveRun
	}
	if runID == "" {
		return nil, errors.New("not joined to any run; specify run to leave or remove a member")
	}

	var remoteLeft bool
	if r.RemoveMember == "" {
		defer func() {
			err := s.updateSessionCursors(func(c *cursors) {
				if remoteLeft {
					c.clearMember(runID)
					return
				}
				// Keep the binding so remote cleanup can be retried by run ID.
				if c.JoinedRun == runID {
					c.JoinedRun = ""
				}
				if c.ActiveRun == runID {
					c.ActiveRun = ""
				}
			})
			if err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("clearing local pin for run %s: %w", runID, err))
			}
		}()
	}

	v, err := s.api.Run(ctx, runID, 0, 0)
	var ae *api.Error
	notFound := errors.As(err, &ae) && ae.Authoritative && ae.Code == api.CodeNotFound
	if err != nil && !notFound {
		if r.RemoveMember == "" {
			return nil, fmt.Errorf("remote leave for run %s could not be confirmed: %w", runID, s.serverErr(err))
		}
		return nil, s.serverErr(err)
	}

	// Removing another (stale) member requires an active session on an open run.
	if r.RemoveMember != "" {
		if notFound || v == nil {
			return nil, fmt.Errorf("no run %q", runID)
		}
		if v.Run.Status != model.StatusOpen {
			return nil, fmt.Errorf("run %s is closed", runID)
		}
		op, err := s.memberOpContext(ctx, v, nil, true)
		if err != nil {
			return nil, err
		}
		if _, err := op.api.LeaveMember(ctx, runID, r.RemoveMember, api.LeaveMemberRequest{Reason: "removed", ExpectedRev: r.ExpectedRev}); err != nil {
			return nil, s.serverErr(err)
		}
		nv, err := op.api.Run(ctx, runID, 0, 0)
		if err != nil {
			return nil, s.serverErr(err)
		}
		s.setView(nv)
		return &JoinRunResult{
			Run:     string(runID),
			Removed: r.RemoveMember,
			Primary: nv.Run.Primary,
			Members: memberInfos(nv, op.memberID, s.now()),
		}, nil
	}

	// Leaving self: always clear local joined state even if the run was already
	// closed or pruned on the server, so the session can never stay trapped.
	var memberID, clientID string
	if b, ok := cur.RunMembers[runID]; ok {
		memberID, clientID = b.ID, b.ClientID
	} else if v != nil && cur.ClientID != "" {
		for _, id := range v.Run.MemberOrder {
			if m := v.Run.Members[id]; m != nil && m.Left == nil && m.ClientID == cur.ClientID {
				memberID, clientID = m.ID, cur.ClientID
				break
			}
		}
	}
	if v != nil && v.Run.Status == model.StatusOpen && memberID != "" {
		m := v.Run.Members[memberID]
		if m.Active() && clientID != "" && m.ClientID == clientID {
			if _, err := s.api.WithMember(memberID, clientID).LeaveMember(ctx, runID, memberID, api.LeaveMemberRequest{Reason: "left"}); err != nil {
				var lae *api.Error
				if !errors.As(err, &lae) || !lae.Authoritative || (lae.Code != api.CodeNotFound && lae.Code != api.CodeClosed && lae.Code != api.CodeConflict && lae.Code != api.CodeForbidden) {
					return nil, fmt.Errorf("remote leave for run %s could not be confirmed: %w", runID, s.serverErr(err))
				}
			}
		}
	}
	remoteLeft = true

	res := &JoinRunResult{Run: string(runID), Left: true}
	if !notFound {
		if nv, err := s.api.Run(ctx, runID, 0, 0); err == nil {
			s.setView(nv)
			res.Primary = nv.Run.Primary
			res.Members = memberInfos(nv, "", s.now())
		}
	}
	return res, nil
}

// CleanupEphemeral issues a best-effort LeaveMember for every open run joined
// by an ephemeral session instance (such as an auto-generated mcp-<hex>
// process) and removes its temporary cursor file so exiting MCP processes
// never leave active ghost members blocking close_run or orphaned cursor files.
func (s *Session) CleanupEphemeral(ctx context.Context) {
	if s == nil || s.attempt != nil {
		return
	}
	cur := s.loadSessionCursors()
	if s.api != nil && len(cur.RunMembers) > 0 {
		runs := make([]model.RunID, 0, len(cur.RunMembers))
		for rid := range cur.RunMembers {
			runs = append(runs, rid)
		}
		slices.Sort(runs)
		for _, rid := range runs {
			b := cur.RunMembers[rid]
			if b.ID == "" {
				continue
			}
			cid := b.ClientID
			if cid == "" {
				cid = cur.ClientID
			}
			_, _ = s.api.WithMember(b.ID, cid).LeaveMember(ctx, rid, b.ID, api.LeaveMemberRequest{Reason: "disconnected"})
		}
	}
	if p := s.cursorFile(); p != "" {
		_ = os.Remove(p)
		_ = os.Remove(p + ".lock")
	}
}

// resolveJoinTarget picks the run to join: explicit r.Run, else already-joined
// run (for in-place updates/promotions), else the sole open run on this RepoKey
// (or local session).
func (s *Session) resolveJoinTarget(ctx context.Context, explicit string, cur cursors) (model.RunID, error) {
	if explicit != "" {
		return model.RunID(explicit), nil
	}
	if cur.JoinedRun != "" {
		return cur.JoinedRun, nil
	}
	var candidates []api.RunSummary
	var err error
	if s.repoKey != "" {
		candidates, err = s.api.RunsFiltered(ctx, api.RunsFilter{
			Status:  model.StatusOpen,
			RepoKey: s.repoKey,
		})
	} else {
		candidates, err = s.api.RunsFiltered(ctx, api.RunsFilter{
			Session: s.id,
			Status:  model.StatusOpen,
		})
	}
	if err != nil {
		return "", s.serverErr(err)
	}
	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("no open run found for this repository; start one with %s", s.hints.spawn())
	case 1:
		return candidates[0].ID, nil
	default:
		desc := make([]string, len(candidates))
		for i, c := range candidates {
			if c.Goal != "" {
				desc[i] = fmt.Sprintf("%s (%q)", c.ID, firstLine(c.Goal))
			} else {
				desc[i] = string(c.ID)
			}
		}
		return "", fmt.Errorf("multiple open runs on this repository (%s); pass run to choose one", strings.Join(desc, ", "))
	}
}

// memberInfos projects active participants of a RunView with presence staleness.
func memberInfos(v *api.RunView, selfID string, now time.Time) []MemberInfo {
	if v == nil || v.Run == nil {
		return nil
	}
	active := v.Run.ActiveMembers()
	if len(active) == 0 {
		return nil
	}
	out := make([]MemberInfo, 0, len(active))
	for _, m := range active {
		seen := v.MemberSeen[m.ID]
		if seen.IsZero() {
			seen = m.Updated
		}
		stale := !seen.IsZero() && now.Sub(seen) > memberStaleAfter
		out = append(out, MemberInfo{
			ID:       m.ID,
			Status:   string(m.Status),
			Primary:  v.Run.Primary == m.ID,
			You:      selfID != "" && m.ID == selfID,
			Focus:    m.Focus,
			Scope:    slices.Clone(m.Scope),
			Checkout: m.Checkout,
			Rev:      m.Rev,
			LastSeen: seen,
			Stale:    stale,
		})
	}
	return out
}

// callerOverlapsForScope checks a peer's scope strictly against selfID's own
// active claimed scope and selfID's own unapplied patches (ignoring third-party
// members' scopes and patches).
func callerOverlapsForScope(run *model.Run, selfID string, peerScope []string) []model.ScopeOverlap {
	if run == nil || selfID == "" {
		return nil
	}
	scope := model.NormalizeScope(peerScope)
	if len(scope) == 0 {
		return nil
	}
	var overlaps []model.ScopeOverlap
	if sm := run.Members[selfID]; sm != nil && sm.Left == nil && len(sm.Scope) > 0 {
		var hits []string
		for _, theirs := range scope {
			for _, ours := range sm.Scope {
				if model.PathsOverlap(theirs, ours) {
					if len(theirs) >= len(ours) {
						hits = append(hits, theirs)
					} else {
						hits = append(hits, ours)
					}
				}
			}
		}
		if len(hits) > 0 {
			slices.Sort(hits)
			hits = slices.Compact(hits)
			overlaps = append(overlaps, model.ScopeOverlap{
				With:  model.ActorMember(selfID),
				Kind:  "scope",
				Paths: hits,
			})
		}
	}
	selfActor := model.ActorMember(selfID)
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t.Spec.Kind != model.KindAgent || t.Spec.ReadOnly || t.Applied {
			continue
		}
		if t.By != selfActor && !(run.Primary == selfID && t.By == model.AddrLead) {
			continue
		}
		a := run.Deciding(t)
		if a == nil || a.Result == nil || a.Result.Patch == nil || len(a.Result.Patch.Paths) == 0 {
			continue
		}
		var hits []string
		for _, theirs := range scope {
			for _, p := range a.Result.Patch.Paths {
				if model.PathsOverlap(theirs, p) {
					hits = append(hits, p)
				}
			}
		}
		if len(hits) > 0 {
			slices.Sort(hits)
			hits = slices.Compact(hits)
			if len(hits) > 16 {
				hits = hits[:16]
			}
			overlaps = append(overlaps, model.ScopeOverlap{
				With:  string(id),
				Kind:  "patch",
				Focus: t.Spec.Title,
				Paths: hits,
			})
		}
	}
	return overlaps
}

// peerHasLiveOverlap reports whether peerID is still an active member of run
// whose current claimed scope overlaps selfID's current scope or unapplied
// patches. Departed peers and superseded historical scopes return false.
func peerHasLiveOverlap(run *model.Run, selfID, peerID string) bool {
	if run == nil || selfID == "" || peerID == "" || peerID == selfID {
		return false
	}
	m := run.Members[peerID]
	if m == nil || m.Left != nil || len(m.Scope) == 0 {
		return false
	}
	return len(callerOverlapsForScope(run, selfID, m.Scope)) > 0
}

// peerUpdatesFor returns unacknowledged peer-member lifecycle updates (joins,
// focus/scope updates, promotions, departures) for selfID after seenSeq, along
// with the highest seq inspected.
func peerUpdatesFor(run *model.Run, selfID string, seenSeq uint64) ([]PeerUpdateInfo, uint64) {
	if run == nil || selfID == "" || len(run.PeerUpdates) == 0 {
		return nil, seenSeq
	}
	var out []PeerUpdateInfo
	maxSeq := seenSeq
	for _, pu := range run.PeerUpdates {
		if pu.Seq <= seenSeq {
			continue
		}
		if pu.Seq > maxSeq {
			maxSeq = pu.Seq
		}
		if pu.Member == selfID {
			continue
		}
		var overlaps []model.ScopeOverlap
		if pu.Action != "left" && len(pu.Scope) > 0 {
			overlaps = callerOverlapsForScope(run, selfID, pu.Scope)
		}
		out = append(out, PeerUpdateInfo{
			Run:      string(run.ID),
			Seq:      pu.Seq,
			Member:   pu.Member,
			Status:   string(pu.Status),
			Action:   pu.Action,
			Focus:    pu.Focus,
			Scope:    slices.Clone(pu.Scope),
			Overlaps: overlaps,
			Time:     pu.Time,
		})
	}
	return out, maxSeq
}
