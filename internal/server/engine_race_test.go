package server

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Readers never take the engine lock. Under -race, this fails if the engine
// or the fold ever mutates data reachable from a published snapshot or from
// a stored event body while writers run.
func TestLockFreeReadsUnderLoad(t *testing.T) {
	h := newHarness(t)
	h.node("n1", nodeInfo(1, 64, 1<<20, 64))
	run := h.run(testSpec())
	const tasks = 10 // max_tasks of testSpec
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup

	for range 3 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				b, _, err := h.e.View(t.Context(), run, 0, 0)
				var v api.RunView
				if err != nil || json.Unmarshal(b, &v) != nil {
					t.Errorf("view: %v", err)
				}
				ev, err := h.e.Events(t.Context(), run, 0, 0)
				if _, merr := json.Marshal(ev.Events); err != nil || merr != nil {
					t.Errorf("events: %v %v", err, merr)
				}
				if _, err := json.Marshal(h.e.Runs("")); err != nil {
					t.Error(err)
				}
				if _, err := json.Marshal(h.e.Nodes()); err != nil {
					t.Error(err)
				}
			}
		})
	}

	declared := make(chan struct{})
	writers.Go(func() { // the Lead
		defer close(declared)
		for i := range tasks {
			id := model.TaskID(fmt.Sprintf("t%d", i))
			if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq(id)}}); err != nil {
				t.Errorf("declare %s: %v", id, err)
				return
			}
			if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: string(id), Kind: model.MsgNote, Body: "go"}); err != nil {
				t.Errorf("post: %v", err)
			}
		}
	})
	writers.Go(func() { // the node: run everything it is given
		held := map[model.AttemptID]api.AttemptReport{}
		finished := 0
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			var reports []api.AttemptReport
			for _, r := range held {
				reports = append(reports, r)
			}
			resp, err := h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 1, Attempts: reports})
			if err != nil {
				t.Errorf("poll: %v", err)
				return
			}
			progressed := len(resp.Deliveries) > 0 || len(resp.Assignments) > 0
			for _, d := range resp.Deliveries {
				r := held[d.Attempt]
				r.Inbox = d.Messages[len(d.Messages)-1].Seq
				held[d.Attempt] = r
			}
			for _, a := range resp.Assignments {
				held[a.Attempt] = api.AttemptReport{Attempt: a.Attempt, Stage: api.StageRunning}
			}
			for id, r := range held {
				if r.Inbox == 0 {
					continue // wait for its message first
				}
				progressed = true
				recs := []api.Record{
					{Seq: 1, Started: &model.AttemptStarted{StartTree: gh("s")}},
					{Seq: 2, Finished: &model.AttemptFinished{Outcome: model.OutcomeDone, Patch: donePatch(string(id))}},
				}
				if _, err := h.e.Post(run, Caller{Attempt: id}, api.MessageRequest{To: "lead", Kind: model.MsgNote}); err != nil {
					t.Errorf("task post: %v", err)
				}
				if _, err := h.e.Records(id, api.RecordsRequest{Node: "n1", Epoch: 1, Records: recs}); err != nil {
					t.Errorf("records: %v", err)
				}
				delete(held, id)
				finished++
			}
			select {
			case <-declared:
				if finished == tasks {
					return
				}
			default:
			}
			if !progressed {
				runtime.Gosched()
			}
		}
		t.Errorf("node finished %d of %d tasks", finished, tasks)
	})

	writers.Wait()
	close(stop)
	readers.Wait()
	for id, task := range h.view(run).Run.Tasks {
		if task.State != model.StateDone {
			t.Errorf("%s is %s", id, task.State)
		}
	}
}
