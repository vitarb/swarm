package httpapi

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// TestRestartMidRun stops the server while an attempt runs and opens a new
// one on the same directory: the fold is identical and the attempt finishes.
func TestRestartMidRun(t *testing.T) {
	e := newEnv(t, false, server.Config{})
	run := e.createRun()
	e.declare(run, task("t1"), task("t2", "t1"))
	n := e.node("n1", nodeInfo(4, 4, nil))
	as := n.assignment()
	n.start(as.Attempt, as.Base.Tree)
	if _, err := n.c.PutLog(e.ctx, as.Attempt, api.LogStderr, 0, strings.NewReader("before\n")); err != nil {
		t.Fatal(err)
	}
	before := e.view(run)

	e.restart()
	n.c = e.lead
	after := e.view(run)
	sameRun(t, before.Run, after.Run)

	// The node comes back at the same epoch and reports what it holds.
	n.register()
	n.poll(0)
	e.clock.Advance(2 * time.Second) // live data publishes at most once a second
	e.srv.Engine().Tick()
	if v := e.view(run); v.Live[as.Attempt].Stage != api.StageRunning {
		t.Fatalf("live data after the report: %+v", v.Live)
	}
	size, err := n.c.PutLog(e.ctx, as.Attempt, api.LogStderr, 7, strings.NewReader("after\n"))
	if err != nil || size != 13 {
		t.Fatalf("log after restart: %d %v", size, err)
	}
	n.finish(as.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone, Patch: &model.Patch{
		Digest: digest("patch"), Commit: as.Base.Commit, Tree: as.Base.Tree}})
	if st := e.state(run, "t1"); st != model.StateDone {
		t.Fatalf("t1 is %s", st)
	}
	if as2 := n.assignment(); as2.Task.ID != "t2" {
		t.Fatalf("next assignment %s", as2.Task.ID)
	}
}

func TestHistoryFromStoredEvidence(t *testing.T) {
	e := newEnv(t, false, server.Config{})
	run := e.createRun()
	e.declare(run, task("review"))
	info := nodeInfo(2, 2, nil)
	m := api.InferenceModel{Model: "local/qwen", State: api.ModelReady, Slots: 1, Summary: true, SupportsHistory: true}
	info.Harnesses["pi"] = api.HarnessStatus{Installed: true, Ready: true, Models: []string{m.Model}}
	n := e.node("east", info)
	as := n.assignment()
	n.start(as.Attempt, as.Base.Tree)
	const decision = "The manifest uses 43 unique passengers."
	// Read from the actual artifact. Neither the fenced code nor content
	// beyond the bounded read should reach the node.
	result, err := n.c.Upload(e.ctx, strings.NewReader(decision+"\n~~~\nprivate code\n~~~\n"+strings.Repeat(" ", 8192)+"unrelated tail"))
	if err != nil {
		t.Fatal(err)
	}
	n.finish(as.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone, Result: result})
	poll := func(out *api.SummaryResult) *api.SummaryJob {
		t.Helper()
		resp, err := n.c.Poll(e.ctx, n.id, api.PollRequest{Epoch: n.info.Epoch, Inference: []api.InferenceModel{m}, Summary: out})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Summary
	}
	before := e.view(run)
	if before.SummaryPending == 0 || poll(nil) != nil {
		t.Fatal("inference should wait for an explicit request")
	}
	if err := e.lead.RequestSummary(e.ctx, run); err != nil {
		t.Fatal(err)
	}
	job := poll(nil)
	if job == nil || len(job.Inputs) != 1 || job.Inputs[0].Excerpt != decision {
		t.Fatalf("unexpected evidence: %+v", job)
	}
	poll(&api.SummaryResult{ID: job.ID, Text: decision, Sources: []int{1}})
	view := e.view(run)
	if view.SummaryPending != 0 || len(view.History) != len(before.History)+1 ||
		view.History[0].Kind != "insight" || len(view.History[0].Sources) != 1 || view.History[0].Sources[0].Result != string(result) {
		t.Fatalf("missing source link: %+v", view.History)
	}
	e.restart()
	after := e.view(run)
	if after.SummaryPending != before.SummaryPending || len(after.History) != len(before.History) ||
		after.History[0].Kind != "done" || after.History[0].Sources[0].Result != string(result) {
		t.Fatalf("expected recorded history only after restart: %+v", after.History)
	}
}

// TestPrune: an idle run is closed, then pruned with its logs, artifacts and
// commits, except what a live run shares; the event file shrinks.
func TestPrune(t *testing.T) {
	const retention = time.Hour
	e := newEnv(t, false, server.Config{Retention: retention})
	ctx := e.ctx

	shared, err := e.lead.Upload(ctx, strings.NewReader("attached to both runs"))
	if err != nil {
		t.Fatal(err)
	}
	attach := []model.File{{Path: "shared.txt", Digest: shared, Size: 21}}

	// Run B stays busy and shares the base commit and the attachment. Its
	// task is declared before any node exists, so it waits for a machine
	// with its label instead of being refused.
	runB := e.createRun()
	b1 := task("b1")
	b1.Placement.Labels = map[string]string{"nowhere": "yes"}
	e.declare(runB, b1)

	// Run A: one task done with a real result commit and a patch artifact,
	// a log, and enough messages to grow the event file.
	runA := e.createRun()
	e.declare(runA, api.TaskRequest{ID: "a1", Prompt: "only in A"})
	n := e.node("n1", nodeInfo(4, 4, nil))
	as := n.assignment()
	result, err := e.objects.SnapshotCheckout(ctx, gitDir(t, map[string]string{"README": "result\n"}), nil, e.base.Commit)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := e.lead.Upload(ctx, strings.NewReader("patch of A"))
	if err != nil {
		t.Fatal(err)
	}
	n.start(as.Attempt, as.Base.Tree)
	if _, err := n.c.PutLog(ctx, as.Attempt, api.LogStream, 0, strings.NewReader("log of A\n")); err != nil {
		t.Fatal(err)
	}
	n.finish(as.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone,
		Patch: &model.Patch{Digest: patch, Commit: result.Commit, Tree: result.Tree}})
	bulk := strings.Repeat("x", 64<<10)
	for range 40 {
		if _, err := e.lead.PostMessage(ctx, runA, api.MessageRequest{To: "a1", Kind: model.MsgNote, Body: bulk}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.lead.PostMessage(ctx, runA, api.MessageRequest{To: "a1", Kind: model.MsgNote, Artifacts: attach}); err != nil {
		t.Fatal(err)
	}

	touchB := func() {
		t.Helper()
		if _, err := e.lead.PostMessage(ctx, runB, api.MessageRequest{To: "b1", Kind: model.MsgNote, Artifacts: attach}); err != nil {
			t.Fatal(err)
		}
	}
	touchB()

	promptA := e.view(runA).Run.Task("a1").Spec.Prompt
	events := filepath.Join(e.dir, "events.db")
	sizeBefore := stat(t, events).Size()

	e.clock.Advance(retention + time.Minute)
	touchB()
	e.srv.Engine().Tick()
	if v := e.view(runA); v.Run.Status != model.StatusClosed {
		t.Fatalf("idle run A is %s", v.Run.Status)
	}

	e.clock.Advance(retention + time.Minute)
	touchB()
	e.srv.Engine().Tick()
	_, err = e.lead.Run(ctx, runA, 0, 0)
	mustCode(t, err, api.CodeNotFound)
	if e.view(runB).Run.Status != model.StatusOpen {
		t.Fatal("run B was closed")
	}

	if _, err := os.Stat(filepath.Join(e.dir, "logs", string(as.Attempt))); !os.IsNotExist(err) {
		t.Errorf("logs of A remain: %v", err)
	}
	for _, d := range []model.Digest{promptA, patch} {
		if has, _ := e.lead.HasArtifact(ctx, d); has {
			t.Errorf("artifact %s of A remains", d)
		}
	}
	if has, _ := e.lead.HasArtifact(ctx, shared); !has {
		t.Error("shared artifact was pruned")
	}
	keep := keepRefs(t, e.objects.Dir())
	if strings.Contains(keep, string(result.Commit)) {
		t.Error("result commit of A is still protected")
	}
	if !strings.Contains(keep, string(e.base.Commit)) {
		t.Error("shared base commit lost its protection")
	}
	if after := stat(t, events).Size(); after >= sizeBefore {
		t.Errorf("events file %d bytes after pruning, %d before: not compacted", after, sizeBefore)
	}
}

func keepRefs(t *testing.T, gitDir string) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", gitDir, "for-each-ref", "--format=%(refname)", "refs/swarm/keep/").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// TestCorruptUploads: a wrong digest or a truncated bundle is refused and
// leaves nothing behind.
func TestCorruptUploads(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	ctx := e.ctx

	wrong := digest("what the client claims")
	err := e.lead.PutArtifact(ctx, wrong, strings.NewReader("what it sends"))
	mustCode(t, err, api.CodeInvalid)
	if has, _ := e.lead.HasArtifact(ctx, wrong); has {
		t.Fatal("mismatched artifact stored")
	}
	if left, _ := os.ReadDir(filepath.Join(e.dir, "tmp")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}

	other := newEnv(t, true, server.Config{})
	snap, err := other.objects.SnapshotCheckout(ctx, gitDir(t, map[string]string{"big": strings.Repeat("data ", 10000)}), nil)
	if err != nil {
		t.Fatal(err)
	}
	full := bundleOf(t, other.objects, snap.Commit).Bytes()
	refs := keepRefs(t, e.objects.Dir())
	packs := packFiles(t, e.objects.Dir())
	err = e.lead.PutBundle(ctx, bytes.NewReader(full[:len(full)/2]))
	mustCode(t, err, api.CodeInvalid)
	if got, _ := e.objects.Has(ctx, snap.Commit); len(got) != 0 {
		t.Fatal("truncated bundle's commit is in the store")
	}
	if keepRefs(t, e.objects.Dir()) != refs || packFiles(t, e.objects.Dir()) != packs {
		t.Fatal("truncated bundle changed the store")
	}
	if err := e.lead.PutBundle(ctx, bytes.NewReader(full)); err != nil {
		t.Fatalf("whole bundle: %v", err)
	}
}

func packFiles(t *testing.T, gitDir string) string {
	t.Helper()
	names, _ := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "*"))
	return strings.Join(names, "\n")
}
