package tui

import (
	"slices"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/ui"
)

// Selection is by ID. In automatic mode the executing agent is derived
// from the new page each time, never from an old row number.
type selection struct {
	id, messageID, group string
	itemID               string // published path in Files, selected attempt in Log
	focus, fault         bool
	view                 string
	check, scroll        int
}

// Tab and the footer offer the same set of views. The automatic
// preview only needs its own stop when it shows live activity.
type agentTab struct {
	hotkey      key
	view, label string
	available   bool
}

func agentTabs(row ui.Row) []agentTab {
	auto, _, _ := inspectorView(Snapshot{}, row)
	return []agentTab{
		{0, "", "", auto == ""},
		{'l', client.ViewLog, "Log", true},
		{'c', client.ViewChecks, "Checks", len(row.Checks) > 0},
		{'d', client.ViewDiff, "Diff", row.Patch != nil},
		{'v', client.ViewResult, "Result", row.Result != ""},
		{'p', client.ViewFiles, "Files", len(row.Files) > 0},
	}
}

// Dispatch against the frame the user saw, even if a newer page (with a
// different tree order) arrived between the last paint and the key press.
func (r *runner) handleKey(k key, s Snapshot, w, h int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	opts := r.cfg.Options
	defer notify(r.logsWake)
	if r.browser.editing && k != 3 {
		r.editQuery(k, s)
		return false
	}
	if k != ',' && k != '.' {
		r.jumpKey = 0
	}
	l := s.layout(opts, w, h)
	body := max(1, l.body)
	if k == 'q' || k == 'Q' || k == 3 {
		return true
	}
	if k == '?' || r.help {
		switch k {
		case '?', 27:
			r.help = !r.help
			r.helpScroll = 0
		case keyUp, 'k':
			r.helpScroll--
		case keyDown, 'j':
			r.helpScroll++
		case keyPgUp:
			r.helpScroll -= body
		case keyPgDown:
			r.helpScroll += body
		case keyHome:
			r.helpScroll = 0
		case keyEnd:
			r.helpScroll = max(0, len(l.help)-body)
		}
		r.helpScroll = min(max(0, len(l.help)-body), max(0, r.helpScroll))
		return false
	}
	// Fleet is an overlay. Its cursor never changes the run, agent or tab.
	if !opts.PanesOnly && (k == 'f' || k == 'F' || r.fleet) {
		s.Nodes = s.visibleNodes()
		switch {
		case !s.Picking && len(s.Nodes) == 0:
			return false
		case !r.fleet:
			r.fleet = true
			if i := s.nodeIndex(); i >= 0 {
				r.fleetID = string(s.Nodes[i].ID)
			}
		case k == 'f' || k == 'F' || k == 27:
			r.fleet, r.fleetID = false, ""
		case len(s.Nodes) > 0 && !s.NodesStale:
			_, height, _, _ := s.fleetSize(w, body)
			i := moveIndex(k, s.nodeIndex(), len(s.Nodes), max(1, height-1))
			r.fleetID = string(s.Nodes[i].ID)
		}
		return false
	}
	if k == '0' {
		r.browser = agentBrowser{}
		r.sel = selection{}
		r.history = historySelection{}
		if len(r.runs) > 0 {
			r.switchRunLocked(string(r.runs[0].ID))
		}
		r.activeID, r.choice = r.watchID(), followRun
		notify(r.runsWake)
		notify(r.logsWake)
		return false
	}
	if r.choice == browseRuns {
		r.movePicker(k, s.Runs, body)
		return false
	}
	if r.history.open && k != 'r' && k != 'R' {
		r.moveHistory(k, s, l, w)
		return false
	}
	if k == 27 && !r.sel.focus && !r.sel.fault && r.browser.filtered() {
		if s.outline == nil || !s.outline.outside {
			r.browser.query, r.browser.status = "", 0
		}
		r.sel = selection{}
		return false
	}
	// The run list is the root. An agent's tabs share a single level.
	if k == 'r' || k == 'R' || k == 27 {
		if k == 27 && (r.sel.focus || r.sel.fault) {
			r.sel = selection{id: r.sel.id}
			if (s.HideSidebar || opts.PanesOnly) && l.index >= 0 && !s.Page.Agents[l.index].IsExecuting() {
				// Return from attention or an inspector to automatic live selection.
				r.sel = selection{}
			}
		} else {
			r.choice, r.pickerID = browseRuns, r.activeID
			r.hideSidebar, r.sel = false, selection{}
			r.history = historySelection{}
			notify(r.logsWake)
			notify(r.runsWake)
		}
		return false
	}
	if s.Page == nil || r.page == nil || s.Page.Run.ID != r.page.Run.ID {
		return false
	}
	if (k == 'h' || k == 'H') && !r.sel.fault {
		r.history = historySelection{open: true, initialized: true, previous: r.sel, items: historyRows(s.Page, opts.Scrub)}
		return false
	}
	if (k == 'b' || k == 'B') && !r.sel.fault && len(s.Page.Board) > 0 {
		r.history = historySelection{
			open: true, boardMode: true, initialized: true, previous: r.sel,
			items:     boardHistoryRows(s.Page, opts.Scrub, false),
			boardKeys: boardStateSnapshot(s.Page),
		}
		return false
	}
	if (k == 't' || k == 'T') && !r.sel.fault && !r.sel.focus && len(s.Page.Board) > 0 {
		r.progressLog = !r.progressLog
		return false
	}
	if k == 'a' || k == 'A' {
		r.nextAttention(s)
		return false
	}
	if !opts.PanesOnly && !r.sel.fault && r.browseKey(k, s, l, w) {
		return false
	}
	idx := l.index
	if idx < 0 || r.sel.fault {
		return false
	}
	rows := s.Page.Agents
	row := rows[idx]
	if k >= '1' && k <= '9' {
		if i := int(k - '1'); i < len(rows) && rows[i].ID != s.PinnedID {
			r.sel = selection{id: rows[i].ID, focus: true}
		}
		return false
	}
	switch k {
	case '\r', '\n':
		if !r.sel.focus {
			r.sel = selection{id: row.ID, focus: true}
		}
	case 'g', 'G':
		if !r.sel.focus && !opts.PanesOnly && slices.ContainsFunc(rows, ui.Row.IsExecuting) {
			r.hideSidebar = !r.hideSidebar
		}
	case keyLeft, keyRight:
		delta := 1
		if k == keyLeft {
			delta = -1
		}
		if r.sel.focus {
			if len(rows) > 1 {
				next := rows[(idx+delta+len(rows))%len(rows)]
				view := r.sel.view
				if view == client.ViewFiles && len(next.Files) == 0 {
					view = ""
				}
				r.sel = selection{id: next.ID, focus: true, view: view, check: preferredCheck(next)}
			}
		} else if active := l.page.tiles; len(active) > 0 {
			next := l.page.adjacent(delta)
			if len(active) <= l.page.size {
				i := slices.Index(active, idx)
				if i < 0 && delta < 0 {
					i = 0
				}
				next = active[(i+delta+len(active))%len(active)]
			}
			if next != idx {
				r.sel = selection{id: rows[next].ID}
			}
		}
	case keyUp, 'k', keyDown, 'j', keyHome, keyEnd, keyPgUp, keyPgDown:
		if r.sel.focus {
			sc := s.scrubber(opts.Scrub)
			r.sel.scroll = inspectorScroll(k, s, row, sc, w, body)
			return false
		}
		step := 1
		dest := idx
		if l.left == 0 && len(l.page.tiles) > 0 {
			live := l.page.tiles
			dest = live[moveIndex(k, slices.Index(live, idx), len(live), l.page.size)]
		} else {
			if k == keyPgUp || k == keyPgDown {
				s.Nodes = s.visibleNodes()
				if l.left > 0 {
					step, _, _ = overviewRows(s, Scrubber{}, l.left, body)
				} else {
					step, _ = monitorRows(s, Scrubber{}, w, body)
				}
			}
			dest = moveIndex(k, idx, len(rows), max(1, step))
		}
		if dest != idx {
			r.sel = selection{id: rows[dest].ID}
		}
	default:
		view, itemID := "", ""
		check := preferredCheck(row)
		switch k {
		case '[', ']':
			delta := 1
			if k == '[' {
				delta = -1
			}
			current, _, i := inspectorView(s, row)
			switch current {
			case client.ViewFiles:
				if n := len(row.Files); n > 1 {
					view, itemID = current, row.Files[(i+delta+n)%n].Path
				} else {
					return false
				}
			case client.ViewLog:
				if n := len(row.Attempts); n > 1 {
					view, itemID = current, row.Attempts[(i+delta+n)%n].ID
				} else {
					return false
				}
			default:
				if current != client.ViewChecks || len(row.Checks) < 2 {
					return false
				}
				view = client.ViewChecks
				check = (i + delta + len(row.Checks)) % len(row.Checks)
			}
		case '\t', keyBackTab:
			delta := 1
			if k == keyBackTab {
				delta = -1
			}
			current, _, _ := inspectorView(s, row)
			tabs := agentTabs(row)
			i := slices.IndexFunc(tabs, func(t agentTab) bool { return t.view == current })
			for {
				i = (i + delta + len(tabs)) % len(tabs)
				if tabs[i].available {
					view = tabs[i].view
					break
				}
			}
		default:
			if k >= 'A' && k <= 'Z' {
				k += 'a' - 'A'
			}
			tabs := agentTabs(row)
			i := slices.IndexFunc(tabs, func(t agentTab) bool { return t.hotkey == k })
			if k == 0 || i < 0 {
				return false
			}
			view = tabs[i].view
		}
		if view == client.ViewFiles && itemID == "" {
			if len(row.Files) == 0 {
				return false
			}
			itemID = row.Files[0].Path
		}
		r.sel = selection{id: row.ID, focus: true, view: view, itemID: itemID, check: check, messageID: r.sel.messageID}
	}
	return false
}

func moveIndex(k key, index, count, step int) int {
	switch k {
	case keyUp, 'k':
		index--
	case keyDown, 'j':
		index++
	case keyPgUp:
		index -= step
	case keyPgDown:
		index += step
	case keyHome:
		index = 0
	case keyEnd:
		index = count - 1
	}
	return max(0, min(count-1, index))
}

func (r *runner) movePicker(k key, runs []api.RunSummary, body int) {
	switch k {
	case 's', 'S':
		r.pickerSort = (r.pickerSort + 1) % runSortCount
		return
	case 'o', 'O':
		r.pickerOpenOnly = !r.pickerOpenOnly
		r.syncPickerSelectionLocked()
		return
	case 'r', 'R':
		choices, _ := pickerRepoChoices(r.runs)
		if len(choices) <= 1 {
			if r.pickerRepo.Value != "" {
				r.pickerRepo = api.RepoIdentity{}
				r.syncPickerSelectionLocked()
			}
			return
		}
		if r.pickerRepo.Value == "" {
			r.pickerRepo = choices[0]
		} else if idx := slices.Index(choices, r.pickerRepo); idx >= 0 && idx+1 < len(choices) {
			r.pickerRepo = choices[idx+1]
		} else {
			r.pickerRepo = api.RepoIdentity{}
		}
		r.syncPickerSelectionLocked()
		return
	}
	if len(runs) == 0 {
		return
	}
	i := max(0, slices.IndexFunc(runs, func(run api.RunSummary) bool { return string(run.ID) == r.pickerID }))
	r.switchRunLocked(string(runs[moveIndex(k, i, len(runs), pickerCapacity(body))].ID))
	if k == '\r' || k == '\n' {
		r.choice, r.activeID = fixedRun, r.pickerID
		notify(r.logsWake)
	}
}

func (r *runner) nextAttention(s Snapshot) {
	if s.Page == nil || len(s.Page.Attention) == 0 {
		return
	}
	items := s.Page.Attention
	current := slices.IndexFunc(items, func(a ui.Attention) bool {
		if a.Kind == ui.AttnFault {
			return r.sel.fault
		}
		return r.sel.focus && a.Agent == r.sel.id && a.MessageID == r.sel.messageID
	})
	a := items[(current+1)%len(items)]
	r.sel = selection{id: a.Agent, messageID: a.MessageID, fault: a.Kind == ui.AttnFault, focus: a.Agent != ""}
	if a.Kind == ui.AttnUnapplied {
		r.sel.view = client.ViewDiff
	}
}
