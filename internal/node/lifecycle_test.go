package node

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

// newestAttempt waits until the task has an attempt and returns its id.
func (e *env) newestAttempt(run model.RunID, task model.TaskID, stage string) model.AttemptID {
	e.t.Helper()
	var id model.AttemptID
	e.waitFor(run, string(task)+" at stage "+stage, func(v *api.RunView) bool {
		tk := v.Run.Task(task)
		if tk == nil || len(tk.Attempts) == 0 {
			return false
		}
		id = tk.Attempts[len(tk.Attempts)-1].ID
		return v.Live[id].Stage == stage
	})
	return id
}

// waitFinished waits until the attempt has a result.
func (e *env) waitFinished(run model.RunID, id model.AttemptID) *model.AttemptFinished {
	e.t.Helper()
	v := e.waitFor(run, string(id)+" to finish", func(v *api.RunView) bool {
		a := v.Run.Attempt(id)
		return a != nil && a.Result != nil
	})
	return v.Run.Attempt(id).Result
}

// TestInboxAndCancel: messages posted while the worker runs land in both
// inbox files exactly once; cancelling the task stops the attempt.
func TestInboxAndCancel(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_SLEEP:60\n"))
	id := e.newestAttempt(run, "t1", api.StageRunning)
	inbox := n.attemptDir(id).Inbox()
	if _, err := os.Stat(filepath.Join(inbox, inboxMD)); err != nil {
		t.Fatalf("expected pre-created empty %s before any delivery: %v", inboxMD, err)
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(inbox, name))
		return string(b)
	}
	for _, body := range []string{"first note", "second note"} {
		if _, err := e.lead.PostMessage(e.ctx, run, api.MessageRequest{To: "t1", Kind: model.MsgNote, Body: body}); err != nil {
			t.Fatal(err)
		}
		eventually(t, body+" in the inbox", func() bool {
			return strings.Contains(read(inboxMD), body) && strings.Contains(read(inboxJSONL), body)
		})
	}
	for _, name := range []string{inboxJSONL, inboxMD} {
		if c := strings.Count(read(name), "first note"); c != 1 {
			t.Fatalf("%s holds the first message %d times:\n%s", name, c, read(name))
		}
	}
	if !strings.Contains(read(inboxMD), "## note from lead") {
		t.Fatalf("messages.md:\n%s", read(inboxMD))
	}
	if lastInboxSeq(inbox) == 0 {
		t.Fatal("no seq in messages.jsonl")
	}

	if _, err := e.lead.CancelTask(e.ctx, run, "t1", api.CancelRequest{}); err != nil {
		t.Fatal(err)
	}
	f := e.waitFinished(run, id)
	if f.Outcome != model.OutcomeStopped || f.Patch == nil {
		t.Fatalf("cancelled: %s %+v patch %v", f.Outcome, f.Error, f.Patch)
	}
	eventually(t, "the attempt directory to go", func() bool { return !exists(string(n.attemptDir(id))) })
}

// failFirstStop is a runtime whose first unit stop fails, as a `systemctl
// stop` that times out would.
type failFirstStop struct {
	runtime.Runtime
	failed atomic.Bool
}

func (r *failFirstStop) Stop(ctx context.Context, name string) error {
	if r.failed.CompareAndSwap(false, true) {
		return errors.New("systemctl stop: timed out")
	}
	return r.Runtime.Stop(ctx, name)
}

// TestStopRetried: a stop that fails is tried again when the server repeats
// it, instead of leaving the unit to run until its own limit.
func TestStopRetried(t *testing.T) {
	e := newEnv(t, false)
	o := e.nodeOptions("n1", nodeDir(t))
	rt := &failFirstStop{Runtime: e.rt}
	o.Runtime = rt
	e.startNode(o)
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_SLEEP:600\n"))
	id := e.newestAttempt(run, "t1", api.StageRunning)
	if _, err := e.lead.CancelTask(e.ctx, run, "t1", api.CancelRequest{}); err != nil {
		t.Fatal(err)
	}
	f := e.waitFinished(run, id)
	if !rt.failed.Load() || f.Outcome != model.OutcomeStopped {
		t.Fatalf("first stop failed: %v; outcome %s %+v", rt.failed.Load(), f.Outcome, f.Error)
	}
}

// TestCancelWhileMaterializing: a stop during materialization ends the
// attempt as stopped without launching anything.
func TestCancelWhileMaterializing(t *testing.T) {
	e := newEnv(t, false)
	hold := func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/artifacts/")
	}
	e.gate.Store(&hold)
	n := e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_RESULT:never\n"))
	id := e.newestAttempt(run, "t1", api.StageMaterializing)
	if _, err := e.lead.CancelTask(e.ctx, run, "t1", api.CancelRequest{}); err != nil {
		t.Fatal(err)
	}
	f := e.waitFinished(run, id)
	if f.Outcome != model.OutcomeStopped || f.Patch != nil {
		t.Fatalf("%s %+v", f.Outcome, f.Error)
	}
	if units, _ := e.rt.Active(e.ctx, runtime.UnitPrefix(dirTag(n.o.Dir))); len(units) > 0 {
		t.Fatalf("units launched: %v", units)
	}
}

// TestAgentRestart: the agent stops while the worker runs and a new one
// starts on the same directory. The attempt finishes, the server's logs are
// complete with nothing twice, and the socket answers again.
func TestAgentRestart(t *testing.T) {
	e := newEnv(t, false)
	o := e.nodeOptions("n1", nodeDir(t))
	n := e.startNode(o)
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_STDERR:before\nFAKE_WRITE:a.txt:a\nFAKE_SLEEP:4\nFAKE_STDERR:after\nFAKE_RESULT:ok\n"))
	id := e.newestAttempt(run, "t1", api.StageRunning)
	e.waitLog(id, api.LogStderr, "before")
	n.stop()

	sock := n.attemptDir(id).SocketFile()
	e.startNode(o)
	c, err := api.New("unix://"+sock, "")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the socket to answer again", func() bool {
		v, err := c.Run(e.ctx, run, 0, 0)
		return err == nil && v.Run.ID == run
	})

	v := e.waitState(run, "t1", model.StateDone, model.StateFailed)
	_, f := result(t, v, "t1")
	if f.Outcome != model.OutcomeDone || f.Patch == nil || f.Patch.Files != 1 {
		t.Fatalf("%s %+v %+v", f.Outcome, f.Error, f.Patch)
	}
	stderr := e.log(id, api.LogStderr)
	if strings.Count(stderr, "before") != 1 || strings.Count(stderr, "after") != 1 {
		t.Fatalf("stderr on the server:\n%s", stderr)
	}
	noDuplicateLines(t, e.log(id, api.LogStream))
}

func noDuplicateLines(t *testing.T, log string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(log), "\n")
	if len(lines) < 2 {
		t.Fatalf("stream log too short:\n%s", log)
	}
	if len(slices.Compact(slices.Sorted(slices.Values(lines)))) != len(lines) {
		t.Fatalf("stream log has repeated lines:\n%s", log)
	}
}

// waitLog long-polls a log on the server until it contains s.
func (e *env) waitLog(id model.AttemptID, name, s string) {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var buf bytes.Buffer
	for !strings.Contains(buf.String(), s) {
		if time.Now().After(deadline) {
			e.t.Fatalf("log %s never showed %q: %q", name, s, buf.String())
		}
		if _, _, err := e.lead.GetLog(e.ctx, id, name, int64(buf.Len()), 5*time.Second, &buf); err != nil {
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// Retry through an outage long enough for an unbounded shift to overflow.
func TestLogUploadBackoffDuringOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var last time.Time
		calls := 0
		err := finishLogs(t.Context(), func(context.Context) error {
			if !last.IsZero() && (time.Since(last) < backoffMin || time.Since(last) > backoffMax) {
				t.Fatalf("retry %d after %v during prolonged outage", calls, time.Since(last))
			}
			last = time.Now()
			calls++
			if calls <= 80 {
				return &api.Error{Code: api.CodeInternal}
			}
			return nil
		})
		if err != nil || calls != 81 {
			t.Fatalf("recovered after %d calls: %v", calls, err)
		}
	})
}

// TestCaptureAfterDowntime: an attempt whose unit ended while no agent ran
// is captured when the next one starts.
func TestCaptureAfterDowntime(t *testing.T) {
	e := newEnv(t, false)
	o := e.nodeOptions("n1", nodeDir(t))
	n := e.startNode(o)
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:x.txt:1\nFAKE_SLEEP:1.5\nFAKE_RESULT:later\n"))
	id := e.newestAttempt(run, "t1", api.StageRunning)
	n.stop()
	unit := runtime.UnitName(dirTag(o.Dir), string(id))
	if err := e.rt.(*runtime.Fake).Wait(e.ctx, unit); err != nil {
		t.Fatal(err)
	}
	if !exists(n.attemptDir(id).Final()) {
		t.Fatal("no final.json after the unit ended")
	}
	e.startNode(o)
	f := e.waitFinished(run, id)
	if f.Outcome != model.OutcomeDone || f.Patch == nil || f.Patch.Files != 1 || strings.TrimSpace(e.artifact(f.Result)) != "later" {
		t.Fatalf("%s %+v %+v", f.Outcome, f.Error, f.Patch)
	}
}

// TestOrphanUnitStopped: a unit of this node with no directory is stopped at
// start; another node's unit is left alone.
func TestOrphanUnitStopped(t *testing.T) {
	e := newEnv(t, false)
	fake := e.rt.(*runtime.Fake)
	o := e.nodeOptions("n1", nodeDir(t))
	orphan := runtime.UnitName(dirTag(o.Dir), "r-gone-1")
	other := runtime.UnitName("someone", "r-other-1")
	for _, u := range []string{orphan, other} {
		if err := fake.Launch(e.ctx, runtime.Unit{Name: u, Argv: []string{"sleep", "60"}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { fake.Stop(context.Background(), other) })
	// A directory without a readable assignment is removed too.
	junk := filepath.Join(o.Dir, "attempts", "r-junk-1")
	if err := os.MkdirAll(junk, 0o700); err != nil {
		t.Fatal(err)
	}
	e.startNode(o)
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	if err := fake.Wait(ctx, orphan); err != nil {
		t.Fatal("the orphan unit was not stopped:", err)
	}
	if units, _ := fake.Active(e.ctx, runtime.UnitPrefix("someone")); len(units) != 1 {
		t.Fatalf("another node's unit was touched: %v", units)
	}
	eventually(t, "the junk directory to go", func() bool { return !exists(junk) })
}

// TestOtherServer: a node directory that holds an attempt of an earlier
// server (this machine's own, before it joined another) is started against
// a different server. The new server does not know the attempt, so its unit
// is stopped and its directory removed.
func TestOtherServer(t *testing.T) {
	old := newEnv(t, false)
	o := old.nodeOptions("n1", nodeDir(t))
	n := old.startNode(o)
	run := old.createRun(testSpec())
	old.declare(run, agent("t1", "FAKE_SLEEP:60\n"))
	id := old.newestAttempt(run, "t1", api.StageRunning)
	n.stop()
	unit := runtime.UnitName(dirTag(o.Dir), string(id))
	fake := old.rt.(*runtime.Fake)
	if units, _ := fake.Active(old.ctx, unit); len(units) != 1 {
		t.Fatalf("the unit is not running across the agent's restart: %v", units)
	}

	other := newEnv(t, false)
	o.Server = other.url
	o.Runtime = fake
	other.startNode(o)
	ctx, cancel := context.WithTimeout(other.ctx, 30*time.Second)
	defer cancel()
	if err := fake.Wait(ctx, unit); err != nil {
		t.Fatal("the unit of the earlier server's attempt was not stopped:", err)
	}
	eventually(t, "the attempt directory to go", func() bool { return !exists(string(n.attemptDir(id))) })
}

// TestServerRestart: the server restarts mid-attempt (bbolt); the node
// registers again and the attempt completes.
func TestServerRestart(t *testing.T) {
	e := newEnv(t, true)
	e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:y.txt:1\nFAKE_SLEEP:2\nFAKE_RESULT:survived\n"))
	e.newestAttempt(run, "t1", api.StageRunning)
	e.restartServer()
	v := e.waitState(run, "t1", model.StateDone, model.StateFailed)
	_, f := result(t, v, "t1")
	if f.Outcome != model.OutcomeDone || len(v.Run.Task("t1").Attempts) != 1 || strings.TrimSpace(e.artifact(f.Result)) != "survived" {
		t.Fatalf("%s %+v, %d attempts", f.Outcome, f.Error, len(v.Run.Task("t1").Attempts))
	}
}

// TestSocket: the attempt's socket is the API as the attempt.
func TestSocket(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	spec := testSpec()
	spec.Policy.MaxDepth = 2
	run := e.createRun(spec)
	one := 1
	e.declare(run, api.TaskRequest{ID: "t1", Prompt: "FAKE_SLEEP:60\n", MaxChildren: &one})
	id := e.newestAttempt(run, "t1", api.StageRunning)
	sock := n.attemptDir(id).SocketFile()
	c, err := api.New("unix://"+sock, "")
	if err != nil {
		t.Fatal(err)
	}

	if v, err := c.Run(e.ctx, run, 0, 0); err != nil || v.Run.ID != run {
		t.Fatalf("reading the run as the attempt: %v", err)
	}
	if _, err := c.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{{ID: "kid", Prompt: "FAKE_SLEEP:60\n"}}}); err != nil {
		t.Fatal("declaring a child:", err)
	}
	if kid := e.waitState(run, "kid", model.StateRunning).Run.Task("kid"); kid.Spec.Parent != "t1" {
		t.Fatalf("the child's parent is %q", kid.Spec.Parent)
	}
	if _, err := c.Nodes(e.ctx); errCode(err) != api.CodeForbidden {
		t.Fatalf("listing nodes through the socket: %v", err)
	}
	resp, err := (&http.Client{Transport: n.unixTransport(sock)}).Get("http://swarm/local/anything")
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/local/: %v %v", resp, err)
	}
	resp.Body.Close()

	// A long-poll through the socket shows the attempt as waiting.
	lp, stop := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(lp, run, 1<<62, 30*time.Second)
	}()
	e.waitFor(run, "the attempt to wait", func(v *api.RunView) bool { return v.Live[id].Waiting })
	stop()
	<-done
	e.waitFor(run, "the attempt to stop waiting", func(v *api.RunView) bool { return !v.Live[id].Waiting })

	if _, err := e.lead.CancelTask(e.ctx, run, "t1", api.CancelRequest{}); err != nil {
		t.Fatal(err)
	}
	e.waitState(run, "kid", model.StateCancelled)
	if f := e.waitFinished(run, id); f.Outcome != model.OutcomeStopped {
		t.Fatalf("%s", f.Outcome)
	}
}

func (n *agentNode) unixTransport(sock string) http.RoundTripper {
	_, tr, err := upstream("unix://" + sock)
	if err != nil {
		n.t.Fatal(err)
	}
	return tr
}

// TestOneAgentPerDir: a second agent on a directory in use is refused
// before it changes anything.
func TestOneAgentPerDir(t *testing.T) {
	e := newEnv(t, false)
	o := e.nodeOptions("n1", nodeDir(t))
	e.startNode(o)
	eventually(t, "the first agent to start", func() bool { return exists(filepath.Join(o.Dir, "epoch")) })
	epoch, _ := os.ReadFile(filepath.Join(o.Dir, "epoch"))
	if err := Run(e.ctx, o); err == nil || !strings.Contains(err.Error(), "another node agent") {
		t.Fatalf("second agent: %v", err)
	}
	if again, _ := os.ReadFile(filepath.Join(o.Dir, "epoch")); string(again) != string(epoch) {
		t.Fatal("the refused agent bumped the epoch")
	}
}

// TestObjectsCleared: a node with its own object store empties it when idle
// (on its first idle moment after a start, when no cleanup is recorded);
// afterwards attempts materialize as before, on the same base, from a
// result made before the cleanup, and on a new base.
func TestObjectsCleared(t *testing.T) {
	e := newEnv(t, false)
	o := e.nodeOptions("n1", nodeDir(t))
	n := e.startNode(o)
	stamp := filepath.Join(o.Dir, clearedFile)
	store := filepath.Join(o.Dir, "objects.git")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:one.txt:1\n"))
	v := e.waitState(run, "t1", model.StateDone, model.StateFailed)
	a1, f1 := result(t, v, "t1")
	if f1.Outcome != model.OutcomeDone {
		t.Fatalf("t1: %s %+v", f1.Outcome, f1.Error)
	}
	eventually(t, "t1's attempt to be cleaned up", func() bool { return !exists(string(n.attemptDir(a1.ID))) })
	if !exists(stamp) {
		t.Fatal("no cleanup recorded at the first idle moment")
	}
	if refs, _ := gitOutput(store, "for-each-ref", "refs/swarm/keep/"); refs == "" {
		t.Fatal("the attempt kept nothing in the node's store")
	}

	// A day later, as far as the node can tell.
	n.stop()
	if err := os.Remove(stamp); err != nil {
		t.Fatal(err)
	}
	e.startNode(o)
	eventually(t, "the cleanup", func() bool {
		refs, err1 := gitOutput(store, "for-each-ref")
		objs, err2 := gitOutput(store, "cat-file", "--batch-all-objects", "--batch-check")
		return exists(stamp) && err1 == nil && err2 == nil && refs == "" && objs == ""
	})

	e.declare(run, agent("t2", "FAKE_WRITE:two.txt:2\n", "t1"))
	v = e.waitState(run, "t2", model.StateDone, model.StateFailed)
	if a2, f2 := result(t, v, "t2"); f2.Outcome != model.OutcomeDone || a2.StartTree != f1.Patch.Tree {
		t.Fatalf("t2 after the cleanup: %s %+v, started from %s", f2.Outcome, f2.Error, a2.StartTree)
	}
	b := e.base(map[string]string{"README": "another base\n"})
	resp, err := e.lead.CreateRun(e.ctx, api.CreateRunRequest{Spec: testSpec(), Base: b})
	if err != nil {
		t.Fatal(err)
	}
	e.declare(resp.Run, agent("t1", "FAKE_WRITE:one.txt:1\n"))
	v = e.waitState(resp.Run, "t1", model.StateDone, model.StateFailed)
	if a, f := result(t, v, "t1"); f.Outcome != model.OutcomeDone || a.StartTree != b.Tree {
		t.Fatalf("t1 of a new base: %s %+v, started from %s", f.Outcome, f.Error, a.StartTree)
	}
}
