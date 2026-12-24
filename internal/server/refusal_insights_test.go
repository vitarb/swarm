package server

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestInsightsReportsProviderRefusalHotspotsSeparately(t *testing.T) {
	h := newHarness(t)
	info := nodeInfo(1, 8, 16384, 8)
	info.Harnesses["codex"] = api.HarnessStatus{Installed: true, Ready: true, Models: []string{"gpt-6.2-sol"}}
	n := h.node("n1", info)

	spec := testSpec()
	spec.Defaults.Harness = "codex"
	run := h.run(spec)

	for _, id := range []model.TaskID{"w1", "w2"} {
		req := agentReq(id)
		req.Harness = "codex"
		req.Model = "gpt-6.2-sol"
		h.declare(run, Caller{}, req)
		a := n.assigned()[0]
		n.start(a)
		h.advance(2 * time.Second)
		n.finish(a, model.AttemptFinished{
			Outcome: model.OutcomeFailed,
			Error:   &model.Failure{Code: model.FailRefusal, Message: "violating our usage policy"},
			Metrics: model.Metrics{DurationMS: 2000},
		})
	}

	ins := h.e.Insights(7)
	found := false
	for _, f := range ins.Findings {
		if f.ID == "refusal_hotspot:codex:gpt-6.2-sol" {
			found = true
			if f.EvidenceAttempts != 2 || f.Severity != "warn" {
				t.Fatalf("unexpected refusal finding: %+v", f)
			}
		}
	}
	if !found {
		t.Fatalf("missing refusal_hotspot finding in %+v", ins.Findings)
	}
}
