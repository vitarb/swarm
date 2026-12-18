package httpapi

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/repo"
	"github.com/vitarb/swarm/internal/server"
)

// TestEndToEnd drives one task from the Lead's snapshot to the Lead reading
// the result, with a fake node that uses api.Client only.
func TestEndToEnd(t *testing.T) {
	eachStore(t, func(t *testing.T, memory bool) {
		e := newEnv(t, memory, server.Config{})
		ctx := e.ctx

		// Lead: snapshot a checkout into its own store and push it.
		leadStore, err := repo.Open(ctx, filepath.Join(t.TempDir(), "lead.git"))
		if err != nil {
			t.Fatal(err)
		}
		snap, err := leadStore.SnapshotCheckout(ctx, gitDir(t, map[string]string{"main.go": "package main\n", "notes.txt": "one\n"}), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := leadStore.Push(ctx, e.lead, snap.Commit); err != nil {
			t.Fatal(err)
		}
		cr, err := e.lead.CreateRun(ctx, api.CreateRunRequest{Spec: testSpec(), Base: model.Base{Tree: snap.Tree, Commit: snap.Commit}})
		if err != nil {
			t.Fatal(err)
		}
		run := cr.Run
		const prompt = "append two to notes.txt"
		if _, err := e.lead.Declare(ctx, run, api.DeclareRequest{Tasks: []api.TaskRequest{{ID: "t1", Prompt: prompt}}}); err != nil {
			t.Fatal(err)
		}

		// Node: register, take the assignment, fetch base and prompt.
		n := e.node("n1", nodeInfo(4, 4, nil))
		as := n.assignment()
		if as.Run != run || as.Task.ID != "t1" || as.Base.Commit != snap.Commit {
			t.Fatalf("assignment %+v", as)
		}
		nodeStore, err := repo.Open(ctx, filepath.Join(t.TempDir(), "node.git"))
		if err != nil {
			t.Fatal(err)
		}
		if err := nodeStore.Fetch(ctx, n.c, as.Base.Commit); err != nil {
			t.Fatal(err)
		}
		if got := readArtifact(t, n.c, as.Task.Prompt); got != prompt {
			t.Fatalf("prompt %q", got)
		}
		n.start(as.Attempt, as.Base.Tree)

		// Logs in chunks: new, repeated, overlapping, ahead of the size.
		tail := make(chan string, 1)
		put := func(offset int64, body string) int64 {
			t.Helper()
			size, err := n.c.PutLog(ctx, as.Attempt, api.LogStream, offset, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			return size
		}
		if size := put(0, "hello "); size != 6 {
			t.Fatalf("size %d", size)
		}
		go func() {
			var buf bytes.Buffer
			e.lead.GetLog(ctx, as.Attempt, api.LogStream, 6, 20*time.Second, &buf)
			tail <- buf.String()
		}()
		if size := put(0, "hello "); size != 6 {
			t.Fatalf("repeated chunk: size %d", size)
		}
		if size := put(3, "lo world\n"); size != 12 {
			t.Fatalf("overlapping chunk: size %d", size)
		}
		if size := put(20, "gap"); size != 12 {
			t.Fatalf("chunk ahead of the size: size %d", size)
		}
		if size := put(12, "bye\n"); size != 16 {
			t.Fatalf("size %d", size)
		}
		if got := <-tail; !strings.HasPrefix(got, "world\n") {
			t.Fatalf("tail got %q", got)
		}

		// Work, capture the result, upload patch and commit.
		ws := filepath.Join(t.TempDir(), "ws")
		if err := nodeStore.Checkout(ctx, as.Base.Commit, ws, repo.CheckoutOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "notes.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var patch bytes.Buffer
		p, _, err := nodeStore.Result(ctx, repo.Workspace{Dir: ws, Start: as.Base.Commit}, as.Base.Commit, &patch)
		if err != nil {
			t.Fatal(err)
		}
		if d, err := n.c.Upload(ctx, bytes.NewReader(patch.Bytes())); err != nil || d != p.Digest {
			t.Fatalf("upload patch: %s %v, want %s", d, err, p.Digest)
		}
		if err := nodeStore.Push(ctx, n.c, p.Commit); err != nil {
			t.Fatal(err)
		}

		// The Lead waits; finishing wakes it.
		v := e.view(run)
		woke := make(chan *api.RunView, 1)
		go func() {
			for after := v.Version; ; {
				got, err := e.lead.Run(ctx, run, after, 30*time.Second)
				if err != nil {
					woke <- nil
					return
				}
				if got.Run.Task("t1").State == model.StateDone {
					woke <- got
					return
				}
				after = got.Version
			}
		}()
		n.finish(as.Attempt, model.AttemptFinished{Outcome: model.OutcomeDone, Patch: &p})
		done := <-woke
		if done == nil || done.Run.Task("t1").Winner != as.Attempt {
			t.Fatalf("lead did not see the task done: %+v", done)
		}

		// The Lead fetches the result and reads patch and log.
		if err := leadStore.Fetch(ctx, e.lead, p.Commit); err != nil {
			t.Fatal(err)
		}
		if tree, err := leadStore.TreeOf(ctx, p.Commit); err != nil || tree != p.Tree {
			t.Fatalf("result tree %s %v, want %s", tree, err, p.Tree)
		}
		if got := readArtifact(t, e.lead, p.Digest); got != patch.String() {
			t.Fatalf("patch artifact differs")
		}
		var log bytes.Buffer
		if _, size, err := e.lead.GetLog(ctx, as.Attempt, api.LogStream, 0, 0, &log); err != nil || size != 16 || log.String() != "hello world\nbye\n" {
			t.Fatalf("log %q size %d %v", log.String(), size, err)
		}
		// A finished attempt's log has no more to wait for.
		start := time.Now()
		if n, size, err := e.lead.GetLog(ctx, as.Attempt, api.LogStream, 16, 30*time.Second, io.Discard); err != nil || n != 0 || size != 16 {
			t.Fatalf("tail of finished log: %d %d %v", n, size, err)
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("tail of a finished log waited")
		}
	})
}

func readArtifact(t *testing.T, c *api.Client, d model.Digest) string {
	t.Helper()
	body, err := c.GetArtifact(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	b, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
