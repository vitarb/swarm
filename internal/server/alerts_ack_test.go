package server

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

func TestAckAlertsPersistsAndResurfacesOnNewEvidence(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st := newMemStore()
	e, err := New(st, Config{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	addTimeout := func(run model.RunID, att model.AttemptID, ago time.Duration) {
		e.obs.upsert(&attemptObs{
			key: obsKey{run: run, attempt: att}, seq: 1,
			finishedAt: now.Add(-ago), node: "node-a", harness: "pi", model: "local/qwen",
			stage: "fix", workloadClass: "impl", timeoutClass: "medium",
			outcome: model.OutcomeTimedOut, failureCode: model.FailTimeout, wallS: 600,
		})
		e.obs.sortOrder()
	}
	addTimeout("r1", "r1-1", 48*time.Hour)
	addTimeout("r1", "r1-2", 47*time.Hour)

	ins := e.Insights(7)
	if len(ins.Alerts) != 1 {
		t.Fatalf("expected 1 active alert, got %+v", ins.Alerts)
	}
	id := ins.Alerts[0].ID

	// Unknown alert id fails cleanly.
	if _, err := e.AckAlerts([]string{"timeout_incident:missing"}, false); err == nil {
		t.Fatal("expected error for unknown alert id")
	}

	// Ack all active alerts: disappears from Alerts, marked Acked in Findings.
	resp, err := e.AckAlerts(nil, true)
	if err != nil || len(resp.Acked) != 1 || resp.Acked[0] != id {
		t.Fatalf("AckAlerts(all): resp=%+v err=%v", resp, err)
	}
	ins2 := e.Insights(7)
	if len(ins2.Alerts) != 0 {
		t.Fatalf("expected 0 active alerts after ack, got %+v", ins2.Alerts)
	}
	foundAcked := false
	for _, f := range ins2.Findings {
		if f.ID == id && f.Acked {
			foundAcked = true
		}
	}
	if !foundAcked {
		t.Fatalf("expected finding %q marked Acked in %+v", id, ins2.Findings)
	}

	// Ack survives reload from the same store.
	e2, err := New(st, Config{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	addObsCopy := func(target *Engine) {
		for _, o := range e.obs.order {
			cp := *o
			target.obs.upsert(&cp)
		}
		target.obs.sortOrder()
	}
	addObsCopy(e2)
	if got := e2.Insights(7).Alerts; len(got) != 0 {
		t.Fatalf("expected ack to persist across reload, got %+v", got)
	}

	// New timeout increments EvidenceAttempts -> alert automatically re-surfaces!
	e2.obs.upsert(&attemptObs{
		key: obsKey{run: "r2", attempt: "r2-1"}, seq: 1,
		finishedAt: now.Add(-1 * time.Hour), node: "node-a", harness: "pi", model: "local/qwen",
		stage: "fix", workloadClass: "impl", timeoutClass: "medium",
		outcome: model.OutcomeTimedOut, failureCode: model.FailTimeout, wallS: 600,
	})
	e2.obs.sortOrder()
	resurfaced := false
	for _, al := range e2.Insights(7).Alerts {
		if al.ID == id && !al.Acked && al.EvidenceAttempts == 3 {
			resurfaced = true
		}
	}
	if !resurfaced {
		t.Fatalf("expected alert %q to re-surface on new evidence, got %+v", id, e2.Insights(7).Alerts)
	}
}
