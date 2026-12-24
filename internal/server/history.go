package server

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

type historyAttempt struct {
	created *model.AttemptCreated
	source  api.Evidence
	node    model.NodeID
	rev     uint64
	lost    bool
}

type historyBurst struct {
	m     api.Milestone
	first time.Time
}

// milestoneLog folds only events since the last publication. Input pins and
// old winners can predate the visible window by arbitrarily many events.
type milestoneLog struct {
	attempts map[model.AttemptID]*historyAttempt
	current  map[model.TaskID]api.Evidence
	settled  map[model.TaskID]bool
	specRev  map[model.TaskID]uint64
	held     map[model.TaskID]bool
	bursts   []historyBurst
	sources  []summarySource
}

func (h *milestoneLog) advance(events []model.Event) ([]api.Milestone, []summarySource) {
	if h.attempts == nil {
		h.attempts = make(map[model.AttemptID]*historyAttempt)
		h.current = make(map[model.TaskID]api.Evidence)
		h.settled = make(map[model.TaskID]bool)
		h.specRev = make(map[model.TaskID]uint64)
		h.held = make(map[model.TaskID]bool)
	}
	bursts, sources := h.bursts, h.sources
	for _, e := range events {
		m := api.Milestone{Seq: e.Seq, Time: e.Time}
		switch b := e.Body.(type) {
		case *model.MemberJoined:
			m.Kind = "member"
			m.Text = b.ID + " joined as " + string(cmp.Or(b.Status, model.MemberActive))
			if b.Focus != "" {
				m.Text += " (" + b.Focus + ")"
			}
		case *model.MemberLeft:
			m.Kind = "member"
			m.Text = b.ID + " left"
			if b.Reason != "" {
				m.Text += " (" + b.Reason + ")"
			}
		case *model.TaskDeclared:
			s := b.Spec
			ref := api.Evidence{Agent: string(s.ID)}
			if s.Kind == model.KindCheck {
				ref.Check = cmp.Or(s.Check, string(s.ID))
				if len(s.From) == 1 {
					ref.Agent = string(s.From[0])
				} else {
					ref.Agent = ""
				}
			}
			h.current[s.ID] = ref
			h.specRev[s.ID] = e.Seq
			h.held[s.ID] = s.Hold
			continue
		case *model.TaskUpdated:
			wasHeld := h.held[b.Task]
			h.specRev[b.Task] = e.Seq
			h.held[b.Task] = b.Spec.Hold
			ref := h.current[b.Task]
			m.Sources = []api.Evidence{ref}
			if wasHeld && !b.Spec.Hold {
				m.Kind, m.Text = "updated", historySubject(ref)+" gate released"
			} else {
				m.Kind, m.Text = "updated", historySubject(ref)+" updated"
			}
		case *model.TaskAccepted:
			h.settled[b.Task] = true
			if a := h.attempts[b.Attempt]; a != nil {
				h.current[b.Task] = a.source
			}
			ref := h.current[b.Task]
			m.Kind, m.Sources = "accepted", []api.Evidence{ref}
			m.Text = historySubject(ref) + " accepted"
			if a := h.attempts[b.Attempt]; a != nil && a.source.Check == "" && a.source.Result != "" {
				sources = append(sources, summarySource{seq: e.Seq, ref: a.source, event: m.Text})
			}
		case *model.AttemptCreated:
			ref := h.current[b.Task]
			ref.Attempt = string(b.Attempt)
			h.current[b.Task] = ref
			rev := b.SpecRev
			if rev == 0 {
				rev = h.specRev[b.Task]
			}
			h.attempts[b.Attempt] = &historyAttempt{created: b, source: ref, rev: rev}
			if b.Cause == model.CauseInitial || b.Cause == "" {
				continue
			}
			m.Kind, m.Text = "retry", historySubject(ref)+" queued for retry"
			m.Sources = []api.Evidence{ref}
		case *model.AttemptPlaced:
			h.attempts[b.Attempt].node = b.Node
			continue
		case *model.AttemptStarted:
			a := h.attempts[b.Attempt]
			if a.source.Check != "" || h.settled[a.created.Task] || a.lost {
				continue
			}
			m.Kind, m.Node, m.Sources = "start", a.node, []api.Evidence{a.source}
			if len(a.created.From)+len(a.created.Ref)+len(a.created.OptionalRef) != 0 {
				m.Kind, m.Text = "handoff", historyHandoff(&m, a.created, b.Demoted)
			}
		case *model.AttemptLost:
			a := h.attempts[b.Attempt]
			a.lost = true
			if h.settled[a.created.Task] {
				continue
			}
			m.Kind, m.Node, m.Sources = "lost", a.node, []api.Evidence{a.source}
			m.Text = "Lost contact with " + historySubject(a.source)
		case *model.AttemptFinished:
			a := h.attempts[b.Attempt]
			a.source.Result = string(b.Result)
			if b.Check != nil {
				a.source.Log = string(b.Check.Log)
			}
			// A lost attempt can return late and win, unless superseded by a
			// newer SpecRev or already settled. Suppress finishes from its
			// replacement, and stops caused by cancellation.
			task := a.created.Task
			if h.settled[task] || (b.Outcome != model.OutcomeDone && h.current[task].Attempt != a.source.Attempt) {
				continue
			}
			if b.Outcome == model.OutcomeDone && a.rev == h.specRev[task] {
				h.settled[task] = true
				h.current[task] = a.source
			} else if b.Outcome == model.OutcomeDone {
				continue
			}
			m.Kind, m.Text = historyOutcome(a.source, b)
			m.Node, m.Sources = a.node, []api.Evidence{a.source}
			if a.source.Check == "" && a.source.Result != "" {
				sources = append(sources, summarySource{seq: e.Seq, ref: a.source, event: historyText(m)})
			}
		case *model.TaskCancelled:
			h.settled[b.Task] = true
			ref := h.current[b.Task]
			m.Kind, m.Sources = "cancelled", []api.Evidence{ref}
			if ref.Check != "" {
				m.Text = historySubject(ref) + " cancelled"
			}
		case *model.MessagePosted:
			if b.To == model.AddrBoard {
				agent := ""
				if !model.IsLeadActor(b.From) {
					agent = b.From
				}
				m.Sources = []api.Evidence{{Agent: agent, MessageID: b.ID}}
				m.Kind = string(b.Kind)
				if b.Kind == model.MsgRetraction {
					m.Text = b.From + " retracted " + b.Supersedes
				} else {
					m.Text = b.From + ": " + boardHeadline(b.Body)
				}
				// Board posts are self-representing headlines; exclude from
				// speculative RequestSummary inputs so result summaries stay focused.
				break
			}
			to := b.To
			if len(b.Recipients) > 0 {
				to = historyList(b.Recipients)
			}
			agent := b.From
			if model.IsLeadActor(agent) {
				agent = ""
				for _, r := range b.Recipients {
					if !model.IsLeadActor(r) {
						agent = r
						break
					}
				}
			}
			if agent != "" {
				m.Sources = []api.Evidence{{Agent: agent, MessageID: b.ID}}
			} else {
				m.Sources = []api.Evidence{{MessageID: b.ID}}
			}
			m.Kind = string(b.Kind)
			switch b.Kind {
			case model.MsgQuestion:
				m.Text = b.From + " asked " + to
			case model.MsgAnswer:
				m.Text = b.From + " answered " + to
			case model.MsgNote:
				m.Text = b.From + " sent a note to " + to
			}
			if !model.IsLeadActor(b.From) && strings.TrimSpace(b.Body) != "" {
				sources = append(sources, summarySource{seq: e.Seq, ref: m.Sources[0], event: m.Text})
			}
		case *model.IntegrationApplied:
			for _, task := range b.Tasks {
				m.Sources = append(m.Sources, h.current[task])
			}
			m.Kind, m.Text = "applied", "Applied "+historyNames(m.Sources)
			// The exact host and path belong in the structured receipt.
			// A history entry can outlive that checkout or its participant.
			if model.IsLeadActor(e.Actor) && e.Actor != model.AddrLead {
				m.Text += " by " + e.Actor
			}
		case *model.RunClosed:
			m.Kind, m.Text = "closed", "Run closed"
		default:
			continue
		}
		if len(bursts) > 0 && mergeMilestone(&bursts[len(bursts)-1].m, bursts[len(bursts)-1].first, m) {
			continue
		}
		// Drop old rows in batches to avoid shifting the window on each event.
		if len(bursts) == 2*api.HistoryLimit {
			bursts = slices.Delete(bursts, 0, api.HistoryLimit)
		}
		bursts = append(bursts, historyBurst{m: m, first: m.Time})
	}
	h.bursts = bursts
	bursts = bursts[max(0, len(bursts)-api.HistoryLimit):]
	out := make([]api.Milestone, len(bursts))
	for i := range bursts {
		out[len(bursts)-1-i] = bursts[i].m
	}
	for i := range out {
		m := &out[i]
		// The next burst or a late result must not mutate a published view.
		m.Sources = slices.Clone(m.Sources)
		// Link inputs and finished events to results that arrived later.
		for j, ref := range m.Sources {
			// Preserve message citations verbatim so MessageID is never clobbered.
			if ref.MessageID != "" {
				continue
			}
			// A handoff starts the recipient. Only its inputs had results then.
			if m.Kind == "handoff" && j == 0 {
				continue
			}
			if a := h.attempts[model.AttemptID(ref.Attempt)]; a != nil {
				m.Sources[j] = a.source
			}
		}
		m.Text = historyText(*m)
	}
	// Choose evidence before grouping. A later check must not resubmit a
	// result, and the last few finishers in a burst are the freshest.
	h.sources = slices.Clone(sources[max(0, len(sources)-api.SummaryInputLimit):])
	sources = slices.Clone(h.sources)
	slices.Reverse(sources)
	return out, sources
}

// Keep the recipient first for navigation, followed by the exact input
// attempts. Mark read-only references separately from tree inputs.
func historyHandoff(m *api.Milestone, a *model.AttemptCreated, demoted []model.TaskID) string {
	inputs := func(pins []model.Input) string {
		first := len(m.Sources)
		for _, input := range pins {
			m.Sources = append(m.Sources, api.Evidence{Agent: string(input.Task), Attempt: string(input.Attempt)})
		}
		return historyNames(m.Sources[first:])
	}
	text := string(a.Task) + " started"
	if len(a.From) > 0 {
		text = inputs(a.From) + " → " + string(a.Task)
	}
	if len(a.From) == 0 && len(a.Ref) > 0 && len(a.OptionalRef) == 0 {
		return string(a.Task) + " references " + inputs(a.Ref)
	}
	if len(a.Ref) == 1 {
		text += " with ref " + inputs(a.Ref)
	} else if len(a.Ref) > 1 {
		text += " with refs " + inputs(a.Ref)
	}
	if len(a.OptionalRef) > 0 {
		optNames := make([]string, len(a.OptionalRef))
		for i, o := range a.OptionalRef {
			if o.Attempt != "" {
				m.Sources = append(m.Sources, api.Evidence{Agent: string(o.Task), Attempt: string(o.Attempt)})
			}
			optNames[i] = fmt.Sprintf("%s (%s)", o.Task, o.Disposition)
		}
		text += " with optional " + historyList(optNames)
	}
	if len(demoted) > 0 {
		names := make([]string, len(demoted))
		for i, id := range demoted {
			names[i] = string(id)
		}
		text += " (demoted " + historyList(names) + ")"
	}
	return text
}

// Fold adjacent bursts only, bounded from the burst's first event so a steady
// trickle cannot collapse indefinitely. Preserve each source, anchor the group
// to its newest event, and keep a passed check ahead of its agent result.
func mergeMilestone(prev *api.Milestone, first time.Time, next api.Milestone) bool {
	if prev.Text != "" || next.Text != "" || next.Time.Before(prev.Time) || next.Time.Sub(first) > 3*time.Second {
		return false
	}
	switch next.Kind {
	case "check":
		if prev.Sources[0].Agent != next.Sources[0].Agent {
			return false
		}
		if prev.Kind == "done" && len(prev.Sources) == 1 {
			next.Sources = append(next.Sources, prev.Sources[0])
			*prev = next
			return true
		}
		if prev.Kind != "check" {
			return false
		}
	case "start", "done", "cancelled":
		if prev.Kind != next.Kind || prev.Node != next.Node {
			return false
		}
	default:
		return false
	}
	prev.Sources = append(prev.Sources, next.Sources...)
	prev.Seq, prev.Time = next.Seq, next.Time
	if prev.Node != next.Node {
		prev.Node = ""
	}
	return true
}

// Only grouped kinds defer their wording until the complete burst is known.
func historyText(m api.Milestone) string {
	text := m.Text
	if text == "" {
		switch m.Kind {
		case "done":
			text = historyNames(m.Sources) + " finished"
		case "start":
			text = historyNames(m.Sources) + " started"
		case "cancelled":
			text = historyNames(m.Sources) + " cancelled"
		case "check":
			var checks []string
			for _, ref := range m.Sources {
				if ref.Check != "" {
					checks = append(checks, ref.Check)
				}
			}
			text = m.Sources[0].Agent + " passed " + historyList(checks)
			if len(checks) == 1 {
				text += " check"
			} else {
				text += " checks"
			}
		}
	}
	if m.Node != "" && (m.Kind == "start" || m.Kind == "handoff" || m.Kind == "lost") {
		text += " on " + string(m.Node)
	}
	if r := []rune(text); len(r) > 200 {
		return string(r[:199]) + "…"
	}
	return text
}

func historySubject(ref api.Evidence) string {
	if ref.Check != "" {
		if ref.Agent != "" {
			return ref.Check + " on " + ref.Agent
		}
		return ref.Check
	}
	return ref.Agent
}

func historyNames(sources []api.Evidence) string {
	names := make([]string, len(sources))
	for i, ref := range sources {
		names[i] = ref.Agent
	}
	return historyList(names)
}

func historyList(names []string) string {
	width := 0
	for i, name := range names {
		if i == 3 || (i > 0 && width+len(name) > 32) {
			return fmt.Sprintf("%s + %d more", strings.Join(names[:i], " + "), len(names)-i)
		}
		width += len(name) + len(" + ")
	}
	return strings.Join(names, " + ")
}

func historyOutcome(ref api.Evidence, b *model.AttemptFinished) (string, string) {
	subject := historySubject(ref)
	exit := b.Exit
	if b.Check != nil {
		exit = &b.Check.Exit
	}
	switch b.Outcome {
	case model.OutcomeDone:
		if ref.Check == "" {
			return "done", ""
		}
		if exit == nil || *exit != 0 {
			return "check", subject + " finished"
		}
		if ref.Agent == "" {
			return "check", ref.Check + " passed"
		}
		return "check", ""
	case model.OutcomeStopped:
		return "stopped", subject + " stopped"
	case model.OutcomeInputConflict:
		return "failed", subject + " had conflicting inputs"
	case model.OutcomeTimedOut:
		return "failed", subject + " timed out"
	case model.OutcomeOOM:
		return "failed", subject + " ran out of memory"
	}
	text := subject + " failed"
	if exit != nil && *exit > 0 {
		text += fmt.Sprintf(" (exit %d)", *exit)
	} else if b.Error != nil && b.Error.Code != "" && b.Error.Code != model.FailExit {
		text += fmt.Sprintf(" (%s)", b.Error.Code)
	}
	return "failed", text
}

// boardHeadline extracts a single sanitized headline line from a board post
// for Run Log milestones, collapsing whitespace and stripping control runes.
func boardHeadline(body string) string {
	line := ""
	for raw := range strings.SplitSeq(body, "\n") {
		if s := strings.TrimSpace(raw); s != "" {
			line = s
			break
		}
	}
	if line == "" {
		return "(empty)"
	}
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, line)
	clean = strings.Join(strings.Fields(clean), " ")
	if r := []rune(clean); len(r) > 160 {
		return string(r[:159]) + "…"
	}
	return clean
}
