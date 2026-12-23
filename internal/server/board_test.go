package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestRunBoardIsolationCapsDedupAndStats(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))
	run := h.run(testSpec())

	// Declare two untracked tasks in one batch: server allocates a shared atomic track.
	r1, r2 := agentReq("a"), agentReq("b")
	r1.Stage, r2.Stage = "build", "build"
	h.declare(run, Caller{}, r1, r2)
	isoReq := agentReq("iso")
	isoReq.Track = h.view(run).Run.Tasks["a"].Spec.Track
	isoReq.Isolated = true
	h.declare(run, Caller{}, isoReq)

	trA := h.view(run).Run.Tasks["a"].Spec.Track
	trB := h.view(run).Run.Tasks["b"].Spec.Track
	if trA == "" || trA != trB {
		t.Fatalf("expected shared server-atomic track on batch: a=%q b=%q", trA, trB)
	}

	asgs := n.poll().Assignments
	byTask := map[model.TaskID]model.AttemptID{}
	for _, asg := range asgs {
		byTask[asg.Task.ID] = asg.Attempt
		if asg.Task.ID == "a" && !asg.BoardWritable {
			t.Fatal("expected build sibling a to have BoardWritable=true")
		}
		if asg.Task.ID == "iso" && asg.BoardWritable {
			t.Fatal("expected isolated task iso to have BoardWritable=false")
		}
		n.start(asg.Attempt)
	}

	// S7: Reject oversized >512B body.
	if _, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgFinding, Body: strings.Repeat("x", 513),
	}); err == nil {
		t.Fatal("expected >512B board post to fail")
	}

	// Post 3 findings (with an exact duplicate that must NOT consume cap!).
	m1, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgFinding, Body: "pkg/foo.go: uses ms not s",
	})
	if err != nil {
		t.Fatal(err)
	}
	dup, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgFinding, Body: "  pkg/foo.go:   uses ms not s  ",
	})
	if err != nil || dup.ID != m1.ID {
		t.Fatalf("dedup failed: dup=%+v want=%+v err=%v", dup, m1, err)
	}
	// S10: NotifyPeers atomically posts board warning + delivers directed note to sibling b.
	m2, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgWarning, Body: "tests need SWARM_TEST=1", NotifyPeers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgFinding, Body: "third distinct finding",
	}); err != nil {
		t.Fatal(err)
	}
	// 4th non-retraction post on same attempt must hit cap (3).
	if _, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgFinding, Body: "fourth finding over cap",
	}); err == nil {
		t.Fatal("expected 4th board post on same attempt to hit cap")
	}
	// Retraction does NOT consume cap.
	if _, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgRetraction, Supersedes: m2.ID,
	}); err != nil {
		t.Fatalf("retraction should succeed at cap: %v", err)
	}

	// Verify Owed() never pushes board posts to active inboxes (only the NotifyPeers directed note goes to b).
	pollResp := n.poll()
	for _, d := range pollResp.Deliveries {
		for _, m := range d.Messages {
			if m.To == model.AddrBoard {
				t.Fatalf("board post leaked into active inbox delivery: %+v", m)
			}
		}
	}

	// S8: Server read-boundary isolation!
	// Attempt caller calling ViewFor / EventsFor must NEVER see board messages or board milestones.
	rawAtt, _, err := h.e.ViewFor(context.Background(), run, Caller{Attempt: byTask["iso"]}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var attView api.RunView
	if err := json.Unmarshal(rawAtt, &attView); err != nil {
		t.Fatal(err)
	}
	for _, m := range attView.Run.Messages {
		if m.To == model.AddrBoard {
			t.Fatalf("board message leaked in attempt ViewFor: %+v", m)
		}
	}
	for _, h := range attView.History {
		if model.MessageKind(h.Kind).IsBoard() {
			t.Fatalf("board milestone leaked in attempt ViewFor: %+v", h)
		}
	}
	attEvs, err := h.e.EventsFor(context.Background(), run, Caller{Attempt: byTask["iso"]}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range attEvs.Events {
		if mp, ok := ev.Body.(*model.MessagePosted); ok && mp.To == model.AddrBoard {
			t.Fatalf("board event leaked in attempt EventsFor: %+v", mp)
		}
	}

	// Lead caller sees full inline board milestones and board messages, while summarySources excludes board posts!
	leadView := h.view(run)
	foundFindingMilestone := false
	for _, ms := range leadView.History {
		if ms.Kind == "finding" && strings.Contains(ms.Text, "pkg/foo.go: uses ms not s") {
			foundFindingMilestone = true
			if len(ms.Sources) != 1 || ms.Sources[0].MessageID != m1.ID {
				t.Fatalf("finding milestone sources = %+v, want MessageID=%s", ms.Sources, m1.ID)
			}
		}
	}
	if !foundFindingMilestone {
		t.Fatalf("expected inline finding milestone in Lead Run Log, got %+v", leadView.History)
	}

	// Finish `a` as done, then declare downstream `accept` (From=[a]) and verify it receives board snapshot.
	n.finish(byTask["a"], model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("a-res"), Patch: &model.Patch{Commit: gh("ac"), Tree: gh("at"), Digest: dg("ap"), Bytes: 12}})
	accReq := agentReq("accept")
	accReq.Stage = "accept"
	accReq.Track = trA
	accReq.From = []model.TaskID{"a"}
	h.declare(run, Caller{}, accReq)
	accAsgs := n.poll().Assignments
	if len(accAsgs) != 1 {
		t.Fatalf("expected accept assignment, got %v", accAsgs)
	}
	accAsg := accAsgs[0]
	if len(accAsg.Board) != 2 {
		t.Fatalf("expected 2 active findings on accept assignment (m2 was retracted), got %+v", accAsg.Board)
	}
	if accAsg.BoardWritable {
		t.Fatal("terminal accept stage with no downstream dependents should have BoardWritable=false")
	}

	// Record BoardExposure on AttemptStarted and verify Stats() + obsStore telemetry!
	n.record(accAsg.Attempt, api.Record{
		Started: &model.AttemptStarted{
			Attempt:   accAsg.Attempt,
			StartTree: gh("at"),
			Board:     &model.BoardExposure{Through: accAsg.BoardThrough, IDs: []string{m1.ID}, Bytes: 180},
		},
	})
	n.finish(accAsg.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("acc-res")})
	stats := h.e.Stats("", time.Time{})
	if stats.Summary.BoardPosts != 3 || stats.Summary.BoardRetracted != 1 || stats.Summary.BoardExposedAttempts != 1 || stats.Summary.BoardMeanBytes != 180 {
		t.Fatalf("unexpected board stats summary: %+v", stats.Summary)
	}

	// S9: Replay determinism — restart Engine from the same store and verify identical board & stats!
	h.restart()
	rStats := h.e.Stats("", time.Time{})
	if rStats.Summary.BoardPosts != stats.Summary.BoardPosts ||
		rStats.Summary.BoardRetracted != stats.Summary.BoardRetracted ||
		rStats.Summary.BoardExposedAttempts != stats.Summary.BoardExposedAttempts ||
		rStats.Summary.BoardMeanBytes != stats.Summary.BoardMeanBytes {
		t.Fatalf("replayed board stats mismatch: got %+v, want %+v", rStats.Summary, stats.Summary)
	}
}

func TestRunBoardHighVolumePublishBound(t *testing.T) {
	// S11: High-volume Lead board posts stay bounded in publish latency and snapshot board count.
	h := newHarness(t)
	run := h.run(testSpec())
	start := time.Now()
	for i := range 200 {
		if _, err := h.e.Post(run, Caller{}, api.MessageRequest{
			To: model.AddrBoard, Kind: model.MsgFinding, Body: strings.Repeat("d", 120) + string(rune('a'+(i%26))),
		}); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("200 board posts took %s, expected <5s", elapsed)
	}
	sums := h.e.Runs("")
	if len(sums) != 1 || sums[0].BoardCount != 26 { // 26 unique bodies via dedup
		t.Fatalf("unexpected RunSummary board count after dedup: %+v", sums)
	}
}
