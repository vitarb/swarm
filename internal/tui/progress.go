package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

// Keep an open run's newest evidence eligible while workers are busy.
// Do not generate observations merely by browsing the picker.
type summaryLoader struct {
	id               string
	seq              uint64
	due              <-chan time.Time
	next             time.Time
	settled, retried bool
}

func (l *summaryLoader) update(s Snapshot, opts Options) {
	p := s.Page
	if p == nil || opts.Scrub || opts.PanesOnly || s.Picking || s.Help || s.Fleet || s.history.open || s.history.evidence || s.ErrText != "" {
		*l = summaryLoader{}
		return
	}
	seq := p.SummaryPending
	if seq == 0 {
		*l = summaryLoader{}
		return
	}
	settled := !slices.ContainsFunc(p.Agents, IsActive)
	if l.id == p.Run.ID && l.seq == seq && l.settled == settled {
		return
	}
	// The last worker may just have freed the only model. Ask promptly
	// on settlement; the server still throttles successful dispatch.
	if l.id != p.Run.ID || settled && !l.settled {
		*l = summaryLoader{id: p.Run.ID}
	}
	l.seq, l.settled, l.retried = seq, settled, false
	// Let the title request go first. New evidence updates the batch without
	// postponing a scheduled request, even if agents report continuously.
	if l.due == nil {
		l.due = time.After(max(1500*time.Millisecond, time.Until(l.next)))
	}
}

func (l *summaryLoader) request() model.RunID {
	l.next = time.Now().Add(api.SummaryInterval)
	l.due = nil
	if !l.settled || !l.retried {
		l.due = time.After(api.SummaryInterval)
		l.retried = l.settled
	}
	return model.RunID(l.id)
}

func checkCounts(p *ui.Page) (passed, total int) {
	for _, r := range p.Agents {
		for _, c := range r.Checks {
			total++
			if c.State == string(model.StateDone) && (c.Exit == nil || *c.Exit == 0) {
				passed++
			}
		}
	}
	return
}

// Keep new work and failures ahead of older observations. Successful
// checks or a lead's reply can arrive alongside the same result.
func recentInsight(items []api.Milestone) *api.Milestone {
	for i := range items {
		switch items[i].Kind {
		case "insight":
			// A passing check may contain a newly finished result. Keep
			// the finding only if it cites that exact attempt.
			for _, m := range items[:i] {
				for _, src := range m.Sources {
					if src.Result != "" && src.Check == "" && !slices.Contains(items[i].Sources, src) {
						return nil
					}
				}
			}
			return &items[i]
		case "check", "answer":
		default:
			return nil
		}
	}
	return nil
}

// progressLines reserves the leading rows for current waits, ranked active
// Board headlines (decisions/warnings newest-first, then findings), recent
// lifecycle facts, and an optional bounded insight. Earlier observations and
// full Board entries remain in `b` Board and `h` History.
func progressLines(s Snapshot, sc Scrubber, w, h int) []string {
	if h < 2 {
		return nil
	}
	items := historyItems(s.Page, sc.Enabled)
	waits := s.Page.Waits
	boardAll := s.Page.Board
	boardHeadlines := s.Page.BoardHeadlineEntries(0)
	boardActive := len(boardHeadlines)
	boardFirst := boardActive > 0 && !s.ProgressLog

	title := "RUN PROGRESS"
	meta := "h History"
	if len(boardAll) > 0 {
		if boardFirst {
			title = "BOARD"
			if w >= 44 {
				meta = fmt.Sprintf("%d active · t Log · b Open", boardActive)
			} else {
				meta = fmt.Sprintf("%d · b Board · h Log", boardActive)
			}
		} else {
			if boardActive > 0 && w >= 42 {
				meta = fmt.Sprintf("%d board · t Board · h Log", boardActive)
			} else if w >= 34 {
				meta = "b Board · h Log"
			}
		}
	} else if len(waits) > 1 && w >= 38 {
		meta = fmt.Sprintf("%d waits  ·  %s", len(waits), meta)
	} else if len(waits) == 0 {
		passed, total := checkCounts(s.Page)
		score := fmt.Sprintf("%d/%s passed  ·  %s", passed, quantity(total, "check"), meta)
		if total > 0 && visibleLen(score)+16 <= w {
			meta = score
		}
	}
	lines := []string{section(title, meta, w)}
	add := func(m api.Milestone, limit int) {
		label := historyLabel(m)
		maxLines := min(limit, h-len(lines))
		text := sanitizeLine(sc.Text(m.Text))
		for off, part := range wrapLine(text, w-4, true) {
			if maxLines <= 0 {
				break
			}
			prefix := "   "
			if off == 0 {
				prefix = " " + label.glyph + " "
			}
			if maxLines == 1 {
				part = shortPhrase(text[off:], w-4)
			}
			lines = append(lines, paint(label.color, prefix+part))
			maxLines--
		}
	}
	// Cap waits at 2 physical rows total so waits never crowd out Board/facts.
	waitRoom := min(2, h-len(lines))
	for _, m := range waits {
		if waitRoom <= 0 {
			break
		}
		before := len(lines)
		add(m, waitRoom)
		waitRoom -= len(lines) - before
	}

	// Render ranked active Board headlines ahead of mechanical lifecycle chatter.
	if boardFirst && len(lines) < h {
		// Cap Board rows at 2 in constrained panes and 3 in spacious panes,
		// reserving at least 1 lifecycle row when room permits.
		boardCap := 2
		if h >= 7 {
			boardCap = 3
		}
		avail := h - len(lines)
		if avail > 1 && len(items) > 0 {
			boardCap = min(boardCap, avail-1)
		} else {
			boardCap = min(boardCap, avail)
		}
		for _, b := range boardHeadlines[:min(len(boardHeadlines), boardCap)] {
			lines = append(lines, formatCompactBoardLine(b, sc, w))
		}
	}

	// Suppress grouped `start` milestones in compact Overview ONLY when every
	// source attempt in that start milestone already has a newer relevant event.
	coveredAttempts := map[string]bool{}
	for _, m := range items {
		if m.Kind == "start" || m.Kind == "insight" {
			continue
		}
		for _, src := range m.Sources {
			if src.Attempt != "" {
				coveredAttempts[src.Attempt] = true
			}
		}
	}

	if !boardFirst {
		if insight := recentInsight(items); insight != nil && len(lines) < h {
			add(*insight, 2)
		}
	}

	for i, m := range items {
		if len(lines) >= h {
			break
		}
		if m.Kind == "insight" {
			continue
		}
		if boardFirst && isBoardKind(m.Kind) {
			continue
		}
		if m.Kind == "start" && len(m.Sources) > 0 && allSourcesCovered(m.Sources, coveredAttempts) {
			continue
		}
		label := historyLabel(m)
		stamp := "+" + fmtClock(m.Time.Sub(s.Page.Run.Created))
		prefix := paint(ansiMuted, " "+stamp) + paint(label.color, " "+label.glyph+" ")
		space := w - visibleLen(prefix) - 1
		text, _ := s.milestoneText(m, sc, space)
		if visibleLen(text) > space && (h-len(lines) > len(items)-i || i == 0 && h-len(lines) >= 3 && m.Kind == "handoff") {
			for offset, part := range wrapLine(text, space, true) {
				if offset > 0 {
					lines = append(lines, paint(ansiText, strings.Repeat(" ", visibleLen(prefix))+shortPhrase(text[offset:], space)))
					break
				}
				lines = append(lines, prefix+paint(ansiText, part))
			}
		} else {
			lines = append(lines, prefix+paint(ansiText, shortPhrase(text, space)))
		}
	}
	if boardFirst {
		if insight := recentInsight(items); insight != nil && len(lines) < h {
			add(*insight, 2)
		}
	}
	return lines
}

func allSourcesCovered(sources []api.Evidence, covered map[string]bool) bool {
	for _, src := range sources {
		if src.Attempt == "" || !covered[src.Attempt] {
			return false
		}
	}
	return true
}

func formatCompactBoardLine(b api.BoardEntry, sc Scrubber, w int) string {
	label := historyLabel(api.Milestone{Kind: string(b.Kind)})
	who := sc.Text(b.From)
	if b.Track != "" && w >= 48 {
		who += "·" + sc.Text(b.Track)
	}
	// Never communicate provisional/partial validity via color alone.
	if b.Validity == model.BoardProvisional {
		who += " ~"
	} else if b.Validity == model.BoardPartial {
		who += " [partial]"
	}
	prefix := paint(label.color, " "+label.glyph+" ") + paint(ansiMuted, who+" ")
	space := max(4, w-visibleLen(prefix)-1)
	var body string
	if sc.Enabled {
		body = fmt.Sprintf("posted a %s (hidden in presentation mode)", b.Kind)
	} else {
		body = sanitizeLine(sc.Text(strings.Split(b.Body, "\n")[0]))
	}
	return prefix + paint(ansiText, shortPhrase(body, space))
}
