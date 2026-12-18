package server

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestOneTaskEndToEnd(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	if resp := h.declare(run, Caller{}, agentReq("a")); !slices.Equal(resp.Tasks, []model.TaskID{"a"}) {
		t.Fatalf("declared %v", resp.Tasks)
	}
	if st := h.state(run, "a"); st != model.StatePlaced {
		t.Fatalf("a is %s after declare, want placed", st)
	}
	resp := n.poll()
	if len(resp.Assignments) != 1 {
		t.Fatalf("assignments %+v", resp.Assignments)
	}
	asg := resp.Assignments[0]
	aid := attemptID(run, 1)
	if asg.Attempt != aid || asg.Run != run || asg.Task.ID != "a" || asg.Task.Harness != "claude" ||
		asg.Task.Prompt != dg("do a") || asg.Base != testBase() || asg.Epoch != 1 {
		t.Errorf("assignment %+v", asg)
	}
	n.start(aid)
	if st := h.state(run, "a"); st != model.StateRunning {
		t.Errorf("a is %s, want running", st)
	}
	n.done(aid)
	if task := h.task(run, "a"); task.State != model.StateDone || task.Winner != aid {
		t.Errorf("a is %s won by %q", task.State, task.Winner)
	}
	if resp := n.poll(); !empty(resp) {
		t.Errorf("node told %+v after the run finished", resp)
	}
	sum := h.e.Runs("s1")
	if len(sum) != 1 || sum[0].ID != run || sum[0].Tasks[model.StateDone] != 1 {
		t.Errorf("runs %+v", sum)
	}
	if len(h.e.Runs("other")) != 0 {
		t.Error("session filter")
	}
}

func TestFromChain(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	n.complete(n.assigned()[0])
	h.declare(run, Caller{}, agentReq("b", "a"))
	resp := n.poll()
	if len(resp.Assignments) != 1 {
		t.Fatalf("assignments %+v", resp.Assignments)
	}
	from := resp.Assignments[0].From
	a1 := attemptID(run, 1)
	if len(from) != 1 || from[0].Task != "a" || from[0].Attempt != a1 || from[0].Commit != donePatch(string(a1)).Commit {
		t.Errorf("from %+v", from)
	}
	n.complete(resp.Assignments[0].Attempt)
	h.declare(run, Caller{}, agentReq("c", "b"))
	n.complete(n.assigned()[0])
	h.wantStates(run, map[model.TaskID]model.TaskState{"a": model.StateDone, "b": model.StateDone, "c": model.StateDone})
}

// TestChecksRunAfterAgentTask: every check of the run runs once after each
// successful agent task, whether or not it is required.
func TestChecksRunAfterAgentTask(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(withCheck(withCheck(testSpec(), "lint", false), "test", true))
	h.declare(run, Caller{}, agentReq("a"))
	n.complete(n.assigned()[0])
	resp := n.poll()
	if len(resp.Assignments) != 2 || resp.Assignments[0].Task.ID != "check.lint.a" {
		t.Fatalf("assignments %+v", resp.Assignments)
	}
	n.complete(resp.Assignments[0].Attempt)
	chk := resp.Assignments[1]
	if chk.Task.ID != "check.test.a" || chk.Task.Kind != model.KindCheck || chk.Task.Command != "make test" ||
		chk.Task.Parent != "" || !slices.Equal(chk.Task.From, []model.TaskID{"a"}) || chk.Task.Resources.MemoryMiB != 512 {
		t.Errorf("check task %+v", chk.Task)
	}
	n.start(chk.Attempt)
	if summary := h.e.Runs("")[0]; summary.ActiveChecks != 1 || summary.Waiting != 0 {
		t.Errorf("check in progress: %+v", summary)
	}
	zero := 0
	n.finish(chk.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone, Exit: &zero,
		Check: &model.CheckResult{Name: "test", Exit: 0}})
	h.wantStates(run, map[model.TaskID]model.TaskState{
		"a": model.StateDone, "check.lint.a": model.StateDone, "check.test.a": model.StateDone,
	})
	if got := len(h.view(run).Run.Tasks); got != 3 {
		t.Errorf("%d tasks, want the agent and one task per check", got)
	}
}

func TestDAGDeclaredUpFront(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b"), agentReq("c", "a", "b"), agentReq("d", "c"))
	h.wantStates(run, map[model.TaskID]model.TaskState{
		"a": model.StatePlaced, "b": model.StatePlaced, "c": model.StateBlocked, "d": model.StateBlocked,
	})
	first := n.assigned()
	if len(first) != 2 {
		t.Fatalf("assigned %v, want a and b", first)
	}
	n.complete(first[0])
	if st := h.state(run, "c"); st != model.StateBlocked {
		t.Errorf("c is %s with one input done", st)
	}
	n.complete(first[1])
	resp := n.poll()
	if len(resp.Assignments) != 1 || len(resp.Assignments[0].From) != 2 {
		t.Fatalf("c's assignment %+v", resp.Assignments)
	}
	n.complete(resp.Assignments[0].Attempt)
	n.complete(n.assigned()[0])
	for id, task := range h.view(run).Run.Tasks {
		if task.State != model.StateDone {
			t.Errorf("%s is %s", id, task.State)
		}
	}
}

func TestDeclareIsAllOrNothing(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	before := h.st.count(run)
	_, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{
		agentReq("a"), agentReq("b", "ghost"),
	}})
	if errCode(err) != api.CodeNotFound {
		t.Errorf("err = %v, want not_found", err)
	}
	if h.st.count(run) != before || len(h.view(run).Run.Tasks) != 0 {
		t.Error("a refused batch left something behind")
	}
	_, err = h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("a"), agentReq("a")}})
	if errCode(err) != api.CodeConflict {
		t.Errorf("duplicate id in a batch: %v, want conflict", err)
	}
	_, err = h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{{ID: "Bad"}}})
	if errCode(err) != api.CodeInvalid {
		t.Errorf("invalid spec: %v, want invalid", err)
	}
}

func TestDuplicates(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())

	// The same Declare key twice.
	req := api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("a"), agentReq("b")}, Key: "k1"}
	first, err := h.e.Declare(run, Caller{}, req)
	if err != nil {
		t.Fatal(err)
	}
	count := h.st.count(run)
	again, err := h.e.Declare(run, Caller{}, req)
	if err != nil || !slices.Equal(again.Tasks, first.Tasks) || again.Seq != first.Seq || h.st.count(run) != count {
		t.Errorf("repeated declare: %+v %v, first %+v; events %d -> %d", again, err, first, count, h.st.count(run))
	}

	// An assignment is offered until the node reports it, then never again.
	a1 := attemptID(run, 1)
	for range 2 {
		resp, err := h.e.Poll(t.Context(), "n1", api.PollRequest{Epoch: 1})
		if err != nil || len(resp.Assignments) != 2 || resp.Assignments[0].Attempt != a1 {
			t.Fatalf("unacknowledged poll: %+v %v", resp, err)
		}
	}
	n.poll()
	if resp := n.poll(); len(resp.Assignments) != 0 {
		t.Errorf("acknowledged assignment offered again: %+v", resp.Assignments)
	}

	// The same records batch twice.
	started := api.Record{Seq: 1, Started: &model.AttemptStarted{StartTree: gh("s")}}
	batch := api.RecordsRequest{Node: "n1", Epoch: 1, Records: []api.Record{started}}
	for range 2 {
		resp, err := h.e.Records(a1, batch)
		if err != nil || resp.Acked != 1 {
			t.Fatalf("records: %+v %v", resp, err)
		}
	}
	count = h.st.count(run)
	finished := api.Record{Seq: 2, Finished: &model.AttemptFinished{Outcome: model.OutcomeDone, Patch: donePatch("a")}}
	batch.Records = []api.Record{started, finished}
	for range 2 {
		resp, err := h.e.Records(a1, batch)
		if err != nil || resp.Acked != 2 {
			t.Fatalf("records: %+v %v", resp, err)
		}
	}
	if got := h.st.count(run); got != count+1 {
		t.Errorf("finished applied %d times", got-count)
	}
	if attempts := h.task(run, "a").Attempts; len(attempts) != 1 {
		t.Errorf("a has %d attempts, want 1", len(attempts))
	}

	// Records out of order, from the wrong node, from a stale epoch.
	a2 := attemptID(run, 2)
	// A malformed second record must not commit or acknowledge the first.
	for _, bad := range []api.Record{{Seq: 2}, {Seq: 3, Finished: finished.Finished}} {
		resp, err := h.e.Records(a2, api.RecordsRequest{Node: "n1", Epoch: 1, Records: []api.Record{started, bad}})
		if err == nil || resp.Acked != 0 || h.attempt(run, "b").Phase != model.PhasePlaced {
			t.Fatalf("partial records batch: %+v, %v", resp, err)
		}
	}
	if _, err := h.e.Records(a2, api.RecordsRequest{Node: "n1", Epoch: 1, Records: []api.Record{finished}}); errCode(err) != api.CodeConflict {
		t.Errorf("out of order: %v", err)
	}
	if _, err := h.e.Records(a2, api.RecordsRequest{Node: "n9", Epoch: 1, Records: []api.Record{started}}); errCode(err) != api.CodeConflict {
		t.Errorf("wrong node: %v", err)
	}
	if _, err := h.e.Records(a2, api.RecordsRequest{Node: "n1", Epoch: 0, Records: []api.Record{started}}); errCode(err) != api.CodeConflict {
		t.Errorf("stale epoch: %v", err)
	}
	if _, err := h.e.Records(a2, api.RecordsRequest{Node: "n1", Epoch: 1, Records: []api.Record{{Seq: 1}}}); errCode(err) != api.CodeInvalid {
		t.Errorf("empty record: %v", err)
	}
	if _, err := h.e.Records("nope", batch); errCode(err) != api.CodeNotFound {
		t.Errorf("unknown attempt: %v", err)
	}
}

func TestRestartMidRun(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b", "a"))
	n.complete(n.assigned()[0])
	b := n.assigned()[0]
	n.start(b)
	before, _ := json.Marshal(h.view(run).Run)

	h.restart()
	after, _ := json.Marshal(h.view(run).Run)
	if string(before) != string(after) {
		t.Fatalf("fold after restart differs\nbefore %s\nafter  %s", before, after)
	}
	// The idempotency keys survive too.
	if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("c")}, Key: "k"}); err != nil {
		t.Fatal(err)
	}
	count := h.st.count(run)
	h.restart()
	if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("c")}, Key: "k"}); err != nil || h.st.count(run) != count {
		t.Errorf("repeated declare after restart: %v, events %d -> %d", err, count, h.st.count(run))
	}

	n.register()
	resp := n.poll()
	if slices.ContainsFunc(resp.Assignments, func(a api.Assignment) bool { return a.Attempt == b }) {
		t.Error("b re-offered although the node reports it")
	}
	n.done(b)
	for _, a := range resp.Assignments {
		n.complete(a.Attempt)
	}
	h.wantStates(run, map[model.TaskID]model.TaskState{"a": model.StateDone, "b": model.StateDone, "c": model.StateDone})
	if a := h.task(run, "b").Attempts; len(a) != 1 || a[0].Lost != nil {
		t.Errorf("b's attempts after restart: %+v", a)
	}
}

func TestStoreFailureLeavesMemoryUntouched(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	v := h.view(run).Version
	h.st.fail = errors.New("disk full")
	if _, err := h.e.Declare(run, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("a")}}); errCode(err) != api.CodeInternal {
		t.Errorf("err = %v, want internal", err)
	}
	if view := h.view(run); len(view.Run.Tasks) != 0 || view.Run.Seq != 1 || view.Version != v {
		t.Errorf("failed write changed the run: %+v", view.Run)
	}
	h.st.fail = nil
	h.declare(run, Caller{}, agentReq("a")) // no node: created, not placed
	if h.view(run).Run.Seq != 3 {
		t.Error("write after recovery")
	}
	// A store failure in the reconciler is retried on the next tick.
	h.st.fail = errors.New("disk full")
	h.tick(11 * time.Minute)
	if st := h.state(run, "a"); st != model.StatePending {
		t.Errorf("a is %s while the store fails", st)
	}
	h.st.fail = nil
	h.tick(time.Second)
	if res := h.attempt(run, "a").Result; res == nil || res.Error.Code != model.FailUnschedulable {
		t.Errorf("a's result after the store recovered: %+v", res)
	}
}

// TestDeclareWritesOneAtomicBatch: the whole declaration is one store call,
// and a store failure leaves the run untouched: there is no partial batch
// to repair.
func TestDeclareWritesOneAtomicBatch(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	req := api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("a"), agentReq("b"), agentReq("c", "a")}, Key: "k"}

	// The store refuses the batch: the run keeps exactly what it had.
	h.st.fail, h.st.allow = errors.New("disk full"), 0
	if _, err := h.e.Declare(run, Caller{}, req); errCode(err) != api.CodeInternal {
		t.Fatalf("err = %v, want internal", err)
	}
	if view := h.view(run).Run; len(view.Tasks) != 0 || view.Seq != 1 {
		t.Fatalf("the failed batch changed the run: %+v", view)
	}
	if got := h.st.batchCalls[len(h.st.batchCalls)-1]; got != 3 {
		t.Fatalf("the declaration reached the store as %d events, want one batch of 3", got)
	}

	// The retry declares all of it, in one batch.
	h.st.fail = nil
	mark := len(h.st.batchCalls)
	resp, err := h.e.Declare(run, Caller{}, req)
	if err != nil || !slices.Equal(resp.Tasks, []model.TaskID{"a", "b", "c"}) {
		t.Fatalf("retry: %+v %v", resp, err)
	}
	if h.st.batchCalls[mark] != 3 {
		t.Fatalf("the retry wrote %d events, want one batch of 3", h.st.batchCalls[mark])
	}

	// A third call answers from the log and writes nothing.
	count := h.st.count(run)
	again, err := h.e.Declare(run, Caller{}, req)
	if err != nil || !slices.Equal(again.Tasks, resp.Tasks) || again.Seq != resp.Seq || h.st.count(run) != count {
		t.Errorf("third call: %+v %v; events %d -> %d", again, err, count, h.st.count(run))
	}
	if c := h.task(run, "c"); c.Spec.From[0] != "a" || c.State != model.StateBlocked {
		t.Errorf("c %+v", c)
	}
}

// TestReconcileWritesOneBatch: a decision with several events goes to the
// store as one call, never as one event at a time. Declaring two tasks makes
// the reconciler owe two attempts at once, inside the same Declare.
func TestReconcileWritesOneBatch(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	mark, singles := len(h.st.batchCalls), h.st.appends
	h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
	if h.st.appends != singles {
		t.Errorf("the write path made %d single appends, want none", h.st.appends-singles)
	}
	if got := h.st.batchCalls[mark:]; !slices.Equal(got, []int{2, 2}) {
		t.Fatalf("batches = %v, want the declaration and the attempts as two batches of 2", got)
	}
	if h.attempt(run, "a") == nil || h.attempt(run, "b") == nil {
		t.Fatal("setup: no attempts")
	}
}

func TestCreateRunAndClose(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	req := api.CreateRunRequest{Spec: testSpec(), Base: testBase(), Key: "tree-1"}
	r1, err := h.e.CreateRun(req)
	if err != nil {
		t.Fatal(err)
	}
	if r2, _ := h.e.CreateRun(req); r2 != r1 {
		t.Errorf("same key on an open run gave %s, want %s", r2, r1)
	}
	h.declare(r1, Caller{}, agentReq("a"), agentReq("b", "a"))
	a := n.assigned()[0]
	n.start(a)
	h.closeRun(r1)
	h.wantStates(r1, map[model.TaskID]model.TaskState{"a": model.StateCancelled, "b": model.StateCancelled})
	resp := n.poll()
	if !slices.Equal(resp.Stop, []model.AttemptID{a}) {
		t.Errorf("stop = %v, want %s", resp.Stop, a)
	}
	n.obey(resp)
	if _, err := h.e.Declare(r1, Caller{}, api.DeclareRequest{Tasks: []api.TaskRequest{agentReq("c")}}); errCode(err) != api.CodeClosed {
		t.Errorf("declare in a closed run: %v", err)
	}
	h.advance(1)
	if r3, _ := h.e.CreateRun(req); r3 == r1 {
		t.Error("a closed run was reused for its key")
	}

	h.cfg.HasCommit = func(model.GitHash) bool { return false }
	h.restart()
	if _, err := h.e.CreateRun(req); errCode(err) != api.CodeConflict {
		t.Errorf("base not uploaded: %v", err)
	}
	bad := req
	bad.Spec.Policy.MaxTasks, bad.Key = 0, ""
	h.cfg.HasCommit = nil
	h.restart()
	if _, err := h.e.CreateRun(bad); errCode(err) != api.CodeInvalid {
		t.Errorf("invalid spec: %v", err)
	}
}

func TestApplied(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, managerReq("a", 1))
	a := n.assigned()[0]
	n.start(a)
	if _, err := h.e.Applied(run, Caller{Attempt: a}, api.AppliedRequest{Tasks: []model.TaskID{"a"}, Patch: dg("p")}); errCode(err) != api.CodeForbidden {
		t.Errorf("task recording applied: %v", err)
	}
	if _, err := h.e.Applied(run, Caller{}, api.AppliedRequest{Tasks: []model.TaskID{"a"}, Patch: dg("p")}); errCode(err) != api.CodeConflict {
		t.Errorf("applying an unfinished task: %v", err)
	}
	patch := donePatch(string(a))
	patch.Files = 1
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeDone, Patch: patch})
	if got := h.e.Runs("")[0].AttentionKind; got != "unapplied" {
		t.Errorf("patch ready for review in run list: %q", got)
	}
	if _, err := h.e.Applied(run, Caller{}, api.AppliedRequest{Tasks: []model.TaskID{"a"}, Patch: dg("p")}); err != nil {
		t.Fatal(err)
	}
	if got := h.e.Runs("")[0].AttentionKind; got != "" {
		t.Errorf("applied patch still shown in run list: %q", got)
	}
	if !h.task(run, "a").Applied {
		t.Error("a not marked applied")
	}
	if _, err := h.e.Cancel("ghost", Caller{}, "a", ""); errCode(err) != api.CodeNotFound {
		t.Errorf("unknown run: %v", err)
	}
}

// TestAppendBatch covers the engine's batch write path directly: a bad
// event writes and changes nothing, keys are deduped against the log and
// against the batch itself, and a store failure surfaces as errStore.
func TestAppendBatch(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	rs := h.e.runs[run]
	seq, count := rs.run.Seq, h.st.count(run)

	// An illegal event in the middle of the batch: nothing is written and
	// the run keeps its shape.
	bad := []model.Event{
		{Actor: model.ActorSystem, Body: &model.TaskCancelled{Task: "a"}}, // no such task
		{Actor: model.ActorSystem, Body: &model.AttemptCreated{Task: "a", Attempt: attemptID(run, 99), Cause: model.CauseManual}},
	}
	if _, err := h.e.appendBatch(rs, bad); err == nil {
		t.Fatal("an illegal batch was accepted")
	}
	if rs.run.Seq != seq || h.st.count(run) != count {
		t.Fatal("a rejected batch changed the run or the store")
	}

	// A legal batch is written once and applied once.
	decl := func(key string, spec model.TaskSpec) model.Event {
		return model.Event{Actor: model.ActorSystem, Key: key, Body: &model.TaskDeclared{Spec: model.ResolveTask(&rs.run.Spec, spec)}}
	}
	if last, err := h.e.appendBatch(rs, []model.Event{decl("declare/k/0", agentSpec("a"))}); err != nil || last != seq+1 {
		t.Fatalf("appendBatch = %d, %v", last, err)
	}
	if h.st.count(run) != count+1 || rs.run.Task("a") == nil {
		t.Fatalf("the batch did not land: %d events, task %+v", h.st.count(run), rs.run.Task("a"))
	}

	// A key already in the log, and a key the batch carries twice: both are
	// deduped and only the new event is stored.
	dup := []model.Event{
		decl("declare/k/0", agentSpec("z")),
		decl("declare/k/1", agentSpec("b")),
		decl("declare/k/1", agentSpec("y")),
	}
	if last, err := h.e.appendBatch(rs, dup); err != nil || last != seq+2 {
		t.Fatalf("repeat batch = %d, %v", last, err)
	}
	if h.st.count(run) != count+2 {
		t.Fatalf("deduped events were stored: %d events", h.st.count(run))
	}
	if rs.run.Task("z") != nil || rs.run.Task("y") != nil || rs.run.Task("b") == nil {
		t.Fatalf("dedup changed which events applied: %+v", rs.run.Order)
	}

	// A store failure is a store failure, and leaves everything as it was.
	h.st.fail = errors.New("disk full")
	if _, err := h.e.appendBatch(rs, []model.Event{decl("declare/k/2", agentSpec("c"))}); !errors.Is(err, errStore) {
		t.Fatalf("store failure = %v, want errStore", err)
	}
	if h.st.count(run) != count+2 || rs.run.Task("c") != nil {
		t.Fatal("the failed batch changed the run or the store")
	}
	h.st.fail = nil
}

// A batch whose first event is legal and second is not writes nothing: the
// scratch check rejects the whole batch before any of it reaches the store,
// and the run keeps its shape.
func TestAppendBatchRejectsLeavesNoState(t *testing.T) {
	h := newHarness(t)
	run := h.run(testSpec())
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	rs := h.e.runs[run]
	seq, count := rs.run.Seq, h.st.count(run)
	mixed := []model.Event{
		{Actor: model.ActorSystem, Key: "declare/k/0", Body: &model.TaskDeclared{Spec: model.ResolveTask(&rs.run.Spec, agentSpec("a"))}},
		{Actor: model.ActorSystem, Body: &model.TaskCancelled{Task: "ghost"}}, // no such task, before or after
	}
	if _, err := h.e.appendBatch(rs, mixed); err == nil {
		t.Fatal("the illegal second event was accepted")
	}
	if rs.run.Seq != seq || h.st.count(run) != count || rs.run.Task("a") != nil {
		t.Fatalf("the rejected batch left state: seq %d, store %d, task %+v", rs.run.Seq, h.st.count(run), rs.run.Task("a"))
	}
	// The caller's slice is untouched: no Seq was stamped onto its events.
	if mixed[0].Seq != 0 || mixed[1].Seq != 0 {
		t.Fatalf("appendBatch mutated the caller's events: %+v", mixed)
	}
}

// Two new records of one attempt arrive as one batch. A store failure
// rolls the whole batch back: the acked seq does not advance and the
// attempt's state stays as it was; the retry stores both at once.
func TestRecordsStoreFailureDoesNotAdvance(t *testing.T) {
	h := newHarness(t)
	n1 := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"))
	at := n1.assigned()[0] // placed, not yet recorded
	req := api.RecordsRequest{Node: "n1", Epoch: 1, Records: []api.Record{
		{Seq: 1, Started: &model.AttemptStarted{StartTree: gh("start")}},
		{Seq: 2, Finished: &model.AttemptFinished{Outcome: model.OutcomeDone, Patch: donePatch("a")}},
	}}
	h.st.fail = errors.New("disk full")
	resp, err := h.e.Records(at, req)
	if errCode(err) != api.CodeInternal {
		t.Fatalf("err = %v, want internal", err)
	}
	if resp.Acked != 0 {
		t.Fatalf("acked %d, want the batch rolled back to 0", resp.Acked)
	}
	if a := h.attempt(run, "a"); a.Phase != model.PhasePlaced || h.state(run, "a") != model.StatePlaced {
		t.Fatalf("the failed batch changed the attempt: %s %s", a.Phase, h.state(run, "a"))
	}
	h.st.fail = nil
	mark := len(h.st.batchCalls)
	resp, err = h.e.Records(at, req)
	if err != nil || resp.Acked != 2 {
		t.Fatalf("retry: %+v %v", resp, err)
	}
	if h.st.batchCalls[mark] != 2 {
		t.Fatalf("the retry wrote %d events, want one batch of 2", h.st.batchCalls[mark])
	}
	if st := h.state(run, "a"); st != model.StateDone {
		t.Errorf("a is %s after the retry", st)
	}
}
