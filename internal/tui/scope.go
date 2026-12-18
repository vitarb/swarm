package tui

import (
	"maps"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

// Retain all placements for presentation mode, even from past checks.
func (r *runner) rememberPlacements(view *api.RunView) {
	if !r.cfg.Options.Scrub {
		return
	}
	for _, id := range view.Run.Order {
		for _, a := range view.Run.Tasks[id].Attempts {
			r.rememberNode(a.Node)
		}
	}
}

// Update the placement and polling lifetimes together. Once the last
// placement expires, leave host details and discard the old readings.
func (r *runner) updateHostsLocked(now time.Time) {
	if r.choice == browseRuns || r.cfg.Options.PanesOnly {
		r.hosts = nil
	} else {
		current := hostScope{}
		if r.errText == "" {
			current = activeHosts(r.page)
		}
		current.hold(r.hosts, now)
		r.hosts = current
		if len(r.hosts) == 0 {
			r.fleet, r.fleetID = false, ""
		}
	}
	needed := !r.cfg.Options.PanesOnly && (r.choice == browseRuns || len(r.hosts) > 0)
	if needed != r.nodesOn {
		r.nodesOn = needed
		if needed {
			notify(r.nodesWake)
		} else {
			r.nodes, r.nodesStale = nil, false
		}
	}
}

// Keep the last placements through a brief handoff. Only a real transition
// into waiting starts the clock. Quiet output and node polls never do.
const idleGrace = 3 * time.Second

// A zero deadline means the host is working. A published snapshot keeps
// its own map so a background update cannot move a cursor between frames.
type hostScope map[model.NodeID]time.Time

func activeHosts(p *ui.Page) hostScope {
	if p == nil || p.Run.Status == string(model.StatusClosed) || !slices.ContainsFunc(p.Agents, IsActive) {
		return nil
	}
	next := make(hostScope)
	for _, r := range p.Agents {
		if r.IsExecuting() && r.Node != "" {
			next[model.NodeID(r.Node)] = time.Time{}
		}
		for _, c := range r.Checks {
			if c.Node != "" {
				next[model.NodeID(c.Node)] = time.Time{}
			}
		}
	}
	return next
}

// A nil set denotes a settled or closed run. An empty set is a temporary
// gap in placement or a failed watch and may keep the previous host rows.
func (next hostScope) hold(previous hostScope, now time.Time) {
	if next == nil {
		return
	}
	for id, until := range previous {
		if _, active := next[id]; active {
			continue
		}
		if until.IsZero() {
			until = now.Add(idleGrace)
		}
		if now.Before(until) {
			next[id] = until
		}
	}
}

// The viewport and its keyboard cursor share the same ordered set of hosts.
// Keep the full snapshot for scrubbing text, including historical logs.
func (s Snapshot) visibleNodes() []api.NodeView {
	if s.Picking {
		return s.Nodes
	}
	nodes := make([]api.NodeView, 0, len(s.hosts))
	for _, id := range slices.Sorted(maps.Keys(s.hosts)) {
		n := api.NodeView{ID: id, State: awaitingReading}
		for _, sample := range s.Nodes {
			if sample.ID == id {
				n = sample
				break
			}
		}
		nodes = append(nodes, n)
	}
	return nodes
}

const awaitingReading = "awaiting reading"

func (s Snapshot) missingNodes() bool {
	return slices.ContainsFunc(s.Nodes, func(n api.NodeView) bool { return n.State == awaitingReading })
}

// Redaction outlives telemetry. Keep IDs in first-seen order, even when a
// check ran on a different machine and its final log names that machine.
func (r *runner) rememberNode(id model.NodeID) {
	if id != "" && !slices.Contains(r.knownNodes, string(id)) {
		r.knownNodes = append(r.knownNodes, string(id))
	}
}
