package ui

import (
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

func TestFleetSlots(t *testing.T) {
	nodes := []api.NodeView{
		{State: api.NodeReady, Attempts: 3, Waiting: 2, Info: api.NodeInfo{MaxTasks: 4}},
		{State: api.NodeReady, Attempts: 5, Waiting: 1, Info: api.NodeInfo{MaxTasks: 2}},
		{State: api.NodeDraining, Attempts: 3, Waiting: 1},
		{State: api.NodeReady, Attempts: 4, Waiting: 1, Info: api.NodeInfo{MaxTasks: 8, Problems: []string{"missing tool"}}},
		{State: api.NodeOffline, Attempts: 10, Waiting: 2},
	}
	// The overfull node cannot consume the first node's three free slots.
	want := SlotTotals{Busy: 10, Waiting: 5, Free: 3, Online: 4, Ready: 2}
	if got := FleetSlots(nodes); got != want {
		t.Errorf("mixed fleet = %+v, want %+v", got, want)
	}
	nodes[2].State = api.NodeReady
	want.Ready++
	want.Unlimited = true
	if got := FleetSlots(nodes); got != want {
		t.Errorf("unlimited fleet = %+v, want %+v", got, want)
	}
	if got := FleetSlots(nodes[4:]); got != (SlotTotals{}) {
		t.Errorf("offline fleet = %+v, want zero totals", got)
	}
}

func TestNodeStateAndBusySlots(t *testing.T) {
	n := api.NodeView{State: api.NodeReady, Attempts: 1, Waiting: 2}
	if got := BusySlots(n); got != 0 {
		t.Errorf("more waiting than held gave %d busy slots", got)
	}
	if got := NodeState(n); got != api.NodeReady {
		t.Errorf("healthy node state = %q", got)
	}
	n.Updating = true
	if got := NodeState(n); got != "updating" {
		t.Errorf("updating node state = %q, want updating", got)
	}
	if totals := FleetSlots([]api.NodeView{{State: api.NodeReady, Updating: true, Attempts: 1, Info: api.NodeInfo{MaxTasks: 4}}}); totals != (SlotTotals{Busy: 1, Online: 1}) {
		t.Errorf("updating node must not contribute free slots: %+v", totals)
	}
	n.Updating = false
	n.Info.Problems = []string{"missing tool"}
	for state, want := range map[string]string{
		api.NodeReady: "unhealthy", api.NodeDraining: api.NodeDraining, api.NodeOffline: api.NodeOffline,
	} {
		n.State = state
		if got := NodeState(n); got != want {
			t.Errorf("state %q with problems = %q, want %q", state, got, want)
		}
	}
}

func TestPiModelMatchesTheRequestedProvider(t *testing.T) {
	m := api.InferenceModel{Model: "direct/qwen4", State: api.ModelReady, Busy: 3, Slots: 4, Queued: 2}
	other := api.InferenceModel{Model: "other/qwen4", State: api.ModelSleeping, Summary: true}
	for _, tc := range []struct {
		request string
		models  []api.InferenceModel
		want    api.InferenceModel
	}{
		{"direct/qwen4", []api.InferenceModel{other, m}, m},
		{"other/qwen4", []api.InferenceModel{m, other}, other},
		{"qwen4", []api.InferenceModel{m}, m},
		{"qwen4", []api.InferenceModel{m, other}, api.InferenceModel{Model: "qwen4", State: api.ModelUnknown}},
		{"", []api.InferenceModel{m}, api.InferenceModel{State: api.ModelUnknown}},
		{"direct/qwen4", []api.InferenceModel{other}, api.InferenceModel{Model: "direct/qwen4", State: api.ModelUnknown}},
		{"direct/qwen4", nil, api.InferenceModel{Model: "direct/qwen4", State: api.ModelUnknown}},
	} {
		if got := PiModel(tc.models, tc.request); got != tc.want {
			t.Errorf("PiModel(%+v,%q) = %+v, want %+v", tc.models, tc.request, got, tc.want)
		}
	}
}
