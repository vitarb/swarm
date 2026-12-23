package client

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

func TestIndependentBoardAndMessageCursors(t *testing.T) {
	var c cursors
	run := model.RunID("r1")
	c.seeForMember(run, "lead-a", 101)
	if got := c.seenMsg(run, "lead-a"); got != 101 {
		t.Fatalf("seenMsg = %d, want 101", got)
	}
	// Advancing seenMsg to 101 must NEVER skip an unseen board entry at seq 100.
	if got := c.seenBoard(run, "lead-a"); got != 0 {
		t.Fatalf("seenBoard = %d, want 0", got)
	}
	c.seeBoardForMember(run, "lead-a", 100)
	if got := c.seenBoard(run, "lead-a"); got != 100 {
		t.Fatalf("seenBoard = %d, want 100", got)
	}
	// Other members retain independent cursors.
	if got := c.seenBoard(run, "lead-b"); got != 0 {
		t.Fatalf("lead-b seenBoard = %d, want 0", got)
	}
}

func TestFormatWaitProgressStructuredNoProse(t *testing.T) {
	res := &WaitResult{
		Settled: []Agent{{ID: "s1", State: string(model.StateDone)}},
		Running: []Agent{
			{
				ID: "build-a", State: string(model.StateRunning),
				Activity: &Activity{Phase: "tool", Doing: "SECRET_RAW_PROSE", ActiveTool: "go test", ActiveToolSeconds: 47, ActiveToolCount: 2},
			},
			{ID: "build-b", State: string(model.StatePending)},
			{ID: "accept", State: string(model.StateBlocked), Why: "waiting for build-a, build-b"},
		},
	}
	got := formatWaitProgress(res, 4)
	if !strings.Contains(got, "1/4 settled") || !strings.Contains(got, "1 running") || !strings.Contains(got, "1 queued") || !strings.Contains(got, "1 blocked") {
		t.Fatalf("missing counts in progress: %q", got)
	}
	if !strings.Contains(got, "build-a go test(+1) 47s") || !strings.Contains(got, "accept waiting for build-a, build-b") {
		t.Fatalf("missing active tool / blocker in progress: %q", got)
	}
	if strings.Contains(got, "SECRET_RAW_PROSE") {
		t.Fatalf("raw worker prose leaked into MCP progress heartbeat: %q", got)
	}
}
