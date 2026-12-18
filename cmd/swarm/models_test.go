package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

func TestNodesModels(t *testing.T) {
	nodes := []api.NodeView{
		{ID: "east", State: api.NodeReady, Attempts: 6, Info: api.NodeInfo{
			MaxTasks: 8,
			Harnesses: map[string]api.HarnessStatus{
				"pi":    {Ready: true, Models: []string{"local/small", "local/large", "cloud/*", "local/other"}},
				"codex": {Ready: true},
				"other": {Installed: true, Models: []string{"local/small"}},
			},
		}, Inference: []api.InferenceModel{
			{Model: "local/small", State: api.ModelReady, Slots: 4, Busy: 2, Queued: 3, Summary: true},
			{Model: "local/large", State: api.ModelSleeping, Slots: 2},
			{Model: "cloud/*", State: api.ModelReady, Slots: 4},
		}},
		{ID: "west", State: api.NodeDraining, Info: api.NodeInfo{
			Harnesses: map[string]api.HarnessStatus{"pi": {Ready: true, Models: []string{"local/*"}}},
		}, Inference: []api.InferenceModel{
			{Model: "local/small", State: api.ModelReady, Slots: 2, Busy: -1},
			{Model: "local/loading", State: api.ModelLoading},
			{Model: "local/noslots", State: api.ModelReady},
			{Model: "local/unknown", State: api.ModelUnknown},
			{Model: "local/off", State: api.ModelOffline},
		}},
		{ID: "down", State: api.NodeOffline, Info: api.NodeInfo{
			Harnesses: map[string]api.HarnessStatus{"pi": {Ready: true, Models: []string{"local/small"}}},
		}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Health{OK: true, Protocol: api.ProtocolVersion})
	})
	mux.HandleFunc("GET /v1/nodes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(nodes)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	m := newMachine(t, "")
	m.vars["SWARM_NO_AUTOSTART"] = "1"
	m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n", srv.URL))

	code, out := m.sh("nodes", "--models")
	if code != exitOK {
		t.Fatalf("nodes --models exited %d: %s", code, out)
	}
	// A live probe replaces only the exact Pi selector on this node. A
	// provider wildcard stays inventory even if a specific model is awake.
	want := []string{
		"NODE STATE HARNESS MODEL INFERENCE",
		"east ready codex unreported -",
		"east ready other (not ready) local/small inventory only",
		"east ready pi cloud/* inventory only",
		"east ready pi local/large sleeping",
		"east ready pi local/other inventory only",
		"east ready pi local/small ready, 2/4 slots busy, 3 queued, title model",
		"west draining pi local/* inventory only",
		"west draining pi local/loading loading",
		"west draining pi local/noslots ready, slots unknown",
		"west draining pi local/off offline",
		"west draining pi local/small ready, 2 slots, usage unknown",
		"west draining pi local/unknown unknown",
		"down offline pi local/small inventory only",
	}
	var got []string
	for line := range strings.Lines(out) {
		got = append(got, strings.Join(strings.Fields(line), " "))
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("nodes --models:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}
	for _, args := range [][]string{{"nodes", "--json"}, {"nodes", "--models", "--json"}} {
		code, out := m.sh(args...)
		var got []api.NodeView
		if code != exitOK || json.Unmarshal([]byte(out), &got) != nil || !reflect.DeepEqual(got, nodes) {
			t.Errorf("%v lost node data: %s", args, out)
		}
	}
}
