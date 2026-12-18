package tui

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/ui"
)

// The Fleet cursor is independent of the run selector. Open at the selected
// agent's machine, or at the local machine when browsing runs.
func (s Snapshot) nodeIndex() int {
	if len(s.Nodes) == 0 {
		return -1
	}
	id := s.FleetID
	if id == "" && !s.Picking {
		if i := s.selectedIndex(Options{}); i >= 0 {
			id = s.Page.Agents[i].Node
		}
	}
	fallback := -1
	for i, n := range s.Nodes {
		if string(n.ID) == id {
			return i
		}
		if string(n.ID) == s.LocalNode || fallback < 0 && ui.NodeState(n) == api.NodeReady {
			fallback = i
		}
	}
	return max(0, fallback)
}

func slotRatio(busy, limit int) string {
	if limit == 0 {
		return fmt.Sprintf("%d/∞", busy)
	}
	return fmt.Sprintf("%d/%d", busy, limit)
}

func fleetUsage(t ui.SlotTotals) (string, string) {
	switch {
	case t.Online == 0:
		return "offline", ansiRed
	case t.Unlimited:
		return slotRatio(t.Busy, 0), ansiCyan
	case t.Busy+t.Free == 0:
		return "no slots", ansiYellow
	case t.Free == 0:
		return slotRatio(t.Busy, t.Busy), ansiYellow
	}
	return slotRatio(t.Busy, t.Busy+t.Free), ansiCyan
}

func freeLabel(t ui.SlotTotals) string {
	if t.Unlimited {
		return "unlimited"
	}
	return fmt.Sprintf("%d free", t.Free)
}

func fleetBadge(s Snapshot, w int) string {
	if !s.Picking {
		if len(s.Nodes) == 0 {
			return ""
		}
		label := "Host"
		if len(s.Nodes) > 1 {
			label = "Hosts"
		}
		if s.NodesStale {
			label += " · Stale"
		}
		return paint(ansiCyan, "[f] ") + paint(ansiText, label)
	}
	key := paint(ansiCyan, "[f] ") + paint(ansiText, "Fleet")
	if s.NodesStale {
		return key + paint(ansiYellow, " Stale")
	}
	if len(s.Nodes) == 0 {
		return key
	}
	t := ui.FleetSlots(s.Nodes)
	ratio, color := fleetUsage(t)
	if w >= 92 && (t.Busy+t.Free > 0 || t.Unlimited) {
		ratio += " slots"
	}
	return key + paint(ansiBold+color, " "+ratio)
}

func fleetHeader(s Snapshot, left string, w int) string {
	if len(s.Nodes) == 0 || s.NodesStale || s.missingNodes() {
		return bar(left, w)
	}
	t := ui.FleetSlots(s.Nodes)
	used, color := fleetUsage(t)
	if t.Busy+t.Free > 0 || t.Unlimited {
		used += " slots"
	}
	right := paint(ansiBold+color, used) + "  " + paint(ansiText, freeLabel(t)+" ")
	ready := fmt.Sprintf("%d/%d ready  ", t.Ready, len(s.Nodes))
	if visibleLen(left+ready+right) < w {
		right = paint(ansiMuted, ready) + right
	}
	scope := "All runs"
	if !s.Picking {
		scope = "This run · whole-host readings"
	}
	if visibleLen(left+right+scope)+3 < w {
		left += paint(ansiText, "  "+scope)
	}
	return bar(padANSI(left, max(visibleLen(left), w-visibleLen(right)))+right, w)
}

// A wide terminal compares hosts side by side. Budget the agent group
// before paging the list so the selected machine always stays visible.
func (s Snapshot) fleetSize(w, h int) (left, list, detail int, group tilePage) {
	n := s.Nodes[s.nodeIndex()]
	if !s.Picking && s.Page != nil && n.State != api.NodeOffline {
		for i, row := range s.Page.Agents {
			if row.Node == string(n.ID) && row.IsExecuting() {
				group.tiles = append(group.tiles, i)
			}
		}
	}
	if !s.Picking && len(s.Nodes) == 1 {
		// A single host needs no list or aggregate above its own meters.
		return w, 0, h, group
	}
	if w < 108 {
		return w, max(2, h/3), h, group
	}
	if len(group.tiles) > 0 && h > 10 {
		h = max(8, h-min(len(group.tiles)+2, h/3))
	}
	// Fleet totals occupy at most three rows.
	return w / 2, max(2, h-3), h, group
}

func fleetLines(s Snapshot, sc Scrubber, w, h int) []string {
	if s.NodesStale {
		return []string{paint(ansiYellow, " Stale · reconnecting to fleet…")}
	}
	if len(s.Nodes) == 0 {
		return []string{paint(ansiMuted, " No machines registered")}
	}
	left, limit, detail, group := s.fleetSize(w, h)
	var lines []string
	if limit > 0 && h >= 12 && !s.missingNodes() {
		title := "ALL HOSTS"
		if !s.Picking {
			title = "RUN HOSTS"
		}
		lines = fleetMeters(s.Nodes, title, left)
	}
	lines = append(lines, hardwareLines(s, sc, left, limit)...)
	n := s.Nodes[s.nodeIndex()]
	if left == w {
		room := h - len(lines)
		// Prefer a line for each active agent over expanding a second GPU.
		if len(group.tiles) > 0 && room > 8 {
			room = max(8, room-len(group.tiles)-1)
		}
		lines = append(lines, machineDetails(s, n, sc, w, room)...)
	} else {
		lines = columns(lines, machineDetails(s, n, sc, w-left-1, detail), left)
	}
	if len(group.tiles) > 0 && len(lines) < h {
		lines = append(lines, group.machineAgents(s, sc, string(n.ID), w, h-len(lines))...)
	}
	return lines
}

// The meters include all workloads. Only the tiles below belong to this
// run. Keep the whole group visible without adding a second paging cursor.
func (p tilePage) machineAgents(s Snapshot, sc Scrubber, node string, w, h int) []string {
	title := "THIS RUN"
	if w >= 72 {
		title += "  " + sc.Text(s.Page.Run.ID)
	}
	heading := section(title, fmt.Sprintf("%d live on %s", len(p.tiles), sc.NodeLabel(node)), w)
	p = p.arrange(0, w, h, true)
	if h > minTileHeight && w >= minTileWidth && len(p.tiles) <= p.size {
		lines := make([]string, h)
		lines[0] = heading
		p.drawTiles(s, sc, lines[1:], -1)
		return lines
	}
	lines := []string{heading}
	for _, i := range p.tiles {
		if len(lines) >= h {
			break
		}
		r := s.Page.Agents[i]
		id := truncPlain(sc.Text(r.ID), min(22, w/3))
		age := fmtShortDur(r.Elapsed(s.Now))
		meta := truncModelEffort(r, sc, min(30, w/3)) + "  " + age
		action := truncPlain(sc.Text(rowActivity(s.Page, r, s.stream(r))), w-visibleLen(id+meta)-8)
		line := paint(ansiCyan, " ● ") + paint(ansiBold+ansiBright, id) + paint(ansiText, "  "+action)
		lines = append(lines, padANSI(line, w-visibleLen(meta)-1)+paint(ansiMuted, meta))
	}
	return lines
}

// Sum physical quantities, never percentages or scheduler reservations.
// A partial sample is not a fleet total.
func fleetMeters(nodes []api.NodeView, title string, w int) []string {
	var total api.HostUsage
	var online, cpu, ram, cards int
	for _, n := range nodes {
		if n.State == api.NodeOffline {
			continue
		}
		online++
		if host := n.Host; host != nil {
			if host.CPUCores > 0 {
				cpu++
				total.CPUCores += host.CPUCores
				total.CPUUsedCores += host.CPUUsedCores
			}
			if host.MemTotalMiB > 0 {
				ram++
				total.MemTotalMiB += host.MemTotalMiB
				total.MemUsedMiB += host.MemUsedMiB
			}
			cards += len(host.GPUs)
		}
	}
	if online == 0 {
		return nil
	}
	meta := fmt.Sprintf("%d online", online)
	if cards > 0 {
		meta += " · " + quantity(cards, "GPU")
	}
	lines := []string{section(title, meta, w)}
	if cpu != online {
		total.CPUCores = 0
		lines = append(lines, paint(ansiMuted, fmt.Sprintf(" CPU %d/%d hosts reporting", cpu, online)))
	}
	if ram != online {
		total.MemTotalMiB = 0
		lines = append(lines, paint(ansiMuted, fmt.Sprintf(" RAM %d/%d hosts reporting", ram, online)))
	}
	if w >= 72 && cpu == online && ram == online {
		meters := hostLines(&total, Scrubber{}, w/2, 2)
		return append(lines, padANSI(meters[0], w/2)+meters[1])
	}
	return append(lines, hostLines(&total, Scrubber{}, w, 2)...)
}

func columns(left, right []string, width int) []string {
	for len(left) < len(right) {
		left = append(left, "")
	}
	for i, line := range right {
		left[i] = padANSI(left[i], width) + " " + line
	}
	return left
}

func reservationLine(n api.NodeView, w int) string {
	unit := "cores"
	if n.ReservedCPU == 1 {
		unit = "core"
	}
	value := fmt.Sprintf("%.1f %s   %.1f GiB", n.ReservedCPU, unit, float64(n.ReservedMiB)/1024)
	if n.LiveMiB > 0 && w >= 56 {
		value += fmt.Sprintf("   ·   %d MiB live", n.LiveMiB)
	}
	return paint(ansiMuted, " Reserved    ") + paint(ansiText, truncPlain(value, w-14))
}

// Use the selected executing Pi agent, then the first one on this host.
// Do not follow changing request counts or an old run behind the picker.
func (s Snapshot) runningModel(n api.NodeView) (api.InferenceModel, bool) {
	if s.Picking || s.Page == nil || s.NodesStale || n.State == api.NodeOffline || n.State == awaitingReading {
		return api.InferenceModel{}, false
	}
	selected, best := s.selectedIndex(Options{}), -1
	for i, r := range s.Page.Agents {
		if r.Node != string(n.ID) || r.Harness != "pi" || !r.IsExecuting() {
			continue
		}
		if best < 0 || i == selected {
			best = i
		}
		if i == selected {
			break
		}
	}
	if best < 0 {
		return api.InferenceModel{}, false
	}
	r := s.Page.Agents[best]
	return ui.PiModel(n.Inference, cmp.Or(r.ResolvedModel, r.Model)), true
}

// Outside an active Pi placement, show a resident model if possible.
func (s Snapshot) fleetModel(n api.NodeView) api.InferenceModel {
	if m, ok := s.runningModel(n); ok {
		return m
	}
	var selected api.InferenceModel
	for _, m := range n.Inference {
		switch {
		case m.State == api.ModelReady:
			selected = m
		case selected.State != api.ModelReady && (m.Summary || m.State == api.ModelLoading && !selected.Summary):
			selected = m
		}
		if selected.State == api.ModelReady && selected.Summary {
			break
		}
	}
	return selected
}

func modelLine(m api.InferenceModel, sc Scrubber, w int, detail bool) string {
	if m.Model == "" && m.State == "" {
		return ""
	}
	name := sc.Text(shortModelName(ui.Row{Agent: client.Agent{Model: m.Model}}))
	if name == "" {
		name = "Pi"
	}
	status, color := m.State, ansiMuted
	switch m.State {
	case api.ModelReady:
		status = "req unknown"
		if m.Slots > 0 {
			busy := "?"
			if m.Busy >= 0 {
				busy, color = fmt.Sprint(m.Busy), ansiCyan
			}
			status = fmt.Sprintf("%s/%d req", busy, m.Slots)
			if m.Busy >= m.Slots {
				color = ansiYellow
			}
		}
	case api.ModelLoading:
		color = ansiYellow
	case "", api.ModelUnknown:
		status = "req unknown"
	}
	if m.Queued > 0 {
		status += fmt.Sprintf(" %d queued", m.Queued)
		color = ansiYellow
	}
	prefix := ""
	if detail {
		prefix = " Pi  "
		if w >= 48 {
			prefix, status = " Requests    ", ui.InferenceStatus(m)
			if visibleLen(prefix+status)+10 > w {
				status = strings.TrimPrefix(status, "ready, ")
			}
		}
	}
	status = truncPlain(status, w-visibleLen(prefix)-5)
	space := w - visibleLen(prefix+status) - 2
	if detail {
		name = truncPlain(name, space)
	} else {
		name = fitPlain(name, space)
	}
	return paint(ansiMuted, prefix) + paint(ansiText, name) + paint(color, "  "+status)
}

func machineDetails(s Snapshot, n api.NodeView, sc Scrubber, w, h int) []string {
	width := w
	if w >= 108 && n.Host != nil && len(n.Host.GPUs) > 0 && n.State != api.NodeOffline {
		w = width / 2
	}
	name := sc.NodeLabel(string(n.ID))
	if string(n.ID) == s.LocalNode {
		name += " · local"
	}
	status, _ := nodeStatus(n)
	if n.Info.Priority != 0 {
		status += fmt.Sprintf(" · p=%d", n.Info.Priority)
	}
	if !n.LastSeen.IsZero() {
		status += " · seen " + fmtShortDur(s.Now.Sub(n.LastSeen)) + " ago"
	}
	lines := []string{section(name, status, w)}
	if n.State == api.NodeOffline || n.State == awaitingReading {
		return lines
	}
	if n.Outdated && !n.Updating {
		v := n.Info.Version
		if v == "" {
			v = "unknown"
		}
		lines = append(lines, paint(ansiYellow, " Outdated · running "+truncPlain(sc.Text(v), max(8, w-21))))
	}
	if problems := n.Info.Problems; len(problems) > 0 {
		more := ""
		if len(problems) > 1 {
			more = fmt.Sprintf(" · +%d more", len(problems)-1)
		}
		lines = append(lines, paint(ansiRed, " "+truncPlain(sc.Text(problems[0]), w-visibleLen(more)-2)+more))
	}
	var harnesses []string
	for _, name := range slices.Sorted(maps.Keys(n.Info.Harnesses)) {
		if n.Info.Harnesses[name].Ready {
			harnesses = append(harnesses, sc.Text(name))
		}
	}
	if h >= 7 {
		line := modelLine(s.fleetModel(n), sc, w, true)
		if len(harnesses) > 0 && (line == "" || h >= 10) {
			lines = append(lines, paint(ansiMuted, " Harnesses   ")+paint(ansiText, strings.Join(harnesses, "  ")))
		}
		var aliases []string
		for _, hname := range slices.Sorted(maps.Keys(n.Info.Harnesses)) {
			for _, a := range slices.Sorted(maps.Keys(n.Info.Harnesses[hname].Aliases)) {
				aliases = append(aliases, sc.Text(a))
			}
		}
		if len(aliases) > 0 && h >= 11 {
			lines = append(lines, paint(ansiMuted, " Aliases     ")+paint(ansiText, truncPlain(strings.Join(aliases, ", "), max(8, w-14))))
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	if h >= 5 || n.Host == nil {
		lines = append(lines, reservationLine(n, w))
	}
	if n.Host == nil {
		return append(lines, paint(ansiMuted, " No host readings"))
	}
	meta := ""
	if n.Host.Load1 > 0 {
		meta = fmt.Sprintf("1m load %.2f", n.Host.Load1)
	}
	if h >= 4 {
		lines = append(lines, section("WHOLE HOST", meta, w))
	}
	if w < width {
		host := *n.Host
		host.GPUs = nil
		lines = append(lines, hostLines(&host, sc, w, h-len(lines))...)
		cards := n.Host.GPUs
		gpuWidth := width - w - 1
		right := []string{section("GPUs", quantity(len(cards), "device"), gpuWidth)}
		right = append(right, hostLines(&api.HostUsage{GPUs: cards}, sc, gpuWidth, h-1)...)
		return columns(lines, right, w)
	}
	return append(lines, hostLines(n.Host, sc, w, h-len(lines))...)
}
