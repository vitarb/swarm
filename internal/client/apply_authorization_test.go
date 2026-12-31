package client

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
)

func TestApplyAuthorization(t *testing.T) {
	e := newEnv(t, map[string]string{"out": "base\n"})
	e.startNode("n1")
	var calls []authz.Action
	decision := authz.Deny
	var duringCheck func(context.Context)
	s, err := Open(e.ctx, Options{
		Dir: e.repo, Session: "lead", API: e.api, Getenv: e.getenv,
		Authorize: func(ctx context.Context, a authz.Action) (authz.Decision, error) {
			calls = append(calls, a)
			if duringCheck != nil {
				duringCheck(ctx)
			}
			return decision, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seed, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:out:patched", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	done := e.until(s, seed.ID, "settled", func(a Agent) bool { return a.Settled })
	if done.Patch == nil {
		t.Fatalf("missing patch: %+v", done)
	}
	req := ApplyRequest{ID: seed.ID, ExpectedSHA: done.Patch.SHA, DryRun: true}
	if _, err := s.Apply(e.ctx, req); err != nil || len(calls) != 0 {
		t.Fatalf("preview: %v calls %v", err, calls)
	}
	req.DryRun = false
	out := filepath.Join(e.repo, "out")
	writeFile(t, out, "conflicting edit\n")
	_, err = s.Apply(e.ctx, req)
	var conflict *ConflictError
	if !errors.As(err, &conflict) || len(calls) != 0 {
		t.Fatalf("conflict: %v calls %v", err, calls)
	}
	writeFile(t, out, "base\n")
	reject := func(reason string) {
		t.Helper()
		n := len(calls)
		_, err := s.Apply(e.ctx, req)
		mustErr(t, err, reason)
		if len(calls) != n+1 {
			t.Fatalf("policy calls: %v", calls)
		}
		v, err := e.api.Run(e.ctx, model.RunID(seed.Run), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if readFile(t, out) != "base\n" || len(v.Run.Applied) != 0 {
			t.Fatal("rejected patch changed checkout or recorded a receipt")
		}
	}
	reject("authorization denied")
	if a := calls[0]; a.Operation != authz.Apply || string(a.Run) != seed.Run || string(a.Task) != seed.ID ||
		a.Attempt == "" || string(a.Patch) != done.Patch.SHA || a.Force {
		t.Fatalf("wrong patch offered to policy: %+v", a)
	}
	req.Force = true
	decision = authz.Review
	reject("requires review")
	if !calls[1].Force || calls[0].Binding == calls[1].Binding {
		t.Fatal("force did not change authorization")
	}
	decision = authz.Allow
	duringCheck = func(ctx context.Context) {
		// Another Swarm operation must be able to acquire this checkout lock.
		if err := s.withCheckoutLock(ctx, func() error {
			run(t, e.repo, "git", "commit", "--allow-empty", "-qm", "moved HEAD")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	reject("changed during authorization")
	duringCheck = func(ctx context.Context) {
		if _, err := s.JoinRun(e.ctx, JoinRunRequest{Run: seed.Run, Focus: "other work"}); err != nil {
			t.Fatal(err)
		}
	}
	reject("changed during authorization")
	local := filepath.Join(e.repo, "local")
	duringCheck = func(ctx context.Context) { writeFile(t, local, "edit\n") }
	reject("checkout changed")
	// The preview would write nothing. Restoring the original content during
	// review keeps the same merge result but would turn it into a write.
	writeFile(t, out, "patched\n")
	duringCheck = func(ctx context.Context) { writeFile(t, out, "base\n") }
	reject("checkout changed")
	noop := calls[len(calls)-1].Binding
	duringCheck = nil
	if _, err := s.Apply(e.ctx, req); err != nil {
		t.Fatal(err)
	}
	if calls[len(calls)-1].Binding == noop {
		t.Fatal("a write and a no-op with the same merge result shared an authorization binding")
	}
	if len(calls) != 7 || readFile(t, out) != "patched\n" || readFile(t, local) != "edit\n" {
		t.Fatal("re-authorized patch should land once and preserve concurrent edit")
	}
}

func TestApplyBatchAuthorization(t *testing.T) {
	e := newEnv(t, map[string]string{"a": "base\n", "b": "base\n"})
	e.startNode("n1")
	s := e.session("lead")
	batch, err := s.SpawnBatch(e.ctx, SpawnBatchRequest{Tasks: []BatchTaskSpec{
		{ID: "first", Harness: "fake", Task: "FAKE_WRITE:a:allowed"},
		{ID: "second", Harness: "fake", Task: "FAKE_WRITE:b:denied"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.Wait(e.ctx, WaitRequest{All: true, TimeoutSeconds: 30})
	if err != nil || w.TimedOut || len(w.Settled) != 2 {
		t.Fatalf("wait: %+v %v", w, err)
	}
	var calls []model.TaskID
	s.authorize = func(_ context.Context, a authz.Action) (authz.Decision, error) {
		calls = append(calls, a.Task)
		if a.Task == "first" {
			return authz.Allow, nil
		}
		return authz.Deny, nil
	}
	req := ApplyBatchRequest{Run: batch.Run, AllSettled: true, DryRun: true, SkipConflicts: true}
	if _, err := s.ApplyBatch(e.ctx, req); err != nil || len(calls) != 0 {
		t.Fatalf("batch preview: %v calls %v", err, calls)
	}
	req.DryRun = false
	result, err := s.ApplyBatch(e.ctx, req)
	mustErr(t, err, "authorization denied")
	if result.Failed == nil || result.Failed.ID != "second" || len(result.Applied) != 1 ||
		len(calls) != 2 || calls[0] != "first" || calls[1] != "second" {
		t.Fatalf("batch: %+v calls %v", result, calls)
	}
	_, err = s.ApplyBatch(e.ctx, ApplyBatchRequest{Run: batch.Run, Targets: []ApplyTarget{{
		ID: "second", ExpectedSHA: result.Failed.SHA,
	}}})
	mustErr(t, err, "authorization denied")
	if len(calls) != 3 || calls[2] != "second" ||
		readFile(t, filepath.Join(e.repo, "a")) != "allowed\n" || readFile(t, filepath.Join(e.repo, "b")) != "base\n" {
		t.Fatal("batch should apply only the approved prefix")
	}
}
