package server

import (
	"context"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
)

func TestDispatchChecksExactOfferAndRetransmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		checks := make(chan authz.Action, 8)
		release := make(chan struct{})
		h.cfg.Authorize = func(ctx context.Context, a authz.Action) (authz.Decision, error) {
			checks <- a
			if a.Task == "a" {
				select {
				case <-release:
				case <-ctx.Done():
				}
				return authz.Allow, nil
			}
			return authz.Deny, nil
		}
		h.restart()
		n := h.node("worker", nodeInfo(1, 4, 8192, 4))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("a"))
		if len(n.assigned()) != 0 {
			t.Fatal("dispatched before permission")
		}
		synctest.Wait()
		first := <-checks
		// A fresh declaration changes assignment budget and peer inputs.
		h.declare(run, Caller{}, agentReq("b"))
		close(release)
		synctest.Wait()
		if len(n.assigned()) != 0 {
			t.Fatal("used approval for superseded inputs")
		}
		synctest.Wait()
		if h.state(run, "b") != model.StateFailed {
			t.Fatal("denied sibling did not fail")
		}
		// Removing b as a peer can change the binding again.
		resp := n.poll()
		if len(resp.Assignments) == 0 {
			synctest.Wait()
			resp = n.poll()
		}
		if len(resp.Assignments) != 1 || resp.Assignments[0].Task.ID != "a" {
			t.Fatalf("assignments: %+v", resp.Assignments)
		}
		delivered := resp.Assignments[0]
		current, err := h.e.dispatchAction(h.attempt(run, "a"), delivered)
		if err != nil || current == first {
			t.Fatalf("binding did not change: %v", err)
		}
		var matched int
		for len(checks) > 0 {
			if <-checks == current {
				matched++
			}
		}
		if matched != 1 {
			t.Fatalf("actual assignment approved %d times", matched)
		}
		// Dropped response amid changing budget. Never change the bytes
		// of a dispatch that the node could already be running.
		delete(n.held, delivered.Attempt)
		held := agentReq("later")
		held.Hold = true
		h.declare(run, Caller{}, held)
		if got := n.poll().Assignments; len(got) != 1 || !reflect.DeepEqual(got[0], delivered) || len(checks) > 0 {
			t.Fatal("retransmission consumed another decision")
		}
		n.poll()
		if len(h.e.dispatch) != 0 {
			t.Fatal("kept approvals after ack")
		}
	})
}

func TestDispatchPendingWhileStopping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		cancelled := make(chan model.TaskID, 2)
		h.cfg.Authorize = func(ctx context.Context, a authz.Action) (authz.Decision, error) {
			if a.Task != "active" {
				<-ctx.Done()
				cancelled <- a.Task
			}
			return authz.Allow, nil
		}
		h.restart()
		n := h.node("worker", nodeInfo(1, 4, 8192, 4))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("active"), agentReq("waiting"))
		h.declare(h.run(testSpec()), Caller{}, agentReq("pending"))
		n.poll()
		synctest.Wait()
		got := n.poll().Assignments
		if len(got) != 1 || got[0].Task.ID != "active" {
			t.Fatalf("independent launch: %+v", got)
		}
		n.start(got[0].Attempt)
		if _, err := h.e.Interrupt(run, Caller{}, "active"); err != nil {
			t.Fatal(err)
		}
		if len(n.poll().Interrupt) != 1 {
			t.Fatal("interrupt not delivered")
		}
		for _, id := range []model.TaskID{"waiting", "active"} {
			if _, err := h.e.Cancel(run, Caller{}, id, ""); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if len(cancelled) != 1 || <-cancelled != "waiting" {
			t.Fatal("pending policy not cancelled")
		}
		if a := h.attempt(run, "waiting"); a.Active() || a.Result.Outcome != model.OutcomeStopped {
			t.Fatal("unsent cancelled assignment still occupies a slot")
		}
		if resp := n.poll(); len(resp.Stop) != 1 || len(resp.Assignments) != 0 {
			t.Fatal("late allow or blocked stop")
		}
		h.e.Shutdown()
		synctest.Wait()
		if len(cancelled) != 1 || <-cancelled != "pending" {
			t.Fatal("shutdown left pending policy")
		}
		if len(n.assigned()) != 0 {
			t.Fatal("late dispatch after shutdown")
		}
	})
}

func TestDispatchLostAndGeneratedCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Authorize = func(ctx context.Context, a authz.Action) (authz.Decision, error) {
			if a.Cause == model.CauseLost || a.Kind == model.KindCheck {
				return authz.Review, nil
			}
			return authz.Allow, nil
		}
		h.restart()
		n := h.node("n1", nodeInfo(1, 4, 8192, 4))
		run := h.run(withCheck(testSpec(), "lint", true))
		h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
		n.poll()
		synctest.Wait()
		for _, asg := range n.poll().Assignments {
			if asg.Task.ID == "a" {
				n.complete(asg.Attempt)
			} else {
				n.start(asg.Attempt)
			}
		}
		if len(n.assigned()) > 0 {
			t.Fatal("generated check delivered before approval")
		}
		synctest.Wait()
		if h.state(run, "check.lint.a") != model.StateFailed {
			t.Fatal("generated check bypassed review")
		}
		other := h.node("n2", nodeInfo(1, 4, 8192, 4))
		for range 12 {
			h.advance(time.Minute)
			if len(other.assigned()) != 0 {
				t.Fatal("replacement used initial approval")
			}
			synctest.Wait()
		}
		a := h.attempt(run, "b")
		if a.Cause != model.CauseLost || a.Result == nil || a.Result.Error == nil || a.Result.Error.Code != model.FailAuthorization {
			t.Fatalf("replacement: %+v", a)
		}
	})
}

func TestDispatchRestartBeforeAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		h.cfg.Authorize = func(context.Context, authz.Action) (authz.Decision, error) { return authz.Allow, nil }
		h.restart()
		n := h.node("worker", nodeInfo(1, 4, 8192, 4))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("held"), agentReq("dropped"))
		n.poll()
		synctest.Wait()
		if len(n.assigned()) != 2 {
			t.Fatal("expected two initial assignments")
		}
		delete(n.held, h.attempt(run, "dropped").ID)
		checks := make(chan model.TaskID, 2)
		h.cfg.Authorize = func(_ context.Context, a authz.Action) (authz.Decision, error) {
			checks <- a.Task
			return authz.Deny, nil
		}
		h.restart()
		n.register()
		if resp := n.poll(); len(resp.Assignments) != 0 || len(resp.Stop) != 0 {
			t.Fatal("replayed an old decision or stopped a held assignment")
		}
		synctest.Wait()
		if len(checks) != 1 || <-checks != "dropped" || h.state(run, "dropped") != model.StateFailed {
			t.Fatal("missing fresh decision for dropped assignment")
		}
		n.complete(h.attempt(run, "held").ID)
		if h.state(run, "held") != model.StateDone {
			t.Fatal("held work could not finish")
		}
	})
}

func TestDispatchBoardSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name string
		to   string
		kind model.MessageKind
	}{
		{"unrelated message", "other", model.MsgNote},
		{"new board entry", model.AddrBoard, model.MsgFinding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				release := make(chan struct{})
				checks := make(chan authz.Action, 3)
				h.cfg.Authorize = func(ctx context.Context, a authz.Action) (authz.Decision, error) {
					checks <- a
					select {
					case <-ctx.Done():
					case <-release:
					}
					return authz.Allow, nil
				}
				h.restart()
				n := h.node("worker", nodeInfo(1, 4, 8192, 4))
				run := h.run(testSpec())
				other := agentReq("other")
				other.Hold = true
				h.declare(run, Caller{}, agentReq("job"), other)
				if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: model.AddrBoard, Kind: model.MsgFinding, Body: "initial"}); err != nil {
					t.Fatal(err)
				}
				n.poll()
				synctest.Wait()
				if len(checks) != 1 {
					t.Fatal("expected a pending check")
				}
				first := <-checks
				if _, err := h.e.Post(run, Caller{}, api.MessageRequest{To: tc.to, Kind: tc.kind, Body: "another"}); err != nil {
					t.Fatal(err)
				}
				if len(n.assigned()) != 0 {
					t.Fatal("premature dispatch")
				}
				close(release)
				synctest.Wait()
				got := n.poll().Assignments
				if tc.to == model.AddrBoard {
					if len(got) != 0 {
						t.Fatal("stale approval accepted for updated board")
					}
					synctest.Wait()
					got = n.poll().Assignments
				}
				if len(got) != 1 {
					t.Fatalf("expected one assignment, got %d", len(got))
				}
				if tc.to == model.AddrBoard {
					if len(got[0].Board) != 2 || len(checks) != 1 || <-checks == first {
						t.Fatal("failed to authorize changed board contents")
					}
				} else if len(got[0].Board) != 1 || len(checks) != 0 {
					t.Fatal("unrelated message restarted authorization")
				}
			})
		})
	}
}

func TestDispatchSiblingRefusalsAreTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		checks := make(chan model.TaskID, 8)
		h.cfg.Authorize = func(_ context.Context, a authz.Action) (authz.Decision, error) {
			checks <- a.Task
			return authz.Deny, nil
		}
		h.restart()
		n := h.node("worker", nodeInfo(1, 4, 8192, 4))
		run := h.run(testSpec())
		h.declare(run, Caller{}, agentReq("a"), agentReq("b"), agentReq("c"))
		n.poll()
		synctest.Wait()
		if len(n.assigned()) != 0 {
			t.Fatal("denied assignment returned")
		}
		synctest.Wait()
		if len(checks) != 3 {
			t.Fatalf("got %d checks for three denials", len(checks))
		}
		h.wantStates(run, map[model.TaskID]model.TaskState{"a": model.StateFailed, "b": model.StateFailed, "c": model.StateFailed})
	})
}
