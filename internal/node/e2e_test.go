package node

import (
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// TestAgentEndToEnd runs one agent task from the Lead's snapshot to a result
// the Lead can fetch, verify and read.
func TestAgentEndToEnd(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:hello.txt:hi there\nFAKE_PUBLISH:report.txt:published\nFAKE_STDERR:a line on stderr\nFAKE_RESULT:all done\n"))

	v := e.waitState(run, "t1", model.StateDone, model.StateFailed)
	a, f := result(t, v, "t1")
	if f.Outcome != model.OutcomeDone || a.Node != "n1" {
		t.Fatalf("outcome %s on %s: %+v", f.Outcome, a.Node, f.Error)
	}
	if f.Patch == nil || f.Patch.Files != 1 {
		t.Fatalf("patch %+v", f.Patch)
	}
	// The Lead fetches the result commit, checks the approved digest against
	// it and finds the worker's file in its tree.
	if err := e.leadStore.Fetch(e.ctx, e.lead, f.Patch.Commit); err != nil {
		t.Fatal(err)
	}
	if err := e.leadStore.VerifyPatch(e.ctx, v.Run.Base.Commit, f.Patch.Commit, f.Patch.Digest); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.artifact(f.Patch.Digest), "+hi there") {
		t.Fatalf("patch:\n%s", e.artifact(f.Patch.Digest))
	}
	if tree, _ := e.leadStore.TreeOf(e.ctx, f.Patch.Commit); tree != f.Patch.Tree {
		t.Fatalf("tree %s, patch says %s", tree, f.Patch.Tree)
	}
	if got := strings.TrimSpace(e.artifact(f.Result)); got != "all done" {
		t.Fatalf("answer %q", got)
	}
	if len(f.Published) != 1 || f.Published[0].Path != "report.txt" || e.artifact(f.Published[0].Digest) != "published\n" {
		t.Fatalf("published %+v", f.Published)
	}
	if a.StartTree != v.Run.Base.Tree {
		t.Fatalf("start tree %s, base %s", a.StartTree, v.Run.Base.Tree)
	}
	if !strings.Contains(e.log(a.ID, api.LogStderr), "a line on stderr") || e.log(a.ID, api.LogStream) == "" {
		t.Fatal("logs missing on the server")
	}
	eventually(t, "the attempt directory to go", func() bool { return !exists(string(n.attemptDir(a.ID))) })
}

// TestFromChain: a task built on another starts from its result.
func TestFromChain(t *testing.T) {
	e := newEnv(t, false)
	e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:one.txt:1\n"), agent("t2", "FAKE_WRITE:two.txt:2\n", "t1"))
	v := e.waitState(run, "t2", model.StateDone, model.StateFailed)
	_, f1 := result(t, v, "t1")
	a2, f2 := result(t, v, "t2")
	if f2.Outcome != model.OutcomeDone {
		t.Fatalf("t2: %s %+v", f2.Outcome, f2.Error)
	}
	if a2.StartTree != f1.Patch.Tree {
		t.Fatalf("t2 started from %s, not t1's result %s", a2.StartTree, f1.Patch.Tree)
	}
	if err := e.leadStore.Fetch(e.ctx, e.lead, f2.Patch.Commit); err != nil {
		t.Fatal(err)
	}
	files := lsTree(t, e, f2.Patch.Commit)
	if !slices.Contains(files, "one.txt") || !slices.Contains(files, "two.txt") || f2.Patch.Files != 2 {
		t.Fatalf("t2's result holds %v, patch %+v", files, f2.Patch)
	}
}

// TestInputConflict: two results that touch the same file cannot be merged.
func TestInputConflict(t *testing.T) {
	e := newEnv(t, false)
	e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:same.txt:one\n"), agent("t2", "FAKE_WRITE:same.txt:two\n"))
	e.waitState(run, "t2", model.StateDone)
	e.waitState(run, "t1", model.StateDone)
	e.declare(run, agent("t3", "FAKE_RESULT:never\n", "t1", "t2"))
	v := e.waitState(run, "t3", model.StateInputConflict, model.StateFailed, model.StateDone)
	_, f := result(t, v, "t3")
	if f.Outcome != model.OutcomeInputConflict || f.Error == nil || !strings.Contains(f.Error.Message, "same.txt") {
		t.Fatalf("t3: %s %+v", f.Outcome, f.Error)
	}
	if f.Patch != nil {
		t.Fatal("an attempt that never launched has a patch")
	}
}

// TestRequiredCheck: a required check runs on the result, sees the attempt's
// identity in its environment, and records its exit and output.
func TestRequiredCheck(t *testing.T) {
	e := newEnv(t, false)
	e.node("n1")
	spec := testSpec()
	spec.Checks = []model.CheckSpec{
		{Name: "fails", Command: "echo failing; exit 3", Required: true, Resources: spec.Defaults.Resources},
		{Name: "test", Command: `test -f hello.txt && echo "run=$SWARM_RUN task=$SWARM_TASK attempt=$SWARM_ATTEMPT"`,
			Required: true, Resources: spec.Defaults.Resources},
	}
	run := e.createRun(spec)
	e.declare(run, agent("t1", "FAKE_WRITE:hello.txt:hi\n"))
	pass, fail := server.CheckTaskID("test", "t1"), server.CheckTaskID("fails", "t1")
	v := e.waitState(run, pass, model.StateDone, model.StateFailed)
	a, f := result(t, v, pass)
	if f.Outcome != model.OutcomeDone || f.Check == nil || f.Check.Exit != 0 || f.Check.Name != "test" || f.Patch != nil {
		t.Fatalf("check: %s %+v %+v", f.Outcome, f.Check, f.Error)
	}
	_, f1 := result(t, v, "t1")
	if a.StartTree != f1.Patch.Tree {
		t.Fatalf("the check ran on %s, not t1's result %s", a.StartTree, f1.Patch.Tree)
	}
	want := "run=" + string(run) + " task=" + string(pass) + " attempt=" + string(a.ID)
	if got := e.artifact(f.Check.Log); !strings.Contains(got, want) {
		t.Fatalf("check output %q, want %q", got, want)
	}

	v = e.waitState(run, fail, model.StateDone, model.StateFailed)
	_, f = result(t, v, fail)
	if f.Outcome != model.OutcomeFailed || f.Check == nil || f.Check.Exit != 3 || !strings.Contains(e.artifact(f.Check.Log), "failing") {
		t.Fatalf("failing check: %s %+v %+v", f.Outcome, f.Check, f.Error)
	}
}

// TestPublishToInputs: what one task publishes appears under /inputs/<task>/
// of a task that names it in ref.
func TestPublishToInputs(t *testing.T) {
	e := newEnv(t, false)
	e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_PUBLISH:notes/n.txt:from t1\n"))
	e.waitState(run, "t1", model.StateDone)
	// Unconfined, the inputs sit next to the workspace.
	e.declare(run, api.TaskRequest{ID: "c", Kind: model.KindCheck, Check: "read", Command: "cat ../inputs/t1/notes/n.txt", Ref: []model.TaskID{"t1"}})
	v := e.waitState(run, "c", model.StateDone, model.StateFailed)
	_, f := result(t, v, "c")
	if f.Outcome != model.OutcomeDone || !strings.Contains(e.artifact(f.Check.Log), "from t1") {
		t.Fatalf("c: %s %+v %+v", f.Outcome, f.Check, f.Error)
	}
}

// TestFakeExit: a worker that dies fails the attempt with its message.
func TestFakeExit(t *testing.T) {
	e := newEnv(t, false)
	e.node("n1")
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:partial.txt:x\nFAKE_STDERR:boom detail\nFAKE_EXIT:3\n"))
	v := e.waitState(run, "t1", model.StateFailed, model.StateDone)
	_, f := result(t, v, "t1")
	if f.Outcome != model.OutcomeFailed || f.Error == nil || f.Error.Infra || !strings.Contains(f.Error.Message, "boom detail") {
		t.Fatalf("t1: %s %+v", f.Outcome, f.Error)
	}
	if f.Exit == nil || *f.Exit != 3 {
		t.Fatalf("exit %v", f.Exit)
	}
	if f.Patch == nil || f.Patch.Files != 1 {
		t.Fatalf("a failed attempt's work is captured too: %+v", f.Patch)
	}
}

// TestTwoNodes: two agents with different names, labels and directories
// against one server; placement follows the labels.
func TestTwoNodes(t *testing.T) {
	e := newEnv(t, false)
	for _, name := range []string{"red", "blue"} {
		o := e.nodeOptions(name, nodeDir(t))
		o.Config.Labels = map[string]string{"color": name}
		e.startNode(o)
	}
	run := e.createRun(testSpec())
	e.declare(run,
		api.TaskRequest{ID: "r1", Prompt: "FAKE_WRITE:r1:x\n", Placement: model.Placement{Labels: map[string]string{"color": "red"}}},
		api.TaskRequest{ID: "b1", Prompt: "FAKE_WRITE:b1:x\n", Placement: model.Placement{Labels: map[string]string{"color": "blue"}}},
		api.TaskRequest{ID: "b2", Prompt: "FAKE_WRITE:b2:x\n", Placement: model.Placement{Node: "blue"}},
	)
	for task, node := range map[model.TaskID]model.NodeID{"r1": "red", "b1": "blue", "b2": "blue"} {
		v := e.waitState(run, task, model.StateDone, model.StateFailed)
		a, f := result(t, v, task)
		if f.Outcome != model.OutcomeDone || a.Node != node {
			t.Fatalf("%s: %s on %s, want done on %s", task, f.Outcome, a.Node, node)
		}
	}
}

func lsTree(t *testing.T, e *env, commit model.GitHash) []string {
	t.Helper()
	out, err := gitOutput(e.leadStore.Dir(), "ls-tree", "-r", "--name-only", string(commit))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(out)
}

// TestMergedStartReleased: on a store shared with the server (a node inside
// the server process), the merge commit a task with several inputs starts
// from is not kept past its attempt. Once retention releases the run's own
// commits, gc leaves nothing of the run.
func TestMergedStartReleased(t *testing.T) {
	e := newEnv(t, false)
	o := e.nodeOptions("n1", nodeDir(t))
	o.Objects = e.objects
	n := e.startNode(o)
	run := e.createRun(testSpec())
	e.declare(run, agent("t1", "FAKE_WRITE:one.txt:1\n"), agent("t2", "FAKE_WRITE:two.txt:2\n"))
	e.waitState(run, "t1", model.StateDone)
	e.waitState(run, "t2", model.StateDone)
	e.declare(run, agent("t3", "FAKE_WRITE:three.txt:3\n", "t1", "t2"))
	v := e.waitState(run, "t3", model.StateDone, model.StateFailed)
	a3, f3 := result(t, v, "t3")
	if f3.Outcome != model.OutcomeDone {
		t.Fatalf("t3: %s %+v", f3.Outcome, f3.Error)
	}
	eventually(t, "t3's attempt to be cleaned up", func() bool { return !exists(string(n.attemptDir(a3.ID))) })
	merge, err := gitOutput(e.objects.Dir(), "rev-parse", string(f3.Patch.Commit)+"^1")
	if err != nil {
		t.Fatal(err)
	}
	if parents, _ := gitOutput(e.objects.Dir(), "rev-list", "--parents", "-n1", strings.TrimSpace(merge)); len(strings.Fields(parents)) != 3 {
		t.Fatalf("t3 did not start from a merge commit: %q", parents)
	}

	_, commits := v.Run.Refs()
	if err := e.objects.Release(e.ctx, commits...); err != nil {
		t.Fatal(err)
	}
	if out, err := gitOutput(e.objects.Dir(), "gc", "--quiet", "--prune=now"); err != nil {
		t.Fatalf("gc: %v %s", err, out)
	}
	if refs, _ := gitOutput(e.objects.Dir(), "for-each-ref"); refs != "" {
		t.Errorf("refs left:\n%s", refs)
	}
	if objs, _ := gitOutput(e.objects.Dir(), "cat-file", "--batch-all-objects", "--batch-check"); objs != "" {
		t.Errorf("objects left:\n%s", objs)
	}
}
