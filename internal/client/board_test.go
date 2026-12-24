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

func TestCursorsClonePreservesBoardCursors(t *testing.T) {
	c := cursors{
		SeenBoard:         map[model.RunID]uint64{"r1": 42},
		SeenBoardByMember: map[string]uint64{"r1/lead-a": 77},
	}
	cp := c.clone()
	if cp.seenBoard("r1", "") != 42 || cp.seenBoard("r1", "lead-a") != 77 {
		t.Fatalf("clone lost board cursors: %+v", cp)
	}
	// Mutating clone must not mutate original.
	cp.seeBoardForMember("r1", "lead-a", 99)
	if c.seenBoard("r1", "lead-a") != 77 {
		t.Fatalf("clone aliased SeenBoardByMember map")
	}
}

func TestUnseenBoardDigestRetractionPriorityAndPagination(t *testing.T) {
	run := &model.Run{
		ID:             "r1",
		BoardChangeSeq: map[string]uint64{},
		Tasks:          map[model.TaskID]*model.Task{},
	}
	// 1. Burst of 20 routine findings (seq 1..20) + 1 retracted entry whose original seq was 2
	//    and retraction happened at seq 25 (after seenBoard=5).
	for i := 1; i <= 20; i++ {
		id := "m" + string(rune('a'+(i-1)))
		run.Messages = append(run.Messages, model.Message{
			Seq: uint64(i),
			MessagePosted: model.MessagePosted{
				ID: id, From: model.AddrLead, To: model.AddrBoard, Kind: model.MsgFinding, Body: "routine " + id,
			},
		})
		run.BoardChangeSeq[id] = uint64(i)
	}
	run.Messages = append(run.Messages, model.Message{
		Seq: 25,
		MessagePosted: model.MessagePosted{
			ID: "mret", From: model.AddrLead, To: model.AddrBoard, Kind: model.MsgRetraction, Supersedes: "mb",
		},
	})
	run.BoardChangeSeq["mb"] = 25

	entries, skipped, processed := unseenBoardDigest(run, 5, 16)
	if len(entries) != 16 {
		t.Fatalf("len(entries) = %d, want 16", len(entries))
	}
	if processed != 25 {
		t.Fatalf("processedSeq = %d, want 25", processed)
	}
	if skipped != 0 {
		// Unseen items: seq 6..20 (15 routine) + mb retracted at 25 (1 critical) = 16 total, 0 skipped.
		t.Fatalf("skipped = %d, want 0", skipped)
	}
	foundRet := false
	for _, e := range entries {
		if e.ID == "mb" && e.Validity == model.BoardRetracted && e.ChangeSeq == 25 {
			foundRet = true
		}
	}
	if !foundRet {
		t.Fatalf("retracted entry mb (ChangeSeq=25) was not delivered after seenBoard=5: %+v", entries)
	}

	// 2. Overflow with >16 critical corrections must paginate oldest-first without skipping corrections!
	critRun := &model.Run{ID: "r2", BoardChangeSeq: map[string]uint64{}, Tasks: map[model.TaskID]*model.Task{}}
	for i := 1; i <= 20; i++ {
		id := "d" + string(rune('a'+(i-1)))
		critRun.Messages = append(critRun.Messages, model.Message{
			Seq: uint64(i),
			MessagePosted: model.MessagePosted{
				ID: id, From: model.AddrLead, To: model.AddrBoard, Kind: model.MsgDecision, Body: "decision " + id,
			},
		})
		critRun.BoardChangeSeq[id] = uint64(i)
	}
	p1, _, cur1 := unseenBoardDigest(critRun, 0, 16)
	if len(p1) != 16 || cur1 != 16 {
		t.Fatalf("page 1: len=%d cur=%d, want 16, 16", len(p1), cur1)
	}
	p2, _, cur2 := unseenBoardDigest(critRun, cur1, 16)
	if len(p2) != 4 || cur2 != 20 {
		t.Fatalf("page 2: len=%d cur=%d, want 4, 20", len(p2), cur2)
	}
}

func TestCompactAgentProgressProjection(t *testing.T) {
	run := &model.Run{
		ID: "r1",
		Tasks: map[model.TaskID]*model.Task{
			"rev": {
				Spec: model.TaskSpec{ID: "rev", Kind: model.KindAgent, ReadOnly: true},
				Attempts: []*model.Attempt{
					{ID: "a1", Task: "rev", Phase: model.PhaseFinished, Result: &model.AttemptFinished{Outcome: model.OutcomeDone, Result: model.Digest(strings.Repeat("a", 64))}},
				},
				Winner: "a1",
			},
		},
	}
	ag := Agent{
		ID: "rev", State: string(model.StateDone), Settled: true,
		PlacementReason: "node n1 warmest",
		AppliedIn:       []ApplyReceiptInfo{{Checkout: "c1"}},
		Patch:           &Patch{SHA: "deadbeef", Files: 2, Insertions: 10, Deletions: 2, Paths: []string{"a.go", "b.go"}},
		Activity:        &Activity{EditCount: 3, EditedFiles: []string{"a.go", "b.go"}},
	}
	statusCompact := compactAgent(run, ag, false)
	if len(statusCompact.AppliedIn) != 0 || statusCompact.PlacementReason != "" || len(statusCompact.Patch.Paths) != 0 || statusCompact.Patch.SHA != "deadbeef" {
		t.Fatalf("unexpected status compactAgent: %+v", statusCompact)
	}
	if !statusCompact.ResultReady || len(statusCompact.Activity.EditedFiles) != 2 {
		t.Fatalf("status compactAgent should preserve EditedFiles and set ResultReady: %+v", statusCompact)
	}
	waitCompact := compactAgent(run, ag, true)
	if len(waitCompact.Activity.EditedFiles) != 0 || waitCompact.Activity.EditCount != 3 || !waitCompact.ResultReady {
		t.Fatalf("wait compactAgent should omit raw EditedFiles while keeping EditCount and ResultReady: %+v", waitCompact)
	}
}
