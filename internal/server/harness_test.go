package server

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// harness drives an Engine through its public API with a fake clock and an
// in-memory store.
type harness struct {
	t     *testing.T
	st    *memStore
	clock *clock
	cfg   Config
	e     *Engine
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, st: newMemStore(), clock: &clock{t: t0}, cfg: Config{PollWait: 50 * time.Millisecond}}
	h.start()
	t.Cleanup(h.noFaults)
	return h
}

// noFaults fails the test if the reconciler gave up on any run: a reconciler
// bug must fail loudly here even though the server survives it.
func (h *harness) noFaults() {
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	for _, rs := range h.e.order {
		if rs.fault != "" {
			h.t.Errorf("run %s is faulted: %s", rs.id, rs.fault)
		}
	}
}

func (h *harness) start() {
	h.t.Helper()
	e, err := New(h.st, h.cfg, h.clock.Now)
	if err != nil {
		h.t.Fatalf("New: %v", err)
	}
	h.e = e
	h.t.Cleanup(e.Shutdown)
}

// restart drops the engine and folds a new one from the same store.
func (h *harness) restart() {
	h.e.Shutdown()
	h.start()
}

func (h *harness) advance(d time.Duration) {
	h.clock.Advance(d)
}

func (h *harness) tick(d time.Duration) {
	h.clock.Advance(d)
	h.e.Tick()
}

func (h *harness) run(spec model.RunSpec) model.RunID {
	h.t.Helper()
	id, err := h.e.CreateRun(api.CreateRunRequest{Spec: spec, Base: testBase()})
	if err != nil {
		h.t.Fatalf("CreateRun: %v", err)
	}
	return id
}

func agentReq(id model.TaskID, from ...model.TaskID) api.TaskRequest {
	return api.TaskRequest{ID: id, Prompt: "do " + string(id), From: from}
}

func managerReq(id model.TaskID, maxChildren int) api.TaskRequest {
	r := agentReq(id)
	r.MaxChildren = &maxChildren
	return r
}

func (h *harness) declare(run model.RunID, c Caller, tasks ...api.TaskRequest) api.DeclareResponse {
	h.t.Helper()
	resp, err := h.e.Declare(run, c, api.DeclareRequest{Tasks: tasks})
	if err != nil {
		h.t.Fatalf("Declare %v: %v", tasks[0].ID, err)
	}
	return resp
}

// closeRun closes a run the way retention does. Nothing outside the server
// closes one, so a test that needs a closed run with work still in flight
// writes the event itself.
func (h *harness) closeRun(run model.RunID) {
	h.t.Helper()
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	ev := model.Event{Actor: model.ActorSystem, Body: &model.RunClosed{Reason: "idle"}}
	if _, err := h.e.write(h.e.runs[run], ev); err != nil {
		h.t.Fatalf("closing %s: %v", run, err)
	}
}

func (h *harness) view(run model.RunID) api.RunView {
	h.t.Helper()
	b, _, err := h.e.View(context.Background(), run, 0, 0)
	if err != nil {
		h.t.Fatalf("View: %v", err)
	}
	var v api.RunView
	if err := json.Unmarshal(b, &v); err != nil {
		h.t.Fatalf("decode view: %v", err)
	}
	return v
}

func (h *harness) task(run model.RunID, id model.TaskID) *model.Task {
	h.t.Helper()
	t := h.view(run).Run.Tasks[id]
	if t == nil {
		h.t.Fatalf("no task %s", id)
	}
	return t
}

func (h *harness) state(run model.RunID, id model.TaskID) model.TaskState {
	h.t.Helper()
	return h.task(run, id).State
}

func (h *harness) wantStates(run model.RunID, want map[model.TaskID]model.TaskState) {
	h.t.Helper()
	got := map[model.TaskID]model.TaskState{}
	for id, t := range h.view(run).Run.Tasks {
		got[id] = t.State
	}
	if !maps.Equal(got, want) {
		h.t.Errorf("task states\n got %v\nwant %v", got, want)
	}
}

// attempt returns the current attempt of a task.
func (h *harness) attempt(run model.RunID, task model.TaskID) *model.Attempt {
	h.t.Helper()
	a := h.task(run, task).Current()
	if a == nil {
		h.t.Fatalf("task %s has no attempt", task)
	}
	return a
}

// ---- scripted fake node ---------------------------------------------------

type fakeNode struct {
	h         *harness
	id        model.NodeID
	info      api.NodeInfo
	inference []api.InferenceModel
	held      map[model.AttemptID]api.AttemptReport
	seq       map[model.AttemptID]uint64
}

func (h *harness) node(id model.NodeID, info api.NodeInfo) *fakeNode {
	n := &fakeNode{h: h, id: id, info: info, held: map[model.AttemptID]api.AttemptReport{},
		seq: map[model.AttemptID]uint64{}}
	n.register()
	return n
}

func (n *fakeNode) register() {
	n.h.t.Helper()
	if _, err := n.h.e.Register(n.id, n.info); err != nil {
		n.h.t.Fatalf("register %s: %v", n.id, err)
	}
}

func (n *fakeNode) reports() []api.AttemptReport {
	var out []api.AttemptReport
	for _, id := range slices.Sorted(maps.Keys(n.held)) {
		out = append(out, n.held[id])
	}
	return out
}

// poll reports what the node holds and takes in new assignments, which the
// next poll acknowledges by reporting them.
func (n *fakeNode) poll() api.PollResponse {
	n.h.t.Helper()
	resp, err := n.h.e.Poll(context.Background(), n.id, api.PollRequest{Epoch: n.info.Epoch, Attempts: n.reports(), Inference: n.inference})
	if err != nil {
		n.h.t.Fatalf("poll %s: %v", n.id, err)
	}
	for _, a := range resp.Assignments {
		if _, ok := n.held[a.Attempt]; !ok {
			n.held[a.Attempt] = api.AttemptReport{Attempt: a.Attempt, Stage: api.StageAccepted}
		}
	}
	for _, id := range resp.Unknown {
		delete(n.held, id)
	}
	return resp
}

// assigned polls and returns the ids of the assignments offered.
func (n *fakeNode) assigned() []model.AttemptID {
	n.h.t.Helper()
	var ids []model.AttemptID
	for _, a := range n.poll().Assignments {
		ids = append(ids, a.Attempt)
	}
	return ids
}

func (n *fakeNode) record(a model.AttemptID, r api.Record) uint64 {
	n.h.t.Helper()
	n.seq[a]++
	r.Seq = n.seq[a]
	resp, err := n.h.e.Records(a, api.RecordsRequest{Node: n.id, Epoch: n.info.Epoch, Records: []api.Record{r}})
	if err != nil {
		n.h.t.Fatalf("records %s: %v", a, err)
	}
	return resp.Acked
}

func (n *fakeNode) start(a model.AttemptID) {
	n.h.t.Helper()
	n.record(a, api.Record{Started: &model.AttemptStarted{StartTree: gh("start " + string(a))}})
	r := n.held[a]
	r.Stage = api.StageRunning
	n.held[a] = r
}

func (n *fakeNode) finish(a model.AttemptID, f model.AttemptFinished) {
	n.h.t.Helper()
	n.record(a, api.Record{Finished: &f})
	delete(n.held, a)
}

func (n *fakeNode) done(a model.AttemptID) {
	n.h.t.Helper()
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeDone, Patch: donePatch(string(a))})
}

// complete starts and finishes an attempt as done.
func (n *fakeNode) complete(a model.AttemptID) {
	n.h.t.Helper()
	n.start(a)
	n.done(a)
}

func (n *fakeNode) wait(a model.AttemptID, waiting bool) {
	r := n.held[a]
	r.Waiting = waiting
	n.held[a] = r
}

// obey stops what the response says to stop and confirms its deliveries.
func (n *fakeNode) obey(resp api.PollResponse) {
	n.h.t.Helper()
	for _, a := range resp.Stop {
		if _, ok := n.held[a]; ok {
			n.finish(a, model.AttemptFinished{Outcome: model.OutcomeStopped, Error: &model.Failure{Code: "stopped"}})
		}
	}
	for _, d := range resp.Deliveries {
		r := n.held[d.Attempt]
		r.Inbox = d.Messages[len(d.Messages)-1].Seq
		n.held[d.Attempt] = r
	}
}
