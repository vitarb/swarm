package tui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

type runSort int

const (
	byActivity runSort = iota
	byTokens
	byAgents
	runSortCount
)

func (sort runSort) label() string {
	return [...]string{"Activity", "Tokens", "Agents"}[sort]
}

// Follow always uses the activity list. Only the picker reorders it, so
// ties keep the same priority and selection remains attached to the run ID.
func (sort runSort) order(runs []api.RunSummary, preview *ui.Page) []api.RunSummary {
	if sort == byActivity && preview == nil {
		return runs
	}
	out := slices.Clone(runs)
	// The watch can advance between list polls. Use its counts for both
	// the displayed row and its position without changing the follow list.
	if preview != nil {
		for i := range out {
			r := &out[i]
			if string(r.ID) == preview.Run.ID {
				t := preview.Run.Totals
				r.Agents = len(preview.Agents)
				r.Tokens, r.TokenReported, r.TokenPartial = t.Tokens, t.TokenReported, t.TokenPartial
				break
			}
		}
	}
	if sort == byActivity {
		return out
	}
	slices.SortStableFunc(out, func(a, b api.RunSummary) int {
		if sort == byAgents {
			return cmp.Compare(b.Agents, a.Agents)
		}
		if a.TokenReported != b.TokenReported {
			if a.TokenReported {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.Tokens, a.Tokens)
	})
	return out
}

func pickerRepoChoices(runs []api.RunSummary) ([]api.RepoIdentity, map[api.RepoIdentity]string) {
	var ids []api.RepoIdentity
	seen := make(map[api.RepoIdentity]bool)
	for _, r := range runs {
		if r.Repo == "" && r.RepoKey == "" && !r.Scratch {
			continue
		}
		id := api.RepoIdentityOf(r.Repo, r.RepoKey, r.Scratch)
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	labels := api.DisambiguateRepoLabels(ids)
	slices.SortFunc(ids, func(a, b api.RepoIdentity) int {
		if c := cmp.Compare(labels[a], labels[b]); c != 0 {
			return c
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return ids, labels
}

func filterPickerRuns(runs []api.RunSummary, openOnly bool, repo api.RepoIdentity) []api.RunSummary {
	if !openOnly && repo.Value == "" {
		return runs
	}
	out := make([]api.RunSummary, 0, len(runs))
	for _, r := range runs {
		if openOnly && r.Status != model.StatusOpen {
			continue
		}
		if repo.Value != "" && api.RepoIdentityOf(r.Repo, r.RepoKey, r.Scratch) != repo {
			continue
		}
		out = append(out, r)
	}
	return out
}

func changeAge(now, updated time.Time) string {
	if updated.IsZero() {
		return "—"
	}
	d := max(0, now.Sub(updated))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// Reserve room for the selected goal and run ID so similar run names can be distinguished
// without opening each one. PgUp and PgDn use the same height.
func pickerCapacity(h int) int {
	if h >= 12 {
		return h - 6
	}
	return max(1, h-1)
}

func runPicker(s Snapshot, sc Scrubber, w, h int, stats runStats) []string {
	if len(s.Runs) == 0 {
		return []string{paint(ansiMuted, " "+s.emptyLabel(sc))}
	}
	idx := max(0, slices.IndexFunc(s.Runs, func(r api.RunSummary) bool { return string(r.ID) == s.PickerID }))
	capacity := pickerCapacity(h)
	start := windowStart(idx, len(s.Runs), capacity)
	const statusW = 15
	// Keep numeric columns aligned as values grow. Repo and session are
	// also in the preview, so a short terminal keeps the full-size signals.
	agentsW, tokensW, ageW, metaW := 0, 0, 0, 0
	if w >= 54 || w >= 40 && s.PickerSort == byAgents {
		agentsW = 8
	}
	if w >= 54 || w >= 40 && s.PickerSort != byAgents {
		tokensW = 10
	}
	if w >= 68 {
		ageW = 9
	}
	if w >= 96 {
		metaW = min(36, w/4-6)
	}
	goalW := max(1, w-4-statusW-agentsW-tokensW-ageW-metaW)
	num := func(text string, width int, order runSort) string {
		if width == 0 {
			return ""
		}
		col := ansiMuted
		if order != byActivity && order == s.PickerSort {
			col = ansiCyan
		}
		return paint(col, fmt.Sprintf("%*s", width, truncPlain(text, width)))
	}
	field := func(text string, width int) string {
		if width <= 0 {
			return ""
		}
		return fitPlain(sc.Text(text), width-1) + " "
	}
	var lines []string
	_, repoLabels := pickerRepoChoices(s.Runs)
	info := func(r api.RunSummary) string {
		repo := r.Repo
		if r.Repo != "" || r.RepoKey != "" || r.Scratch {
			if lbl := repoLabels[api.RepoIdentityOf(r.Repo, r.RepoKey, r.Scratch)]; lbl != "" {
				repo = lbl
			} else if r.RepoKey != "" {
				repo = api.RepoDisplayLabel(r.Repo, r.RepoKey)
			}
		}
		if repo == "" || r.Session == "" {
			return repo + r.Session
		}
		if strings.HasPrefix(r.Session, "dir-") || r.Session == r.Repo || r.Session == repo {
			return repo
		}
		return repo + " / " + r.Session
	}
	if h > 1 {
		agents, tokens := "AGENTS", "TOKENS"
		switch s.PickerSort {
		case byAgents:
			agents += "↓"
		case byTokens:
			tokens += "↓"
		}
		lines = append(lines, paint(ansiMuted, "   "+field("STATUS", statusW)+field("PURPOSE", goalW)+field("REPO / SESSION", metaW))+
			num(agents, agentsW, byAgents)+num(tokens, tokensW, byTokens)+num("UPDATED", ageW, byActivity))
	}
	var selectedGoal string
	for i := start; i < min(start+capacity, len(s.Runs)); i++ {
		r := s.Runs[i]
		var p *ui.Page
		marker := "   "
		generated := r.Title
		if i == idx {
			marker = " › "
			if s.Page != nil && s.Page.Run.ID == string(r.ID) {
				p = s.Page
				generated = p.Run.Generated
			}
		}
		status, col := pickerStatus(r, p, stats)
		agents := strconv.Itoa(r.Agents)
		if r.Agents == 0 && len(r.Tasks) > 0 {
			agents = "—"
		}
		attention := r.Attention
		tokens := reportedTokens(r.Tokens, r.TokenReported, r.TokenPartial)
		if p != nil {
			attention = len(p.Attention)
		}
		if attention > 1 {
			more := fmt.Sprintf(" +%d", attention-1)
			status = truncPlain(status, statusW-1-len(more)) + more
		}
		goal, goalColor := purpose(r.Goal, generated, sc)
		if goal == "" && p != nil {
			goal, goalColor = purpose(p.Run.Title, generated, sc)
		}
		if goal == "" {
			goal = string(r.ID)
		}
		goal = shortPhrase(goal, goalW-1)
		if i == idx {
			selectedGoal = goal
			goalColor = ansiBold + goalColor
		} else if goalColor == ansiBright {
			goalColor = ansiText
		}
		line := paint(ansiCyan, marker) + paint(col, field(status, statusW)) + paint(goalColor, padANSI(goal, goalW))
		line += paint(ansiMuted, field(info(r), metaW)) + num(agents, agentsW, byAgents) +
			num(tokens, tokensW, byTokens) + num(changeAge(s.Now, r.Updated), ageW, byActivity)
		if i == idx {
			line = background(ansiBgBadge, line, w)
		}
		lines = append(lines, line)
	}
	if space := h - len(lines); space >= 4 {
		r := s.Runs[idx]
		lines = append(lines, pickerPreview(s, r, info(r), selectedGoal, stats, sc, w, space)...)
	}
	return lines
}

func pickerFacts(p *ui.Page, sc Scrubber) string {
	var hosts, facts []string
	var files int
	for _, r := range p.Agents {
		files += len(r.Files)
		for _, attempt := range r.Attempts {
			if attempt.Node != "" && !slices.Contains(hosts, attempt.Node) {
				hosts = append(hosts, attempt.Node)
			}
		}
	}
	passed, total := checkCounts(p)
	if total > 0 {
		facts = append(facts, fmt.Sprintf("%d/%s passed", passed, quantity(total, "check")))
	}
	if files > 0 {
		facts = append(facts, quantity(files, "published file"))
	}
	if len(hosts) > 0 {
		labels := make([]string, len(hosts))
		for i, h := range hosts {
			labels[i] = sc.NodeLabel(h)
		}
		facts = append(facts, "Agents on "+strings.Join(labels, ", "))
	}
	return strings.Join(facts, "  ·  ")
}

func pickerPreview(s Snapshot, r api.RunSummary, meta, selectedGoal string, stats runStats, sc Scrubber, w, h int) []string {
	p := s.Page
	if p != nil && p.Run.ID != string(r.ID) {
		p = nil
	}
	original, label := r.Goal, r.Title
	meta = sc.Text(meta)
	if p != nil {
		original, label = p.Run.Title, p.Run.Generated
		if meta != "" {
			meta += "  ·  "
		}
		meta += fmt.Sprintf("%d of %d settled", len(p.Agents)-stats.unsettled, len(p.Agents))
		if !p.Run.Created.IsZero() {
			scale := runScale(s, 0)
			meta += "  ·  " + fmtClock(scale.end.Sub(scale.start))
		}
	}
	text, col := purpose(original, label, sc)
	date := ""
	if !r.Created.IsZero() {
		date = r.Created.Local().Format("02 Jan 2006  15:04")
	}
	if r.TokenPartial {
		date = strings.TrimSpace("* partial usage  " + date)
	}
	id := truncPlain(sc.Text(string(r.ID)), w-len(date)-4)
	lines := []string{section(id, date, w), paint(ansiMuted, " "+truncPlain(meta, w-2))}
	var progress string
	switch {
	case r.Fault != "":
		progress = paint(ansiRed, " "+truncPlain(sc.Text(r.Fault), w-2))
	case p != nil && len(p.Attention) > 0:
		progress = progressWithAttention(s, sc, stats, text, w)
	case p != nil:
		progress = paint(ansiCyan, " "+shortPhrase(currentWork(p, stats, text, sc, w-2), w-2))
	}
	// Reserve the same row for live work and actions even if the
	// optional title and its source need a different number of lines.
	lines = append(lines, progress)
	end := h
	var source string
	if col == ansiPurple && original != "" && h >= 5 {
		source = paint(ansiMuted, " "+shortPhrase("First task  "+sc.Text(original), w-2))
		end--
	}
	if text == "" || text == selectedGoal {
		text = ""
		if p != nil {
			if len(p.Waits) > 0 && len(p.Attention) == 0 {
				text, col = shortPhrase("◷ "+sc.Text(p.Waits[0].Text), w-2), ansiYellow
			} else if insight := recentInsight(historyItems(p, sc.Enabled)); insight != nil {
				text, col = shortPhrase("✦ "+sc.Text(insight.Text), w-2), ansiPurple
			} else {
				text, col = shortPhrase(pickerFacts(p, sc), w-2), ansiText
			}
		}
	}
	for _, line := range wrapProse(text, max(1, w-2)) {
		if len(lines) >= end {
			break
		}
		lines = append(lines, paint(col, " "+line))
	}
	if source != "" {
		lines = append(lines, source)
	}
	return lines
}
