package tui

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

type treeGuide struct{ branch, below string }

// Build from the full tree so a sibling offscreen still keeps its rail open.
// Each level occupies two cells. Leave room for names on deep runs.
func agentTree(rows []ui.Row) []treeGuide {
	last := make(map[string]int)
	for i, r := range rows {
		if r.Parent != "" {
			last[r.Parent] = i
		}
	}
	tree := make([]treeGuide, len(rows))
	rails := make(map[string]string, len(last))
	for i, r := range rows {
		if path, ok := rails[r.Parent]; ok {
			if i == last[r.Parent] {
				tree[i] = treeGuide{path + "┗╸", path + "  "}
			} else {
				tree[i] = treeGuide{path + "┣╸", path + "┃ "}
			}
		}
		if _, ok := last[r.ID]; ok {
			path := []rune(tree[i].below)
			rails[r.ID] = string(path[max(0, len(path)-4):])
			tree[i].below = rails[r.ID] + "┃"
		}
	}
	return tree
}

func timeline(s Snapshot, sc Scrubber, idx, w, count, stride int) []string {
	rows := s.Page.Agents
	cursor, n := idx, s.outlineCount()
	if s.outline != nil {
		cursor = s.outline.cursor
	}
	start := windowStart(cursor, n, count)
	meta := quantity(len(rows), "agent")
	if s.outline != nil {
		meta = fmt.Sprintf("%d–%d of %d rows", start+1, start+count, n)
	} else if count < len(rows) {
		meta = fmt.Sprintf("%d–%d of %d agents", start+1, start+count, len(rows))
	}
	// The window owns dependency lines. Count links to hidden rows in
	// the header so a jump remains discoverable when a group is folded.
	index := s.index
	if index != nil && len(s.Page.Groups) > 0 && s.currentHeading() == nil {
		visible := make(map[string]bool, count)
		for i := start; i < start+count; i++ {
			a := i
			if s.outline != nil {
				e := s.outline.rows[i]
				if e.group != nil {
					continue
				}
				a = e.agent
			}
			visible[rows[a].ID] = true
		}
		hidden := func(ids []string) int {
			n := 0
			for _, id := range ids {
				if !visible[id] {
					n++
				}
			}
			return n
		}
		id := rows[idx].ID
		in, out := hidden(index.inputs[id]), hidden(index.outputs[id])
		if in+out > 0 {
			meta = fmt.Sprintf("←%d →%d · %d–%d/%d", in, out, start+1, start+count, n)
		}
	}
	out := []string{section("TIMELINE", meta, w)}
	stateW := 0
	if stride == 1 && w >= 50 {
		stateW = min(13, w-40)
	}
	nameW := max(16, min(26, (w-stateW)/3))
	// Reserve columns by geometry alone. A new usage report or patch
	// must not move the time axis or its dependency junctions.
	timeW, tokenW := 8, 0
	if stride == 2 {
		timeW = 10
	}
	if w-nameW-stateW-timeW >= 24 {
		tokenW = 8
	}
	scale := runScale(s, w-nameW-stateW-timeW-tokenW)
	heading := fitPlain(" AGENT", nameW) + fitPlain("STATE", stateW) + scale.labels()
	out = append(out, paint(ansiMuted, heading+timelineCell("TOKENS", tokenW)+timelineCell("TIME", timeW)))
	var tree []treeGuide
	if s.index != nil {
		tree = s.index.guides
	} else {
		tree = agentTree(rows)
	}
	var window []ui.Row
	if s.outline != nil {
		window = make([]ui.Row, count)
		onlyGroups := true
		for j, e := range s.outline.rows[start : start+count] {
			if e.group == nil {
				window[j] = rows[e.agent]
				onlyGroups = false
			}
		}
		if onlyGroups {
			legend := "SETTLED ●LIVE !ACT ×FAIL"
			out[1] = paint(ansiMuted, fitPlain(" GROUP", w-visibleLen(legend)-1)+legend)
		}
	} else {
		window = rows[start : start+count]
	}
	plot := scale.draw(window, 0, count, stride)
	for j, r := range window {
		i := start + j
		selected := i == cursor
		y := j * stride
		if s.outline != nil {
			e := s.outline.rows[i]
			if e.group != nil {
				out = append(out, groupLine(e, sc, w, selected))
				if stride == 2 {
					ratio := float64(e.group.Settled) / float64(max(1, e.group.Total))
					out = append(out, "   "+gauge(ratio, w-10, ansiGreen)+paint(ansiMuted, fmt.Sprintf(" %4.0f%%", ratio*100)))
				}
				continue
			}
			i = e.agent
		}
		status := statusOf(r)
		if r.IsExecuting() && r.Activity != nil {
			switch r.Activity.Phase {
			case "thinking":
				status.label = "Thinking"
			case "writing":
				status.label = "Writing"
			case "preparing":
				status.label = "Preparing"
			case "tool":
				status.label = "Using tool"
			}
		}
		number := " "
		if i < 9 {
			number = fmt.Sprint(1 + i)
		}
		key, col := paint(ansiMuted, " "+number+" "), ansiText
		if selected {
			key, col = paint(ansiBold+ansiCyan, "›"+number+" "), ansiBold+ansiBright
		}
		prefix := key + paint(ansiBlue, tree[i].branch) + paint(status.color, status.glyph+" ")
		offset := visibleLen(prefix)
		label := sc.Text(r.ID)
		if stride == 1 {
			// Prioritize anomaly badges (?1, !2, ↺2) ahead of unblock hints on stride=1.
			if badge, _ := rowAnomalyBadge(r); badge != "" {
				if visibleLen(status.label+" "+badge) < stateW {
					status.label += " " + badge
				} else if visibleLen(label+" "+badge) < nameW-offset {
					label += " " + badge
				}
			} else if r.Unblocks > 0 {
				hint := fmt.Sprintf("→%d", r.Unblocks)
				if visibleLen(status.label+" "+hint) < stateW {
					status.label += " " + hint
				} else if visibleLen(label+hint) < nameW-offset {
					label += hint
				}
			}
		}
		name := prefix + paint(col, fitPlain(label, nameW-offset-1)) + " "
		if stateW > 0 {
			name += paint(status.color, fitPlain(status.label, stateW-1)+" ")
		}

		tokens := reportedTokens(r.Tokens, r.TokenReported, r.TokenPartial)
		line := name + plot[y] + paint(ansiMuted, timelineCell(tokens, tokenW)+timelineCell(elapsedLabel(r, s.Now), timeW))
		if selected {
			line = background(ansiBgBadge, line, w)
		}
		out = append(out, line)
		if stride == 2 {
			guide := paint(ansiBlue, fitPlain("   "+tree[i].below, offset))
			subW := max(0, nameW-offset-1)
			subLabel := paint(status.color, fitPlain(status.label, subW))
			if badge, bcol := rowAnomalyBadge(r); badge != "" {
				need := visibleLen(status.label) + 1 + visibleLen(badge)
				if need <= subW {
					pad := strings.Repeat(" ", subW-need)
					subLabel = paint(status.color, status.label) + " " + paint(bcol, badge) + pad
				}
			}
			line = guide + subLabel + " " + plot[y+1]
			detail, color := "", ansiMuted
			if p := r.Patch; p != nil {
				detail = fmt.Sprintf("+%d −%d", p.Insertions, p.Deletions)
				if visibleLen(detail) >= timeW+tokenW || p.Insertions+p.Deletions == 0 {
					detail = quantity(p.Files, "file")
				}
			} else if r.Unblocks > 0 {
				color = ansiCyan
				detail = fmt.Sprintf("Unblocks %d", r.Unblocks)
				if len(detail) >= timeW+tokenW {
					detail = fmt.Sprintf("→ %d next", r.Unblocks)
				}
			} else if tokenW == 0 && (r.Tokens > 0 || r.TokenReported) {
				detail = tokens + " tok"
				if len(detail) >= timeW {
					detail = tokens
				}
			}
			line += paint(color, timelineCell(detail, timeW+tokenW))
			if selected {
				line = background(ansiBgBadge, line, w)
			}
			out = append(out, line)
		}
	}
	return out
}

func groupLine(e outlineRow, sc Scrubber, w int, selected bool) string {
	g := e.group
	marker := " "
	if selected {
		marker = "›"
	}
	fold := "▸"
	if e.open {
		fold = "▾"
	}
	prefix := paint(ansiBold+ansiCyan, marker+strings.Repeat(" ", min(e.depth, 3)*2)+fold+" ")
	meta := paint(ansiText, fmt.Sprintf(" %d/%d", g.Settled, g.Total))
	if g.Executing > 0 {
		meta += paint(ansiCyan, fmt.Sprintf(" ●%d", g.Executing))
	}
	if g.Attention > 0 {
		meta += paint(ansiYellow, fmt.Sprintf(" !%d", g.Attention))
	}
	if g.Failed > 0 {
		meta += paint(ansiRed, fmt.Sprintf(" ×%d", g.Failed))
	}
	line := prefix + paint(ansiBold+ansiBright, fitPlain(sc.Text(g.Label), max(4, w-visibleLen(prefix+meta)-1))) + meta
	if selected {
		line = background(ansiBgBadge, line, w)
	}
	return line
}

func rowAnomalyBadge(r ui.Row) (string, string) {
	if len(r.Questions) > 0 {
		return fmt.Sprintf("?%d", len(r.Questions)), ansiBlue
	}
	if r.ToolErrors > 0 {
		return fmt.Sprintf("!%d", r.ToolErrors), ansiRed
	}
	if len(r.Attempts) > 1 {
		return fmt.Sprintf("↺%d", len(r.Attempts)), ansiYellow
	}
	return "", ""
}

func phaseColor(phase string) string {
	switch phase {
	case "preparing":
		return ansiMuted
	case "thinking":
		return ansiPurple
	case "tool":
		return ansiCyan
	case "writing":
		return ansiGreen
	case "waiting":
		return ansiBlue
	default:
		return ""
	}
}

func timelineCell(text string, width int) string {
	if width == 0 {
		return ""
	}
	text = truncPlain(text, width-1)
	return strings.Repeat(" ", width-visibleLen(text)-1) + text + " "
}

// All bars share the run's time axis, including offscreen agents. A closed
// or fully settled run freezes on its last known timestamp.
type timeScale struct {
	start, end time.Time
	width      int
}

func runScale(s Snapshot, w int) timeScale {
	if s.index != nil {
		t := s.index.bounds
		t.width = w
		if s.index.active && s.Now.After(t.end) {
			t.end = s.Now
		}
		if t.start.IsZero() {
			t.start = t.end
		}
		return t
	}
	start, end := s.Page.Run.Created, s.Page.Run.Closed
	active := false
	for _, row := range s.Page.Agents {
		active = active || IsActive(row)
		if row.Created.After(end) {
			end = row.Created
		}
		for _, a := range row.Attempts {
			for _, v := range []time.Time{a.Created, a.Placed, a.Started, a.LostAt, a.Finished} {
				if v.IsZero() {
					continue
				}
				if start.IsZero() || v.Before(start) {
					start = v
				}
				if v.After(end) {
					end = v
				}
			}
		}
		for _, c := range row.Checks {
			for _, v := range []time.Time{c.Started, c.LostAt, c.Finished} {
				if v.IsZero() {
					continue
				}
				if start.IsZero() || v.Before(start) {
					start = v
				}
				if v.After(end) {
					end = v
				}
			}
		}
		if row.Cancelled.After(end) {
			end = row.Cancelled
		}
	}
	if active && s.Page.Run.Closed.IsZero() && s.Now.After(end) {
		end = s.Now
	}
	if start.IsZero() {
		start = end
	}
	if end.Before(start) {
		end = start
	}
	return timeScale{start: start, end: end, width: w}
}

func (t timeScale) x(at time.Time) int {
	if !at.After(t.start) || !t.end.After(t.start) {
		return 0
	}
	if !at.Before(t.end) {
		return t.width - 1
	}
	return int(float64(at.Sub(t.start))/float64(t.end.Sub(t.start))*float64(t.width-1) + 0.5)
}

func (t timeScale) labels() string {
	end := fmtClock(t.end.Sub(t.start))
	line := "0"
	if t.width >= 24 {
		middle := fmtClock(t.end.Sub(t.start) / 2)
		line = fitPlain(line, (t.width-len(middle))/2) + middle
	}
	return fitPlain(line, t.width-len(end)) + end
}

func elapsedLabel(r ui.Row, now time.Time) string {
	switch r.State {
	case string(model.StatePending):
		// A declaration can predate its dependencies. Only time the
		// current unplaced attempt, including after a retry.
		a := r.DecidingBar()
		if !a.Created.IsZero() && a.Placed.IsZero() && !now.Before(a.Created) {
			return "Q" + fmtShortDur(now.Sub(a.Created))
		}
		return "—"
	case string(model.StatePlaced):
		a := r.DecidingBar()
		if !a.Placed.IsZero() && a.Started.IsZero() && !now.Before(a.Placed) {
			return "S" + fmtShortDur(now.Sub(a.Placed))
		}
	}
	if d := r.Elapsed(now); d > 0 {
		return fmtShortDur(d)
	}
	return "—"
}

// The name tree shows delegation. Solid links carry code, dashed links
// indicate read-only references. A shared segment keeps the code style.
type plotCell struct {
	glyph              rune
	color              string
	links              uint8 // handoffs
	span               uint8 // horizontal connections within this attempt
	arrival, departure bool
	refOnly            bool
}

const (
	up = 1 << iota
	right
	down
	left
)

var junction = []rune(" ╵╶╰╷│╭├╴╯─┴╮┤┬┼")

func (c *plotCell) link(direction uint8, ref bool) {
	c.refOnly = ref && (c.links == 0 || c.refOnly)
	c.links |= direction
}

func connectBars(canvas [][]plotCell, x, source, target, y int, ref bool) {
	canvas[source][x].departure = true
	// Tree order can place a child's input below the child.
	top, bottom := min(source, y), max(source, y)
	canvas[top][x].link(down, ref)
	for line := top + 1; line < bottom; line++ {
		canvas[line][x].link(up|down, ref)
	}
	canvas[bottom][x].link(up, ref)
	for ; x < target; x++ {
		canvas[y][x].link(right, ref)
		canvas[y][x+1].link(left, ref)
	}
	canvas[y][target].arrival = true
}

func (t timeScale) draw(rows []ui.Row, start, count, stride int) []string {
	canvas := make([][]plotCell, count*stride)
	for i := range canvas {
		canvas[i] = make([]plotCell, t.width)
	}
	visible := rows[start : start+count]
	index := make(map[string]int, count)
	for i, r := range visible {
		index[r.ID] = i
		t.attempts(canvas[i*stride], r)
	}
	for i, r := range visible {
		if len(r.Attempts) == 0 {
			continue
		}
		a := r.Attempts[0]
		begin := cmp.Or(a.Started, a.Placed, a.Created)
		link := func(deps []string, ref bool) {
			for _, id := range deps {
				parent, ok := index[id]
				if !ok || parent == i {
					continue
				}
				when := visible[parent].DecidingBar().Finished
				if when.IsZero() || begin.Before(when) {
					continue
				}
				connectBars(canvas, t.x(when), parent*stride, t.x(begin), i*stride, ref)
			}
		}
		link(r.From, false)
		link(r.Ref, true)
	}

	out := make([]string, len(canvas))
	for y, row := range canvas {
		var b strings.Builder
		previous := ""
		for x, cell := range row {
			guide := x == 0 || x == t.width-1 || t.width >= 24 && x == t.width/2
			glyph, color := cell.style(guide)
			if x > 0 && row[x-1].arrival && row[x-1].links != left && glyph == '━' {
				// The target cell itself carries the turn on a vertical arrival.
				glyph = '▶'
				if row[x-1].refOnly {
					glyph = '◇'
				}
			}
			if color != previous {
				// Stop a span's background at its true end. On a selected
				// row background() restores the highlight after each reset.
				if previous != "" {
					b.WriteString(ansiReset)
				}
				b.WriteString(color)
				previous = color
			}
			b.WriteRune(glyph)
		}
		out[y] = b.String() + ansiReset
	}
	return out
}

// Give the entire execution interval a continuous band of color. Handoffs
// use the thin line set so crossings stay distinct, even in a one-row chart.
func (c plotCell) style(guide bool) (rune, string) {
	if c.glyph == 0 || c.glyph == '┄' {
		switch {
		case c.glyph == '┄' && c.links&(up|down) == 0:
			return '┄', c.color
		case c.refOnly:
			switch c.links {
			case left | right:
				return '┈', ansiPurple
			case up | down:
				return '┆', ansiPurple
			}
			return junction[c.links], ansiPurple
		case c.links != 0:
			return junction[c.links], ansiText
		case guide:
			return '┊', ansiBorder
		default:
			return ' ', ""
		}
	}
	style := spanBackground(c.color) + c.color
	switch {
	case c.glyph == '×':
		return '×', spanBackground(c.color) + ansiRed
	case c.glyph == '●':
		return '●', style
	case c.arrival && c.links == left:
		if c.refOnly {
			return '◇', style
		}
		return '▶', style
	case c.links == up|down && !c.arrival && !c.departure:
		// A passing wire may share a column with an unrelated end cap.
		return '┿', style
	case c.links != 0:
		branches := c.links | c.span
		if branches == up|down|left|right {
			return '┿', style
		}
		if branches&(left|right) == 0 {
			if c.arrival {
				branches |= right
			} else {
				branches |= left
			}
		}
		return junction[branches], style
	case c.span == 0:
		return '◆', style
	case c.span == left:
		return '╸', style
	case c.span == right:
		return '╺', style
	default:
		return '━', style
	}
}

func spanBackground(color string) string {
	switch color {
	case ansiGreen:
		return "\x1b[48;2;53;79;55m"
	case ansiCyan, ansiBlue:
		return "\x1b[48;2;39;80;111m"
	case ansiRed:
		return "\x1b[48;2;98;49;71m"
	case ansiYellow:
		return "\x1b[48;2;91;70;48m"
	case ansiPurple:
		return "\x1b[48;2;72;57;103m"
	default:
		return "\x1b[48;2;52;60;84m"
	}
}

func (t timeScale) attempts(line []plotCell, r ui.Row) {
	deciding := r.DecidingIndex()
	if deciding < 0 {
		return
	}
	// A lost worker can win after a retry started. Paint the winner last
	// so a later attempt cannot overwrite its bar or outgoing handoff.
	for i, a := range r.Attempts {
		if i != deciding {
			t.attempt(line, a, cmp.Or(a.LostAt, a.Finished, r.Cancelled), ansiRed, false)
		}
	}
	a := r.Attempts[deciding]
	end := cmp.Or(a.Finished, a.LostAt, r.Cancelled)
	live := end.IsZero() && r.IsExecuting()
	if end.IsZero() && IsActive(r) {
		end = t.end
	}
	t.attempt(line, a, end, statusOf(r).color, live)
	// Mark the loss itself, even if it shares a time bucket with a retry.
	for _, a := range r.Attempts {
		if a.Lost && !a.LostAt.IsZero() {
			line[t.x(a.LostAt)].glyph = '×'
		}
	}
}

func (t timeScale) attempt(line []plotCell, a ui.Bar, end time.Time, color string, live bool) {
	begin := cmp.Or(a.Started, a.Placed, a.Created)
	if begin.IsZero() {
		return
	}
	first, last := t.x(begin), t.x(cmp.Or(end, begin))
	usePhases := len(a.Phases) > 0 && (a.Outcome == "" || a.Outcome == string(model.OutcomeDone)) && !a.Lost && !a.Reconnecting
	var phaseCol []string
	if usePhases {
		phaseCol = make([]string, t.width)
		barEnd := cmp.Or(end, t.end)
		for _, ph := range a.Phases {
			pc := phaseColor(ph.Phase)
			if pc == "" || ph.Start.IsZero() {
				continue
			}
			pEnd := cmp.Or(ph.End, barEnd)
			if pEnd.Before(ph.Start) {
				continue
			}
			px0, px1 := max(first, t.x(ph.Start)), min(last, t.x(pEnd))
			for x := px0; x <= px1; x++ {
				phaseCol[x] = pc
			}
		}
	}
	for x := t.x(cmp.Or(a.Created, a.Placed, begin)); x <= last; x++ {
		c := color
		if usePhases && x >= first && phaseCol[x] != "" {
			c = phaseCol[x]
		}
		cell := plotCell{glyph: '━', color: c}
		if a.Started.IsZero() || x < first {
			cell.glyph = '┄'
		} else {
			if x > first {
				cell.span |= left
			}
			if x < last {
				cell.span |= right
			}
		}
		if x == last && live {
			cell.glyph = '●'
		}
		line[x] = cell
	}
}
