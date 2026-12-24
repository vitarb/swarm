package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

// Hold the bounded list the reader opened. The watch and live streams keep
// moving, even if the selected event has since fallen out of the window.
type historySelection struct {
	open, evidence, boardMode, boardAll, initialized bool
	items                                            []api.Milestone
	boardKeys                                        map[string]string // messageID -> "changeSeq:validity:supersededBy"
	index, source                                    int
	previous                                         selection
}

func isBoardKind(k string) bool {
	return k == "finding" || k == "warning" || k == "decision" || k == "retraction"
}

func historyItems(p *ui.Page, scrub bool) []api.Milestone {
	if p == nil {
		return nil
	}
	if !scrub {
		return p.History
	}
	out := make([]api.Milestone, 0, len(p.History))
	for _, m := range p.History {
		if m.Kind == "insight" {
			continue
		}
		if isBoardKind(m.Kind) {
			who := "lead"
			if len(m.Sources) > 0 && m.Sources[0].Agent != "" {
				who = m.Sources[0].Agent
			}
			m.Text = fmt.Sprintf("%s posted a %s (hidden in presentation mode)", who, m.Kind)
		}
		out = append(out, m)
	}
	return out
}

func boardHistoryRows(p *ui.Page, scrub, includeAll bool) []api.Milestone {
	if p == nil || len(p.Board) == 0 {
		return nil
	}
	out := make([]api.Milestone, 0, len(p.Board))
	for i := len(p.Board) - 1; i >= 0; i-- {
		b := p.Board[i]
		if !includeAll && !b.Active() {
			continue
		}
		who := b.From
		if b.Track != "" {
			who += "·" + b.Track
		}
		if b.Validity != "" && b.Validity != model.BoardCurrent {
			who += " [" + string(b.Validity) + "]"
		}
		if b.SupersededBy != "" {
			who += " → " + b.SupersededBy
		} else if b.Supersedes != "" {
			who += " ↺ " + b.Supersedes
		}
		text := fmt.Sprintf("%s: %s", who, strings.Split(b.Body, "\n")[0])
		if scrub {
			text = fmt.Sprintf("%s posted a %s (hidden in presentation mode)", b.From, b.Kind)
		}
		agent := b.From
		if model.IsLeadActor(agent) {
			agent = ""
		}
		out = append(out, api.Milestone{
			Seq:     b.Seq,
			Time:    b.Time,
			Kind:    string(b.Kind),
			Text:    text,
			Sources: []api.Evidence{{Agent: agent, MessageID: b.ID}},
		})
	}
	return out
}

func boardStateSnapshot(p *ui.Page) map[string]string {
	if p == nil || len(p.Board) == 0 {
		return nil
	}
	m := make(map[string]string, len(p.Board))
	for _, b := range p.Board {
		m[b.ID] = fmt.Sprintf("%d:%s:%s", max(b.Seq, b.ChangeSeq), b.Validity, b.SupersededBy)
	}
	return m
}

// Waits are a snapshot of current blockers, not timestamped events.
func historyRows(p *ui.Page, scrub bool) []api.Milestone {
	items := historyItems(p, scrub)
	if p == nil || len(p.Waits) == 0 {
		return items
	}
	return slices.Concat(p.Waits, items)
}

// An insight may arrive after newer events and share a factual event's seq.
func (h historySelection) updates(p *ui.Page, scrub bool) string {
	if h.boardMode {
		filterLabel := "Active"
		if h.boardAll {
			filterLabel = "All"
		}
		if p == nil {
			return filterLabel
		}
		live := boardStateSnapshot(p)
		changed := 0
		for id, sig := range live {
			if h.boardKeys[id] != sig {
				changed++
			}
		}
		if changed > 0 {
			return fmt.Sprintf("%s · %d updated · Home refresh", filterLabel, changed)
		}
		return fmt.Sprintf("%s · %d/%d active · a filter · h Log", filterLabel, p.BoardActive, len(p.Board))
	}
	type key struct {
		seq  uint64
		kind string
	}
	seen := make(map[key]bool, len(h.items))
	waits := 0
	for _, m := range h.items {
		if m.Kind == "wait" {
			waits++
			continue
		}
		seen[key{m.Seq, m.Kind}] = true
	}
	n := 0
	for _, m := range historyItems(p, scrub) {
		if !seen[key{m.Seq, m.Kind}] {
			n++
		}
	}
	var changes []string
	if n > 0 {
		changes = append(changes, fmt.Sprintf("%d new", n))
	}
	if p != nil && !slices.EqualFunc(p.Waits, h.items[:waits], func(a, b api.Milestone) bool {
		return a.Text == b.Text && slices.Equal(a.Sources, b.Sources)
	}) {
		changes = append(changes, "Waits changed")
	}
	if len(changes) > 0 {
		return strings.Join(changes, " · ") + " · Home latest"
	}
	if waits > 0 {
		return "Wait snapshot · Newest first"
	}
	return "Newest first"
}

func (h historySelection) current() (m api.Milestone, src api.Evidence) {
	if h.index < len(h.items) {
		m = h.items[h.index]
		if h.source < len(m.Sources) {
			src = m.Sources[h.source]
		}
	}
	return
}

var historyLabels = map[string]rowStatus{
	"start":      {"Started", "●", ansiCyan},
	"handoff":    {"Handoff", "◇", ansiBlue},
	"done":       {"Done", "✓", ansiGreen},
	"check":      {"Check", "✓", ansiGreen},
	"failed":     {"Failed", "×", ansiRed},
	"lost":       {"Lost", "×", ansiRed},
	"retry":      {"Retry", "↻", ansiOrange},
	"cancelled":  {"Cancelled", "⊘", ansiMuted},
	"question":   {"Question", "?", ansiYellow},
	"answer":     {"Answer", "◆", ansiCyan},
	"note":       {"Note", "•", ansiBlue},
	"finding":    {"Finding", "◈", ansiGreen},
	"warning":    {"Warning", "▲", ansiOrange},
	"decision":   {"Decision", "◆", ansiPurple},
	"retraction": {"Retracted", "⊘", ansiMuted},
	"applied":    {"Applied", "✓", ansiGreen},
	"closed":     {"Closed", "○", ansiMuted},
	"insight":    {"Insight", "✦", ansiPurple},
	"wait":       {"Waiting", "◷", ansiYellow},
}

func historyLabel(m api.Milestone) rowStatus {
	if label, ok := historyLabels[m.Kind]; ok {
		return label
	}
	return rowStatus{"Event", "·", ansiMuted}
}

// Both the row preview and the opened evidence use the same source cursor.
func (r *runner) moveHistory(k key, s Snapshot, l layout, w int) {
	h := &r.history
	reload := func() {
		h.initialized = true
		if h.boardMode {
			h.items = boardHistoryRows(s.Page, r.cfg.Options.Scrub, h.boardAll)
			h.boardKeys = boardStateSnapshot(s.Page)
		} else {
			h.items = historyRows(s.Page, r.cfg.Options.Scrub)
		}
		h.index, h.source = 0, 0
	}
	if k == 27 {
		r.sel = h.previous
		if h.evidence {
			h.evidence = false
			notify(r.logsWake)
		} else {
			*h = historySelection{}
		}
		return
	}
	if k == 'h' || k == 'H' {
		if h.evidence {
			r.sel = h.previous
			h.evidence = false
			notify(r.logsWake)
			return
		}
		if !h.boardMode {
			r.sel = h.previous
			*h = historySelection{}
			return
		}
		h.boardMode = false
		reload()
		return
	}
	if (k == 'b' || k == 'B') && !h.evidence {
		if h.boardMode {
			r.sel = h.previous
			*h = historySelection{}
			return
		}
		if s.Page != nil && len(s.Page.Board) > 0 {
			h.boardMode = true
			reload()
		}
		return
	}
	if (k == 'a' || k == 'A') && h.boardMode && !h.evidence {
		h.boardAll = !h.boardAll
		reload()
		return
	}
	if k == keyHome && !h.evidence {
		reload()
	}
	m, _ := h.current()
	switch k {
	case keyLeft, keyRight, '\t', keyBackTab:
		if len(m.Sources) < 2 {
			return
		}
		delta := 1
		if k == keyLeft || k == keyBackTab {
			delta = -1
		}
		h.source = (h.source + len(m.Sources) + delta) % len(m.Sources)
	case '\r', '\n':
		if h.evidence || len(m.Sources) == 0 {
			return
		}
		h.evidence = true
	case keyUp, 'k', keyDown, 'j', keyPgUp, keyPgDown, keyHome, keyEnd:
		if h.evidence {
			r.sel.scroll = inspectorScroll(k, s, s.evidenceRow(), s.scrubber(r.cfg.Options.Scrub), w, l.body)
		} else if i := moveIndex(k, h.index, len(h.items), historyCapacity(l.body)); i != h.index {
			h.index, h.source = i, 0
		}
		return
	default:
		return
	}
	if h.evidence {
		_, src := h.current()
		r.sel = selection{id: src.Agent, view: client.EvidenceView(m, src), focus: true, messageID: src.MessageID}
		notify(r.logsWake)
	}
}

func (s Snapshot) evidenceRow() ui.Row {
	_, src := s.history.current()
	return s.agentRow(src.Agent)
}

func (s Snapshot) agentRow(id string) ui.Row {
	if s.Page != nil {
		for i := range s.Page.Agents {
			if s.Page.Agents[i].ID == id {
				return s.Page.Agents[i]
			}
		}
	}
	// The Lead can send messages but has no row in the agent tree.
	return ui.Row{Agent: client.Agent{ID: id}}
}

// The check mark already conveys completion. Use the space for the
// actual task when it fits without wrapping or obscuring a sibling.
func (s Snapshot) milestoneText(m api.Milestone, sc Scrubber, w int) (text string, hasTitle bool) {
	if m.Kind == "done" && len(m.Sources) == 1 {
		r := s.agentRow(m.Sources[0].Agent)
		if r.Title != "" && r.Title != r.ID {
			title := sanitizeLine(sc.Text(r.ID + " · " + r.Title))
			if visibleLen(title) <= w {
				return title, true
			}
		}
	}
	return sanitizeLine(sc.Text(m.Text)), false
}

func historyCapacity(h int) int {
	switch {
	case h >= 12:
		return h - max(6, h/4)
	case h >= 7:
		return h - 4
	default:
		return max(1, h-1)
	}
}

// Preview an immutable result, check or message while reading the list.
// Live and prior attempt streams stay behind Enter so scrolling never
// changes tail subscriptions or downloads a succession of log files.
func (h historySelection) canPreview(height int) bool {
	if !h.open || h.evidence || height-min(len(h.items), historyCapacity(height)) < 6 {
		return false
	}
	m, src := h.current()
	switch client.EvidenceView(m, src) {
	case client.ViewResult, "message":
		return true
	case client.ViewChecks:
		return src.Log != ""
	default:
		return false
	}
}

func (h historySelection) sourceLabel(sc Scrubber) string {
	m, src := h.current()
	if len(m.Sources) == 0 {
		return "Run event"
	}
	label := "Source"
	if len(m.Sources) > 1 {
		label += fmt.Sprintf(" %d/%d", h.source+1, len(m.Sources))
	}
	name := src.Agent
	if src.Check != "" {
		name += " / " + src.Check
	}
	return label + "  " + sc.Text(name) + "  ·  " + strings.ToUpper(client.EvidenceView(m, src))
}

func attemptLabel(r ui.Row, id string) string {
	for i, a := range r.Attempts {
		if a.ID != id {
			continue
		}
		label := fmt.Sprintf("Attempt %d/%d  ·  %s", i+1, len(r.Attempts), id)
		if i == r.DecidingIndex() {
			label += "  ·  deciding"
		}
		if a.Error != "" {
			label += "  ·  " + a.Error
		}
		return label
	}
	// A check attempt belongs to the check, not to its parent agent.
	return "Attempt " + id
}

func historyLines(s Snapshot, sc Scrubber, w, height int) []string {
	h := s.history
	if len(h.items) == 0 {
		if h.boardMode {
			hdr := section("BOARD  0/0", h.updates(s.Page, sc.Enabled), w)
			msg := " No active board entries · press a for All or h for Log"
			if h.boardAll {
				msg = " No board entries recorded yet · press h for Log"
			}
			return []string{hdr, paint(ansiMuted, truncPlain(msg, w))}
		}
		return []string{paint(ansiMuted, " No milestones yet")}
	}
	capacity := historyCapacity(height)
	start := windowStart(h.index, len(h.items), capacity)
	var lines []string
	var detail string
	var titleShown bool
	if height > 1 {
		prefix := "HISTORY"
		if h.boardMode {
			prefix = "BOARD"
		}
		lines = append(lines, section(fmt.Sprintf("%s  %d/%d", prefix, h.index+1, len(h.items)), h.updates(s.Page, sc.Enabled), w))
	}
	for i := start; i < min(start+capacity, len(h.items)); i++ {
		m := h.items[i]
		label := historyLabel(m)
		marker, col := "   ", ansiText
		if m.Kind == "insight" {
			col = ansiPurple
		}
		if i == h.index {
			marker, col = " › ", col+ansiBold
		}
		row := paint(ansiCyan, marker)
		if w >= 47 {
			when := m.Time.Local().Format("15:04:05")
			if m.Kind == "wait" {
				when = "Snapshot"
			}
			row += paint(ansiMuted, when+"  ")
		}
		tag := label.glyph
		if w >= 32 {
			tag += " " + fitPlain(label.label, 9)
		}
		row += paint(label.color, tag+"  ")
		space := w - visibleLen(row) - 1
		text, hasTitle := s.milestoneText(m, sc, space)
		phrase := shortPhrase(text, space)
		row += paint(col, phrase)
		if i == h.index {
			titleShown = hasTitle
			row = background(ansiBgBadge, row, w)
			if phrase != text {
				detail = text
			}
		}
		lines = append(lines, row)
	}
	if height-len(lines) < 2 {
		return lines
	}
	m, src := h.current()
	meta := historyTime(m)
	if m.Kind == "insight" {
		meta = "✦ " + sc.Text(m.Model)
		if m.Node != "" {
			meta += " @" + sc.NodeLabel(string(m.Node))
		}
	}
	if height-len(lines) > 4 {
		lines = append(lines, "")
	}
	lines = append(lines, section(truncPlain(h.sourceLabel(sc), max(w/2, w-visibleLen(meta)-4)), meta, w))
	if detail != "" {
		for _, line := range wrapProse(detail, max(1, w-2)) {
			if len(lines) >= height {
				return lines
			}
			lines = append(lines, paint(ansiText, " "+line))
		}
	}
	if len(m.Sources) == 0 || len(lines) >= height {
		return lines
	}
	r := s.evidenceRow()
	if !titleShown && r.Title != "" && r.Title != r.ID && src.MessageID == "" {
		lines = append(lines, paint(ansiMuted, " "+shortPhrase(sc.Text(r.Title), w-2)))
	}
	if h.canPreview(height) && len(lines) < height {
		s.history.evidence = true
		s.PinnedID, s.MessageID = "", src.MessageID
		for _, line := range inspectorBody(s, r, sc, max(1, w-2), height-len(lines)) {
			if len(lines) >= height {
				break
			}
			lines = append(lines, " "+line)
		}
	} else if src.Attempt != "" && len(lines) < height {
		lines = append(lines, paint(ansiMuted, " "+sc.Text(attemptLabel(r, src.Attempt))))
	}
	return lines
}

func historyTime(m api.Milestone) string {
	if m.Kind == "wait" {
		return "Wait snapshot"
	}
	return m.Time.Local().Format("02 Jan 15:04:05")
}
