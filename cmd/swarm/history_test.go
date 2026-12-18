package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
)

func TestInspectHistory(t *testing.T) {
	start := time.Now().Add(-time.Minute)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.Health{OK: true, Protocol: api.ProtocolVersion})
	})
	mux.HandleFunc("GET /v1/runs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]api.RunSummary{{ID: "run1"}, {ID: "run2"}})
	})
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("run")
		agent := model.TaskID("a" + strings.TrimPrefix(id, "run"))
		run := &model.Run{ID: model.RunID(id), Created: start, Status: model.StatusOpen, Order: []model.TaskID{agent},
			Tasks: map[model.TaskID]*model.Task{agent: {Spec: model.TaskSpec{ID: agent, Kind: model.KindAgent}, State: model.StateRunning}}}
		_ = json.NewEncoder(w).Encode(api.RunView{Run: run, History: []api.Milestone{
			{Seq: 2, Time: start.Add(time.Second), Kind: "start", Text: "started " + string(agent)},
		}})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	m := newMachine(t, "")
	m.vars["SWARM_NO_AUTOSTART"] = "1"
	m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n", srv.URL))
	code, out := m.sh("inspect", "a1", "history", "--session", "chosen")
	if code != exitOK || !strings.Contains(out, "Run run1") || !strings.Contains(out, "started a1") || strings.Contains(out, "started a2") {
		t.Fatalf("inspect history exited %d: %s", code, out)
	}
	code, raw := m.sh("inspect", "a1", "history", "--session", "chosen", "--json", "--max-bytes", "8")
	var in client.Inspection
	if code != exitOK || json.Unmarshal([]byte(raw), &in) != nil || in.Text != "Run run1" || !in.Truncated || in.Bytes <= 8 {
		t.Fatalf("inspect history --json exited %d: %s", code, raw)
	}
}
