package client

import (
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

func TestFilterAlertsForRun(t *testing.T) {
	alerts := []api.InsightFinding{
		{
			ID:       "timeout_incident:node-a:pi:qwen4:fix",
			Category: "timeout_incident",
			Severity: "high",
			Evidence: []api.InsightEvidence{{Node: "node-a", Model: "qwen4"}},
		},
		{
			ID:       "timeout_incident:node-a:pi:mistral:audit",
			Category: "timeout_incident",
			Severity: "high",
			Evidence: []api.InsightEvidence{{Node: "node-a", Model: "mistral"}},
		},
		{
			ID:       "config_hygiene:stale",
			Category: "config_and_run_hygiene",
			Severity: "high",
		},
	}

	// Empty run leaves all alerts visible.
	if got := filterAlertsForRun(alerts, nil); len(got) != 3 {
		t.Fatalf("nil agents: got %d alerts, want 3", len(got))
	}

	// Run using only mistral (via ResolvedModel) filters out qwen4 while keeping mistral and model-less hygiene alert.
	agents := []Agent{
		{ID: "a1", Harness: "pi", Models: []string{"fast", "mistral"}, ResolvedModel: "mistral"},
	}
	got := filterAlertsForRun(alerts, agents)
	if len(got) != 2 {
		t.Fatalf("filtered alerts = %+v, want 2", got)
	}
	if got[0].ID != "timeout_incident:node-a:pi:mistral:audit" || got[1].ID != "config_hygiene:stale" {
		t.Fatalf("unexpected filtered alerts: %+v", got)
	}
}
