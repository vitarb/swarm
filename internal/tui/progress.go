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

// progressLines reserves the leading rows for current dependencies and the
// latest observation. Earlier observations remain in the full history.
func progressLines(s Snapshot, sc Scrubber, w, h int) []string {
	if h < 2 {
		return nil
	}
	items := historyItems(s.Page, sc.Enabled)
	waits := s.Page.Waits
	meta := "h History"
	if len(waits) > 1 && w >= 38 {
		meta = fmt.Sprintf("%d waits  ·  %s", len(waits), meta)
	} else if len(waits) == 0 {
		passed, total := checkCounts(s.Page)
		score := fmt.Sprintf("%d/%s passed  ·  %s", passed, quantity(total, "check"), meta)
		if total > 0 && visibleLen(score)+16 <= w {
			meta = score
		}
	}
	lines := []string{section("RUN PROGRESS", meta, w)}
	// Wrap consequential text before shrinking the historical rows. Mark
	// a truncation even when it falls at a word boundary.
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
	// Enough room to explain the dependency and its underlying reason.
	for i, m := range waits[:min(len(waits), 2)] {
		if i != 0 && h-len(lines) < 2 {
			break
		}
		add(m, 2)
	}
	if insight := recentInsight(items); insight != nil && len(lines) < h {
		add(*insight, 6)
	}
	for i, m := range items {
		if len(lines) >= h {
			break
		}
		if m.Kind == "insight" {
			continue
		}
		label := historyLabel(m)
		stamp := "+" + fmtClock(m.Time.Sub(s.Page.Run.Created))
		prefix := paint(ansiMuted, " "+stamp) + paint(label.color, " "+label.glyph+" ")
		space := w - visibleLen(prefix) - 1
		text, _ := s.milestoneText(m, sc, space)
		if visibleLen(text) > space && (h-len(lines) > len(items)-i || i == 0 && h-len(lines) >= 3 && m.Kind == "handoff") {
			// Keep the names at the receiving end of a handoff visible.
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
	return lines
}
