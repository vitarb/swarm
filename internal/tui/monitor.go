package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

type rowStatus struct{ label, glyph, color string }

// Task completion, check completion and acceptance are different events.
// The projection decides whose patches and questions belong to the Lead.
func statusOf(r ui.Row) rowStatus {
	switch model.TaskState(r.Status()) {
	case "applied":
		return rowStatus{"Applied", "✓", ansiGreen}
	case "check_failed":
		return rowStatus{"Check failed", "×", ansiRed}
	case "checking":
		return rowStatus{"Checking", "◌", ansiPurple}
	case "review":
		return rowStatus{"Review", "◇", ansiGreen}
	case model.StateDone:
		return rowStatus{"Done", "✓", ansiGreen}
	case "lost":
		return rowStatus{"Lost", "×", ansiRed}
	case "reconnecting":
		return rowStatus{"Reconnecting", "◌", ansiYellow}
	case "question":
		return rowStatus{"Question", "?", ansiYellow}
	case "waiting":
		return rowStatus{"Waiting", "◷", ansiMuted}
	case "starting":
		return rowStatus{"Starting", "◌", ansiBlue}
	case model.StateRunning:
		return rowStatus{"Running", "●", ansiCyan}
	case "gate":
		return rowStatus{"Gate", "◈", ansiYellow}
	case "held":
		return rowStatus{"Held", "○", ansiYellow}
	case model.StateBlocked:
		if r.Settled {
			return rowStatus{"Blocked", "×", ansiRed}
		}
		return rowStatus{"Blocked", "○", ansiYellow}
	case "queued":
		return rowStatus{"Queued", "○", ansiMuted}
	case model.StateOOM:
		return acceptedStatus(r, rowStatus{"OOM", "×", ansiRed})
	case model.StateTimedOut:
		return acceptedStatus(r, rowStatus{"Timed out", "×", ansiRed})
	case model.StateInputConflict:
		return acceptedStatus(r, rowStatus{"Conflict", "×", ansiRed})
	case model.StateFailed:
		return acceptedStatus(r, rowStatus{"Failed", "×", ansiRed})
	case model.StateStopped:
		return acceptedStatus(r, rowStatus{"Stopped", "⊘", ansiMuted})
	case model.StateCancelled:
		return rowStatus{"Cancelled", "⊘", ansiMuted}
	default:
		return rowStatus{r.State, "·", ansiMuted}
	}
}

func acceptedStatus(r ui.Row, st rowStatus) rowStatus {
	if r.Accepted {
		return rowStatus{st.label + " (accepted)", "✓", ansiGreen}
	}
	return st
}

func rowActivity(page *ui.Page, r ui.Row, st *AgentStream) string {
	if r.Attention == ui.AttnCheck && len(r.Checks) > 0 {
		check := r.Checks[preferredCheck(r)]
		if check.Exit != nil {
			return fmt.Sprintf("%s · exit %d", check.Name, *check.Exit)
		}
		return check.Name
	}
	if r.Why != "" {
		return r.Why
	}
	if len(r.Questions) > 0 && !r.Settled {
		return r.Questions[0].Body
	}
	if action := agentAction(page, r); action != "" {
		return action
	}
	if p := r.Patch; p != nil {
		return fmt.Sprintf("%s  +%d −%d", quantity(p.Files, "file"), p.Insertions, p.Deletions)
	}
	if r.Result != "" {
		return "Report ready"
	}
	if st != nil {
		for _, ev := range slices.Backward(st.Events) {
			if ev.Summary != "" && ev.Kind != "thinking" {
				return ev.Summary
			}
		}
	}
	return ""
}

func windowStart(index, count, capacity int) int {
	return min(max(0, index-capacity/2), max(0, count-capacity))
}

// Small terminals stack the same timeline and inspector vertically.
func monitorRows(s Snapshot, sc Scrubber, w, h int) (int, []string) {
	if w < 35 || h < 6 {
		return 0, nil
	}
	var hardware []string
	if h >= 14 {
		hardware = hardwareLines(s, sc, w, min(6, h/4))
	}
	available := h - len(hardware) - 2
	return min(s.outlineCount(), available-min(7, available/2)), hardware
}

func renderMonitor(s Snapshot, sc Scrubber, index, w, h int) []string {
	count, hardware := monitorRows(s, sc, w, h)
	var lines []string
	if count > 0 {
		lines = timeline(s, sc, index, w, count, 1)
	}
	available := h - len(hardware)
	lines = append(lines, renderInspector(s, s.Page.Agents[index], sc, w, available-len(lines))...)
	for len(lines) < available {
		lines = append(lines, "")
	}
	return append(lines, hardware...)
}

var shortcuts = [][2]string{
	{"NAVIGATION", ""},
	{"Enter", "Open a run, then an agent"},
	{"Esc", "Go back one level, up to Runs"},
	{"↑ ↓   k j", "Select a run or agent, scroll inside an agent"},
	{"← →", "Switch agents or turn the tile page"},
	{"Home   End", "Go to the start or end"},
	{"PgUp   PgDn", "Move one page"},
	{"s", "Sort Runs by activity, tokens or agents"},
	{"o", "In Runs: toggle Open-only vs All runs"},
	{"*", "Partial token usage · — means unreported"},
	{"f", "Fleet in Runs · hosts in an active run"},
	{"?   q", "Help or quit"},
	{"RUN", ""},
	{"✦", "Generated purpose or insight"},
	{"/   s", "Find agents · cycle state filter · Esc clears"},
	{"z   Space", "Toggle groups · expand or fold a group"},
	{"u   ,   .", "Parent · cycle inputs · cycle dependents"},
	{"←N   →N", "Offscreen inputs and dependents in timeline"},
	{"1–9", "Open a numbered agent"},
	{"g", "Hide or show the sidebar while agents work"},
	{"b   h   t", "Open Board, open Log, or toggle Overview Board/Log"},
	{"a", "Next question, failure or patch for review"},
	{"r   0", "In Runs: cycle repo filter · in a run: Runs or Follow"},
	{"BOARD / HISTORY", ""},
	{"b   h   a", "Switch Board/Log tabs · toggle Active/All in Board"},
	{"Home", "Refresh waits, board and latest milestones"},
	{"Enter", "Open evidence · ← → or Tab switches sources"},
	{"AGENT", ""},
	{"Tab   Shift+Tab", "Cycle views"},
	{"l   c   p", "Log, checks or published files"},
	{"[   ]", "Switch attempts, checks or files"},
	{"d   v", "Diff or final answer"},
}

func helpLines(s Snapshot, l layout) []string {
	start := min(s.Scroll, max(0, len(l.help)-l.body))
	var lines []string
	for _, item := range l.help[start:min(start+l.body, len(l.help))] {
		if item[1] == "" {
			lines = append(lines, paint(ansiBold+ansiBright, " "+item[0]))
			continue
		}
		lines = append(lines, paint(ansiCyan, "  "+fitPlain(item[0], 18))+paint(ansiText, item[1]))
	}
	return lines
}

func footer(s Snapshot, l layout, w int) string {
	if s.outline != nil && (s.PinnedID == "" || s.outline.outside) {
		if hint := s.browseHint(s.scrubber(l.scrub)); hint != "" {
			return bar(paint(ansiCyan, truncPlain(hint, w)), w)
		}
	}
	var keys []string
	switch {
	case s.Help:
		keys = []string{"Esc Back"}
		if len(l.help) > l.body {
			keys = append(keys, "PgUp/PgDn Scroll")
		}
	case s.Fleet:
		keys = []string{"Esc Back"}
		if !s.NodesStale && len(s.Nodes) > 1 {
			keys = append(keys, "↑↓ Machine", "Home/End First/last")
		}
	case s.Picking:
		if len(s.Runs) > 0 {
			keys = []string{"↑↓ Select", "Enter Open", "s Sort · " + s.PickerSort.label()}
		}
		if s.PickerOpenOnly {
			keys = append(keys, "o All")
		} else {
			keys = append(keys, "o Open")
		}
		if s.PickerRepoLabel != "" {
			keys = append(keys, "r Repo · "+truncPlain(s.PickerRepoLabel, 14))
		} else if s.PickerRepoCount > 1 {
			keys = append(keys, "r Repo")
		}
		keys = append(keys, "0 Follow")
	case s.history.open:
		m, _ := s.history.current()
		if s.history.evidence {
			keys = []string{"Esc History", "↑↓ Scroll"}
		} else {
			back := "Esc Run"
			if s.history.previous.focus {
				back = "Esc Agent"
			}
			keys = []string{back, "↑↓ Select"}
			if len(m.Sources) > 0 {
				keys = append(keys, "Enter Evidence")
			}
		}
		if len(m.Sources) > 1 {
			keys = append(keys, "←→ Source")
		}
		if !s.history.evidence {
			if s.history.boardMode {
				keys = append(keys, "a Active/All", "h Log")
			} else if s.Page != nil && len(s.Page.Board) > 0 {
				keys = append(keys, "b Board")
			}
			keys = append(keys, "Home Latest")
		}
		keys = append(keys, "PgUp/PgDn Page")
	case s.ShowFault:
		keys = []string{"Esc Run"}
	case s.PinnedID != "":
		keys = []string{"Esc Run", "↑↓ Scroll"}
		if l.index >= 0 && len(s.Page.Agents) > 1 {
			keys = append(keys, "←→ Agent")
		}
		keys = append(keys, "Tab View")
	default:
		keys = []string{"Esc Runs"}
		if s.currentHeading() != nil {
			action := "Enter Expand"
			if s.outline.rows[s.outline.cursor].open {
				action = "Enter Fold"
			}
			keys = append(keys, "↑↓ Select", action)
		} else if l.index >= 0 {
			keys = append(keys, "↑↓ Select", "Enter Agent")
		}
		if s.Page != nil {
			if len(s.Page.Groups) > 0 {
				keys = append(keys, "/ Find", "s State", "z Groups")
			}
			if len(s.Page.Board) > 0 {
				keys = append(keys, "b Board", "h Log")
			} else {
				keys = append(keys, "h History")
			}
		}
		if len(l.page.tiles) > l.page.size {
			keys = append(keys, "←→ Page")
		} else if len(l.page.tiles) > 1 {
			keys = append(keys, "←→ Live")
		}
		if s.HideSidebar && len(l.page.tiles) > 0 {
			keys = append(keys, "g Show sidebar")
		} else if l.index >= 0 && slices.ContainsFunc(s.Page.Agents, ui.Row.IsExecuting) {
			keys = append(keys, "g Hide sidebar")
		}
		if s.Manual {
			keys = append(keys, "0 Follow")
		}
	}
	if l.index >= 0 && !s.Help && !s.Fleet && !s.Picking && !s.ShowFault && !s.history.open {
		row := s.Page.Agents[l.index]
		current, _, _ := inspectorView(s, row)
		if s.PinnedID != "" {
			switch {
			case current == client.ViewChecks && len(row.Checks) > 1:
				keys = append(keys, "[] Check")
			case current == client.ViewFiles && len(row.Files) > 1:
				keys = append(keys, "[] File")
			case current == client.ViewLog && len(row.Attempts) > 1:
				keys = append(keys, "[] Attempt")
			}
		}
		for _, tab := range agentTabs(row) {
			if tab.available && tab.hotkey != 0 && (s.PinnedID == "" || tab.view != current) {
				keys = append(keys, fmt.Sprintf("%c %s", tab.hotkey, tab.label))
			}
		}
	}
	tail := paint(ansiCyan, "  ?") + paint(ansiText, " Help") + paint(ansiCyan, "  q") + paint(ansiText, " Quit ")
	if w < 38 {
		tail = " ? q "
	}
	out := ""
	for _, chunk := range keys {
		if visibleLen(out)+2+visibleLen(chunk)+visibleLen(tail) > w {
			break
		}
		k, v, _ := strings.Cut(chunk, " ")
		out += "  " + paint(ansiCyan, k) + paint(ansiText, " "+v)
	}
	return bar(padANSI(out, max(1, w-visibleLen(tail)))+tail, w)
}
