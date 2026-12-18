package server

import (
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestAttemptRun(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	aid := attemptID(run, 1)
	n.poll()
	n.start(aid)
	if r, finished, err := h.e.AttemptRun(aid); r != run || finished || err != nil {
		t.Fatalf("running: %s %v %v", r, finished, err)
	}
	n.done(aid)
	if r, finished, err := h.e.AttemptRun(aid); r != run || !finished || err != nil {
		t.Fatalf("done: %s %v %v", r, finished, err)
	}
	if _, _, err := h.e.AttemptRun(model.AttemptID(string(run) + "-9")); errCode(err) != api.CodeNotFound {
		t.Fatalf("unknown attempt: %v", err)
	}
}
