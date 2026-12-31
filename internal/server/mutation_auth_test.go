package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
)

func startAuthorizedAttempt(t *testing.T, n *fakeNode) model.AttemptID {
	t.Helper()
	n.poll()
	synctest.Wait()
	ids := n.assigned()
	if len(ids) != 1 {
		t.Fatalf("expected one authorized assignment, got %v", ids)
	}
	n.start(ids[0])
	return ids[0]
}

func TestMutationAuthorizationNestedGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		var calls []authz.Action
		decision := authz.Deny
		h.cfg.Authorize = func(ctx context.Context, a authz.Action) (authz.Decision, error) {
			if a.Operation == authz.Dispatch {
				return authz.Allow, nil
			}
			calls = append(calls, a)
			return decision, nil
		}
		h.restart()
		n := h.node("n", nodeInfo(1, 8, 8192, 4))
		run := h.run(testSpec())
		h.declare(run, Caller{}, managerReq("m", 1))
		manager := startAuthorizedAttempt(t, n)
		worker := Caller{Attempt: manager}
		req := agentReq("child")
		req.Hold = true
		h.declare(run, worker, req)
		child := h.task(run, "child")
		update := api.UpdateTaskRequest{ExpectedRev: child.SpecRev, Title: new("private title")}
		before := h.view(run).Run.Seq
		if _, err := h.e.UpdateTask(run, worker, "m", update); errCode(err) != api.CodeForbidden || len(calls) != 0 {
			t.Fatalf("out-of-scope mutation reached policy: %v, calls %v", err, calls)
		}
		if _, err := h.e.UpdateTask(run, worker, "child", update); errCode(err) != api.CodeForbidden || len(calls) != 1 || calls[0].Operation != authz.Update {
			t.Fatalf("edit: %v, calls %v", err, calls)
		}
		// The same gate can be released by a manager or lead, with an edit.
		// A decision for one caller or edit must not cover the others.
		decision = authz.Review
		update.Hold = new(false)
		for i, caller := range []Caller{worker, {}, {}} {
			if i == 2 {
				update.Title = new("changed title")
			}
			if _, err := h.e.UpdateTask(run, caller, "child", update); errCode(err) != api.CodeForbidden {
				t.Fatalf("release without approval: %v", err)
			}
		}
		if len(calls) != 4 || calls[1].Binding == calls[2].Binding || calls[2].Binding == calls[3].Binding {
			t.Fatalf("unbound release: %+v", calls)
		}
		for _, a := range calls[1:] {
			if a.Operation != authz.Release || !a.EditsSpec || a.Run != run || a.Task != "child" || a.Parent != "m" || a.Harness != "claude" {
				t.Fatalf("release: %+v", a)
			}
		}
		plain := api.UpdateTaskRequest{ExpectedRev: child.SpecRev, Hold: new(false)}
		if _, err := h.e.UpdateTask(run, worker, "child", plain); errCode(err) != api.CodeForbidden || len(calls) != 5 || calls[4].EditsSpec {
			t.Fatalf("plain release: %v, calls %+v", err, calls)
		}
		if h.view(run).Run.Seq != before {
			t.Fatal("denied changes wrote events")
		}
		decision = authz.Allow
		if _, err := h.e.UpdateTask(run, worker, "child", update); err != nil {
			t.Fatal(err)
		}
		if got := h.task(run, "child").Spec; got.Hold || got.Title != *update.Title {
			t.Fatalf("authorized release missing edit: %+v", got)
		}
	})
}

func TestMutationAuthorizationRetryAndAccept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		var last authz.Action
		h.cfg.Authorize = func(ctx context.Context, a authz.Action) (authz.Decision, error) {
			if a.Operation == authz.Dispatch {
				return authz.Allow, nil
			}
			last = a
			return authz.Allow, errors.New("private policy failure")
		}
		h.restart()
		n := h.node("n", nodeInfo(1, 8, 8192, 4))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("a"))
		id := startAuthorizedAttempt(t, n)
		n.finish(id, model.AttemptFinished{
			Outcome: model.OutcomeTimedOut, Error: &model.Failure{Code: model.FailTimeout},
			Result: dg("partial result"), Patch: donePatch("partial"),
		})
		before := h.view(run).Run.Seq
		rev := h.task(run, "a").SpecRev
		for _, req := range []api.RetryRequest{{}, {ExpectedRev: rev, Model: new("opus")}} {
			previous := last
			_, err := h.e.Retry(run, Caller{}, "a", req)
			if errCode(err) != api.CodeForbidden || strings.Contains(err.Error(), "private") {
				t.Fatalf("retry returned %v", err)
			}
			if last.Operation != authz.Retry || last.EditsSpec != (req.Model != nil) ||
				last.Attempt == "" || last.Attempt == id || last.Binding == previous.Binding {
				t.Fatalf("retry: %v, action %+v", err, last)
			}
		}
		_, err := h.e.AcceptTask(run, Caller{}, "a", api.AcceptTaskRequest{Attempt: id, Reason: "usable"})
		if errCode(err) != api.CodeForbidden || last.Operation != authz.Accept || last.Attempt != id {
			t.Fatalf("accept: %v, action %+v", err, last)
		}
		h.restart()
		if h.view(run).Run.Seq != before {
			t.Fatal("denied mutation changed the event log")
		}
	})
}

func TestMutationAuthorizationPendingRetirement(t *testing.T) {
	h := newHarness(t)
	h.cfg.Authorize = func(context.Context, authz.Action) (authz.Decision, error) { return authz.Deny, nil }
	h.restart()
	h.node("n", nodeInfo(1, 8, 8192, 4))
	if err := h.e.Drain("n", true); err != nil {
		t.Fatal(err)
	}
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("p"))
	p := h.task(run, "p")
	before := h.view(run).Run.Seq
	_, err := h.e.UpdateTask(run, Caller{}, "p", api.UpdateTaskRequest{ExpectedRev: p.SpecRev, Hold: new(true)})
	if errCode(err) != api.CodeForbidden {
		t.Fatalf("update: %v", err)
	}
	_, err = h.e.Retry(run, Caller{}, "p", api.RetryRequest{ExpectedRev: p.SpecRev, Model: new("opus")})
	if errCode(err) != api.CodeForbidden {
		t.Fatalf("retry: %v", err)
	}
	p = h.task(run, "p")
	if len(p.Attempts) != 1 || p.Attempts[0].Phase != model.PhaseCreated || h.view(run).Run.Seq != before {
		t.Fatal("denied mutation must preserve the pending attempt")
	}
}

func TestMutationAuthorizationWhileWaiting(t *testing.T) {
	for _, mode := range []string{"cancel task", "reload policy", "disconnect", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.ReloadPolicy = func() (PolicySnapshot, error) { return PolicySnapshot{}, nil }
			entered := make(chan struct{})
			release := make(chan struct{})
			h.cfg.Authorize = func(ctx context.Context, a authz.Action) (authz.Decision, error) {
				close(entered)
				select {
				case <-ctx.Done():
				case <-release:
				}
				return authz.Allow, nil
			}
			h.restart()
			h.node("n", nodeInfo(1, 8, 8192, 4))
			run := h.run(testSpec())
			req := agentReq("a")
			req.Hold = true
			h.declare(run, Caller{}, req)
			change := api.UpdateTaskRequest{ExpectedRev: h.task(run, "a").SpecRev, Hold: new(false)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := h.e.UpdateTask(run, Caller{Context: ctx}, "a", change)
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("did not check policy: %v", err)
			}
			want := api.CodeConflict
			switch mode {
			case "cancel task":
				if _, err := h.e.Cancel(run, Caller{}, "a", "stop"); err != nil {
					t.Fatal(err)
				}
				close(release)
			case "reload policy":
				if _, err := h.e.ReloadPolicy(); err != nil {
					t.Fatal(err)
				}
				close(release)
			case "disconnect":
				cancel()
			case "shutdown":
				h.e.Shutdown()
				want = api.CodeForbidden
			}
			err := <-done
			if mode == "disconnect" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("disconnect: %v", err)
				}
			} else if errCode(err) != want {
				t.Fatalf("got %v, want %s", err, want)
			}
			if !h.task(run, "a").Spec.Hold {
				t.Fatal("stale decision released the gate")
			}
		})
	}
}
