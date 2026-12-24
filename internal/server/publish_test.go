package server

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Delay the first read of both views until after the writer has finished the
// attempt, closed its phase and posted another message.
func TestLazyViewsFreezeAtPublication(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 8, 16384, 8))
	id := h.run(testSpec())
	h.declare(id, Caller{}, agentReq("a"))
	aid := n.assigned()[0]
	n.start(aid)
	if _, err := h.e.Post(id, Caller{}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgWarning, Body: "private warning",
	}); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	rs := h.e.runs[id]
	prev := rs.feed.cur.Load()
	rs.recordPhase(aid, "thinking", t0)
	rs.pending = map[model.TaskID]string{"a": "earlier"}
	rs.memberSeen = map[string]time.Time{"member": t0}
	h.e.publish(rs, t0)
	frozen := rs.feed.cur.Load()
	rs.pending["a"] = "later"
	rs.memberSeen["member"] = t0.Add(time.Second)
	h.e.mu.Unlock()
	if prev.run != frozen.run {
		t.Fatal("progress-only update copied the unchanged fold")
	}
	h.advance(time.Second)
	n.finish(aid, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("done"), Patch: donePatch("done")})
	if _, err := h.e.Post(id, Caller{}, api.MessageRequest{
		To: model.AddrBoard, Kind: model.MsgWarning, Body: "late warning",
	}); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	for i := range 16 {
		readers.Go(func() {
			redact := i%2 == 0
			read := frozen.view
			if redact {
				read = frozen.attemptView
			}
			data, err := read()
			if err != nil {
				t.Error(err)
				return
			}
			var v api.RunView
			if err := json.Unmarshal(data, &v); err != nil {
				t.Error(err)
				return
			}
			if v.Version != frozen.version || v.Run.Seq != frozen.summary.Seq ||
				v.Run.Tasks["a"].State != model.StateRunning || v.Pending["a"] != "earlier" ||
				!v.MemberSeen["member"].Equal(t0) || len(v.Phases[aid]) == 0 || !v.Phases[aid][0].End.IsZero() {
				t.Errorf("delayed read changed: %s", data)
			}
			if bytes.Contains(data, []byte("late warning")) || bytes.Contains(data, []byte("private warning")) == redact ||
				redact && len(v.Run.BoardChangeSeq) != 0 {
				t.Errorf("wrong board exposure: %s", data)
			}
		})
	}
	readers.Wait()
}
