package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/server"
)

func TestLongPoll(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	run := e.createRun()
	v := e.view(run)

	// No change: the poll answers at its timeout with the same version.
	start := time.Now()
	got, err := e.lead.Run(e.ctx, run, v.Version, time.Second)
	if err != nil || got.Version != v.Version {
		t.Fatalf("idle poll: %+v %v", got, err)
	}
	if took := time.Since(start); took < 900*time.Millisecond {
		t.Fatalf("idle poll returned after %v", took)
	}

	// A change wakes a waiting view and a waiting event read.
	views := make(chan uint64, 1)
	events := make(chan int, 1)
	go func() {
		got, err := e.lead.Run(e.ctx, run, v.Version, 30*time.Second)
		if err != nil {
			views <- 0
			return
		}
		views <- got.Version
	}()
	go func() {
		got, err := e.lead.Events(e.ctx, run, v.Run.Seq, 30*time.Second)
		if err != nil {
			events <- -1
			return
		}
		events <- len(got.Events)
	}()
	e.declare(run, task("t1"))
	if after := <-views; after <= v.Version {
		t.Fatalf("view poll returned version %d, had %d", after, v.Version)
	}
	if n := <-events; n < 1 {
		t.Fatalf("events poll returned %d events", n)
	}
}

// TestDisconnectEndsWait: a client that gives up ends every kind of wait on
// the server. httptest.Server.Close blocks until every handler has returned,
// so a leaked waiter would hold it for the full minute.
func TestDisconnectEndsWait(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	run := e.createRun()
	e.declare(run, task("t1"))
	n := e.node("n1", nodeInfo(4, 4, nil))
	as := n.assignment()
	v := e.view(run)

	entered := make(chan struct{}, 8)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		e.srv.Handler().ServeHTTP(w, r)
	}))
	c, err := api.New(hs.URL, testToken)
	if err != nil {
		t.Fatal(err)
	}
	waits := []func(ctx context.Context){
		func(ctx context.Context) { c.Run(ctx, run, v.Version, time.Minute) },
		func(ctx context.Context) { c.Events(ctx, run, v.Run.Seq+100, time.Minute) },
		func(ctx context.Context) { c.GetLog(ctx, as.Attempt, api.LogStream, 0, time.Minute, io.Discard) },
		func(ctx context.Context) {
			c.Poll(ctx, n.id, api.PollRequest{Epoch: 1, WaitSeconds: 60,
				Attempts: []api.AttemptReport{{Attempt: as.Attempt, Stage: api.StageAccepted}}})
		},
	}
	done := make(chan struct{}, len(waits))
	ctx, cancel := context.WithCancel(e.ctx)
	for _, wait := range waits {
		go func() {
			wait(ctx)
			done <- struct{}{}
		}()
		<-entered
	}
	cancel()
	for range waits {
		<-done
	}
	start := time.Now()
	hs.Close()
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("handlers kept waiting %v after their clients left", took)
	}
}
