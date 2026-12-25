package main

import (
	"encoding/json"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/mcp"
)

// Exercise one workflow across both interfaces. Each step depends on the
// previous interface having registered the same agent, run and patch.
func TestCLIAndMCPHandoff(t *testing.T) {
	e := newLeadEnv(t)
	lead := &lazyLead{opts: client.Options{
		Dir: e.repo, Getenv: func(k string) string { return e.env[k] },
		Version: version, Stderr: io.Discard, Hints: client.HintsMCP,
	}}
	defer lead.close()
	in, send := io.Pipe()
	receive, out := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := mcp.Serve(t.Context(), in, out, mcp.Options{Lead: lead, Version: version})
		out.CloseWithError(err)
		done <- err
	}()
	defer func() {
		send.Close()
		receive.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	enc, dec := json.NewEncoder(send), json.NewDecoder(receive)
	id := 0
	call := func(tool string, args map[string]any, dst any) {
		t.Helper()
		id++
		if err := enc.Encode(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args},
		}); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
			Error json.RawMessage
		}
		if err := dec.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if len(reply.Error) != 0 || reply.Result.IsError || len(reply.Result.Content) != 1 {
			t.Fatalf("%s: %s %+v", tool, reply.Error, reply.Result)
		}
		if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), dst); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
	}

	var held client.Agent
	call("spawn_agent", map[string]any{"id": "fix", "task": "FAKE_EXIT:1", "hold": true, "harness": "fake"}, &held)
	if !held.ReadyGate || held.Run == "" {
		t.Fatalf("expected a ready gate: %+v", held)
	}
	e.must("update", "--run", held.Run, held.ID, "--release")
	var failed client.WaitResult
	call("wait_agents", map[string]any{"ids": []string{held.ID}, "run": held.Run, "timeout_seconds": 60}, &failed)
	if len(failed.Settled) != 1 || failed.Settled[0].State != "failed" {
		t.Fatalf("failed attempt: %+v", failed)
	}
	e.must("retry", "--run", held.Run, held.ID, "--task", "FAKE_WRITE:added.txt:hello\nFAKE_RESULT:fixed")
	e.must("wait", held.ID, "--run", held.Run, "--timeout", "60")

	// Reuse the agent ID in another run. Neither interface may read or
	// apply the current run's agent when given the original run explicitly.
	e.must("spawn", "--new-run", "--id", held.ID, "--hold", "--harness", "fake", "unrelated")
	var inspected struct {
		Agent    client.Agent
		Attempts []client.Attempt
	}
	call("inspect_agent", map[string]any{"id": held.ID, "run": held.Run}, &inspected)
	if inspected.Agent.Run != held.Run || len(inspected.Attempts) != 2 || inspected.Agent.Patch == nil {
		t.Fatalf("retried agent: %+v", inspected)
	}
	sha := inspected.Agent.Patch.SHA
	handoff := e.must("inspect", held.ID, "handoff", "--run", held.Run)
	if !strings.Contains(handoff, sha) || !strings.Contains(handoff, "added.txt") || !strings.Contains(handoff, "fixed") {
		t.Errorf("missing evidence in handoff: %q", handoff)
	}
	earlier := e.must("inspect", held.ID, "handoff", "--run", held.Run, "--attempt", "1")
	if !strings.Contains(earlier, "(failed) exit 1 [historical]") || strings.Contains(earlier, sha) || strings.Contains(earlier, "fixed") {
		t.Errorf("historical handoff mixed data across attempts: %q", earlier)
	}
	var preview, applied client.ApplyResult
	call("apply_patch", map[string]any{"id": held.ID, "run": held.Run, "expected_sha": sha, "dry_run": true}, &preview)
	if !preview.DryRun || preview.SHA != sha || !slices.Equal(preview.Paths, []string{"added.txt"}) {
		t.Fatalf("preview: %+v", preview)
	}
	if err := json.Unmarshal([]byte(e.must("apply", held.ID, sha, "--run", held.Run, "--json")), &applied); err != nil {
		t.Fatal(err)
	}
	preview.DryRun = false
	if !reflect.DeepEqual(preview, applied) {
		t.Errorf("MCP preview %+v differs from CLI application %+v", preview, applied)
	}
}
