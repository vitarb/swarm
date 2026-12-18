package server

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestPublishedProgressTracksOpenWaits(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 8, 16384, 1))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("parser"), agentReq("storage"), agentReq("report", "parser", "storage"))
	parser := h.attempt(run, "parser").ID
	n.start(parser)
	v := h.view(run)
	if len(v.Waits) != 2 || v.Waits[0].Text != "report waiting on parser + storage" || len(v.Waits[0].Sources) != 3 ||
		!strings.Contains(v.Waits[1].Text, "storage waiting for capacity on worker") {
		t.Fatalf("dependency and placement: %+v", v.Waits)
	}
	if len(v.History) != 1 || v.History[0].Kind != "start" || v.History[0].Sources[0].Attempt != string(parser) {
		t.Fatalf("history: %+v", v.History)
	}
	q, err := h.e.Post(run, Caller{Attempt: parser}, api.MessageRequest{To: "lead", Kind: model.MsgQuestion, Body: "which schema?"})
	if err != nil {
		t.Fatal(err)
	}
	v = h.view(run)
	if len(v.Waits) != 3 || v.Waits[0].Text != "parser needs a reply from lead" || v.Waits[0].Sources[0].MessageID != q.ID {
		t.Fatalf("question: %+v", v.Waits)
	}
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "parser", Kind: model.MsgAnswer, ReplyTo: q.ID, Body: "v2"}); err != nil {
		t.Fatal(err)
	}
	n.done(parser)
	v = h.view(run)
	if len(v.Waits) != 1 || v.Waits[0].Text != "report waiting on storage" {
		t.Fatalf("stale waits: %+v", v.Waits)
	}
	n.complete(h.attempt(run, "storage").ID)
	n.complete(h.attempt(run, "report").ID)
	v = h.view(run)
	if len(v.Waits) != 0 {
		t.Fatalf("settled waits: %+v", v.Waits)
	}
	h.restart()
	if got := h.view(run); len(got.Waits) != 0 || !reflect.DeepEqual(got.History, v.History) {
		t.Fatalf("replayed history %+v, waits %+v", got.History, got.Waits)
	}
}

func TestPublishedWaitRequiresExplicitEvidence(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 8, 16384, 2))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("agent"))
	a := h.attempt(run, "agent").ID
	n.poll()
	n.start(a)
	n.poll()
	n.wait(a, true)
	h.advance(time.Second)
	n.poll()
	v := h.view(run)
	if len(v.Waits) != 1 || v.Waits[0].Sources[0].Attempt != string(a) {
		t.Fatalf("reported wait: %+v", v.Waits)
	}
	n.wait(a, false)
	r := n.held[a]
	r.Progress.IdleSeconds = 3600
	n.held[a] = r
	h.advance(time.Second)
	n.poll()
	got := h.view(run)
	if len(got.Waits) != 0 || !reflect.DeepEqual(got.History, v.History) {
		t.Fatalf("quiet changed progress: %+v, %+v", got.Waits, got.History)
	}
}

func TestTransitiveDeadWaitsAndPlacedSocketWait(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 8, 16384, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b", "a"), agentReq("c", "b"), agentReq("placed"))
	ids := n.assigned()
	// Fail a, leave placed in StatePlaced with a live socket wait.
	var aID, pID model.AttemptID
	for _, id := range ids {
		if h.attempt(run, "a").ID == id {
			aID = id
		} else {
			pID = id
		}
	}
	n.start(aID)
	n.finish(aID, model.AttemptFinished{Outcome: model.OutcomeFailed})
	n.wait(pID, true)
	h.advance(time.Second)
	n.poll()

	v := h.view(run)
	var texts []string
	for _, w := range v.Waits {
		texts = append(texts, w.Text)
	}
	want := []string{
		"b blocked · a failed",
		"c blocked · a failed (via b)",
		"placed waiting for an update",
	}
	if !reflect.DeepEqual(texts, want) {
		t.Fatalf("waits = %v, want %v", texts, want)
	}
}

func TestPublishedWaitReadyGate(t *testing.T) {
	h := newHarness(t)
	n := h.node("worker", nodeInfo(1, 8, 16384, 4))
	run := h.run(testSpec())
	scout := agentReq("scout")
	gate := agentReq("gate")
	gate.Ref = []model.TaskID{"scout"}
	gate.Hold = true
	h.declare(run, Caller{}, scout, gate)

	v := h.view(run)
	if len(v.Waits) != 1 || v.Waits[0].Text != "gate waiting on scout" {
		t.Fatalf("before scout completes: waits = %+v", v.Waits)
	}

	n.complete(h.attempt(run, "scout").ID)
	v = h.view(run)
	if len(v.Waits) != 1 || !strings.Contains(v.Waits[0].Text, "gate held (gate ready for release)") {
		t.Fatalf("after scout completes: waits = %+v", v.Waits)
	}

	hold := false
	if _, err := h.e.UpdateTask(run, Caller{}, "gate", api.UpdateTaskRequest{
		ExpectedRev: v.Run.Tasks["gate"].SpecRev,
		Hold:        &hold,
	}); err != nil {
		t.Fatal(err)
	}
	n.complete(h.attempt(run, "gate").ID)
	v = h.view(run)
	if len(v.Waits) != 0 {
		t.Fatalf("after gate completes: waits = %+v", v.Waits)
	}
}
