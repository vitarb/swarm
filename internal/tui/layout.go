package tui

import (
	"slices"

	"github.com/vitarb/swarm/internal/ui"
)

// Rect is a terminal cell rectangle (0-based top-left, width x height).
type Rect struct {
	X, Y, W, H int
}

const (
	maxVisibleTiles = 6
	minTileWidth    = 37 // enough for a file, a short code line and activity
	minTileHeight   = 8  // borders, file, four preview lines and current activity
)

// IsActive reports whether an agent row has not yet settled (including running,
// placed, pending, blocked, or done with checks still running).
func IsActive(r ui.Row) bool {
	return !r.Settled
}

// A single viewport calculation drives rendering, preview requests and keys.
// The sidebar owns the agent list, so the grid beside it needs no ribbon.
type layout struct {
	footer, brief, attention, scrub bool
	body, left, right               int
	index                           int
	page                            tilePage
	help                            [][2]string
}

func (s Snapshot) layout(opts Options, w, h int) layout {
	l := layout{scrub: opts.Scrub, body: h - 1, right: w, index: s.selectedIndex(opts)}
	if !s.Picking && !s.Help && !s.Fleet && !s.history.open && s.Page != nil {
		l.brief = !opts.PanesOnly && !s.ShowFault && s.PinnedID == "" && h >= 12 && w >= 44
		l.attention = len(s.Page.Attention) > 0 && h >= 3
		if l.brief || l.attention {
			l.body--
		}
	}
	if (!opts.PanesOnly || s.Picking || s.Help || s.history.open || s.PinnedID != "" || s.ShowFault) && h >= 8 {
		l.footer = true
		l.body--
	}
	if s.Help {
		l.help = shortcuts
		if opts.PanesOnly {
			l.help = slices.DeleteFunc(slices.Clone(shortcuts), func(binding [2]string) bool {
				switch binding[0] {
				case "f", "g", "/   s", "z   Space", "u   ,   .", "←N   →N":
					return true
				}
				return false
			})
		}
	}
	if s.history.open {
		if !s.history.evidence {
			l.index = -1 // History selects its own immutable source.
		}
		return l
	}
	if l.index < 0 || s.Picking || s.Help || s.Fleet || s.PinnedID != "" || s.ShowFault {
		return l
	}
	// The run has one layout. Show the timeline alongside live tiles when
	// there is room, otherwise stack it above the selected worker.
	rows := s.Page.Agents
	if !opts.PanesOnly && !(s.HideSidebar && rows[l.index].IsExecuting()) {
		if w < 78 || l.body < minTileHeight+1 {
			return l
		}
		l.left = max(35, min(w*3/8, w-1-2*minTileWidth))
		l.right = w - l.left - 1
	}
	if s.index == nil {
		l.page = selectTiles(rows, rows[l.index].ID, l.right, l.body, l.left > 0)
	} else {
		p := tilePage{selected: -1}
		if o := s.outline; o != nil && o.matches != nil {
			for _, i := range o.matches {
				if rows[i].IsExecuting() {
					p.tiles = append(p.tiles, i)
				} else if l.left == 0 {
					p.ribbon = append(p.ribbon, i)
				}
			}
		} else {
			p.tiles = s.index.live
			if l.left == 0 {
				p.ribbon = s.index.other
			}
		}
		zoom, _ := slices.BinarySearch(p.tiles, l.index)
		if zoom >= len(p.tiles) || p.tiles[zoom] != l.index {
			zoom = 0
		}
		l.page = p.arrange(zoom, l.right, l.body, l.left > 0)
	}
	return l
}

func (s Snapshot) selectedIndex(opts Options) int {
	if s.Page == nil || len(s.Page.Agents) == 0 {
		return -1
	}
	if o := s.outline; o != nil && (s.browser.filtered() || s.browser.editing || s.group != "") {
		if len(o.rows) == 0 {
			return -1
		}
		return o.rows[o.cursor].agent
	}
	rows := s.Page.Agents
	id := s.SelectedID
	if s.PinnedID != "" {
		id = s.PinnedID
	}
	focus := -1
	if s.index != nil {
		focus = s.index.defaultIndex
	} else {
		focus = s.Page.DefaultIndex()
	}
	onlyLive := s.PinnedID == "" && (s.HideSidebar || opts.PanesOnly) && rows[focus].IsExecuting()
	if id != "" && s.index != nil {
		if i, ok := s.index.byID[id]; ok {
			if !onlyLive || rows[i].IsExecuting() {
				return i
			}
			// When a selected tile settles, keep the grid near it. The
			// original selection still applies if that agent resumes.
			live := s.index.live
			next, _ := slices.BinarySearch(live, i)
			return live[min(next, len(live)-1)]
		}
	} else if id != "" {
		if i := slices.IndexFunc(rows, func(r ui.Row) bool { return r.ID == id && (!onlyLive || r.IsExecuting()) }); i >= 0 {
			return i
		}
	}
	return focus
}

// tilePage holds indices in the complete agent list so shortcuts stay the
// same in the monitor, in a paged grid and when a sibling stops running.
type tilePage struct {
	tiles, ribbon []int // all executing and collapsed agents, respectively
	first, size   int   // page start and capacity within tiles
	selected      int   // index in the complete list, -1 if nothing is executing
	rects         []Rect
}

func (p tilePage) visible() []int {
	return p.tiles[p.first:min(p.first+p.size, len(p.tiles))]
}

// Wrap by page, even when the last page has a single worker.
func (p tilePage) adjacent(delta int) int {
	if len(p.tiles) <= p.size {
		return p.selected
	}
	pages := (len(p.tiles) + p.size - 1) / p.size
	next := (p.first/p.size + delta + pages) % pages
	return p.tiles[next*p.size]
}

func selectTiles(rows []ui.Row, selectedID string, w, h int, alongside bool) tilePage {
	p := tilePage{selected: -1}
	selected := 0
	for i, r := range rows {
		if !r.IsExecuting() {
			if !alongside {
				p.ribbon = append(p.ribbon, i)
			}
			continue
		}
		if r.ID == selectedID {
			selected = len(p.tiles)
		}
		p.tiles = append(p.tiles, i)
	}
	return p.arrange(selected, w, h, alongside)
}

func (p tilePage) arrange(selected, w, h int, alongside bool) tilePage {
	if len(p.tiles) == 0 {
		return p
	}
	if alongside {
		h-- // live-agent heading includes the page counter
	}
	columns := 1
	if w >= 2*minTileWidth {
		columns = 2
	}
	capacity := func(height int) int { return min(maxVisibleTiles, max(1, height/minTileHeight*columns)) }
	if !alongside && h > 1 && (len(p.ribbon) > 0 || len(p.tiles) > capacity(h)) {
		h--
	}
	p.size = capacity(h)
	p.selected = p.tiles[selected]
	p.first = selected / p.size * p.size
	p.rects = computeTiles(len(p.visible()), w, h, columns)
	return p
}

// Give an odd worker the extra height in the left column. Equal rows
// read left to right, matching the shortcut order.
func computeTiles(n, w, h, columns int) []Rect {
	if n <= 0 || w <= 0 || h <= 0 {
		return nil
	}
	if n == 1 || columns == 1 {
		return stackRows(min(n, maxVisibleTiles, h), w, h)
	}
	n = min(n, maxVisibleTiles, 2*h)
	left := stackRows(n/2, w/2, h)
	right := stackRows(n-n/2, w-w/2, h)
	for i := range right {
		right[i].X = w / 2
	}
	if len(left) == len(right) {
		var rects []Rect
		for i := range left {
			rects = append(rects, left[i], right[i])
		}
		return rects
	}
	return append(left, right...)
}

func stackRows(n, w, h int) []Rect {
	out := make([]Rect, n)
	for i := range out {
		y := i * h / n
		out[i] = Rect{Y: y, W: w, H: (i+1)*h/n - y}
	}
	return out
}
