package tui

import (
	"fmt"
	"strings"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

// Rendering and page navigation share the visible row count. Spend spare
// height on per-agent status, never at the cost of a visible agent.
func overviewRows(s Snapshot, sc Scrubber, w, h int) (count, stride int, hardware []string) {
	rows := s.Page.Agents
	hardware = hardwareLines(s, sc, w, min(5, min(h-4, max(3, h*2/5))))
	available := h - len(hardware) - 2 // section heading and time axis
	count, stride = min(len(rows), available), 1
	if 2*len(rows)+10 <= available {
		stride = 2
	} else if count < len(rows) && available >= 7 {
		// When paging is unavoidable, reserve a short progress summary.
		count -= 4
	}
	return
}

// The timeline is the selector. Only executing agents get a live tile, so
// the grid can keep moving while the user reads a finished sibling's status.
func renderOverview(s Snapshot, sc Scrubber, l layout) []string {
	w, h := l.left, l.body
	rows := s.Page.Agents
	count, stride, hardware := overviewRows(s, sc, w, h)
	available := h - len(hardware)
	chart := timeline(s, sc, l.index, w, count, stride)
	left := make([]string, h)
	copy(left, chart)
	if free := available - len(chart); free >= 2 {
		start := len(chart)
		if free > 7 {
			start++
			free--
		}
		// Allocate strictly by terminal geometry, never by the selected row,
		// event count, or optional observations, so arrowing between running
		// and settled workers never shifts RUN PROGRESS or the selection header.
		details := 0
		if free >= 8 {
			details = min(4, free/3)
		}
		if details < free {
			copy(left[start:], progressLines(s, sc, w, free-details))
		}
		if details > 0 {
			copy(left[available-details:], selectionLinesFor(s, sc, l.index, w, details, len(l.page.tiles) > 0))
		}
	}
	copy(left[available:], hardware)

	var right []string
	if len(l.page.tiles) > 0 {
		right = renderGrid(s, sc, l)
	} else {
		// A result, check log or outstanding question stays readable after
		// the last worker exits. New work automatically restores the grid.
		right = renderInspector(s, rows[l.index], sc, l.right, h)
	}
	for i := range left {
		line := padANSI(left[i], w) + " "
		if i < len(right) {
			line += right[i]
		}
		left[i] = line
	}
	return left
}

func section(label, meta string, w int) string {
	title := paint(ansiBold+ansiCyan, " "+label)
	right := paint(ansiMuted, truncPlain(meta, w-visibleLen(title)-2)+" ")
	return bar(padANSI(title, max(1, w-visibleLen(right)))+right, w)
}

// From describes the starting tree. Includes can also name earlier
// unapplied inputs that will land together when this patch is accepted.
func (sc Scrubber) agentContext(r ui.Row, add func(color, text string)) {
	var meta []string
	if r.Stage != "" {
		meta = append(meta, "["+r.Stage+"]")
	}
	track := r.DisplayTrack
	if track == "" {
		track = r.Track
	}
	if track != "" && track != r.Stage {
		meta = append(meta, "track "+track)
	}
	if r.Role != "" {
		meta = append(meta, "role "+r.Role)
	}
	if r.LastAuthor != "" && r.LastAuthor != r.By {
		meta = append(meta, "edited by "+r.LastAuthor)
	} else if r.ProposedBy != "" {
		meta = append(meta, "proposed by "+r.ProposedBy)
	} else if by, ok := strings.CutPrefix(r.By, "lead:"); ok && by != "" {
		meta = append(meta, "by "+by)
	}
	if len(r.AppliedIn) > 0 {
		var locs []string
		for _, rc := range r.AppliedIn {
			s := rc.Checkout
			if sc.Enabled || s == "" {
				s = "checkout"
			}
			if rc.By != "" {
				s = rc.By + "@" + s
			}
			locs = append(locs, s)
		}
		meta = append(meta, "applied "+strings.Join(locs, ", "))
	}
	if r.EffectiveBase != "" {
		b := r.EffectiveBase
		if len(b) > 7 {
			b = b[:7]
		}
		meta = append(meta, "base "+b)
	}
	if len(meta) > 0 {
		add(ansiCyan, strings.Join(meta, "  ·  "))
	}
	if len(r.Includes) > 0 {
		add(ansiOrange, "Includes "+strings.Join(r.Includes, ", ")+"  ·  unapplied inputs")
	}
	if len(r.Demoted) > 0 {
		add(ansiYellow, "Demoted "+strings.Join(r.Demoted, ", ")+"  ·  mounted in /inputs")
	}
	if n := len(r.Files); n > 0 {
		names := r.Files[0].Path
		if n > 1 {
			names += ", " + r.Files[1].Path
		}
		if n > 2 {
			names += fmt.Sprintf(" +%d", n-2)
		}
		add(ansiCyan, "Published "+quantity(n, "file")+"  ·  "+names)
	}
	var deps []string
	if len(r.From) > 0 {
		deps = append(deps, "From "+strings.Join(r.From, ", "))
	}
	if len(r.Ref) > 0 {
		deps = append(deps, "Ref "+strings.Join(r.Ref, ", ")+" (read-only)")
	}
	if r.Parent != "" {
		deps = append(deps, "Parent "+r.Parent)
	}
	if len(deps) > 0 {
		add(ansiMuted, strings.Join(deps, "  ·  "))
	}
}

func selectionLines(s Snapshot, sc Scrubber, index, w, h int) []string {
	return selectionLinesFor(s, sc, index, w, h, false)
}

func selectionLinesFor(s Snapshot, sc Scrubber, index, w, h int, hasLiveTiles bool) []string {
	r := s.Page.Agents[index]
	status := statusOf(r)
	if n := len(r.Attempts); n > 1 {
		status.label += fmt.Sprintf("  #%d/%d", r.DecidingIndex()+1, n)
	}
	label := paint(ansiBold+ansiBright, " "+truncPlain(sc.Text(r.ID), w-visibleLen(status.label)-7))
	badge := paint(status.color, status.glyph+" "+status.label+" ")
	lines := []string{bar(padANSI(label, w-visibleLen(badge))+badge, w)}
	add := func(col, text string) {
		if text != "" && len(lines) < h {
			lines = append(lines, paint(col, " "+truncPlain(sc.Text(text), w-2)))
		}
	}
	st := s.stream(r)
	// When live tiles are visible beside an executing agent, omit static
	// metadata (model@node, Parent, base) already visible on the tile/tree
	// and prioritize current activity, observed edits, and live metrics.
	if hasLiveTiles && r.IsExecuting() {
		if action := rowActivity(s.Page, r, st); action != "" && action != r.Title {
			add(status.color, action)
		} else if r.Title != r.ID {
			add(ansiText, r.Title)
		}
		if r.Activity != nil && r.Activity.EditCount > 0 {
			editLine := quantity(r.Activity.EditCount, "edit")
			if len(r.Activity.EditedFiles) > 0 {
				editLine += " · " + r.Activity.EditedFiles[0]
				if len(r.Activity.EditedFiles) > 1 {
					editLine += fmt.Sprintf(" +%d", len(r.Activity.EditedFiles)-1)
				}
			}
			add(ansiCyan, editLine)
		}
		for parts := focusMetrics(r, st, s.Now); len(parts) > 0; parts = parts[:len(parts)-1] {
			if metrics := strings.Join(parts, " · "); visibleLen(metrics) <= w-2 {
				add(ansiMuted, metrics)
				break
			}
		}
		return lines
	}
	if r.Title != r.ID {
		add(ansiText, r.Title)
	}
	// On a done agent, Why describes the checks listed just below.
	checkReason := r.State == string(model.StateDone) && len(r.Checks) > 0 && (r.Why != "" || r.Attention == ui.AttnCheck)
	if !checkReason {
		if action := rowActivity(s.Page, r, st); action != r.Title {
			add(status.color, action)
		}
	}
	if !checkReason {
		sc.agentContext(r, add)
	}
	if len(r.Checks) > 0 {
		first := preferredCheck(r)
		for i := range r.Checks {
			c := r.Checks[(first+i)%len(r.Checks)]
			check, col := checkStatus(c)
			if c.Advisory {
				check += " · advisory"
			}
			add(col, fmt.Sprintf("%s  ·  %s", c.Name, check))
			if i == 0 && checkReason {
				sc.agentContext(r, add)
			}
			if len(lines) >= h-2 {
				break
			}
		}
	}
	for parts := focusMetrics(r, st, s.Now); len(parts) > 0; parts = parts[:len(parts)-1] {
		if metrics := strings.Join(parts, " · "); visibleLen(metrics) <= w-2 {
			add(ansiMuted, metrics)
			break
		}
	}
	node := ""
	if r.Node != "" {
		node = "  @" + truncPlain(sc.NodeLabel(r.Node), w/2)
	}
	if len(lines) < h {
		model := truncModelEffort(r, sc, w-visibleLen(node)-2)
		if node != "" || model != "" {
			lines = append(lines, paint(ansiPurple, " "+model)+paint(ansiMuted, node))
		}
	}
	if r.Summary != "" && r.Settled && len(lines)+1 < h {
		lines = append(lines, "")
		for _, line := range markdown(sc.Text(r.Summary), w-2, h-len(lines)) {
			lines = append(lines, " "+line)
		}
	}
	return lines
}
