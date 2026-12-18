package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// syncBuffer is a log sink safe for the engine's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// setDecider swaps the reconciler, as a bug would.
func (h *harness) setDecider(f func(*model.Run, *Cluster, time.Time) Decision) {
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	h.e.decider = f
}

func TestRunSummaryFaultWithoutEvent(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	before := h.e.Runs("")[0]
	h.setDecider(func(*model.Run, *Cluster, time.Time) Decision { panic("boom") })
	h.tick(time.Second)
	after := h.e.Runs("")[0]
	if after.Seq != before.Seq || after.Fault == "" || after.Fault != h.view(run).Fault {
		t.Errorf("expected a fault at seq %d, got %+v", before.Seq, after)
	}
	h.setDecider(Decide)
	h.declare(run, Caller{}, agentReq("b"))
	if fault := h.e.Runs("")[0].Fault; fault != "" {
		t.Errorf("fault after recovery: %s", fault)
	}
}

func TestReconcilerBugFaultsOneRun(t *testing.T) {
	h := newHarness(t)
	var logs syncBuffer
	h.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h.restart()
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	badSpec, goodSpec := testSpec(), testSpec()
	badSpec.Session, goodSpec.Session = "sess-bad", "sess-good"
	bad, good := h.run(badSpec), h.run(goodSpec)

	cases := []struct {
		name   string
		decide func(*model.Run, *Cluster, time.Time) Decision
		fault  string
	}{
		{"illegal event", func(r *model.Run, cl *Cluster, now time.Time) Decision {
			if r.ID == bad {
				return system([]model.Body{&model.AttemptPlaced{Attempt: "nope", Node: "n1"}})
			}
			return Decide(r, cl, now)
		}, "illegal event"},
		{"never settles", func(r *model.Run, cl *Cluster, now time.Time) Decision {
			if r.ID == bad {
				return system([]model.Body{&model.MessagePosted{ID: messageID(r.Seq + 1), From: "lead", To: "lead",
					Recipients: []string{"lead"}, Kind: model.MsgNote}})
			}
			return Decide(r, cl, now)
		}, "did not settle"},
		{"panics", func(r *model.Run, cl *Cluster, now time.Time) Decision {
			if r.ID == bad {
				panic("boom")
			}
			return Decide(r, cl, now)
		}, "panicked: boom"},
	}
	for i, c := range cases {
		h.setDecider(c.decide)
		task := model.TaskID([]string{"a", "b", "c"}[i])
		h.declare(bad, Caller{}, agentReq(task)) // an outside event retries the faulted run
		if f := h.view(bad).Fault; !strings.Contains(f, c.fault) {
			t.Errorf("%s: fault %q", c.name, f)
		}
		if !strings.Contains(logs.String(), c.fault) {
			t.Errorf("%s: not logged", c.name)
		}
		// The other run is still reconciled and placed.
		h.declare(good, Caller{}, agentReq(task))
		if st := h.state(good, task); st != model.StatePlaced {
			t.Errorf("%s: the healthy run's task is %s", c.name, st)
		}
		h.tick(time.Second)
	}

	// The bug is fixed; the next event clears the fault and the run catches up.
	h.setDecider(Decide)
	if _, err := h.e.Post(bad, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgNote}); err != nil {
		t.Fatal(err)
	}
	v := h.view(bad)
	if v.Fault != "" || v.Run.Tasks["a"].State != model.StatePlaced {
		t.Errorf("after the fix: fault %q, a is %s", v.Fault, v.Run.Tasks["a"].State)
	}
	n.poll()
}

// A run whose log no longer folds, say under a stricter rule of a newer
// binary, is logged and skipped; the server starts with every other run and
// leaves the bad run's events alone.
func TestRunThatDoesNotFoldIsSkippedAtStart(t *testing.T) {
	h := newHarness(t)
	var logs syncBuffer
	h.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))
	goodSpec, badSpec := testSpec(), testSpec()
	goodSpec.Session, badSpec.Session = "sess-good", "sess-bad"
	good, bad := h.run(goodSpec), h.run(badSpec)
	h.declare(good, Caller{}, agentReq("a"))
	h.declare(bad, Caller{}, agentReq("a"))
	// Declaring a twice is something the fold refuses.
	dup, _ := json.Marshal(model.Event{Seq: uint64(h.st.count(bad)) + 1, Time: t0, Actor: model.ActorSystem,
		Body: &model.TaskDeclared{Spec: h.task(bad, "a").Spec}})
	h.st.mu.Lock()
	h.st.events[bad] = append(h.st.events[bad], dup)
	h.st.mu.Unlock()
	count := h.st.count(bad)

	h.restart()
	if st := h.state(good, "a"); st != model.StatePending {
		t.Errorf("the good run's task is %s after the restart", st)
	}
	if _, _, err := h.e.View(t.Context(), bad, 0, 0); errCode(err) != api.CodeNotFound {
		t.Errorf("the bad run is served: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "run="+string(bad)) ||
		!strings.Contains(got, "already exists: task a") {
		t.Errorf("log does not name the run and its error at error level:\n%s", got)
	}
	if n := h.st.count(bad); n != count {
		t.Errorf("the bad run's log went from %d to %d events", count, n)
	}
}
