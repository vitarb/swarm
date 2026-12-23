package server

import (
	"fmt"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// recipients resolves a message address, as written by sender (AddrLead,
// "lead:<id>", or a task id), into concrete recipients. Broadcast addresses
// ("peers", "leads", "children") accept notes only; blocking questions are
// worker-only and must target a single concrete recipient.
func recipients(run *model.Run, sender string, to string, kind model.MessageKind) ([]string, error) {
	isLead := model.IsLeadActor(sender)
	if kind == model.MsgQuestion && isLead {
		return nil, invalidf("blocking questions are worker-only; send a note to %q instead", to)
	}
	switch to {
	case model.AddrLead:
		target := run.PrimaryAddr()
		if sender == target || (sender == model.AddrLead && target == model.AddrLead) {
			return nil, invalidf("the Lead cannot message itself")
		}
		return []string{target}, nil
	case model.AddrLeads:
		if kind == model.MsgQuestion {
			return nil, invalidf("cannot ask a blocking question to %q; send a note or ask a specific member", to)
		}
		return leads(run, sender)
	case model.AddrParent:
		if isLead {
			return nil, invalidf("the Lead has no parent")
		}
		t := run.Tasks[model.TaskID(sender)]
		if t != nil && t.Spec.Parent != "" {
			return []string{string(t.Spec.Parent)}, nil
		}
		if t != nil {
			if id, ok := model.MemberFromAddr(t.By); ok && run.Members[id].Active() {
				return []string{t.By}, nil
			}
		}
		return []string{run.PrimaryAddr()}, nil
	case model.AddrChildren:
		if kind == model.MsgQuestion {
			return nil, invalidf("cannot ask a blocking question to %q; send a note or ask a specific child", to)
		}
		return children(run, sender)
	case model.AddrPeers:
		if isLead {
			return nil, invalidf("leads have no peers; use \"children\" or \"leads\"")
		}
		if kind == model.MsgQuestion {
			return nil, invalidf("cannot ask a blocking question to \"peers\"; send a note with swarm message peers or ask parent / a specific agent")
		}
		return peers(run, model.TaskID(sender))
	case model.AddrBoard:
		return nil, invalidf("board posts are handled separately from addressed recipients")
	}
	if id, ok := model.MemberFromAddr(to); ok {
		m := run.Members[id]
		if m == nil {
			return nil, &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("no member %q in run %s", id, run.ID)}
		}
		if !m.Active() {
			return nil, conflict("member %q has left run %s", id, run.ID)
		}
		if to == sender {
			return nil, invalidf("member %s cannot message itself", id)
		}
		return []string{to}, nil
	}
	if run.Tasks[model.TaskID(to)] == nil {
		return nil, &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("no task %q in run %s", to, run.ID)}
	}
	if to == sender {
		return nil, invalidf("task %s cannot message itself", to)
	}
	return []string{to}, nil
}

func leads(run *model.Run, sender string) ([]string, error) {
	var out []string
	for _, m := range run.ActiveMembers() {
		addr := model.ActorMember(m.ID)
		if addr != sender {
			out = append(out, addr)
		}
	}
	if len(out) == 0 && !model.IsLeadActor(sender) {
		return []string{run.PrimaryAddr()}, nil
	}
	if len(out) == 0 {
		return nil, &api.Error{Code: api.CodeConflict, Message: "no other active members in run " + string(run.ID)}
	}
	return out, nil
}

// children are the sender's agent children; for a Lead/member, the root agent
// tasks they own (or all root tasks for anonymous legacy lead).
func children(run *model.Run, sender string) ([]string, error) {
	var out []string
	isNamedMember := sender != model.AddrLead && model.IsLeadActor(sender)
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t.Spec.Kind != model.KindAgent {
			continue
		}
		if t.Spec.Parent != "" {
			if string(t.Spec.Parent) == sender {
				out = append(out, string(id))
			}
			continue
		}
		if sender == model.AddrLead || (isNamedMember && (t.By == sender || t.By == model.AddrLead)) {
			out = append(out, string(id))
		}
	}
	if len(out) == 0 {
		return nil, &api.Error{Code: api.CodeConflict, Message: sender + " has no children"}
	}
	return out, nil
}

func peers(run *model.Run, sender model.TaskID) ([]string, error) {
	active := run.EligiblePeers(sender, true)
	if len(active) == 0 {
		return nil, &api.Error{Code: api.CodeConflict, Message: string(sender) + " has no active peers"}
	}
	out := make([]string, len(active))
	for i, t := range active {
		out[i] = string(t.Spec.ID)
	}
	return out, nil
}

// canAnswerQuestion validates that sender is allowed to answer open question q.
// The addressed recipient may answer; if the addressed recipient was a named
// member that has since left, the run's current primary may answer on their behalf.
func canAnswerQuestion(run *model.Run, q model.Message, sender string) error {
	if q.Kind != model.MsgQuestion {
		return invalidf("message %s is not a question", q.ID)
	}
	if run.OpenQuestion(&q, sender) {
		return nil
	}
	if run.Answered(q.ID) {
		return conflict("question %s was already answered", q.ID)
	}
	return forbidden("%s may not answer question %s addressed to %v", sender, q.ID, q.Recipients)
}

func invalidf(format string, args ...any) error {
	return &api.Error{Code: api.CodeInvalid, Message: fmt.Sprintf(format, args...)}
}
