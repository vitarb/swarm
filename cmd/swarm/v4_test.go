package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
)

func TestV4CLIWorkflow(t *testing.T) {
	e := newLeadEnv(t)
	// Add a read-only role to swarm.toml so we can test --role + presence-aware --read-only=false!
	write(t, filepath.Join(e.repo, "swarm.toml"), `[workspace]
deps = "none"
[defaults]
memory_mib = 256
[roles.reviewer]
description = "Read-only reviewer"
read_only = true
[roles.worker]
description = "Code writer"
read_only = false
`)

	// 1. `swarm plan -` declares an atomic batch DAG with a held gate.
	planJSON := `{
		"goal": "cli v4 plan",
		"tasks": [
			{"id": "scout", "role": "reviewer", "stage": "scout", "harness": "fake", "task": "FAKE_EXIT:1"},
			{"id": "impl", "role": "worker", "stage": "build", "harness": "fake", "ref": ["scout"], "hold": true, "task": "FAKE_WRITE:built.txt:ok\nFAKE_RESULT:built"}
		]
	}`
	stdin = strings.NewReader(planJSON)
	var batch client.SpawnBatchResult
	if err := json.Unmarshal([]byte(e.must("plan", "-", "--json")), &batch); err != nil || len(batch.Agents) != 2 {
		t.Fatalf("swarm plan: %+v %v", batch, err)
	}

	// Wait until scout fails & impl settles blocked.
	e.must("wait", "--all", "--timeout", "60")

	// 2. `swarm retry` with prompt & memory override fixes scout.
	e.must("retry", "scout", "--memory", "512", "--task", "FAKE_PUBLISH:notes.txt:good\nFAKE_RESULT:scouted")

	// Wait wakes on ready gate impl and prints release command.
	waitOut := e.must("wait", "impl", "--timeout", "60")
	if !strings.Contains(waitOut, "ready gates") || !strings.Contains(waitOut, "swarm update impl --release") {
		t.Fatalf("wait ready gate output:\n%s", waitOut)
	}

	// 3. `swarm update impl --release` unblocks the gate.
	e.must("update", "impl", "--release")
	e.must("wait", "impl", "--timeout", "60")

	// 4. `swarm inspect scout result --attempt 1` vs `--attempt 2`.
	att1 := e.must("inspect", "scout", "result", "--attempt", "1")
	att2 := e.must("inspect", "scout", "result", "--attempt", "2")
	if !strings.Contains(att1, "gave no answer") || strings.TrimSpace(att2) != "scouted" {
		t.Fatalf("inspect attempts: a1=%q a2=%q", att1, att2)
	}

	// 5. Presence-aware `--read-only=false` overrides reviewer role's read_only=true!
	var overrideAg client.Agent
	if err := json.Unmarshal([]byte(e.must("spawn", "--id", "ro-off", "--role", "reviewer", "--harness", "fake", "--read-only=false", "--json", "FAKE_WRITE:ov.txt:yes")), &overrideAg); err != nil {
		t.Fatalf("spawn override: %v", err)
	}
	if overrideAg.ReadOnly {
		t.Errorf("--read-only=false failed to override reviewer role: %+v", overrideAg)
	}
	e.must("wait", "ro-off", "--timeout", "60")

	// 6. `swarm accept` on a failed agent with output.
	e.must("spawn", "--id", "partial", "--role", "reviewer", "--harness", "fake", "FAKE_PUBLISH:review.md:partial review\nFAKE_EXIT:1")
	e.must("wait", "partial", "--timeout", "60")
	var acc client.Agent
	if err := json.Unmarshal([]byte(e.must("accept", "partial", "--reason", "good enough", "--json")), &acc); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if !acc.Accepted || acc.State != "failed" {
		t.Fatalf("accepted agent = %+v", acc)
	}

	// 7. `swarm runs close` closes the settled run cleanly.
	closeOut := e.must("runs", "close", "--reason", "all done")
	if !strings.Contains(closeOut, "closed run "+batch.Run) {
		t.Errorf("runs close = %q", closeOut)
	}

	// 8. `swarm runs --stats --json` reports attempt-attributed metrics!
	var stats api.StatsResponse
	if err := json.Unmarshal([]byte(e.must("runs", "--stats", "--since", "24h", "--json")), &stats); err != nil {
		t.Fatalf("runs --stats: %v", err)
	}
	if stats.Summary.Runs < 1 || stats.Summary.Retries < 1 || stats.Summary.RetryWins < 1 ||
		stats.Summary.Gates < 1 || stats.Summary.AcceptedPartial < 1 {
		t.Errorf("unexpected stats summary: %+v", stats.Summary)
	}
	textStats := e.must("runs", "--stats")
	if !strings.Contains(textStats, "REPO") || !strings.Contains(textStats, "TIER") ||
		!strings.Contains(textStats, "1ST%") || !strings.Contains(textStats, "reviewer") {
		t.Errorf("runs --stats text:\n%s", textStats)
	}

	// 9. Scratch run outside git via CLI (`--workspace none`) works end-to-end!
	scratchDir := t.TempDir()
	runIn := func(args ...string) string {
		t.Helper()
		var out, errb strings.Builder
		code := run(args, &out, &errb, func(k string) string { return e.env[k] }, scratchDir)
		if code != exitOK {
			t.Fatalf("scratch swarm %v: exit %d\n%s%s", args, code, out.String(), errb.String())
		}
		return out.String()
	}
	runIn("spawn", "--workspace", "none", "--harness", "fake", "--id", "s1", "--read-only", "FAKE_RESULT:scratch ok")
	waitScratch := runIn("wait", "s1", "--timeout", "60")
	if !strings.Contains(waitScratch, "scratch ok") {
		t.Errorf("scratch wait:\n%s", waitScratch)
	}
	runsScratch := runIn("runs")
	if !strings.Contains(runsScratch, "scratch") {
		t.Errorf("scratch runs:\n%s", runsScratch)
	}
	runIn("runs", "close")
}
