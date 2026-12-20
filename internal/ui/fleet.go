package ui

import (
	"fmt"

	"github.com/vitarb/swarm/internal/api"
)

// NodeState distinguishes a ready node with failed host prerequisites or a
// pending binary update.
func NodeState(n api.NodeView) string {
	if n.State == api.NodeReady && len(n.Info.Problems) > 0 {
		return "unhealthy"
	}
	if n.State == api.NodeReady && n.Updating {
		return "updating"
	}
	return n.State
}

// BusySlots counts held attempts that still occupy a slot.
func BusySlots(n api.NodeView) int {
	return max(0, n.Attempts-n.Waiting)
}

// SlotTotals counts work and capacity across online nodes.
type SlotTotals struct {
	Busy, Waiting, Free int
	Online, Ready       int
	Unlimited           bool // at least one ready node has no slot limit
}

// FleetSlots includes work on draining and unhealthy hosts. Only ready
// hosts contribute free slots, each capped at its own remaining capacity.
func FleetSlots(nodes []api.NodeView) SlotTotals {
	var total SlotTotals
	for _, n := range nodes {
		state := NodeState(n)
		if state == api.NodeOffline {
			continue
		}
		busy := BusySlots(n)
		total.Online++
		total.Busy += busy
		total.Waiting += n.Waiting
		if state == api.NodeReady {
			total.Ready++
			total.Unlimited = total.Unlimited || n.Info.MaxTasks == 0
			total.Free += max(0, n.Info.MaxTasks-busy)
		}
	}
	return total
}

// PiModel returns the requested selector's node-local reading. A bare ID
// must resolve uniquely. A missing selector can reserve several endpoints
// for scheduling, but none can be identified as the one in use.
func PiModel(models []api.InferenceModel, requested string) api.InferenceModel {
	unknown := api.InferenceModel{Model: requested, State: api.ModelUnknown}
	if requested == "" {
		return unknown
	}
	var selected api.InferenceModel
	for _, m := range models {
		if !api.PiUsesModel(m.Model, requested) {
			continue
		}
		if selected.Model != "" {
			return unknown
		}
		selected = m
	}
	if selected.Model == "" {
		return unknown
	}
	return selected
}

// InferenceStatus describes request-slot use independently of agent slots.
// Some backends cannot report occupancy without resetting their idle timer.
func InferenceStatus(m api.InferenceModel) string {
	s := m.State
	if s == "" {
		s = api.ModelUnknown
	}
	if m.State == api.ModelReady && m.Slots > 0 {
		if m.Busy < 0 {
			s += fmt.Sprintf(", %d slots, usage unknown", m.Slots)
		} else {
			s += fmt.Sprintf(", %d/%d slots busy", m.Busy, m.Slots)
		}
	} else if m.State == api.ModelReady {
		s += ", slots unknown"
	}
	if m.Queued > 0 {
		s += fmt.Sprintf(", %d queued", m.Queued)
	}
	if m.ContextWindow > 0 {
		s += fmt.Sprintf(", ctx %s", formatContextTokens(m.ContextWindow))
	}
	return s
}

func formatContextTokens(n int) string {
	if n >= 1000 && n%1000 == 0 {
		return fmt.Sprintf("%dk", n/1000)
	}
	if n >= 1024 && n%1024 == 0 {
		return fmt.Sprintf("%dKi", n/1024)
	}
	if n >= 10000 {
		return fmt.Sprintf("%dk", n/1000)
	}
	return fmt.Sprintf("%d", n)
}
