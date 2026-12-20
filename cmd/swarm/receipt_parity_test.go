package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/client"
)

func TestInspectReceiptParity(t *testing.T) {
	e := newLeadEnv(t)
	write(t, filepath.Join(e.repo, "swarm.toml"), `[workspace]
deps = "none"
[defaults]
memory_mib = 256
`)

	// Spawn a held task (0 attempts) and a real completed task (1 attempt).
	planJSON := `{
		"goal": "receipt parity",
		"tasks": [
			{"id": "done1", "harness": "fake", "task": "FAKE_PUBLISH:out.txt:ok\nFAKE_WRITE:f.txt:hi\nFAKE_RESULT:all good"},
			{"id": "held1", "harness": "fake", "hold": true, "task": "FAKE_RESULT:never"}
		]
	}`
	stdin = strings.NewReader(planJSON)
	e.must("plan", "-", "--json")
	e.must("wait", "done1", "--timeout", "60")

	// Never-started held task must serialize `"attempts": []` (non-nil) on CLI JSON.
	rawHeld := e.must("inspect", "held1", "--json")
	var heldMap map[string]any
	if err := json.Unmarshal([]byte(rawHeld), &heldMap); err != nil {
		t.Fatalf("unmarshal held inspect: %v\n%s", err, rawHeld)
	}
	arr, ok := heldMap["attempts"].([]any)
	if !ok || len(arr) != 0 {
		t.Fatalf("expected non-nil empty attempts array on CLI JSON, got %#v\n%s", heldMap["attempts"], rawHeld)
	}

	// Completed task receipt must include canonical lifecycle timestamps, queue_ms,
	// duration_ms, phase, cause, patch_sha, result_sha, and published files.
	rawDone := e.must("inspect", "done1", "--json")
	var got struct {
		Agent    *client.Agent    `json:"agent"`
		Attempts []client.Attempt `json:"attempts"`
	}
	if err := json.Unmarshal([]byte(rawDone), &got); err != nil {
		t.Fatalf("unmarshal done1 inspect: %v\n%s", err, rawDone)
	}
	if got.Agent == nil || got.Agent.HasActiveAttempts || len(got.Attempts) != 1 {
		t.Fatalf("unexpected done1 receipt envelope: agent=%+v attempts=%d", got.Agent, len(got.Attempts))
	}
	rcpt := got.Attempts[0]
	if rcpt.Cause == "" || rcpt.Phase != "finished" || rcpt.Outcome != "done" {
		t.Fatalf("missing lifecycle fields: %+v", rcpt)
	}
	if rcpt.CreatedAt.IsZero() || rcpt.PlacedAt.IsZero() || rcpt.StartedAt.IsZero() || rcpt.FinishedAt.IsZero() {
		t.Fatalf("missing timestamps: %+v", rcpt)
	}
	if rcpt.QueueMS == nil || rcpt.DurationMS == nil {
		t.Fatalf("missing queue_ms/duration_ms: %+v", rcpt)
	}
	if rcpt.PatchSHA == "" || rcpt.ResultSHA == "" || len(rcpt.Published) != 1 || rcpt.Published[0] != "out.txt" {
		t.Fatalf("missing artifact refs: %+v", rcpt)
	}

	// Status JSON surfaces LeadAttention for the held ready gate and unapplied done1 patch.
	rawStatus := e.must("status", "--json")
	var st client.StatusResult
	if err := json.Unmarshal([]byte(rawStatus), &st); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if len(st.Attention) == 0 {
		t.Fatalf("expected LeadAttention items in status --json, got none")
	}
}
