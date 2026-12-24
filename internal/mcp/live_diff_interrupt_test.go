package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/client"
)

func TestMCPInputFilesLiveDiffAndInterrupt(t *testing.T) {
	var gotSpawn client.SpawnRequest
	var gotInspect client.InspectRequest
	var gotInterrupt client.InterruptRequest
	f := &fakeLead{
		spawn: func(_ context.Context, r client.SpawnRequest) (*client.Agent, error) {
			gotSpawn = r
			return &client.Agent{ID: "a1", Run: "r1", State: "pending"}, nil
		},
		inspect: func(_ context.Context, r client.InspectRequest) (*client.Inspection, error) {
			gotInspect = r
			return &client.Inspection{Text: "diff --git a/x b/x\n+live\n"}, nil
		},
		interrupt: func(_ context.Context, r client.InterruptRequest) (*client.Agent, error) {
			gotInterrupt = r
			return &client.Agent{ID: r.ID, Run: "r1", State: "running"}, nil
		},
	}
	c := start(t, Options{Lead: f})

	r := c.callTool("spawn_agent", map[string]any{
		"task":        "audit",
		"input_files": []string{"/tmp/a.md", "sub/b.md=/tmp/b.md"},
	})
	if r.IsError {
		t.Fatalf("spawn_agent error: %s", r.text(t))
	}
	if !slices.Equal(gotSpawn.InputFiles, []string{"/tmp/a.md", "sub/b.md=/tmp/b.md"}) {
		t.Fatalf("InputFiles = %v", gotSpawn.InputFiles)
	}

	r = c.callTool("inspect_agent", map[string]any{"id": "a1", "view": "diff", "live": true})
	if r.IsError || !strings.Contains(r.text(t), "+live") {
		t.Fatalf("inspect_agent live: %+v", r)
	}
	if !gotInspect.Live || gotInspect.View != client.ViewDiff {
		t.Fatalf("gotInspect = %+v", gotInspect)
	}

	r = c.callTool("interrupt_agent", map[string]any{"id": "a1", "run": "r1"})
	if r.IsError {
		t.Fatalf("interrupt_agent error: %s", r.text(t))
	}
	if gotInterrupt.ID != "a1" || gotInterrupt.Run != "r1" {
		t.Fatalf("gotInterrupt = %+v", gotInterrupt)
	}
}
