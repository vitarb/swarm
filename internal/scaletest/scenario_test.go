package scaletest

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// A summary for a background run must still match the detail fetched after
// switching runs. Tests mutate progress and state to simulate live updates.
func TestMonitorSnapshots(t *testing.T) {
	for _, cfg := range []Scenario{{Agents: 70}, {Agents: 70, AllRunning: true, Flat: true, Now: Now.Add(time.Hour)}} {
		sums := cfg.Summaries(2)
		sum := sums[1]
		v := cfg.View(1)
		r := v.Run
		if err := r.Spec.Validate(); err != nil {
			t.Fatal(err)
		}
		if sum.ID != r.ID || sum.Goal != r.Spec.Goal || sum.Seq != r.Seq || !sum.Updated.Equal(cfg.now()) {
			t.Fatal("summary does not match detail")
		}
		agents := 0
		for _, task := range r.Tasks {
			if err := task.Spec.Validate(); err != nil {
				t.Fatal(err)
			}
			if task.Spec.Kind == model.KindAgent {
				agents++
			}
			for _, a := range task.Attempts {
				if r.Attempt(a.ID) != a {
					t.Fatalf("incorrect attempt index for %s", a.ID)
				}
			}
		}
		if agents != cfg.Agents || agents != sum.Agents || len(v.Live) != sum.AgentStates[model.StateRunning] {
			t.Fatal("inconsistent agent counts")
		}
		if cfg.AllRunning && sum.ExecutingAgents() != agents {
			t.Fatal("active workload includes inactive agents")
		}
		if !cfg.AllRunning && (sum.BoardCount == 0 || sum.Waiting == 0 || sum.Attention == 0) {
			t.Fatal("mixed workload is missing board, wait, or attention traffic")
		}
		active := 0
		for _, n := range cfg.Nodes() {
			active += n.Attempts
		}
		if active != len(v.Live) {
			t.Fatalf("nodes account for %d of %d live attempts", active, len(v.Live))
		}
		sum.Tasks[model.StateRunning]++
		if sums[0].Tasks[model.StateRunning] != len(v.Live) {
			t.Fatal("runs share mutable state")
		}
	}
}
