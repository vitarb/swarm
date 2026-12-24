package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/ui"
)

func nodeStatus(n api.NodeView) (string, string) {
	used := ui.BusySlots(n)
	slots := slotRatio(used, n.Info.MaxTasks) + " slots"
	if n.Info.MaxTasks == 0 {
		slots = fmt.Sprintf("%d/unlimited slots", used)
	}
	if n.Waiting > 0 {
		slots += fmt.Sprintf(" · %d waiting", n.Waiting)
	}
	switch state := ui.NodeState(n); state {
	case awaitingReading:
		return state, ansiMuted
	case api.NodeOffline:
		return state, ansiRed
	case api.NodeDraining, "updating":
		return state + " · " + slots, ansiYellow
	case "unhealthy":
		return state + " · " + slots, ansiRed
	}
	if n.Info.MaxTasks > 0 && used >= n.Info.MaxTasks {
		return slots, ansiYellow
	}
	return slots, ansiCyan
}

// Keep the timeline and its paging stable through handoffs and late
// readings. Seven rows fit two machines with two GPUs each.
func hardwareLines(s Snapshot, sc Scrubber, w, h int) []string {
	if h <= 0 || len(s.Nodes) == 0 {
		return nil
	}
	if !s.Fleet {
		h = min(h, 7)
	}
	nodes := s.Nodes
	idx := s.nodeIndex()
	count := min(len(nodes), max(1, h-1))
	start := windowStart(idx, len(nodes), count)
	cards := max(0, (h-1)/count-1)
	title, meta := "MACHINES", quantity(len(nodes), "node")
	t := ui.FleetSlots(nodes)
	if !s.Fleet {
		title = "HARDWARE"
		if s.NodesStale {
			lines := make([]string, h)
			lines[0] = section(title, "Stale · reconnecting", w)
			return lines
		}
		if cards == 0 {
			gpus := 0
			for _, n := range nodes {
				if n.State != api.NodeOffline && n.Host != nil {
					gpus += len(n.Host.GPUs)
				}
			}
			if gpus > 0 {
				meta = quantity(gpus, "GPU")
			}
		}
		if t.Waiting == 0 && !s.missingNodes() {
			meta += " · " + freeLabel(t) + " slot"
			if t.Unlimited || t.Free != 1 {
				meta += "s"
			}
		}
	}
	if t.Waiting > 0 {
		meta += fmt.Sprintf(" · %d waiting", t.Waiting)
	}
	if count < len(nodes) {
		meta = fmt.Sprintf("%d of %d", idx+1, len(nodes))
		if count > 1 {
			meta = fmt.Sprintf("%d–%d of %d", start+1, start+count, len(nodes))
		}
	}
	lines := []string{section(title, meta, w)}
	if !s.Fleet && w >= 35 {
		// Keep every meter and the timeline in place as readings arrive.
		// The @ marker identifies the host whose Pi requests we display.
		if m, ok := s.runningModel(nodes[idx]); ok {
			label := paint(ansiBold+ansiCyan, " "+title)
			// Leave the same room for the queue whether idle or saturated.
			if visibleLen(label+meta)+29 <= w {
				label += paint(ansiMuted, "  "+meta)
			}
			reading := modelLine(m, sc, w-visibleLen(label)-3, false)
			lines[0] = bar(label+"  "+reading+" ", w)
		}
	}
	if h <= 1 {
		return lines
	}
	for i := start; i < start+count; i++ {
		n := nodes[i]
		marker, col := "  ", ansiText
		if i == idx {
			marker, col = " @", ansiBold+ansiCyan
			if s.Fleet {
				marker, col = "› ", ansiBold+ansiBright
			}
		}
		if !s.Fleet && len(nodes) == 1 && h >= 6 && n.Host != nil && n.State != api.NodeOffline {
			// A single host has room for CPU and RAM meters in place of
			// the inline percentages needed when comparing hosts.
			host := n.Host
			n.Host = nil
			lines = append(lines, machineRow(n, sc, w, marker, col))
			lines = append(lines, hostLines(host, sc, w, h-2)...)
			if len(lines) < h {
				lines = append(lines, reservationLine(n, w))
			}
			break
		}
		row := machineRow(n, sc, w, marker, col)
		if s.Fleet && i == idx {
			row = background(ansiBgBadge, row, w)
		}
		lines = append(lines, row)
		var gpus []api.GPUUsage
		if n.State != api.NodeOffline && n.Host != nil {
			gpus = n.Host.GPUs
		}
		for j, g := range gpus[:min(cards, len(gpus))] {
			more := 0
			if j+1 == cards {
				more = len(gpus) - cards
			}
			lines = append(lines, compactGPU(g, sc, w, more))
		}
		if !s.Fleet {
			for j := len(gpus); j < cards; j++ {
				lines = append(lines, "")
			}
		}
	}
	for !s.Fleet && len(lines) < h {
		lines = append(lines, "")
	}
	return lines
}

func slotPips(n api.NodeView) (string, int) {
	if n.State == api.NodeOffline || ui.NodeState(n) == awaitingReading {
		return "", 0
	}
	cap := n.Info.MaxTasks
	if cap <= 0 || cap > 8 {
		return "", 0
	}
	busy := min(cap, max(0, ui.BusySlots(n)))
	fillCol := ansiCyan
	switch ui.NodeState(n) {
	case api.NodeDraining, "updating":
		fillCol = ansiYellow
	case "unhealthy":
		fillCol = ansiRed
	default:
		if busy >= cap {
			fillCol = ansiYellow
		}
	}
	return paint(fillCol, strings.Repeat("▪", busy)) + paint(ansiMuted, strings.Repeat("▫", cap-busy)), cap
}

func machineRow(n api.NodeView, sc Scrubber, w int, marker, col string) string {
	status, color := nodeStatus(n)
	system := ""
	if host := n.Host; n.State != api.NodeOffline && host != nil {
		cpu, ram := "—", "—"
		if host.CPUCores > 0 {
			cpu = fmt.Sprintf("%.0f%%", 100*host.CPUUsedCores/host.CPUCores)
		}
		if host.MemTotalMiB > 0 {
			ram = fmt.Sprintf("%.0f%%", 100*float64(host.MemUsedMiB)/float64(host.MemTotalMiB))
		}
		system = fmt.Sprintf("  CPU%4s  RAM%4s", cpu, ram)
		if visibleLen(system+status)+10 > w && ui.NodeState(n) == api.NodeReady {
			status = slotRatio(ui.BusySlots(n), n.Info.MaxTasks)
			if visibleLen(status)+31 <= w {
				status += " slots"
				system = fmt.Sprintf(" CPU%4s RAM%4s", cpu, ram)
			}
		}
		if visibleLen(system+status)+9 > w {
			system = ""
		}
	}
	status = truncPlain(status, w-visibleLen(system)-8)
	pips, pipW := slotPips(n)
	pipsSlot := ""
	if pipW > 0 && visibleLen(status+system)+pipW+13 <= w {
		pipsSlot = " " + pips
		pipW++
	} else {
		pipW = 0
	}
	name := fitPlain(sc.NodeLabel(string(n.ID)), w-visibleLen(status+system)-pipW-4)
	return paint(ansiCyan, marker) + paint(col, name) + pipsSlot + paint(color, " "+status) + paint(ansiText, system)
}

func gpuName(sc Scrubber, g api.GPUUsage) string {
	name := strings.TrimPrefix(sc.Text(g.Name), "NVIDIA ")
	name = strings.TrimPrefix(strings.TrimSuffix(name, " Workstation Edition"), "GeForce ")
	if name == "" {
		return fmt.Sprintf("GPU %d", g.Index)
	}
	return name
}

func compactGPU(g api.GPUUsage, sc Scrubber, w, more int) string {
	load, value := "—", "—"
	if g.Utilization != nil {
		load = fmt.Sprintf("%d%%", *g.Utilization)
	}
	if g.MemTotalMiB > 0 {
		value = memoryLabel(g.MemUsedMiB, g.MemTotalMiB)
	}
	suffix := ""
	if more > 0 {
		suffix = fmt.Sprintf(" +%d", more)
	}
	name := fmt.Sprintf("GPU %d", g.Index)
	// Keep load, VRAM and any extra-device count aligned as readings change.
	space := w - visibleLen(suffix) - 26
	if w > 35 {
		space--
	}
	barW := min(14, max(0, space-6))
	if space >= 21 {
		barW = min(14, space-20)
		if g.Name != "" {
			short := strings.TrimSuffix(gpuName(sc, g), " Blackwell Max-Q")
			short = strings.TrimPrefix(short, "AMD Radeon ")
			short = strings.TrimSuffix(short, " GPU")
			name += "  " + short
		}
	}
	if barW < 3 || g.Utilization == nil {
		barW = 0
	}
	line := paint(ansiMuted, "  "+fitPlain(name, space-barW))
	if barW > 0 {
		line += gauge(float64(*g.Utilization)/100, barW, ansiGreen)
	}
	line += paint(ansiGreen, fmt.Sprintf("%5s", load))
	return line + paint(ansiMuted, " VRAM") + paint(ansiText, fmt.Sprintf("%14s", value)) + paint(ansiMuted, suffix)
}

func hostLines(host *api.HostUsage, sc Scrubber, w, h int) []string {
	if h <= 0 {
		return nil
	}
	// Reserve CPU and RAM before expanding GPUs. On short terminals show
	// percentages together to keep at least the main accelerator visible.
	gpus := host.GPUs
	var system []string
	compact := h < 2 || (len(gpus) > 0 && h == 2)
	if host.CPUCores > 0 {
		cpu := host.CPUUsedCores / host.CPUCores
		if compact {
			system = append(system, fmt.Sprintf("CPU %.0f%%", 100*cpu))
		} else {
			system = append(system, meter("CPU", cpu, fmt.Sprintf("%.1f/%.0f cores", host.CPUUsedCores, host.CPUCores), ansiCyan, w))
		}
	}
	if host.MemTotalMiB > 0 {
		ram := float64(host.MemUsedMiB) / float64(host.MemTotalMiB)
		if compact {
			system = append(system, fmt.Sprintf("RAM %.0f%%", 100*ram))
		} else {
			system = append(system, meter("RAM", ram, memoryLabel(host.MemUsedMiB, host.MemTotalMiB), ansiPurple, w))
		}
	}
	if compact && len(system) > 0 {
		if h == 1 && len(gpus) > 0 && gpus[0].Utilization != nil {
			system = append(system, fmt.Sprintf("GPU %d%%", *gpus[0].Utilization))
		}
		system = []string{paint(ansiText, " "+strings.Join(system, "   "))}
	}
	var lines []string
	for i, g := range gpus {
		budget := h - len(system) - len(lines)
		left := len(gpus) - i
		if budget == 0 {
			break
		}
		// Show every card we can fit before expanding one into meters.
		if budget < left+2 {
			more := 0
			if budget == 1 {
				more = left - 1
			}
			lines = append(lines, compactGPU(g, sc, w, more))
			continue
		}
		name := gpuName(sc, g)
		sensors := ""
		if g.PowerWatts != nil {
			sensors = fmt.Sprintf("%.0f", *g.PowerWatts)
			if g.PowerLimitWatts != nil {
				sensors += fmt.Sprintf("/%.0f", *g.PowerLimitWatts)
			}
			sensors += " W"
		}
		if g.TemperatureC != nil {
			sensors += fmt.Sprintf("  %d°C", *g.TemperatureC)
		}
		lines = append(lines, paint(ansiBlue, " "+fitPlain(name, w-visibleLen(sensors)-3))+paint(ansiText, " "+sensors))
		if g.Utilization != nil {
			lines = append(lines, meter("GPU", float64(*g.Utilization)/100, fmt.Sprintf("%d%%", *g.Utilization), ansiGreen, w))
		}
		if g.MemTotalMiB > 0 {
			lines = append(lines, meter("VRAM", float64(g.MemUsedMiB)/float64(g.MemTotalMiB), memoryLabel(g.MemUsedMiB, g.MemTotalMiB), ansiBlue, w))
		}
	}
	return append(lines, system...)
}

func memoryLabel(used, total int) string {
	return fmt.Sprintf("%.1f/%.1f GiB", float64(used)/1024, float64(total)/1024)
}

func meter(label string, ratio float64, value, color string, w int) string {
	width := max(1, w-24)
	return paint(ansiMuted, " "+fitPlain(label, 5)) + gauge(ratio, width, color) + paint(ansiText, fmt.Sprintf("%17s", value))
}

func gauge(ratio float64, width int, color string) string {
	fill := int(math.Round(min(1, max(0, ratio)) * float64(width)))
	filled := strings.Repeat("▅", fill)
	if ratio > 0 && fill == 0 {
		filled = "▪"
		fill = 1
	}
	return paint(color, filled) + paint(ansiGauge, strings.Repeat("▅", width-fill))
}
