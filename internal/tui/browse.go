package tui

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/vitarb/swarm/internal/ui"
)

// A page never changes after publication. Keep derived indexes with the page,
// not with a particular cursor, terminal size, or log update.
type pageIndex struct {
	page            *ui.Page
	byID            map[string]int
	guides          []treeGuide
	inputs, outputs map[string][]string
	owners          map[string]string
	groups          map[string]*ui.Group
	children        map[string][]outlineRow
	live, other     []int
	defaultIndex    int
	bounds          timeScale
	active          bool
	stats           runStats
	nodes           []string
}

func indexPage(p *ui.Page) *pageIndex {
	idx := &pageIndex{
		page: p, byID: make(map[string]int, len(p.Agents)),
		inputs: map[string][]string{}, outputs: map[string][]string{},
		groups: map[string]*ui.Group{}, owners: map[string]string{},
		guides: agentTree(p.Agents), stats: summarizeRun(p),
	}
	idx.children = map[string][]outlineRow{}
	idx.defaultIndex = p.DefaultIndex()
	idx.bounds = runScale(Snapshot{Page: p}, 0)
	idx.active = idx.stats.unsettled > 0 && p.Run.Closed.IsZero()
	idx.nodes = collectNodeNames(Snapshot{Page: p})
	for i := range p.Groups {
		g := &p.Groups[i]
		idx.groups[g.ID] = g
		for _, id := range g.Agents {
			idx.owners[id] = g.ID
		}
	}
	for i := range p.Agents {
		a := &p.Agents[i]
		idx.byID[a.ID] = i
		if a.IsExecuting() {
			idx.live = append(idx.live, i)
		} else {
			idx.other = append(idx.other, i)
		}
		seen := map[string]bool{}
		for _, deps := range [][]string{a.From, a.Ref, a.OptionalRef} {
			for _, src := range deps {
				if seen[src] {
					continue
				}
				seen[src] = true
				idx.inputs[a.ID] = append(idx.inputs[a.ID], src)
				idx.outputs[src] = append(idx.outputs[src], a.ID)
			}
		}
	}
	// Order each level by the declaration position of its first member.
	// Groups are parent-first, so children are complete on the reverse pass.
	for i := len(p.Groups) - 1; i >= 0; i-- {
		g := &p.Groups[i]
		children := idx.children[g.ID]
		for _, id := range g.Agents {
			children = append(children, outlineRow{agent: idx.byID[id]})
		}
		slices.SortFunc(children, func(a, b outlineRow) int { return a.agent - b.agent })
		idx.children[g.ID] = children
		if len(children) > 0 {
			idx.children[g.Parent] = append(idx.children[g.Parent], outlineRow{agent: children[0].agent, group: g})
		}
	}
	slices.Reverse(idx.children[""])
	return idx
}

func (s *Snapshot) prepareBrowser(opts Options) {
	if s.Page == nil {
		return
	}
	if s.index == nil || s.index.page != s.Page {
		s.index = indexPage(s.Page)
	}
	if opts.PanesOnly {
		s.outline = nil
		return
	}
	sc := s.scrubber(opts.Scrub && s.browser.query != "")
	s.outline = s.makeOutline(sc)
}

type agentBrowser struct {
	query         string
	status        int
	editing       bool
	flat          bool
	expanded      map[string]bool
	previousQuery string
}

var statusFilters = [...]string{"all", "running", "queued", "blocked", "failed", "review", "attention", "settled"}

func (b agentBrowser) filtered() bool { return b.query != "" || b.status != 0 }
func (b agentBrowser) matches(r *ui.Row, sc Scrubber) bool {
	state := r.Status()
	switch statusFilters[b.status] {
	case "running":
		if !r.IsExecuting() {
			return false
		}
	case "review":
		if state != "review" && !r.ReadyGate {
			return false
		}
	case "settled":
		if !r.Settled {
			return false
		}
	case "queued":
		if state != "queued" {
			return false
		}
	case "blocked":
		if state != "blocked" && state != "held" && state != "gate" && state != "waiting" && state != "question" {
			return false
		}
	case "failed":
		if !r.Failed {
			return false
		}
	case "attention":
		if r.Attention == "" {
			return false
		}
	}
	if b.query == "" {
		return true
	}
	for _, v := range []string{r.ID, r.Title, r.Role, r.Harness, r.Model, r.Parent, r.Stage, r.By, r.Track, r.DisplayTrack, sc.NodeLabel(r.Node)} {
		if strings.Contains(strings.ToLower(v), b.query) && (!sc.Enabled || strings.Contains(strings.ToLower(sc.Text(v)), b.query)) {
			return true
		}
	}
	return false
}

type outlineRow struct {
	agent int // index into the complete list, first member for a heading
	group *ui.Group
	depth int
	open  bool
}

// Group headings live only on the timeline. Inspector, shortcuts, counters,
// history and log subscriptions always address the original agent rows.
type outline struct {
	rows    []outlineRow
	cursor  int
	matches []int
	outside bool
}

func (s Snapshot) makeOutline(sc Scrubber) *outline {
	p, b := s.Page, s.browser
	if p == nil || s.Picking || s.history.open || s.Fleet || s.Help || s.ShowFault {
		return nil
	}
	if b.filtered() || b.editing {
		o := &outline{}
		b.query = strings.ToLower(strings.TrimSpace(b.query))
		exact := -1
		for i := range p.Agents {
			a := &p.Agents[i]
			if !b.matches(a, sc) {
				if a.ID != s.SelectedID {
					continue
				}
				o.outside = true
			}
			if b.query != "" && strings.EqualFold(a.ID, b.query) && strings.EqualFold(sc.Text(a.ID), b.query) {
				exact = len(o.rows)
			}
			if s.SelectedID == a.ID {
				o.cursor = len(o.rows)
			}
			o.rows = append(o.rows, outlineRow{agent: i})
			o.matches = append(o.matches, i)
		}
		if exact >= 0 && s.SelectedID == "" {
			o.cursor = exact
		}
		return o
	}
	if len(p.Groups) == 0 || b.flat || s.HideSidebar || s.PinnedID != "" {
		return nil
	}

	o := &outline{}
	target := s.SelectedID
	if target == "" && len(p.Agents) > 0 {
		target = p.Agents[s.index.defaultIndex].ID
	}
	// The explicitly selected agent must remain visible if a retry moves it
	// between status buckets. An automatic selection keeps the rollup closed.
	reveal := map[string]bool{}
	parent := s.index.owners[s.SelectedID]
	if s.group != "" {
		if g := s.index.groups[s.group]; g != nil {
			parent = g.Parent
		}
	}
	for parent != "" {
		reveal[parent] = true
		parent = s.index.groups[parent].Parent
	}
	heading := s.group
	if s.index.groups[heading] == nil {
		heading = ""
		for gid := s.index.owners[target]; gid != ""; gid = s.index.groups[gid].Parent {
			if !b.expanded[gid] && !reveal[gid] {
				heading = gid
			}
		}
	}
	var visit func(string, int)
	visit = func(parent string, depth int) {
		for _, e := range s.index.children[parent] {
			if e.group == nil {
				if heading == "" && p.Agents[e.agent].ID == target {
					o.cursor = len(o.rows)
				}
				o.rows = append(o.rows, e)
				continue
			}
			if e.group.ID == heading {
				o.cursor = len(o.rows)
			}
			e.depth = depth
			e.open = b.expanded[e.group.ID] || reveal[e.group.ID]
			o.rows = append(o.rows, e)
			if e.open {
				visit(e.group.ID, depth+1)
			}
		}
	}
	visit("", 0)
	return o
}

func (s Snapshot) outlineCount() int {
	if s.outline != nil {
		return len(s.outline.rows)
	}
	return len(s.Page.Agents)
}

func (s Snapshot) currentHeading() *ui.Group {
	if s.outline != nil && len(s.outline.rows) > 0 {
		return s.outline.rows[s.outline.cursor].group
	}
	return nil
}

// Editing intercepts normal shortcut keys, including digits and q. Input
// arrives byte-by-byte over SSH. Delete backs up one UTF-8 rune.
func (r *runner) editQuery(k key, s Snapshot) {
	b := &r.browser
	switch k {
	case 27:
		b.editing = false
		b.query = b.previousQuery
	case '\r', '\n':
		b.editing = false
		if o := s.outline; o != nil && len(o.rows) > 0 {
			r.sel = selection{id: s.Page.Agents[o.rows[o.cursor].agent].ID}
		}
	case 8, 127:
		_, size := utf8.DecodeLastRuneInString(b.query)
		b.query = b.query[:len(b.query)-size]
	case 21:
		b.query = ""
	default:
		if k >= 32 && k <= 255 && len(b.query) < 160 {
			b.query += string([]byte{byte(k)})
		}
	}
}

func (r *runner) browseKey(k key, s Snapshot, l layout, w int) bool {
	b := &r.browser
	if !r.sel.focus {
		switch k {
		case '/':
			b.editing, b.previousQuery = true, b.query
			r.hideSidebar = false
			r.sel = selection{}
			return true
		case 's', 'S':
			b.status = (b.status + 1) % len(statusFilters)
			r.hideSidebar = false
			r.sel = selection{}
			return true
		case 'z', 'Z':
			if len(s.Page.Groups) > 0 {
				b.flat = !b.flat
				r.sel.group = ""
			}
			return true
		}
	}
	if l.index < 0 {
		return false
	}
	a := &s.Page.Agents[l.index]
	switch k {
	case 'u', '.', ',':
		target := a.Parent
		if k != 'u' {
			source := a.ID
			if r.jumpKey == k && r.jumpTarget == a.ID {
				source = r.jumpSource
			}
			ids := s.index.inputs[source]
			if k == '.' {
				ids = s.index.outputs[source]
			}
			if len(ids) == 0 {
				return true
			}
			target = ids[(slices.Index(ids, a.ID)+1)%len(ids)]
			r.jumpKey, r.jumpTarget, r.jumpSource = k, target, source
			if len(ids) == 1 {
				r.jumpKey = 0
			}
		}
		if _, ok := s.index.byID[target]; ok {
			r.sel = selection{id: target, focus: r.sel.focus}
			r.hideSidebar = false
		}
		return true
	}
	if r.sel.focus || s.outline == nil {
		return false
	}
	o := s.outline
	group := s.currentHeading()
	switch k {
	case ' ', '\r', '\n':
		if group == nil && k == ' ' && !b.filtered() {
			group = s.index.groups[s.index.owners[a.ID]]
		}
		if group == nil {
			return false
		}
		b.expanded = maps.Clone(b.expanded)
		if b.expanded == nil {
			b.expanded = map[string]bool{}
		}
		b.expanded[group.ID] = s.currentHeading() != nil && !o.rows[o.cursor].open
		r.sel = selection{id: a.ID, group: group.ID}
		return true
	case keyUp, 'k', keyDown, 'j', keyHome, keyEnd, keyPgUp, keyPgDown:
		step := 1
		if l.left > 0 {
			step, _, _ = overviewRows(s, Scrubber{}, l.left, l.body)
		} else {
			step, _ = monitorRows(s, Scrubber{}, w, l.body)
		}
		next := o.rows[moveIndex(k, o.cursor, len(o.rows), max(1, step))]
		r.sel = selection{id: s.Page.Agents[next.agent].ID}
		if next.group != nil {
			r.sel.group = next.group.ID
			if next.open && !b.expanded[next.group.ID] {
				b.expanded = maps.Clone(b.expanded)
				if b.expanded == nil {
					b.expanded = map[string]bool{}
				}
				b.expanded[next.group.ID] = true
			}
		}
		return true
	}
	return false
}

func (s Snapshot) browseHint(sc Scrubber) string {
	b := s.browser
	if b.editing {
		return fmt.Sprintf(" Find · %s▏  %d matches · Enter select  Esc cancel", sc.Text(b.query), len(s.outline.rows))
	}
	if s.outline != nil && s.outline.outside {
		return " Outside filter · Esc return to matches"
	}
	if b.filtered() {
		return fmt.Sprintf(" %s %s · %d matches · / Find  s State  Esc clear", statusFilters[b.status], sc.Text(b.query), len(s.outline.rows))
	}
	return ""
}
