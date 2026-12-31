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

// Snapshot is the immutable input to Render for one frame.
type Snapshot struct {
	browser         agentBrowser
	index           *pageIndex
	outline         *outline
	group           string
	Page            *ui.Page
	Nodes           []api.NodeView
	hosts           hostScope
	knownNodes      []string
	NodesStale      bool
	LocalNode       string
	Fleet           bool
	FleetID         string
	Streams         map[string]*AgentStream // keyed by agent ID
	Now             time.Time
	PinnedID        string
	SelectedID      string
	HideSidebar     bool
	Manual          bool
	Session         string
	Picking         bool
	PickerID        string
	PickerSort      runSort
	PickerOpenOnly  bool
	PickerRepo      api.RepoIdentity
	PickerRepoLabel string
	PickerRepoCount int
	PickerTotalRuns int
	Runs            []api.RunSummary
	Help            bool
	history         historySelection
	ProgressLog     bool // when true, Overview progress shows RUN LOG even if Board has active entries
	ShowFault       bool
	MessageID       string
	ItemID          string
	View            string
	CheckIndex      int
	Scroll          int
	Artifact        *artifact
	ErrText         string
}

// Options controls visual presentation of the TUI.
type Options struct {
	PanesOnly  bool   // start in the live grid without footer or resources
	ModelLabel string // optional override shown in top bar
	Scrub      bool   // redact local hostname and private paths
	Title      string // optional header label override
}

func (s Snapshot) scrubber(enabled bool) Scrubber {
	if !enabled {
		return Scrubber{}
	}
	return NewScrubber(true, slices.Concat(s.knownNodes, collectNodeNames(s))...)
}

func collectNodeNames(snap Snapshot) []string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, n := range snap.Nodes {
		add(string(n.ID))
	}
	if snap.Page != nil {
		if snap.index != nil {
			for _, id := range snap.index.nodes {
				add(id)
			}
		} else {
			for _, a := range snap.Page.Agents {
				add(a.Node)
				for _, attempt := range a.Attempts {
					add(attempt.Node)
				}
			}
			for _, m := range snap.Page.History {
				if m.Kind != "insight" {
					add(string(m.Node))
				}
			}
		}
		for _, m := range snap.history.items {
			if m.Kind != "insight" {
				add(string(m.Node))
			}
		}
	}
	return out
}

// shortModelName strips a provider prefix (e.g. "local/foo" -> "foo")
// and falls back to the harness name when no model was recorded.
func shortModelName(r ui.Row) string {
	m := strings.TrimSpace(r.Model)
	if _, tail, ok := strings.Cut(m, "/"); ok && tail != "" {
		m = tail
	}
	if m == "" {
		m = strings.TrimSpace(r.Harness)
	}
	return m
}

// truncModelEffort formats "model:effort" fitting within maxW cells while
// preserving the ":effort" suffix whenever possible.
func truncModelEffort(r ui.Row, sc Scrubber, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	m := sc.Text(shortModelName(r))
	eff := sc.Text(strings.TrimSpace(r.Effort))
	if m == "" {
		return ""
	}
	if eff == "" {
		return truncPlain(m, maxW)
	}
	full := m + ":" + eff
	if visibleLen(full) <= maxW {
		return full
	}
	suffix := ":" + eff
	stemW := maxW - visibleLen(suffix)
	if stemW >= 4 {
		return truncPlain(m, stemW) + suffix
	}
	return truncPlain(full, maxW)
}

func summarizeRunModels(agents []ui.Row, sc Scrubber) string {
	var unique []string
	seen := map[string]bool{}
	for _, r := range agents {
		m := sc.Text(shortModelName(r))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		unique = append(unique, m)
	}
	switch len(unique) {
	case 0:
		return ""
	case 1:
		return truncPlain(unique[0], 32)
	default:
		return fmt.Sprintf("%d models (mixed)", len(unique))
	}
}

func quantity(n int, singular string) string {
	if n != 1 {
		singular += "s"
	}
	return fmt.Sprintf("%d %s", n, singular)
}

func fmtTokens(n int64) string {
	switch {
	case n >= 999_950_000:
		return fmt.Sprintf("%.1fB", float64(n)/1_000_000_000)
	case n >= 999_950:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func reportedTokens(n int64, reported, partial bool) string {
	if !reported && n == 0 {
		return "—"
	}
	if partial {
		return fmtTokens(n) + "*"
	}
	return fmtTokens(n)
}

func fmtClock(d time.Duration) string {
	sec := max(0, int(d.Seconds()))
	if sec >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", sec/3600, (sec%3600)/60, sec%60)
	}
	return fmt.Sprintf("%02d:%02d", sec/60, sec%60)
}

func fmtShortDur(d time.Duration) string {
	sec := max(0, int(d.Seconds()))
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	}
	if sec < 24*3600 {
		return fmt.Sprintf("%dh%02dm", sec/3600, sec/60%60)
	}
	return fmt.Sprintf("%dd%02dh", sec/86400, sec/3600%24)
}

// Render produces a complete frame. A terminal may be resized to just one
// row or column, and writing even one cell too many could scroll it.
func Render(s Snapshot, opts Options, w, h int) string {
	if w < 1 || h < 1 {
		return ""
	}
	if opts.PanesOnly {
		s.hosts, s.Fleet = nil, false
	} else if !s.Picking && s.hosts == nil {
		if s.ErrText == "" {
			s.hosts = activeHosts(s.Page)
		}
		s.Fleet = s.Fleet && len(s.hosts) > 0
	}
	s.prepareBrowser(opts)
	return renderFrame(s, opts, s.layout(opts, w, h), w)
}

func renderFrame(s Snapshot, opts Options, l layout, w int) string {
	if s.Now.IsZero() {
		s.Now = time.Now()
	}
	sc := s.scrubber(opts.Scrub)
	s.Nodes = s.visibleNodes()
	var stats runStats
	if s.index != nil && s.index.page == s.Page {
		stats = s.index.stats
	} else {
		stats = summarizeRun(s.Page)
	}
	lines := []string{renderTopBar(s, opts, sc, w, stats, l.brief)}
	if l.brief {
		lines = append(lines, purposeLine(s, sc, stats, w))
	} else if l.attention {
		lines = append(lines, attentionLine(s, sc, w))
	}
	idx := l.index
	var body []string
	switch {
	case l.body < 1:
	case s.Help:
		body = helpLines(s, l)
	case s.Fleet:
		body = fleetLines(s, sc, w, l.body)
	case s.Picking:
		body = runPicker(s, sc, w, l.body, stats)
	case s.history.evidence:
		body = renderInspector(s, s.evidenceRow(), sc, w, l.body)
	case s.history.open:
		body = historyLines(s, sc, w, l.body)
	case s.ShowFault && s.Page != nil && s.Page.Run.Fault != "":
		body = append(body, paint(ansiRed, " Run fault"))
		for _, ln := range wrapProse(sc.Text(s.Page.Run.Fault), max(1, w-2)) {
			body = append(body, paint(ansiText, " "+ln))
		}
	case idx < 0:
		label := s.emptyLabel(sc)
		if s.ErrText != "" {
			label = sc.Text(s.ErrText)
		}
		body = make([]string, l.body)
		body[l.body/2] = strings.Repeat(" ", max(0, (w-visibleLen(label))/2)) + paint(ansiMuted, truncPlain(label, w))
	case s.PinnedID != "":
		body = renderInspector(s, s.Page.Agents[idx], sc, w, l.body)
	case l.left > 0:
		body = renderOverview(s, sc, l)
	case len(l.page.tiles) > 0:
		body = renderGrid(s, sc, l)
	default:
		body = renderMonitor(s, sc, idx, w, l.body)
	}
	lines = append(lines, body[:min(l.body, len(body))]...)
	for i := len(body); i < l.body; i++ {
		lines = append(lines, "")
	}
	if l.footer {
		lines = append(lines, footer(s, l, w))
	}
	for i, line := range lines {
		lines[i] = padANSI(line, w)
	}
	return "\x1b[H" + strings.Join(lines, "\n")
}

func (s Snapshot) emptyLabel(sc Scrubber) string {
	if s.outline != nil {
		return "No matching agents · Esc clears the filter"
	}
	if s.Picking && (s.PickerOpenOnly || s.PickerRepo.Value != "") {
		var parts []string
		if s.PickerOpenOnly {
			parts = append(parts, "open")
		}
		if s.PickerRepoLabel != "" {
			parts = append(parts, "repo "+sc.Text(s.PickerRepoLabel))
		}
		return "No runs matching " + strings.Join(parts, " · ") + " · o Open/All · r Repo"
	}
	if s.Session != "" && len(s.Runs) == 0 && (s.Page == nil || s.Picking) {
		return "No runs in " + sc.Text(s.Session) + " · swarm top --all"
	}
	return "Waiting for agents · swarm spawn"
}

func renderTopBar(s Snapshot, opts Options, sc Scrubber, w int, stats runStats, brief bool) string {
	title := "SWARM RUN"
	switch {
	case s.Help:
		title = "SWARM HELP"
	case s.Fleet && !s.Picking:
		title = "SWARM HOSTS"
	case s.Fleet:
		title = "SWARM FLEET"
	case s.Picking:
		title = "SWARM RUNS"
	case s.history.evidence:
		title = "SWARM EVIDENCE"
	case s.history.open && s.history.boardMode:
		title = "SWARM BOARD"
	case s.history.open:
		title = "SWARM HISTORY"
	case s.PinnedID != "":
		title = "SWARM AGENT"
	case opts.PanesOnly:
		title = "SWARM LIVE AGENTS"
	}
	if opts.Title != "" && !s.Fleet && !s.history.open {
		title = sc.Text(opts.Title)
	}
	if w < 52 && !s.Fleet && !s.history.open {
		title = "SWARM"
	}
	left := paint(ansiBold+ansiBrand, " "+title+" ")
	right := ""
	add := func(chunk string) {
		if chunk != "" && visibleLen(left)+visibleLen(right)+visibleLen(chunk)+3 <= w {
			right = chunk + "  " + right
		}
	}
	if s.Help {
		return bar(left, w)
	}
	if s.Fleet {
		return fleetHeader(s, left, w)
	}
	if !opts.PanesOnly {
		add(fleetBadge(s, w))
	}
	if s.ErrText != "" {
		add(paint(ansiRed, "! stale"))
	}
	if s.Picking {
		add(paint(ansiText, quantity(len(s.Runs), "run")))
		var attention int
		for _, r := range s.Runs {
			if r.Attention > 0 || r.AttentionKind != "" || r.Fault != "" {
				attention++
			}
		}
		if attention > 0 {
			label := fmt.Sprintf("%d need you", attention)
			if attention == 1 {
				label = "1 needs you"
			}
			add(paint(ansiYellow, label))
		}
		scope := "All sessions"
		if s.Session != "" {
			scope = "Session " + sc.Text(s.Session)
		}
		if s.PickerOpenOnly {
			scope += " · Open"
		}
		if s.PickerRepoLabel != "" {
			scope += " · Repo " + sc.Text(s.PickerRepoLabel)
		}
		left += paint(ansiMuted, "  "+scope)
		if s.ErrText != "" {
			left += "  " + paint(ansiRed, sc.Text(s.ErrText))
		}
		return bar(padANSI(left, max(1, w-visibleLen(right)))+right, w)
	}
	if s.Page == nil {
		left += paint(ansiMuted, "  Waiting for run… ")
		return bar(padANSI(left, w-visibleLen(right))+right, w)
	}
	p := s.Page
	if len(p.Run.Members) > 1 {
		add(paint(ansiCyan, quantity(len(p.Run.Members), "member")))
	}
	live, other := len(stats.liveTitles), stats.unsettled-len(stats.liveTitles)
	unsettled, failed, checks := stats.unsettled, stats.failed, stats.checks
	switch {
	case p.Run.Fault != "":
		add(paint(ansiRed, "Run fault"))
	case unsettled == 0 && (checks > 0 || failed > 0):
		var issues []string
		if failed > 0 {
			issues = append(issues, fmt.Sprintf("%d failed", failed))
		}
		if checks > 0 {
			issues = append(issues, quantity(checks, "check")+" failed")
		}
		add(paint(ansiRed, "Settled · "+strings.Join(issues, " · ")))
	case p.Run.Status == string(model.StatusClosed):
		add(paint(ansiMuted, "Closed"))
	case unsettled == 0:
		add(paint(ansiText, fmt.Sprintf("%d settled", len(p.Agents))))
	case live == 0:
		add(paint(ansiYellow, stats.PendingLabel()))
	case w < 40:
		add(paint(ansiCyan, fmt.Sprintf("● %d live", live)))
	default:
		add(paint(ansiCyan, fmt.Sprintf("● %d running", live)))
	}
	if t := p.Run.Totals; t.Tokens > 0 || t.TokenReported {
		add(paint(ansiText, reportedTokens(t.Tokens, t.TokenReported, t.TokenPartial)+" tok"))
	}
	ident := sc.Text(p.Run.Session)
	if ident == "" || strings.HasPrefix(ident, "dir-") {
		repo := p.Run.RepoLabel
		if repo == "" {
			repo = p.Run.Repo
		}
		ident = sc.Text(repo)
	}
	if space := w - visibleLen(left) - visibleLen(right) - 3; space >= 5 {
		id := sc.Text(p.Run.ID)
		if ident != "" {
			nameWidth := min(space, 28)
			if space >= visibleLen(id)+10 {
				nameWidth = min(nameWidth, space-visibleLen(id)-2)
			}
			name := truncPlain(ident, nameWidth)
			left += paint(ansiBold+ansiBright, " "+name)
			space -= visibleLen(name) + 2
		}
		if space >= visibleLen(id) || ident == "" {
			left += paint(ansiMuted, "  "+truncPlain(id, space))
		}
	}
	if !p.Run.Created.IsZero() {
		scale := runScale(s, 0)
		add(paint(ansiText, fmtClock(scale.end.Sub(scale.start))))
	}
	if s.PinnedID != "" || s.Manual {
		add(paint(ansiYellow, "PINNED"))
	} else if !opts.PanesOnly {
		add(paint(ansiMuted, "FOLLOW"))
	}
	if live > 0 && w >= 108 {
		if other > 0 {
			add(paint(ansiYellow, stats.PendingLabel()))
		}
		if failed > 0 {
			add(paint(ansiRed, fmt.Sprintf("%d failed", failed)))
		} else if done := len(p.Agents) - unsettled; done > 0 {
			add(paint(ansiMuted, fmt.Sprintf("%d settled", done)))
		}
	}
	if opts.ModelLabel != "" {
		add(paint(ansiPurple, truncPlain(sc.Text(opts.ModelLabel), 28)))
	} else if models := summarizeRunModels(p.Agents, sc); models != "" && w >= 125 {
		add(paint(ansiPurple, models))
	}
	if !s.NodesStale && len(s.Nodes) > 1 {
		add(paint(ansiMuted, quantity(len(s.Nodes), "node")))
	}
	showTitle := !brief && p.Run.Title != "" && (len(p.Agents) < 2 || p.Run.Title != p.Agents[0].Title)
	if space := w - visibleLen(left) - visibleLen(right) - 4; space >= 12 && showTitle {
		left += "  " + paint(ansiMuted, truncPlain(sc.Text(p.Run.Title), space))
	}
	return bar(padANSI(left, max(1, w-visibleLen(right)))+right, w)
}

func attentionLine(s Snapshot, sc Scrubber, w int) string {
	items := s.Page.Attention
	prefix := fmt.Sprintf(" Needs attention · %d", len(items))
	col := ansiYellow
	if items[0].Kind == ui.AttnUnapplied {
		prefix = fmt.Sprintf(" Ready for review · %d", len(items))
		col = ansiGreen
	}
	if w < 65 {
		prefix = fmt.Sprintf(" ! %d", len(items))
		if items[0].Kind == ui.AttnUnapplied && w >= 28 {
			prefix = " Review"
		}
	}
	if items[0].Kind == ui.AttnUnapplied && len(items) == 1 && w >= 40 {
		prefix = " Ready for review"
	}
	hint := paint(ansiCyan, " [a] Next ")
	if len(items) == 1 {
		hint = paint(ansiCyan, " [a] Open ")
	}
	if w < 38 {
		hint = paint(ansiCyan, " [a]")
	}
	if s.Picking {
		hint = ""
	}
	space := max(0, w-visibleLen(hint))
	line := paint(ansiBold+col, prefix)
	for i, a := range items {
		label, color := "Review", ansiGreen
		switch a.Kind {
		case ui.AttnQuestion:
			label, color = "Question", ansiYellow
		case ui.AttnGate:
			label, color = "Gate", ansiYellow
		case ui.AttnFault:
			label, color = "Run fault", ansiRed
		case ui.AttnFailed:
			label, color = "Failed", ansiRed
		case ui.AttnCheck:
			label, color = "Check failed", ansiRed
		}
		if items[0].Kind == ui.AttnUnapplied {
			label = ""
		}
		chunk := paint(color, "  "+strings.TrimSpace(truncPlain(sc.Text(a.Agent), min(18, w/4))+" "+label))
		if i > 0 && visibleLen(line)+visibleLen(chunk) > space {
			line += paint(ansiMuted, fmt.Sprintf(" +%d", len(items)-i))
			break
		}
		line += chunk
	}
	if extra := space - visibleLen(line) - 3; len(items) == 1 && extra > 5 {
		a := items[0]
		if a.Kind != ui.AttnUnapplied {
			text := strings.TrimSpace(strings.TrimPrefix(a.Text, a.Agent+":"))
			if a.Kind == ui.AttnGate {
				text = strings.TrimPrefix(text, "Gate · ")
			}
			line += paint(ansiText, "  "+truncPlain(sc.Text(text), extra))
		} else if extra >= 16 && (s.Page.Run.Generated == nil || sc.Enabled) {
			// The inherited first task often names only one part of
			// the deliverable. Show what is actually ready for review.
			for _, r := range s.Page.Agents {
				if r.ID == a.Agent && r.Title != "" && r.Title != r.ID && r.Title != s.Page.Run.Title {
					line += paint(ansiText, "  "+shortPhrase(sc.Text(r.Title), extra))
					break
				}
			}
		}
	}
	return padANSI(line, space) + hint
}
