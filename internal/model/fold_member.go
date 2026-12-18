package model

import (
	"cmp"
	"slices"
)

func validateMemberJoined(b *MemberJoined) error {
	status := cmp.Or(b.Status, MemberActive)
	switch {
	case !ValidName(b.ID):
		return invalid("member id %q is not a valid name", b.ID)
	case ReservedTaskID(TaskID(b.ID)):
		return invalid("member id %q is reserved", b.ID)
	case b.ClientID == "":
		return invalid("member %s: client_id is required", b.ID)
	case !status.Valid():
		return invalid("member %s: status %q must be %q or %q", b.ID, status, MemberActive, MemberPlanning)
	}
	return ValidateScope(b.Scope)
}

func (r *Run) checkMemberJoined(b *MemberJoined) error {
	if err := r.checkOpen(); err != nil {
		return err
	}
	return validateMemberJoined(b)
}

func (r *Run) memberJoined(e Event, b *MemberJoined) {
	if r.Members == nil {
		r.Members = map[string]*Member{}
	}
	scope := NormalizeScope(b.Scope)
	status := cmp.Or(b.Status, MemberActive)
	prev := r.Members[b.ID]
	action := "joined"
	if prev != nil && prev.Active() {
		switch {
		case b.Primary && r.Primary != b.ID:
			action = "primary"
		default:
			action = "updated"
		}
	}
	if prev == nil {
		r.MemberOrder = append(r.MemberOrder, b.ID)
		r.Members[b.ID] = &Member{
			ID:       b.ID,
			ClientID: b.ClientID,
			Status:   status,
			Focus:    b.Focus,
			Scope:    scope,
			Checkout: b.Checkout,
			Rev:      e.Seq,
			Joined:   e.Time,
			Updated:  e.Time,
		}
	} else {
		prev.ClientID = b.ClientID
		prev.Status = status
		prev.Focus = b.Focus
		prev.Scope = scope
		if b.Checkout != "" {
			prev.Checkout = b.Checkout
		}
		prev.Rev = e.Seq
		prev.Updated = e.Time
		if prev.Left != nil {
			prev.Joined = e.Time
			prev.Left = nil
		}
	}
	switch {
	case b.Primary:
		r.Primary = b.ID
	case !r.Members[r.Primary].Active():
		r.Primary = r.electPrimary()
	}
	r.PeerUpdates = append(r.PeerUpdates, PeerUpdate{
		Seq:    e.Seq,
		Time:   e.Time,
		Member: b.ID,
		Status: status,
		Action: action,
		Focus:  b.Focus,
		Scope:  slices.Clone(scope),
		By:     e.Actor,
	})
}

func (r *Run) checkMemberLeft(b *MemberLeft) error {
	if err := r.checkOpen(); err != nil {
		return err
	}
	m := r.Members[b.ID]
	if m == nil {
		return errf(ErrUnknown, "member %q", b.ID)
	}
	if !m.Active() {
		return errf(ErrIllegal, "member %s has already left", b.ID)
	}
	return nil
}

func (r *Run) memberLeft(e Event, b *MemberLeft) {
	m := r.Members[b.ID]
	left := e.Time
	m.Left = &left
	m.Rev = e.Seq
	m.Updated = e.Time
	if r.Primary == b.ID {
		r.Primary = r.electPrimary()
	}
	r.PeerUpdates = append(r.PeerUpdates, PeerUpdate{
		Seq:    e.Seq,
		Time:   e.Time,
		Member: b.ID,
		Status: m.Status,
		Action: "left",
		Reason: b.Reason,
		By:     e.Actor,
	})
}

func (r *Run) electPrimary() string {
	for _, id := range r.MemberOrder {
		if m := r.Members[id]; m.Active() {
			return id
		}
	}
	return ""
}

// ActiveMembers returns currently joined members in join order.
func (r *Run) ActiveMembers() []*Member {
	var out []*Member
	for _, id := range r.MemberOrder {
		if m := r.Members[id]; m.Active() {
			out = append(out, m)
		}
	}
	return out
}

// PrimaryAddr returns the primary member's address ("lead:<primary>"), or
// AddrLead for runs with no active primary member.
func (r *Run) PrimaryAddr() string {
	if r.Primary != "" && r.Members[r.Primary].Active() {
		return ActorMember(r.Primary)
	}
	return AddrLead
}

// OpenLeadQuestion reports whether m is an unanswered question addressed to
// the legacy lead or any named member ("lead:<id>").
func (r *Run) OpenLeadQuestion(m *Message) bool {
	return m.Kind == MsgQuestion && !r.Answered(m.ID) && slices.ContainsFunc(m.Recipients, IsLeadActor)
}
