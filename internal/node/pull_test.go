package node

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// TestPull: a manager declares children through its socket and merges a
// finished one's changes into its workspace; the merge is in its own result
// and its finished record. A conflicting pull, a running child and a
// stranger are refused, and changes nothing.
func TestPull(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	spec := testSpec()
	spec.Policy.MaxDepth = 2
	run := e.createRun(spec)
	release := filepath.Join(t.TempDir(), "release")
	three := 3
	e.declare(run, api.TaskRequest{ID: "mgr", MaxChildren: &three,
		Prompt: "TEST_HOLD:" + release + "\nFAKE_WRITE:mgr.txt:manager\nFAKE_RESULT:merged\n"})
	id := e.newestAttempt(run, "mgr", api.StageRunning)
	d := n.attemptDir(id)
	sock := d.SocketFile()

	// The prompt starts with the brief, delegation included.
	prompt, err := os.ReadFile(d.Prompt())
	if err != nil {
		t.Fatal(err)
	}
	if p := string(prompt); !strings.HasPrefix(p, `You are agent "mgr" on swarm.`) || !strings.Contains(p, "swarm pull <id>") ||
		!strings.HasSuffix(p, "stop servers, report concisely.\n\nTEST_HOLD:"+release+"\nFAKE_WRITE:mgr.txt:manager\nFAKE_RESULT:merged\n") {
		t.Fatalf("prompt:\n%s", p)
	}

	c, err := api.New("unix://"+sock, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{
		{ID: "kid", Prompt: "FAKE_WRITE:kid/new.txt:from kid\n"},
		{ID: "rival", Prompt: "FAKE_WRITE:README:rival\n"},
		{ID: "slow", Prompt: "FAKE_SLEEP:60\n"},
	}}); err != nil {
		t.Fatal(err)
	}
	// Not the manager's: declared by the Lead.
	e.declare(run, agent("stranger", "FAKE_WRITE:s.txt:s\n"))
	for _, task := range []model.TaskID{"kid", "rival", "stranger"} {
		e.waitState(run, task, model.StateDone)
	}
	e.waitState(run, "slow", model.StateRunning)
	v := e.waitState(run, "kid", model.StateDone)
	kid := v.Run.Attempt(v.Run.Task("kid").Winner)

	// The manager's own edit, made before any pull.
	work := d.Work()
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("manager\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := Pull(e.ctx, sock, "kid")
	if err != nil {
		t.Fatal(err)
	}
	if got.Task != "kid" || got.SHA != kid.Result.Patch.Digest || !slices.Equal(got.Paths, []string{"kid/new.txt"}) || got.Again {
		t.Fatalf("pull: %+v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "kid", "new.txt")); string(b) != "from kid\n" {
		t.Fatalf("kid/new.txt = %q", b)
	}
	if again, err := Pull(e.ctx, sock, "kid"); err != nil || !again.Again || again.SHA != got.SHA || len(again.Paths) != 0 {
		t.Fatalf("second pull: %+v %v", again, err)
	}

	_, err = Pull(e.ctx, sock, "rival")
	var ce *PullConflictError
	if !errors.As(err, &ce) || !slices.Equal(ce.Paths, []string{"README"}) || !strings.Contains(err.Error(), "README") {
		t.Fatalf("conflicting pull: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "README")); string(b) != "manager\n" {
		t.Fatalf("a conflicting pull changed README: %q", b)
	}
	for task, want := range map[model.TaskID]string{"slow": "still running", "stranger": "not one of the agents you started", "nosuch": "not one of"} {
		if _, err := Pull(e.ctx, sock, task); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("pulling %s: %v, want %q", task, err, want)
		}
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f := e.waitFinished(run, id)
	if f.Outcome != model.OutcomeDone || f.Patch == nil {
		t.Fatalf("manager: %s %+v", f.Outcome, f.Error)
	}
	want := []model.Pull{{Task: "kid", Attempt: kid.ID, Tree: kid.Result.Patch.Tree}}
	if !slices.Equal(f.Pulled, want) {
		t.Fatalf("pulled %+v, want %+v", f.Pulled, want)
	}
	patch := e.artifact(f.Patch.Digest)
	for _, s := range []string{"+from kid", "+manager"} {
		if !strings.Contains(patch, s) {
			t.Errorf("the manager's patch lacks %q:\n%s", s, patch)
		}
	}
	if f.Patch.Files != 3 { // README, kid/new.txt, mgr.txt
		t.Errorf("patch %+v", f.Patch)
	}
	if _, err := Pull(e.ctx, sock, "kid"); err == nil {
		t.Error("a pull after the agent ended")
	}
}

// TestChildInheritsParentWorkspace verifies that a child spawned by a running
// parent without --from inherits a snapshot of the parent's current /workspace
// (both for read-only verifiers and writable helpers whose changes pull cleanly
// back into the parent without conflicting on parent-created files).
func TestChildInheritsParentWorkspace(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	spec := testSpec()
	spec.Policy.MaxDepth = 2
	run := e.createRun(spec)
	release := filepath.Join(t.TempDir(), "release")
	five := 5
	roTrue := true
	e.declare(run, api.TaskRequest{
		ID: "mgr", MaxChildren: &five,
		Prompt: "TEST_HOLD:" + release + "\nFAKE_RESULT:integrated\n",
	})
	id := e.newestAttempt(run, "mgr", api.StageRunning)
	d := n.attemptDir(id)
	sock := d.SocketFile()
	work := d.Work()

	// Parent writes engine.js BEFORE spawning children.
	if err := os.WriteFile(filepath.Join(work, "engine.js"), []byte("export const v = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c, err := api.New("unix://"+sock, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{
		{
			ID:       "verify",
			ReadOnly: &roTrue,
			Prompt:   "FAKE_SH:cat engine.js > \"$SWARM_FAKE_PUBLISH/seen.txt\"\nFAKE_RESULT:verified\n",
		},
		{
			ID:     "helper",
			Prompt: "FAKE_WRITE:engine.js:export const v = 2;\nFAKE_WRITE:e2e.py:print('ok')\nFAKE_RESULT:updated\n",
		},
	}}); err != nil {
		t.Fatal(err)
	}

	vVerify := e.waitState(run, "verify", model.StateDone)
	vAtt := vVerify.Run.Attempt(vVerify.Run.Task("verify").Winner)
	if len(vAtt.Result.Published) == 0 || e.artifact(vAtt.Result.Published[0].Digest) != "export const v = 1;\n" {
		t.Fatalf("read-only child did not see parent's engine.js: published=%+v", vAtt.Result.Published)
	}

	e.waitState(run, "helper", model.StateDone)
	// Parent also writes an unrelated file while helper was running.
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("parent note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Pull(e.ctx, sock, "helper")
	if err != nil {
		t.Fatalf("pull helper that edited parent-created file: %v", err)
	}
	if len(got.Paths) != 2 {
		t.Fatalf("pulled paths = %v, want engine.js and e2e.py", got.Paths)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "engine.js")); string(b) != "export const v = 2;\n" {
		t.Fatalf("engine.js after pull = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "notes.txt")); string(b) != "parent note\n" {
		t.Fatalf("notes.txt lost after pull = %q", b)
	}
	// Verify Run.Refs() retains child snapshot Base commits for GC protection.
	_, commits := vVerify.Run.Refs()
	if base := vVerify.Run.Task("verify").Spec.Base; base == nil || !slices.Contains(commits, base.Commit) {
		t.Fatalf("Run.Refs() missing child base commit: base=%+v commits=%v", base, commits)
	}

	// Verify caller-supplied Base is rejected by the node socket.
	if _, err := c.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{
		{ID: "spoof", Base: &model.Base{Commit: vVerify.Run.Base.Commit, Tree: vVerify.Run.Base.Tree}, Prompt: "FAKE_RESULT:no\n"},
	}}); err == nil {
		t.Fatal("expected caller-supplied Base to be rejected")
	}

	// Verify pulling an explicit --from child does NOT delete parent's own files.
	if _, err := c.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{
		{ID: "sib", Prompt: "FAKE_WRITE:sib.txt:from sib\nFAKE_RESULT:sib\n"},
	}}); err != nil {
		t.Fatal(err)
	}
	e.waitState(run, "sib", model.StateDone)
	if _, err := c.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{
		{ID: "explicit-from", From: []model.TaskID{"sib"}, Prompt: "FAKE_WRITE:from_kid.txt:ok\nFAKE_RESULT:done\n"},
	}}); err != nil {
		t.Fatal(err)
	}
	e.waitState(run, "explicit-from", model.StateDone)
	if _, err := Pull(e.ctx, sock, "explicit-from"); err != nil {
		t.Fatalf("pull explicit --from child: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "notes.txt")); string(b) != "parent note\n" {
		t.Fatalf("notes.txt deleted by explicit --from pull: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "from_kid.txt")); string(b) != "ok\n" {
		t.Fatalf("from_kid.txt missing after explicit --from pull: %q", b)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f := e.waitFinished(run, id)
	if f.Outcome != model.OutcomeDone || f.Patch == nil {
		t.Fatalf("manager finished: %s %+v", f.Outcome, f.Error)
	}
}

// TestParentEditsSurviveOutOfOrderIncrementalPullsAndConflict verifies the
// concurrent frontier ownership pattern: parent commits a shared interface,
// spawns independent children, continues editing its own files concurrently,
// pulls children out of completion order, and preserves uncommitted parent work
// even when one child conflicts on a shared file.
func TestParentEditsSurviveOutOfOrderIncrementalPullsAndConflict(t *testing.T) {
	e := newEnv(t, false)
	n := e.node("n1")
	spec := testSpec()
	spec.Policy.MaxDepth = 2
	run := e.createRun(spec)
	release := filepath.Join(t.TempDir(), "release")
	five := 5
	e.declare(run, api.TaskRequest{
		ID: "owner", MaxChildren: &five,
		Prompt: "TEST_HOLD:" + release + "\nFAKE_RESULT:owned\n",
	})
	id := e.newestAttempt(run, "owner", api.StageRunning)
	d := n.attemptDir(id)
	sock := d.SocketFile()
	work := d.Work()

	// Owner writes shared interface BEFORE batch-spawning children.
	if err := os.WriteFile(filepath.Join(work, "iface.go"), []byte("package p\ntype API interface{ Do() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c, err := api.New("unix://"+sock, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Declare(e.ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{
		{ID: "c1", Prompt: "FAKE_WRITE:c1.go:package p; var C1 = 1\nFAKE_RESULT:c1\n"},
		{ID: "c2", Prompt: "FAKE_WRITE:c2.go:package p; var C2 = 2\nFAKE_RESULT:c2\n"},
		{ID: "c3-conflict", Prompt: "FAKE_WRITE:iface.go:package p; type API interface{ Child() }\nFAKE_RESULT:c3\n"},
	}}); err != nil {
		t.Fatal(err)
	}

	// Owner concurrently edits its own slice AND modifies iface.go while children run.
	if err := os.WriteFile(filepath.Join(work, "owner_slice.go"), []byte("package p\nvar Owner = 99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "iface.go"), []byte("package p\ntype API interface{ Owner() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	e.waitState(run, "c2", model.StateDone)
	if _, err := Pull(e.ctx, sock, "c2"); err != nil {
		t.Fatalf("pull c2 first: %v", err)
	}
	e.waitState(run, "c1", model.StateDone)
	if _, err := Pull(e.ctx, sock, "c1"); err != nil {
		t.Fatalf("pull c1 second: %v", err)
	}
	e.waitState(run, "c3-conflict", model.StateDone)
	if _, err := Pull(e.ctx, sock, "c3-conflict"); err == nil {
		t.Fatalf("expected conflict error pulling c3-conflict over owner's iface.go edit")
	}

	// Owner's concurrent edits and previously pulled children must all remain intact.
	for path, want := range map[string]string{
		"owner_slice.go": "package p\nvar Owner = 99\n",
		"iface.go":       "package p\ntype API interface{ Owner() }\n",
		"c1.go":          "package p; var C1 = 1\n",
		"c2.go":          "package p; var C2 = 2\n",
	} {
		b, err := os.ReadFile(filepath.Join(work, path))
		if err != nil || string(b) != want {
			t.Fatalf("%s = %q (err=%v), want %q", path, string(b), err, want)
		}
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f := e.waitFinished(run, id)
	if f.Outcome != model.OutcomeDone || f.Patch == nil || f.Patch.Files < 4 {
		t.Fatalf("owner finish = %s patch=%+v err=%+v", f.Outcome, f.Patch, f.Error)
	}
}
