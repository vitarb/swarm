package main

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strconv"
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

	// A sibling is still held. Deliver the completed attempt immediately,
	// preserving the inspection schema and a durable replay cursor.
	run := got.Agent.Run
	var first client.Receipt
	raw := e.must("events", run, "--receipts")
	if err := json.Unmarshal([]byte(raw), &first); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	if first.Seq == 0 || string(first.Run) != run || first.Task != "done1" || !first.Winner || !reflect.DeepEqual(first.Attempt, rcpt) {
		t.Fatalf("receipt differs from inspect: %s", raw)
	}
	cursor := strconv.FormatUint(first.Seq, 10)
	if tail := e.must("events", run, "--receipts", "--after", cursor); tail != "" {
		t.Fatalf("duplicate delivery: %s", tail)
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

	// Releasing a sibling followed by a run close must not erase the
	// earlier receipt, even when the reader reconnects after close.
	e.must("update", "held1", "--release")
	e.must("wait", "held1", "--timeout", "60")
	e.must("runs", "close", run)
	tail := e.must("events", run, "--receipts", "--after", cursor, "--follow")
	var second client.Receipt
	if err := json.Unmarshal([]byte(tail), &second); err != nil || second.Task != "held1" || second.Attempt.Outcome != "done" || second.Seq <= first.Seq {
		t.Fatalf("resume: %s %v", tail, err)
	}
	if replay := e.must("events", run, "--receipts"); replay != raw+tail {
		t.Fatalf("replay drifted: %s", replay)
	}
}
