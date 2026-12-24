package server

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// BenchmarkPublish measures the part executed while holding Engine.mu. Build
// the initial fold and node reports outside the measurement, then alternate
// activity-only snapshots with versions that change durable state.
func BenchmarkPublish(b *testing.B) {
	const size = 2000
	spec := testSpec()
	spec.Policy.MaxTasks, spec.Policy.MaxParallel = size, size
	e, err := New(newMemStore(), Config{}, func() time.Time { return t0 })
	if err != nil {
		b.Fatal(err)
	}
	n := &NodeState{ID: "node", LastSeen: t0, Reported: true, Held: map[model.AttemptID]api.AttemptReport{}}
	e.nodes[n.ID] = n
	rs := newRunState("scale", new(model.Run))
	add := func(body model.Body) {
		ev := model.Event{Seq: rs.run.Seq + 1, Time: t0, Actor: model.ActorLead, Body: body}
		if err := rs.run.Apply(ev); err != nil {
			b.Fatal(err)
		}
		rs.events = append(rs.events, ev)
	}
	add(&model.RunCreated{Run: rs.id, Spec: spec, Base: testBase()})
	for i := range size {
		id := model.TaskID(fmt.Sprintf("task-%d", i))
		aid := model.AttemptID(id + "-1")
		add(&model.TaskDeclared{Spec: model.ResolveTask(&spec, model.TaskSpec{ID: id, Title: string(id), Prompt: dg(string(id))})})
		add(&model.AttemptCreated{Task: id, Attempt: aid, Cause: model.CauseInitial, SpecRev: rs.run.Seq})
		add(&model.AttemptPlaced{Attempt: aid, Node: n.ID, Epoch: 1})
		add(&model.AttemptStarted{Attempt: aid, StartTree: testBase().Tree})
		n.Held[aid] = api.AttemptReport{Attempt: aid, Stage: api.StageRunning}
		rs.recordPhase(aid, "tool", t0)
	}
	for i := range 100 {
		add(&model.MessagePosted{ID: fmt.Sprintf("m%d", i), From: model.AddrLead, To: "task-1", Recipients: []string{"task-1"}, Kind: model.MsgNote, Body: "working"})
	}
	e.publish(rs, t0)
	samples := make([]time.Duration, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			b.StopTimer()
			add(&model.MessagePosted{ID: fmt.Sprintf("update%d", i), From: model.AddrLead, To: "task-2", Recipients: []string{"task-2"}, Kind: model.MsgNote, Body: "update"})
			b.StartTimer()
		}
		e.mu.Lock()
		start := time.Now()
		e.publish(rs, t0)
		samples[i] = time.Since(start)
		e.mu.Unlock()
	}
	b.StopTimer()
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(len(samples)*95-1)/100].Nanoseconds())/1e6, "ms/p95")
}
