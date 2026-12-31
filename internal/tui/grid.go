package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/ui"
)

// renderGrid gets the body after the run header, attention and footer have
// been accounted for. Each pane contributes exactly its width to each line.
func renderGrid(snap Snapshot, sc Scrubber, l layout) []string {
	w, h, page := l.right, l.body, l.page
	if w <= 0 || h <= 0 {
		return nil
	}
	out := make([]string, h)
	rows := snap.Page.Agents
	tiles := page.visible()
	top := 0
	if l.left > 0 {
		info := page.span()
		if info == "" {
			info = fmt.Sprintf("%d live", len(tiles))
		}
		out[0] = section("LIVE AGENTS", info, w)
		top = 1
	} else if h > 1 && (len(page.ribbon) > 0 || len(tiles) < len(page.tiles)) {
		out[0] = renderRibbon(rows, page, sc, w)
		top = 1
	}
	page.drawTiles(snap, sc, out[top:], l.index)
	return out
}

func (page tilePage) drawTiles(snap Snapshot, sc Scrubber, out []string, selected int) {
	tiles := page.visible()
	multiNode := !snap.Fleet && len(collectNodeNames(snap)) > 1
	for i, rect := range page.rects {
		idx := tiles[i]
		r := snap.Page.Agents[idx]
		number := idx
		if snap.Fleet {
			number = -1 // the Fleet cursor selects machines, not agents
		}
		pane := renderAgentTile(r, snap.stream(r), sc, number, idx == selected, multiNode, rect.W, rect.H, snap.Now)
		for j, line := range pane {
			out[rect.Y+j] += line
		}
	}
}

func (page tilePage) span() string {
	tiles := page.visible()
	if len(tiles) >= len(page.tiles) {
		return ""
	}
	span := fmt.Sprint(page.first + 1)
	if len(tiles) > 1 {
		span += fmt.Sprintf("–%d", page.first+len(tiles))
	}
	return fmt.Sprintf("← %s of %d →", span, len(page.tiles))
}

func renderRibbon(rows []ui.Row, page tilePage, sc Scrubber, w int) string {
	line := " "
	if span := page.span(); span != "" {
		line += paint(ansiCyan, span+"  ")
	}
	for i, idx := range page.ribbon {
		r := rows[idx]
		status := statusOf(r)
		id := truncPlain(sc.Text(r.ID), 16)
		item := paint(status.color, status.glyph+" "+id+" "+status.label) + "  "
		remaining := len(page.ribbon) - i
		budget := w - visibleLen(line)
		if remaining > 1 {
			budget -= len(fmt.Sprintf("+%d", remaining-1))
		}
		if visibleLen(item) > budget {
			line += paint(ansiMuted, fmt.Sprintf("+%d", remaining))
			break
		}
		line += item
	}
	return padANSI(line, w)
}

func renderAgentTile(r ui.Row, st *AgentStream, sc Scrubber, idx int, selected, multiNode bool, w, h int, now time.Time) []string {
	out := make([]string, h)
	edge, label, marker := ansiBorder, ansiMuted, " "
	if selected {
		edge, label, marker = ansiCyan, ansiCyan, "›"
	}
	if idx >= 0 && idx < 9 {
		marker += fmt.Sprintf("[%d]", idx+1)
	}
	if w < 12 || h < 3 {
		out[0] = paint(ansiText, fitPlain(sc.Text(r.ID+" "+r.Title), w))
		copy(out[1:], renderActivityLines(r, st, sc, w, h-1))
		for i := 1; i < h; i++ {
			out[i] = padANSI(out[i], w)
		}
		return out
	}
	inner := w - 2
	title := paint(label, marker) + paint(ansiBold+ansiBright, " "+truncPlain(sc.Text(r.ID), inner-visibleLen(marker)-2))
	if r.Title != "" && r.Title != r.ID {
		if room := inner - visibleLen(title) - 3; room >= 4 {
			title += paint(ansiMuted, "  "+truncPlain(sc.Text(r.Title), room))
		}
	}
	out[0] = paint(edge, "╭") + title + paint(edge, " "+strings.Repeat("─", inner-visibleLen(title)-1)+"╮")

	bodyH := h - 2
	body := make([]string, bodyH)
	codeRows := 0
	if st != nil && len(st.LatestCode) > 0 && bodyH >= 3 {
		codeRows = copy(body, tileCode(st, sc, inner, bodyH-max(1, min(5, bodyH/4))))
	}
	activity := renderActivityLines(r, st, sc, inner, bodyH-codeRows)
	// Keep the current action in a fixed place even before the first edit.
	// The user can scan across the tile bottoms as older events scroll.
	start := 0
	if codeRows > 0 {
		start = bodyH - len(activity)
	}
	copy(body[start:], activity[:len(activity)-1])
	current := activity[len(activity)-1]
	if selected {
		body[bodyH-1] = background(ansiBgBadge, current, inner)
	} else {
		body[bodyH-1] = bar(current, inner)
	}
	side := paint(edge, "│")
	for j, line := range body {
		out[j+1] = side + padANSI(line, inner) + side
	}
	out[h-1] = paint(edge, "╰") + tileMeta(r, st, sc, multiNode, inner, now) + paint(edge, "╯")
	return out
}

// Keep model:effort and placement readable even in two-column layouts.
// Add live metrics only while each whole field fits.
func tileMeta(r ui.Row, st *AgentStream, sc Scrubber, multiNode bool, w int, now time.Time) string {
	left := ""
	if multiNode && r.Node != "" {
		left = paint(ansiMuted, " @"+truncPlain(sc.NodeLabel(r.Node), min(18, w/3)))
	}
	if m := truncModelEffort(r, sc, min(w-visibleLen(left)-2, 36)); m != "" {
		left = paint(ansiPurple, " "+m) + left
	}
	var right string
	add := func(part string) {
		if visibleLen(left)+visibleLen(right)+len(part)+3 <= w {
			right += part + "  "
		}
	}
	if d := r.Elapsed(now); d > 0 {
		add(fmtShortDur(d))
	}
	if r.Activity != nil && r.Activity.Quiet >= 5 {
		add(fmtShortDur(time.Duration(r.Activity.Quiet)*time.Second) + " quiet")
	}
	if r.Activity != nil && r.Activity.EditCount > 0 {
		add(quantity(r.Activity.EditCount, "edit"))
	}
	tools := r.ToolCalls
	if st != nil {
		tools = max(tools, st.ToolCalls)
	}
	if tools > 0 {
		add(quantity(tools, "tool"))
	}
	if r.Tokens > 0 || r.TokenReported {
		add(reportedTokens(r.Tokens, r.TokenReported, r.TokenPartial) + " tok")
	}
	return padANSI(left, w-visibleLen(right)) + paint(ansiMuted, right)
}

// Read just the visible tail, suppressing a repeated activity line when
// telemetry and the stream both report the current tool.
func renderActivityLines(r ui.Row, st *AgentStream, sc Scrubber, w, h int) []string {
	if h <= 0 {
		return nil
	}
	type entry struct{ lead, detail, text string }
	var entries []entry
	last := ""
	add := func(prefix, color, summary string) {
		if len(entries) >= h || summary == "" || (summary == last && color != ansiRed) {
			return
		}
		last = summary
		detail := ansiMuted
		if len(entries) == 0 {
			detail = ansiBright
		}
		if tool, args, ok := strings.Cut(summary, ": "); ok && color != ansiRed {
			switch tool {
			case "read", "edit", "write", "grep", "find", "ls":
				prefix = tool
				summary = strings.TrimPrefix(args, "/workspace/")
			case "bash", "shell":
				prefix = "$"
				summary = strings.TrimPrefix(args, "cd /workspace && ")
			}
		}
		lead := paint(color, " "+prefix+" ")
		entries = append(entries, entry{lead, detail, sc.Text(summary)})
	}
	if IsActive(r) && r.Activity != nil {
		if r.Activity.Doing != "" {
			add("▸", ansiCyan, r.Activity.Doing)
		} else if r.Activity.Phase != "" {
			add("⋯", ansiMuted, r.Activity.Phase)
		}
	}
	if st != nil {
		if st.errText != "" {
			add("!", ansiRed, "Log refresh failed")
		}
		for _, ev := range slices.Backward(st.Events) {
			if len(entries) >= h {
				break
			}
			if ev.Summary == "" {
				ev.Summary = ev.Tool
			}
			switch {
			case ev.Error || ev.Kind == "error":
				add("✗", ansiRed, ev.Summary)
			case ev.Kind == "message":
				add("◆", ansiPurple, ev.Summary)
			case ev.Kind == "result":
				add("✓", ansiGreen, ev.Summary)
			case ev.Kind == "init":
				add("●", ansiMuted, ev.Summary)
			case ev.Kind == "tool_start":
				col := ansiBlue
				if ev.Tool == "write" || ev.Tool == "edit" {
					col = ansiGreen
				}
				add("▸", col, ev.Summary)
			}
		}
	}
	if len(entries) == 0 {
		if r.Why != "" {
			add("⋯", ansiMuted, r.Why)
		} else {
			add("⋯", ansiMuted, "Waiting for output")
		}
	}
	// Reserve one row for every visible event and use extra rows to
	// wrap recent commands and messages. The current action stays last.
	spare := h - len(entries)
	out := make([]string, 0, h)
	for i, e := range entries {
		width := w - visibleLen(e.lead) - 1
		if i > 0 && spare > 0 && width > 8 && visibleLen(e.text) > width {
			parts := wrapProseFit(e.text, width, min(spare, 4)+1)
			if extra := len(parts) - 1; extra >= 0 {
				indent := strings.Repeat(" ", visibleLen(e.lead))
				for j := extra; j > 0; j-- {
					out = append(out, indent+paint(e.detail, parts[j]))
				}
				e.text = parts[0]
				spare -= extra
			}
		}
		out = append(out, e.lead+paint(e.detail, truncPlain(e.text, width)))
	}
	slices.Reverse(out)
	return out
}

// Short edits often contain just one replacement line. Give the preceding
// snippet its own label, since its file or position may be different.
func tileCode(st *AgentStream, sc Scrubber, w, h int) []string {
	var out []string
	if room := h - len(st.LatestCode) - 1; room >= 5 {
		if path, lines := st.earlierEdit(); len(lines) > 0 {
			out = snippet("Earlier", path, lines, sc, w, room)
		}
	}
	return append(out, snippet("Latest", st.LatestFile, st.LatestCode, sc, w, h-len(out))...)
}

func snippet(label, file string, code []string, sc Scrubber, w, h int) []string {
	title := paint(ansiBold+ansiBlue, " "+fitPlain(sc.Text(file), w-len(label)-3))
	title += paint(ansiMuted, " "+label)
	out := []string{bar(title, w)}
	if text, ok := markdownFile(file, code); ok {
		lines := markdown(sc.Text(text), w-2, h-1)
		for _, line := range lines {
			out = append(out, " "+line)
		}
		return out
	}
	// These are excerpts without line offsets. Drop the common indent,
	// never show fabricated line numbers, and preserve relative indentation.
	lines := code[max(0, len(code)-h+1):]
	for len(lines) > 1 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	indent := w
	for _, line := range lines {
		if trimmed := strings.TrimLeft(line, " "); trimmed != "" {
			indent = min(indent, len(line)-len(trimmed))
		}
	}
	for _, line := range lines {
		out = append(out, " "+highlightCode(sc.Text(line[min(indent, len(line)):]), w-2))
	}
	return out
}
