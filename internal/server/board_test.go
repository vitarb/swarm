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
	// S10: NotifyActive atomically posts board warning + delivers attempt-scoped inbox note to sibling b.
	m2, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgWarning, Body: "tests need SWARM_TEST=1", NotifyActive: true,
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
	// Leave the notification unacknowledged so the next poll has to check
	// its current standing after the retraction.
	deliveries := n.poll().Deliveries
	if len(deliveries) != 1 || deliveries[0].Attempt != byTask["b"] || len(deliveries[0].Messages) != 1 {
		t.Fatalf("expected a single warning for sibling b, got %+v", deliveries)
	}
	warning := deliveries[0].Messages[0]
	if warning.ID != m2.ID || warning.To != "b" || warning.Kind != model.MsgNote || !strings.Contains(warning.Body, "SWARM_TEST=1") {
		t.Fatalf("unexpected projected warning: %+v", warning)
	}
	// Retraction does not consume the cap.
	if _, err := h.e.Post(run, Caller{Attempt: byTask["a"]}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgRetraction, Supersedes: m2.ID,
	}); err != nil {
		t.Fatalf("retraction should succeed at cap: %v", err)
	}
	if got := n.poll().Deliveries; len(got) != 0 {
		t.Fatalf("retracted warning redelivered: %+v", got)
	}

	// S8: Server read-boundary isolation!
	// Attempt caller calling ViewFor / EventsFor must NEVER see board messages,
	// board milestones, or ANY board prose sentinel anywhere in serialized output.
	rawAtt, _, err := h.e.ViewFor(context.Background(), run, Caller{Attempt: byTask["iso"]}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, sentinel := range []string{"uses ms not s", "SWARM_TEST=1", "third distinct finding"} {
		if strings.Contains(string(rawAtt), sentinel) {
			t.Fatalf("board prose sentinel %q leaked in attempt ViewFor!", sentinel)
		}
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
	for _, after := range []uint64{0, 1, 5} {
		attEvs, err := h.e.EventsFor(context.Background(), run, Caller{Attempt: byTask["iso"]}, after, 0)
		if err != nil {
			t.Fatal(err)
		}
		rawEvs, _ := json.Marshal(attEvs)
		for _, sentinel := range []string{"uses ms not s", "SWARM_TEST=1", "third distinct finding"} {
			if strings.Contains(string(rawEvs), sentinel) {
				t.Fatalf("board prose sentinel %q leaked in attempt EventsFor(after=%d)!", sentinel, after)
			}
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

func TestRunBoardUniqueHighVolumePublishBound(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	start := time.Now()
	for i := range 200 {
		if _, err := h.e.Post(run, Caller{}, api.MessageRequest{
			To: model.AddrBoard, Kind: model.MsgFinding, Body: strings.Repeat("u", 80) + " #" + string(rune('A'+(i/26))) + string(rune('a'+(i%26))),
		}); err != nil {
			t.Fatalf("unique post %d: %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("200 unique board posts took %s, expected <5s", elapsed)
	}
	sums := h.e.Runs("")
	if len(sums) != 1 || sums[0].BoardCount != 200 {
		t.Fatalf("unexpected RunSummary board count for 200 unique posts: %+v", sums)
	}
}

func TestRunBoardLeadNotifyActiveAndOrderedBarrier(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 16, 32768, 16))
	run := h.run(testSpec())

	// Topology:
	//   t1-run    (track t1, running)
	//   t1-placed (track t1, placed — not yet started, tests ordered barrier)
	//   t2-run    (track t2, running)
	//   iso-run   (track t1, isolated, running)
	//   held-t1   (track t1, held — must NOT be in NotifyAttempts)
	r1, r2, r3, r4, r5 := agentReq("t1-run"), agentReq("t1-placed"), agentReq("t2-run"), agentReq("iso-run"), agentReq("held-t1")
	r1.Track, r2.Track, r3.Track, r4.Track, r5.Track = "t1", "t1", "t2", "t1", "t1"
	r4.Isolated = true
	r5.Hold = true
	h.declare(run, Caller{}, r1, r2, r3, r4, r5)

	asgs := n.poll().Assignments
	byTask := map[model.TaskID]model.AttemptID{}
	for _, asg := range asgs {
		byTask[asg.Task.ID] = asg.Attempt
		if asg.Task.ID != "t1-placed" {
			n.start(asg.Attempt)
		}
	}
	if byTask["t1-placed"] == "" || byTask["t1-run"] == "" {
		t.Fatalf("expected placed and running assignments, got %+v", byTask)
	}

	// NotifyActive rejected on ordinary non-board messages.
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{
		To: "t1-run", Kind: model.MsgNote, Body: "ordinary", NotifyActive: true,
	}); err == nil {
		t.Fatal("expected NotifyActive on non-board note to fail")
	}

	// Send an ordinary message to t1-placed BEFORE the board post (must deliver even while placed!).
	earlyMsg, err := h.e.Post(run, Caller{}, api.MessageRequest{
		To: "t1-placed", Kind: model.MsgNote, Body: "early-direct-msg",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Lead posts a track-scoped decision with NotifyActive=true.
	dec, err := h.e.Post(run, Caller{}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgDecision, Track: "t1",
		Body: "LEAD_DECISION_SENTINEL: preserve baseline contract", NotifyActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Notified != 2 { // t1-run and t1-placed only (excludes t2-run, iso-run, held-t1)
		t.Fatalf("dec.Notified = %d, want 2", dec.Notified)
	}

	// Duplicate repost must NOT re-notify.
	dup, err := h.e.Post(run, Caller{}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgDecision, Track: "t1",
		Body: "LEAD_DECISION_SENTINEL:   preserve baseline contract", NotifyActive: true,
	})
	if err != nil || dup.ID != dec.ID || dup.Notified != 0 {
		t.Fatalf("dedup repost = %+v (err=%v), want id=%s notified=0", dup, err, dec.ID)
	}

	// Send a second ordinary message to t1-placed AFTER the board post.
	// Ordered barrier MUST hold this behind the unresolved board notification while placed!
	lateMsg, err := h.e.Post(run, Caller{}, api.MessageRequest{
		To: "t1-placed", Kind: model.MsgNote, Body: "late-direct-msg",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Poll while t1-placed is still PhasePlaced:
	//   - t1-run gets the decision inbox delivery
	//   - t2-run and iso-run get nothing
	//   - t1-placed gets ONLY earlyMsg (barrier holds dec and lateMsg!)
	poll1 := n.poll()
	byAttempt := map[model.AttemptID][]model.Message{}
	for _, d := range poll1.Deliveries {
		byAttempt[d.Attempt] = d.Messages
	}
	if len(byAttempt[byTask["t1-run"]]) != 1 || !strings.Contains(byAttempt[byTask["t1-run"]][0].Body, "LEAD_DECISION_SENTINEL") {
		t.Fatalf("expected t1-run to receive lead decision, got %+v", byAttempt[byTask["t1-run"]])
	}
	if len(byAttempt[byTask["t2-run"]]) != 0 || len(byAttempt[byTask["iso-run"]]) != 0 {
		t.Fatalf("unexpected out-of-scope delivery: t2=%+v iso=%+v", byAttempt[byTask["t2-run"]], byAttempt[byTask["iso-run"]])
	}
	if got := byAttempt[byTask["t1-placed"]]; len(got) != 1 || got[0].ID != earlyMsg.ID {
		t.Fatalf("ordered barrier failed while placed: got %+v, want only %s", got, earlyMsg.ID)
	}

	// Acknowledge earlyMsg on t1-placed, then record AttemptStarted WITHOUT dec.ID in Board.IDs
	// (simulating startup omission/race): both dec and lateMsg must now deliver in order!
	n.obey(poll1)
	n.record(byTask["t1-placed"], api.Record{
		Started: &model.AttemptStarted{
			Attempt:   byTask["t1-placed"],
			StartTree: gh("base"),
			Board:     &model.BoardExposure{Through: dec.Seq, IDs: nil, Bytes: 0},
		},
	})
	poll2 := n.poll()
	var placedMsgs []model.Message
	for _, d := range poll2.Deliveries {
		if d.Attempt == byTask["t1-placed"] {
			placedMsgs = d.Messages
		}
	}
	if len(placedMsgs) != 2 || placedMsgs[0].ID != dec.ID || placedMsgs[1].ID != lateMsg.ID {
		t.Fatalf("post-start delivery = %+v, want [%s, %s]", placedMsgs, dec.ID, lateMsg.ID)
	}

	// Sentinel prose must never appear in isolated attempt's ViewFor or EventsFor.
	rawIso, _, err := h.e.ViewFor(context.Background(), run, Caller{Attempt: byTask["iso-run"]}, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawIso), "LEAD_DECISION_SENTINEL") {
		t.Fatal("lead decision sentinel leaked into isolated attempt ViewFor")
	}

	// Retraction inherits track "t1" from dec, so with NotifyActive it reaches t1-run and t1-placed.
	n.obey(poll2)
	ret, err := h.e.Post(run, Caller{}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgRetraction, Supersedes: dec.ID,
		Body: "baseline contract reverted", NotifyActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ret.Notified != 2 {
		t.Fatalf("ret.Notified = %d, want 2", ret.Notified)
	}
	poll3 := n.poll()
	gotRet := 0
	for _, d := range poll3.Deliveries {
		for _, m := range d.Messages {
			if m.ID == ret.ID && strings.Contains(m.Body, "retracts "+dec.ID) {
				gotRet++
			}
		}
	}
	if gotRet != 2 {
		t.Fatalf("expected retraction inbox delivery to 2 active t1 attempts, got %d", gotRet)
	}
}

func TestBoardInsightsReadTelemetryAndSummaryFunnel(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 16, 32768, 16))

	// Create 3 independent runs with 8 total instrumented exposed acceptance attempts,
	// none of which read /inputs/_board.md -> triggers board_unread_exposure!
	unreadVal := false
	for rIdx := range 3 {
		run := h.run(testSpec())
		dec, err := h.e.Post(run, Caller{}, api.MessageRequest{
			To: model.AddrBoard, Kind: model.MsgDecision, Body: "use RFC3339 timestamps",
		})
		if err != nil {
			t.Fatal(err)
		}
		count := 3
		if rIdx == 2 {
			count = 2
		}
		var reqs []api.TaskRequest
		for i := range count {
			req := agentReq(model.TaskID("acc" + string(rune('0'+i))))
			req.Stage = "accept"
			reqs = append(reqs, req)
		}
		h.declare(run, Caller{}, reqs...)
		asgs := n.poll().Assignments
		for i, asg := range asgs {
			n.record(asg.Attempt, api.Record{
				Started: &model.AttemptStarted{
					Attempt:   asg.Attempt,
					StartTree: gh("base"),
					Board:     &model.BoardExposure{Through: dec.Seq, IDs: []string{dec.ID}, Bytes: 120},
				},
			})
			// In run 0, retract dec while acc0 is still executing -> triggers board_stale_exposure!
			if rIdx == 0 && i == 0 {
				if _, err := h.e.Post(run, Caller{}, api.MessageRequest{
					To: model.AddrBoard, Kind: model.MsgRetraction, Supersedes: dec.ID, Body: "superseded",
				}); err != nil {
					t.Fatal(err)
				}
			}
			n.finish(asg.Attempt, model.AttemptFinished{
				Outcome: model.OutcomeDone,
				Result:  dg("res"),
				Metrics: model.Metrics{DurationMS: 1000, BoardRead: &unreadVal},
			})
		}
		// Exercise RequestSummary funnel counters (no eligible summary model online).
		_ = h.e.RequestSummary(run, Caller{}, func(model.Digest) string { return "summary text" })
	}

	stats := h.e.Stats("", time.Time{})
	if stats.Summary.BoardExposedAttempts != 8 || stats.Summary.BoardReadInstrumented != 8 || stats.Summary.BoardReadObserved != 0 {
		t.Fatalf("unexpected board read stats: %+v", stats.Summary)
	}
	if stats.Summary.SummaryFunnel == nil || stats.Summary.SummaryFunnel.Requested != 3 {
		t.Fatalf("expected SummaryFunnel.Requested=3, got %+v", stats.Summary.SummaryFunnel)
	}

	ins := h.e.Insights(7)
	foundUnread, foundStale := false, false
	for _, f := range ins.Findings {
		if f.Category == "board_unread_exposure" {
			foundUnread = true
		}
		if f.Category == "board_stale_exposure" {
			foundStale = true
		}
	}
	if !foundUnread {
		t.Fatalf("expected board_unread_exposure finding, got %+v", ins.Findings)
	}
	if !foundStale {
		t.Fatalf("expected board_stale_exposure finding, got %+v", ins.Findings)
	}

	// Verify replay determinism of both findings after restart!
	h.restart()
	ins2 := h.e.Insights(7)
	foundUnread2, foundStale2 := false, false
	for _, f := range ins2.Findings {
		if f.Category == "board_unread_exposure" {
			foundUnread2 = true
		}
		if f.Category == "board_stale_exposure" {
			foundStale2 = true
		}
	}
	if !foundUnread2 || !foundStale2 {
		t.Fatalf("board insights did not survive restart replay: unread=%v stale=%v", foundUnread2, foundStale2)
	}
}
