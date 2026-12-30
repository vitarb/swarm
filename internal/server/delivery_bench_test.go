package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// BenchmarkDelivery measures one node's desired poll response under the engine
// lock, excluding fixture construction, JSON encoding and the long poll wait.
// The index case separately measures replay indexing for the direct messages.
func BenchmarkDelivery(b *testing.B) {
	for _, size := range []struct{ workers, history int }{{8, 100}, {32, 1000}, {128, 10000}, {1000, 100000}} {
		b.Run(fmt.Sprintf("%dworkers/%dposts", size.workers, size.history), func(b *testing.B) {
			benchmarkDelivery(b, size.workers, size.history)
		})
	}
}

func benchmarkDelivery(b *testing.B, workers, history int) {
	e, err := New(newMemStore(), Config{}, func() time.Time { return t0 })
	if err != nil {
		b.Fatal(err)
	}
	defer e.Shutdown()
	rs := newRunState("inboxes", new(model.Run))
	e.add(rs)
	n := &NodeState{ID: "node", Held: map[model.AttemptID]api.AttemptReport{}}
	e.conns[n.ID] = &conn{}
	add := func(body model.Body) {
		ev := model.Event{Seq: rs.run.Seq + 1, Time: t0, Actor: model.ActorLead, Body: body}
		if err := rs.run.Apply(ev); err != nil {
			b.Fatal(err)
		}
		e.index(rs, ev)
	}
	spec := testSpec()
	spec.Policy.MaxTasks, spec.Policy.MaxParallel = workers, workers
	add(&model.RunCreated{Run: rs.id, Spec: spec, Base: testBase()})
	tasks := make([]string, workers)
	attempts := make([]model.AttemptID, workers)
	for i := range workers {
		tasks[i] = fmt.Sprintf("task-%d", i)
		id := model.TaskID(tasks[i])
		aid := model.AttemptID(id + "-1")
		attempts[i] = aid
		add(&model.TaskDeclared{Spec: model.ResolveTask(&spec, model.TaskSpec{ID: id, Title: string(id), Prompt: dg(string(id))})})
		add(&model.AttemptCreated{Task: id, Attempt: aid, Cause: model.CauseInitial, SpecRev: rs.run.Seq})
		add(&model.AttemptPlaced{Attempt: aid, Node: n.ID, Epoch: 1})
		add(&model.AttemptStarted{Attempt: aid, StartTree: testBase().Tree})
		n.Held[aid] = api.AttemptReport{Attempt: aid, Stage: api.StageRunning}
	}

	measure := func(name string, want int) {
		b.Run(name, func(b *testing.B) {
			got := 0
			for _, d := range e.desired(n).Deliveries {
				got += len(d.Messages)
			}
			if got != want {
				b.Fatalf("delivered %d messages, want %d", got, want)
			}
			b.ReportAllocs()
			for b.Loop() {
				e.mu.Lock()
				e.desired(n)
				e.mu.Unlock()
			}
		})
	}
	// Half the workers receive no traffic. Inbox only advances on actual
	// delivery, so their watermark stays at zero even when fully caught up.
	post := func(to string, recipients []string) {
		add(&model.MessagePosted{ID: messageID(rs.run.Seq + 1), From: model.AddrLead, To: to, Recipients: recipients, Kind: model.MsgNote, Body: "working"})
	}
	for i := range history {
		target := tasks[i%(workers/2)]
		post(target, []string{target})
	}
	b.Run("index", func(b *testing.B) {
		events := rs.events[len(rs.events)-history:]
		b.ReportAllocs()
		for b.Loop() {
			replay := newRunState(rs.id, rs.run)
			for _, ev := range events {
				e.index(replay, ev)
			}
		}
	})
	measure("reconnect", history)
	ack := func() {
		for _, d := range e.desired(n).Deliveries {
			rep := n.Held[d.Attempt]
			rep.Inbox = d.Messages[len(d.Messages)-1].Seq
			n.Held[d.Attempt] = rep
		}
	}
	ack()
	measure("idle", 0)
	post(tasks[0], []string{tasks[0]})
	measure("direct", 1)
	ack()
	post(model.AddrChildren, tasks)
	measure("broadcast", workers)
	ack()
	add(&model.MessagePosted{ID: messageID(rs.run.Seq + 1), From: model.AddrLead, To: model.AddrBoard, Kind: model.MsgDecision, Body: "update", NotifyAttempts: attempts})
	measure("board", workers)
}
