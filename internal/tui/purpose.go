package tui

import (
	"fmt"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

type runStats struct {
	liveTitles                                                    []string
	livePhase                                                     string
	unsettled, failed, checks                                     int
	waiting, checking, queued, gates, blocked, lost, reconnecting int
}

// PendingLabel counts only work outside the live tiles. A dependency
// wait does not imply that a worker or a model is out of capacity.
func (s runStats) PendingLabel() string {
	var parts []string
	add := func(count int, label string) {
		if count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count, label))
		}
	}
	add(s.lost, "lost")
	add(s.reconnecting, "reconnecting")
	add(s.gates, "gate")
	add(s.queued, "queued")
	add(s.blocked, "blocked")
	add(s.waiting, "waiting")
	add(s.checking, "checking")
	return strings.Join(parts, " · ")
}

func summarizeRun(p *ui.Page) runStats {
	var stats runStats
	if p == nil {
		return stats
	}
	for _, r := range p.Agents {
		if IsActive(r) {
			stats.unsettled++
			switch {
			case r.IsExecuting():
				// The page is immutable across key presses and log redraws.
				stats.liveTitles = append(stats.liveTitles, strings.Join(strings.Fields(r.Title), " "))
				if r.Activity != nil {
					stats.livePhase = r.Activity.Phase
				}
			case r.State == string(model.StateDone):
				var hasActive, hasLost, hasReconnecting, hasPending bool
				for _, c := range r.Checks {
					st := model.TaskState(c.State)
					if st.Terminal() {
						continue
					}
					switch {
					case c.Lost:
						hasLost = true
					case c.Reconnecting:
						hasReconnecting = true
					case (st == model.StateRunning || st == model.StatePlaced) && c.Node == "":
						hasLost = true
					case st == model.StateRunning || st == model.StatePlaced:
						hasActive = true
					default:
						hasPending = true
					}
				}
				switch {
				case hasActive:
					stats.checking++
				case hasLost:
					stats.lost++
				case hasReconnecting:
					stats.reconnecting++
				case hasPending:
					stats.queued++
				default:
					stats.checking++
				}
			case r.State == string(model.StateBlocked):
				if r.ReadyGate {
					stats.gates++
				} else {
					stats.blocked++
				}
			case r.State == string(model.StatePending):
				stats.queued++
			case r.Status() == "lost":
				stats.lost++
			case r.Status() == "reconnecting":
				stats.reconnecting++
			default:
				stats.waiting++
			}
		}
		// The shared projection excludes failures carried by later work
		// and leaves a child's failures to its parent. The historical
		// status stays visible on its own timeline row.
		switch r.Attention {
		case ui.AttnFailed:
			stats.failed++
		case ui.AttnCheck:
			for _, c := range r.Checks {
				if c.FailedRequired() {
					stats.checks++
				}
			}
		}
	}
	return stats
}

// A generated title only changes the wording on screen. Status, current
// work and actions always come from the live projection.
func purpose(goal string, generated *api.RunTitle, sc Scrubber) (string, string) {
	goal = strings.Join(strings.Fields(sc.Text(goal)), " ")
	if !sc.Enabled && generated != nil && generated.Text != "" && !strings.EqualFold(generated.Text, goal) {
		return "✦ " + generated.Text, ansiPurple
	}
	return goal, ansiBright
}

// Clip at a word boundary when it is close to the edge. Long identifiers
// and languages without spaces still get the available cells.
func shortPhrase(text string, w int) string {
	text = sanitizeLine(text)
	if w > 1 && visibleLen(text) > w {
		for _, part := range wrapLine(text, w-1, true) {
			if visibleLen(part) >= w*2/3 && visibleLen(part) < w {
				return part + "…"
			}
			break
		}
	}
	return truncPlain(text, w)
}

// currentWork follows what is executing in tree order, independently of
// keyboard focus. Avoid repeating the run title as its own progress.
func currentWork(p *ui.Page, stats runStats, goal string, sc Scrubber, w int) string {
	if len(stats.liveTitles) > 0 {
		var titles []string
		remaining := len(stats.liveTitles)
		for _, title := range stats.liveTitles {
			title = sc.Text(title)
			if title == "" {
				continue
			}
			if strings.EqualFold(title, goal) {
				if remaining == len(stats.liveTitles) {
					remaining--
				}
			} else if len(titles) < 2 && (len(titles) == 0 || titles[0] != title) {
				titles = append(titles, title)
			}
		}
		if len(titles) > 0 {
			text := titles[0]
			n := remaining - 1
			if len(titles) > 1 && visibleLen(text)+visibleLen(titles[1])+3 <= w-4 {
				text += " · " + titles[1]
				n--
			}
			if n > 0 {
				more := fmt.Sprintf(" +%d", n)
				return shortPhrase(text, w-len(more)) + more
			}
			return text
		}
		if len(stats.liveTitles) == 1 {
			switch stats.livePhase {
			case "preparing":
				return "Preparing the workspace"
			case "thinking":
				return "Thinking"
			case "writing":
				return "Writing"
			}
		}
		return fmt.Sprintf("%d running", len(stats.liveTitles))
	}

	var check, why string
	var done, applied, passed, reports int
	var failedCheck bool
	for _, r := range p.Agents {
		if !r.Settled && why == "" {
			why = sc.Text(r.Why)
		}
		if r.ReadOnly && r.Result != "" {
			reports++
		}
		if r.Applied {
			applied++
		}
		if r.State == string(model.StateDone) {
			done++
		}
		for _, c := range r.Checks {
			failedCheck = failedCheck || c.FailedRequired()
			switch model.TaskState(c.State) {
			case model.StateRunning:
				// A lost attempt keeps its running state until replaced.
				if check == "" && c.Node != "" {
					check = sc.Text(c.Name)
				}
			case model.StateDone:
				passed++
			}
		}
	}
	switch {
	case p.Run.Fault != "":
		return sc.Text(p.Run.Fault)
	case p.Run.Status == string(model.StatusClosed):
		return "Closed"
	case check != "":
		return "Running " + check + " checks"
	case why != "":
		return why
	case stats.unsettled > 0:
		return stats.PendingLabel()
	case applied > 0:
		if applied == 1 {
			return "Patch applied"
		}
		return fmt.Sprintf("%d patches applied", applied)
	case len(p.Agents) == 0:
		return "Waiting for agents"
	case failedCheck || done != len(p.Agents):
		return "Settled"
	case reports == len(p.Agents):
		return quantity(reports, "report") + " ready"
	case passed > 0:
		return quantity(passed, "check") + " passed"
	default:
		return "Work complete"
	}
}

// A finished patch can be ready for review while other agents still
// work. Keep both visible if there's room, prioritizing the action.
func progressWithAttention(s Snapshot, sc Scrubber, stats runStats, goal string, w int) string {
	items := s.Page.Attention
	room := w - 48
	if len(items) > 1 {
		room = w - 65
	}
	if len(stats.liveTitles) > 0 && items[0].Kind == ui.AttnUnapplied && room >= 20 {
		text := currentWork(s.Page, stats, goal, sc, room)
		left := " " + paint(ansiCyan, shortPhrase(text, room)) + paint(ansiMuted, "  · ")
		return left + attentionLine(s, sc, w-visibleLen(left))
	}
	return attentionLine(s, sc, w)
}

func purposeLine(s Snapshot, sc Scrubber, stats runStats, w int) string {
	p := s.Page
	goal, color := purpose(p.Run.Title, p.Run.Generated, sc)
	if goal == "" && len(p.Agents) > 0 {
		goal, color = purpose(p.Agents[0].Title, nil, sc)
	}
	if len(p.Attention) > 0 {
		// Leave an actionable alert readable even on a narrow terminal.
		space := w - 48
		if len(p.Attention) > 1 && p.Attention[0].Kind != ui.AttnUnapplied {
			space = w - 75
		}
		if goal == "" || space < 16 {
			return progressWithAttention(s, sc, stats, goal, w)
		}
		left := " " + paint(color, shortPhrase(goal, min(space, w/2))) + paint(ansiMuted, "  › ")
		return left + progressWithAttention(s, sc, stats, goal, w-visibleLen(left))
	}
	space := w - 7
	left := shortPhrase(goal, min(visibleLen(goal), space*3/5))
	text := currentWork(p, stats, goal, sc, space-visibleLen(left))
	// A short status leaves more room for the purpose.
	left = shortPhrase(goal, max(visibleLen(left), space-visibleLen(text)))
	if goal == "" {
		return paint(ansiText, " "+truncPlain(text, w-2))
	}
	return " " + paint(color, left) + paint(ansiMuted, "  ›  ") + paint(ansiCyan, shortPhrase(text, space-visibleLen(left)))
}

// The watch can resolve a question or show a new active agent before
// the next list poll. Only the summary distinguishes queued and lost
// checks from checks running on a node.
func pickerStatus(r api.RunSummary, p *ui.Page, stats runStats) (string, string) {
	if r.Fault != "" || p != nil && p.Run.Fault != "" {
		return "× Fault", ansiRed
	}
	if r.Status == model.StatusClosed || p != nil && p.Run.Status == string(model.StatusClosed) {
		return "· Closed", ansiMuted
	}
	priority := r.Priority()
	attention, busy := r.AttentionKind, priority >= api.RunQueued
	live := r.ExecutingAgents()
	if p != nil {
		attention, busy, live = "", stats.unsettled > 0, len(stats.liveTitles)
		if len(p.Attention) > 0 {
			attention = p.Attention[0].Kind
		}
	}
	switch attention {
	case ui.AttnQuestion:
		return "? Question", ansiYellow
	case ui.AttnGate:
		return "◈ Gate", ansiYellow
	case ui.AttnFailed:
		return "× Failed", ansiRed
	case ui.AttnCheck:
		return "Check failed", ansiRed
	case ui.AttnUnapplied:
		if !busy {
			return "◇ Review", ansiGreen
		}
	}
	if live > 0 {
		return fmt.Sprintf("● %d active", live), ansiCyan
	}
	if p != nil {
		switch {
		case stats.unsettled == 0 && len(p.Agents) > 0:
			return "· Settled", ansiMuted
		case stats.unsettled == 0:
			return "○ Idle", ansiMuted
		case stats.lost > 0:
			return "× Lost", ansiRed
		case stats.checking == stats.unsettled:
			return "◌ Checking", ansiPurple
		case stats.waiting == stats.unsettled:
			return "◷ Waiting", ansiYellow
		case stats.gates == stats.unsettled:
			return "◈ Gate", ansiYellow
		case stats.blocked == stats.unsettled:
			return "○ Blocked", ansiYellow
		case stats.queued == stats.unsettled:
			return "◌ Queued", ansiYellow
		default:
			return "◌ Unsettled", ansiYellow
		}
	}
	switch priority {
	case api.RunChecking:
		return "◌ Checking", ansiPurple
	case api.RunWaiting:
		if r.Lost > 0 {
			return "× Lost", ansiRed
		}
		return "◷ Waiting", ansiYellow
	case api.RunQueued:
		return "◌ Queued", ansiYellow
	}
	if len(r.Tasks) > 0 {
		return "· Settled", ansiMuted
	}
	return "○ Idle", ansiMuted
}
