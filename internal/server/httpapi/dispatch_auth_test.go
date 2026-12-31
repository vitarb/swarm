package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

func TestDispatchRetriesThroughHTTP(t *testing.T) {
	checks := make(chan authz.Action, 8)
	e := newEnv(t, false, server.Config{Authorize: func(_ context.Context, a authz.Action) (authz.Decision, error) {
		checks <- a
		if a.Operation == authz.Dispatch && a.Cause != model.CauseInitial {
			return authz.Deny, nil
		}
		return authz.Allow, nil
	}})
	run := e.createRun()
	n := e.node("worker", nodeInfo(4, 4, nil))
	e.declare(run, task("job"))
	first := n.assignment()
	n.start(first.Attempt, first.Base.Tree)
	n.finish(first.Attempt, model.AttemptFinished{Outcome: model.OutcomeFailed, Error: &model.Failure{Code: model.FailInfra, Infra: true}})
	for i, cause := range []string{model.CauseRetry, model.CauseManual} {
		if i > 0 {
			if _, err := e.lead.RetryTask(e.ctx, run, "job", api.RetryRequest{}); err != nil {
				t.Fatal(err)
			}
		}
		before := e.view(run).Run.Seq
		if got := n.poll(0).Assignments; len(got) > 0 {
			t.Fatalf("offered %s without approval: %+v", cause, got)
		}
		if _, err := e.lead.Events(e.ctx, run, before, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		job := e.view(run).Run.Task("job")
		a := job.Current()
		if len(job.Attempts) != i+2 || a.Cause != cause || a.Result == nil || a.Result.Error == nil || a.Result.Error.Code != model.FailAuthorization || a.Result.Error.Infra {
			t.Fatalf("expected terminal policy refusal of %s: %+v", cause, a)
		}
		if got := n.poll(0).Assignments; len(got) > 0 {
			t.Fatalf("denied assignment delivered: %+v", got)
		}
	}
	e.restart()
	n = e.node("worker", nodeInfo(4, 4, nil))
	if got := n.poll(0).Assignments; len(got) > 0 || e.state(run, "job") != model.StateFailed {
		t.Fatalf("denial lost after replay: %+v", got)
	}
	if len(checks) != 4 {
		t.Fatalf("got %d checks, expected three dispatches and one retry request", len(checks))
	}
	initial, auto, manual, dispatch := <-checks, <-checks, <-checks, <-checks
	if initial.Attempt != first.Attempt || auto.Attempt == initial.Attempt || manual.Operation != authz.Retry || dispatch.Cause != model.CauseManual || dispatch.Attempt == auto.Attempt {
		t.Fatal("a retry reused a previous decision")
	}
}
