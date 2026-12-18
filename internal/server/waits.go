package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// currentWaits is separate from the event history. Recompute it from
// the same snapshot as the agent rows so that an answer, placement or
// resumption immediately removes its wait. Silence is never evidence.
func currentWaits(r *model.Run, pending map[model.TaskID]string, live map[model.AttemptID]api.Live) []api.Milestone {
	if r.Status == model.StatusClosed {
		return nil
	}
	var waits []api.Milestone
	add := func(text string, refs ...api.Evidence) {
		if len(waits) < api.HistoryLimit {
			waits = append(waits, api.Milestone{Kind: "wait", Text: text, Sources: refs})
		}
	}
	answered := map[string]bool{}
	for _, m := range r.Messages {
		if m.Kind == model.MsgAnswer {
			answered[m.ReplyTo] = true
		}
	}
	asking := map[model.TaskID]bool{}
	for i := range r.Messages {
		m := &r.Messages[i]
		if m.Kind != model.MsgQuestion || answered[m.ID] {
			continue
		}
		id := model.TaskID(m.From)
		if !model.IsLeadActor(m.From) && (r.Tasks[id] == nil || r.Tasks[id].State.Terminal()) {
			continue
		}
		for _, to := range m.Recipients {
			who := model.TaskID(to)
			if !model.IsLeadActor(to) && (r.Tasks[who] == nil || r.Tasks[who].State.Terminal()) {
				continue
			}
			agent := m.From
			if model.IsLeadActor(agent) {
				agent = to
			}
			add(m.From+" needs a reply from "+to, api.Evidence{Agent: agent, MessageID: m.ID})
			asking[id] = true
		}
	}
	// Surface ready held gates waiting for explicit release by the Lead.
	for _, id := range r.Order {
		t := r.Tasks[id]
		if r.ReadyGate(t) {
			msg := string(id) + " held (gate ready for release)"
			if mid, ok := model.MemberFromAddr(t.By); ok {
				if m := r.Members[mid]; m != nil && mid != r.Primary && m.Status == model.MemberPlanning {
					msg = string(id) + " proposed by planning member " + mid + " (gate ready)"
				}
			}
			add(msg, waitSource(t))
		}
	}
	// Show the dependency chain before the scheduler reasons at its leaves.
	for _, id := range r.Order {
		t := r.Tasks[id]
		if t.State != model.StateBlocked {
			continue
		}
		ref := waitSource(t)
		subject := historySubject(ref)
		if dep, ok := r.DeadDependency(t); ok {
			refs := []api.Evidence{ref}
			var desc []string
			for _, d := range dep.Roots {
				refs = append(refs, waitSource(r.Tasks[d]))
				desc = append(desc, fmt.Sprintf("%s %s", d, r.Tasks[d].State))
			}
			msg := fmt.Sprintf("%s blocked · %s", subject, strings.Join(desc, ", "))
			if dep.Via != "" && len(dep.Roots) == 1 {
				msg += " (via " + string(dep.Via) + ")"
			}
			add(msg, refs...)
			continue
		}
		refs := []api.Evidence{ref}
		for _, dep := range t.BlockedOn {
			refs = append(refs, waitSource(r.Tasks[dep]))
		}
		if len(refs) > 1 {
			add(subject+" waiting on "+historyNames(refs[1:]), refs...)
		}
	}
	for _, id := range r.Order {
		t := r.Tasks[id]
		switch t.State {
		case model.StatePending:
			if t.Spec.Hold {
				continue
			}
			ref := waitSource(t)
			reason := strings.Join(strings.Fields(pending[id]), " ")
			add(historySubject(ref)+" "+cmp.Or(reason, "waiting for a node"), ref)
		case model.StatePlaced, model.StateRunning:
			a := t.Current()
			ref := waitSource(t)
			switch api.ClassifyActive(r, t, live) {
			case api.ActivityReconnecting:
				where := "node"
				if a != nil && a.Node != "" {
					where = string(a.Node)
				}
				add(historySubject(ref)+" waiting for "+where+" to reconnect", ref)
			case api.ActivityWaiting:
				if !asking[id] {
					add(string(id)+" waiting for an update", ref)
				}
			}
		}
	}
	return waits
}

func waitSource(t *model.Task) api.Evidence {
	ref := api.Evidence{Agent: string(t.Spec.ID)}
	if t.Spec.Kind == model.KindCheck {
		ref.Check = cmp.Or(t.Spec.Check, ref.Agent)
		if len(t.Spec.From) == 1 {
			ref.Agent = string(t.Spec.From[0])
		} else {
			ref.Agent = ""
		}
	}
	if a := t.Current(); a != nil {
		ref.Attempt = string(a.ID)
	}
	return ref
}

// Insights are ephemeral annotations anchored to real evidence. Keep a
// fact after its annotation when the two share a sequence number.
func (rs *runState) history() []api.Milestone {
	if len(rs.insights) == 0 {
		return rs.facts
	}
	out := slices.Concat(rs.insights, rs.facts)
	slices.SortStableFunc(out, func(a, b api.Milestone) int { return cmp.Compare(b.Seq, a.Seq) })
	return out[:min(len(out), api.HistoryLimit)]
}
