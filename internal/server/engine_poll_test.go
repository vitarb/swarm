package server

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// result is what a long-poll returned, for checking after the fact.
type result[T any] struct {
	v   T
	err error
}

func async[T any](f func() (T, error)) <-chan result[T] {
	ch := make(chan result[T], 1)
	go func() {
		v, err := f()
		ch <- result[T]{v, err}
	}()
	return ch
}

func await[T any](t *testing.T, ch <-chan result[T]) result[T] {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("long-poll did not return")
		return result[T]{}
	}
}

func notYet[T any](t *testing.T, ch <-chan result[T]) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("long-poll returned early: %+v", r)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestMessagesLeadToTask(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
	ids := n.assigned()
	n.start(ids[0])
	n.start(ids[1])
	msg, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgNote, Body: "hello", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgNote, Body: "hello", Key: "k"}); !reflect.DeepEqual(again, msg) {
		t.Errorf("repeated post %+v, first %+v", again, msg)
	}
	for range 2 { // repeated until confirmed
		resp := n.poll()
		if len(resp.Deliveries) != 1 || resp.Deliveries[0].Attempt != ids[0] ||
			resp.Deliveries[0].Messages[0].ID != msg.ID || resp.Deliveries[0].Messages[0].Body != "hello" {
			t.Fatalf("deliveries %+v", resp.Deliveries)
		}
	}
	n.obey(n.poll())
	if resp := n.poll(); len(resp.Deliveries) != 0 {
		t.Errorf("confirmed message delivered again: %+v", resp.Deliveries)
	}
	// "children" from the Lead reaches every root agent.
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "children", Kind: model.MsgNote, Body: "all"}); err != nil {
		t.Fatal(err)
	}
	if resp := n.poll(); len(resp.Deliveries) != 2 {
		t.Errorf("broadcast deliveries %+v", resp.Deliveries)
	}
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "ghost", Kind: model.MsgNote}); errCode(err) != api.CodeNotFound {
		t.Errorf("unknown recipient: %v", err)
	}
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: "shout"}); errCode(err) != api.CodeInvalid {
		t.Errorf("bad kind: %v", err)
	}
}

func TestMessagesQuestionAnswerWakesWaiters(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a := n.assigned()[0]
	n.start(a)
	_, version, _ := h.e.View(t.Context(), run, 0, 0)
	seq := h.view(run).Run.Seq
	view := async(func() (uint64, error) {
		_, v, err := h.e.View(t.Context(), run, version, 5*time.Second)
		return v, err
	})
	events := async(func() (api.EventsResponse, error) { return h.e.Events(t.Context(), run, seq, 5*time.Second) })
	notYet(t, view)

	q, err := h.e.Post(run, Caller{Attempt: a}, api.MessageRequest{To: "lead", Kind: model.MsgQuestion, Body: "which?"})
	if err != nil {
		t.Fatal(err)
	}
	if r := await(t, view); r.err != nil || r.v <= version {
		t.Errorf("view waiter: %+v", r)
	}
	r := await(t, events)
	if r.err != nil || len(r.v.Events) != 1 || r.v.Events[0].Type() != model.EvMessagePosted || r.v.Seq != q.Seq {
		t.Fatalf("events waiter: %+v", r)
	}
	if m := r.v.Events[0].Body.(*model.MessagePosted); m.From != "a" || !slices.Equal(m.Recipients, []string{"lead"}) {
		t.Errorf("question %+v", m)
	}
	if got := h.e.Runs("")[0].AttentionKind; got != "question" {
		t.Errorf("unanswered question in run list: %q", got)
	}

	ans, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgAnswer, ReplyTo: q.ID, Body: "this"})
	if err != nil {
		t.Fatal(err)
	}
	resp := n.poll()
	if len(resp.Deliveries) != 1 || resp.Deliveries[0].Messages[0].ID != ans.ID || resp.Deliveries[0].Messages[0].ReplyTo != q.ID {
		t.Errorf("answer delivery %+v", resp.Deliveries)
	}
	if got := h.e.Runs("")[0].AttentionKind; got != "" {
		t.Errorf("answered question still shown in run list: %q", got)
	}
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgAnswer, ReplyTo: "m999"}); errCode(err) != api.CodeNotFound {
		t.Errorf("unknown reply_to: %v", err)
	}
	if _, err := h.e.Post(run, Caller{Attempt: a}, api.MessageRequest{To: "parent", Kind: model.MsgNote}); err != nil {
		t.Errorf("root task to parent (the Lead): %v", err)
	}
}

func TestViewLongPoll(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	_, v0, _ := h.e.View(t.Context(), run, 0, 0)

	changed := async(func() (uint64, error) {
		_, v, err := h.e.View(t.Context(), run, v0, 5*time.Second)
		return v, err
	})
	notYet(t, changed)
	h.declare(run, Caller{}, agentReq("a"))
	if r := await(t, changed); r.err != nil || r.v <= v0 {
		t.Errorf("on change: %+v", r)
	}

	_, v1, _ := h.e.View(t.Context(), run, 0, 0)
	if _, v, err := h.e.View(t.Context(), run, v1, 20*time.Millisecond); err != nil || v != v1 {
		t.Errorf("on timeout: %d %v", v, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancelled := async(func() (uint64, error) {
		_, v, err := h.e.View(ctx, run, v1, 5*time.Second)
		return v, err
	})
	notYet(t, cancelled)
	cancel()
	if r := await(t, cancelled); !errors.Is(r.err, context.Canceled) {
		t.Errorf("on cancel: %+v", r)
	}

	down := async(func() (api.EventsResponse, error) { return h.e.Events(t.Context(), run, 99, 5*time.Second) })
	notYet(t, down)
	h.e.Shutdown()
	if r := await(t, down); r.err != nil || len(r.v.Events) != 0 {
		t.Errorf("on shutdown: %+v", r)
	}
	if _, _, err := h.e.View(t.Context(), "ghost", 0, 0); errCode(err) != api.CodeNotFound {
		t.Errorf("unknown run: %v", err)
	}
}

func TestPollLongPoll(t *testing.T) {
	h := newHarness(t)
	h.cfg.PollWait = 5 * time.Second
	h.restart()
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	poll := func(ctx context.Context) <-chan result[api.PollResponse] {
		return async(func() (api.PollResponse, error) {
			return h.e.Poll(ctx, "n1", api.PollRequest{Epoch: 1, WaitSeconds: 20, Attempts: n.reports()})
		})
	}

	// A new assignment ends the wait.
	p := poll(t.Context())
	notYet(t, p)
	h.declare(run, Caller{}, agentReq("a"))
	r := await(t, p)
	if r.err != nil || len(r.v.Assignments) != 1 {
		t.Fatalf("on assignment: %+v", r)
	}
	a := r.v.Assignments[0].Attempt
	n.held[a] = api.AttemptReport{Attempt: a, Stage: api.StageRunning}
	n.start(a)

	// A message ends it.
	p = poll(t.Context())
	notYet(t, p)
	if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: "a", Kind: model.MsgNote, Body: "x"}); err != nil {
		t.Fatal(err)
	}
	// (r, not a shadow of it: the delivery must be confirmed, or the next
	// poll repeats it.)
	if r = await(t, p); r.err != nil || len(r.v.Deliveries) != 1 {
		t.Fatalf("on delivery: %+v", r)
	}
	n.obey(api.PollResponse{Deliveries: r.v.Deliveries})

	// A stop ends it; the same stop repeated does not end the next one.
	p = poll(t.Context())
	notYet(t, p)
	if _, err := h.e.Cancel(run, Caller{}, "a", ""); err != nil {
		t.Fatal(err)
	}
	if r := await(t, p); r.err != nil || !slices.Equal(r.v.Stop, []model.AttemptID{a}) {
		t.Fatalf("on stop: %+v", r)
	}
	p = poll(t.Context())
	notYet(t, p)

	// A drain ends it.
	if err := h.e.Drain("n1", true); err != nil {
		t.Fatal(err)
	}
	if r := await(t, p); r.err != nil || !r.v.Drain {
		t.Fatalf("on drain: %+v", r)
	}

	// Cancel and shutdown.
	ctx, cancel := context.WithCancel(t.Context())
	p = poll(ctx)
	notYet(t, p)
	cancel()
	if r := await(t, p); !errors.Is(r.err, context.Canceled) {
		t.Errorf("on cancel: %+v", r)
	}
	p = poll(t.Context())
	notYet(t, p)
	h.e.Shutdown()
	if r := await(t, p); r.err != nil || !r.v.Drain || !slices.Equal(r.v.Stop, []model.AttemptID{a}) {
		t.Errorf("on shutdown: %+v", r)
	}
}

// TestPollRepeatsLostAssignment: a node cancels a poll in flight when one of
// its reports changes, and the answer can be lost with it. Its next poll
// still lacks the assignment, so it gets it again at once instead of after
// the whole wait. Found end to end: two managers going waiting together left
// their children unstarted for a poll interval.
func TestPollRepeatsLostAssignment(t *testing.T) {
	h := newHarness(t)
	h.cfg.PollWait = 5 * time.Second
	h.restart()
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	poll := func() <-chan result[api.PollResponse] {
		return async(func() (api.PollResponse, error) {
			return h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 1, WaitSeconds: 20, Attempts: n.reports()})
		})
	}
	first := await(t, poll())
	if first.err != nil || len(first.v.Assignments) != 1 {
		t.Fatalf("first poll: %+v", first)
	}
	// That answer never arrived: the node polls again holding nothing.
	again := await(t, poll())
	if again.err != nil || len(again.v.Assignments) != 1 || again.v.Assignments[0].Attempt != first.v.Assignments[0].Attempt {
		t.Fatalf("the lost assignment was not repeated: %+v", again)
	}
	// Once the node holds it, the next poll waits.
	a := first.v.Assignments[0].Attempt
	n.held[a] = api.AttemptReport{Attempt: a, Stage: api.StageRunning}
	notYet(t, poll())
}

// Progress and host updates interrupt the node's long poll. An unsuccessful
// stop must still get a retry even if no single poll survives the full wait.
func TestPollRetriesStopAcrossRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.cfg.PollWait = 5 * time.Second
		h.restart()
		n := h.node("n1", nodeInfo(1, 4, 8192, 4))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("a"))
		a := n.assigned()[0]
		n.start(a)
		if _, err := h.e.Cancel(run, Caller{}, "a", ""); err != nil {
			t.Fatal(err)
		}
		if stop := n.poll().Stop; !slices.Equal(stop, []model.AttemptID{a}) {
			t.Fatalf("initial stop: %v", stop)
		}

		start := time.Now()
		for range 3 {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			resp, err := h.e.Poll(ctx, n.id, api.PollRequest{Epoch: 1, WaitSeconds: 20, Attempts: n.reports()})
			cancel()
			if errors.Is(err, context.DeadlineExceeded) {
				continue
			}
			if err != nil || !slices.Equal(resp.Stop, []model.AttemptID{a}) || time.Since(start) != h.cfg.PollWait {
				t.Fatalf("retry at %v: %+v, %v", time.Since(start), resp, err)
			}
			return
		}
		t.Fatalf("no stop retry after %v", time.Since(start))
	})
}

func TestPollTimesOut(t *testing.T) {
	h := newHarness(t) // PollWait 50 ms caps the node's 20 s
	h.node("n1", nodeInfo(1, 4, 8192, 4))
	start := time.Now()
	resp, err := h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 1, WaitSeconds: 20})
	if err != nil || !empty(resp) {
		t.Errorf("timeout: %+v %v", resp, err)
	}
	if d := time.Since(start); d < 40*time.Millisecond || d > 3*time.Second {
		t.Errorf("waited %v", d)
	}
}

// A node re-registering with a new epoch ends a poll of the old one.
func TestPollEndsOnReRegister(t *testing.T) {
	h := newHarness(t)
	h.cfg.PollWait = 5 * time.Second
	h.restart()
	h.node("n1", nodeInfo(1, 4, 8192, 4))
	p := async(func() (api.PollResponse, error) {
		return h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 1, WaitSeconds: 20})
	})
	notYet(t, p)
	if _, err := h.e.Register("n1", nodeInfo(2, 4, 8192, 4)); err != nil {
		t.Fatal(err)
	}
	if r := await(t, p); errCode(r.err) != api.CodeConflict {
		t.Errorf("old-epoch poll: %+v", r)
	}
}

// Node reports alone republish a run view at most about once a second.
func TestLiveUpdatesAreCoalesced(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	a := n.assigned()[0]
	n.start(a)
	report := func(turns int) {
		r := n.held[a]
		r.Progress.Turns = turns
		n.held[a] = r
		n.poll()
	}
	h.advance(time.Second)
	report(1)
	v1 := h.view(run)
	if l := v1.Live[a]; l.Node != "n1" || l.Progress.Turns != 1 || l.Stage != api.StageRunning {
		t.Fatalf("live %+v", v1.Live)
	}
	report(2)
	report(3)
	if v := h.view(run); v.Version != v1.Version {
		t.Errorf("republished within a second: %d -> %d", v1.Version, v.Version)
	}
	h.tick(time.Second)
	if v := h.view(run); v.Version != v1.Version+1 || v.Live[a].Progress.Turns != 3 {
		t.Errorf("after a second: version %d, live %+v", v.Version, v.Live[a])
	}
	n.poll() // unchanged report
	h.tick(time.Second)
	if v := h.view(run); v.Version != v1.Version+1 {
		t.Errorf("unchanged report republished: %d", v.Version)
	}
}
