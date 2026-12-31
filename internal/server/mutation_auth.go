package server

import (
	"context"
	"reflect"

	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
)

// writeMutation authorizes the resolved events as a unit, including any
// retirement of a pending attempt. The caller holds e.mu.
func (e *Engine) writeMutation(rs *runState, c Caller, spec model.TaskSpec, action authz.Action, events ...model.Event) (uint64, error) {
	if e.cfg.Authorize != nil {
		action.Run, action.Task, action.Parent = rs.id, spec.ID, spec.Parent
		action.Kind, action.Harness, action.ReadOnly = spec.Kind, spec.Harness, spec.ReadOnly
		// A release may also rewrite the task, and a retry may override it.
		// Compare resolved specs so only the release itself is discounted.
		before := rs.run.Tasks[spec.ID].Spec
		if action.Operation == authz.Release {
			before.Hold = false
		}
		action.EditsSpec = !reflect.DeepEqual(before, spec)
		if err := e.authorizeMutation(rs, c, action, events); err != nil {
			return 0, err
		}
	}
	if len(events) == 1 {
		return e.write(rs, events[0])
	}
	seq, err := e.appendBatch(rs, events)
	if err != nil {
		return 0, apiError(err)
	}
	e.commit()
	return seq, nil
}

func (e *Engine) authorizeMutation(rs *runState, c Caller, action authz.Action, events []model.Event) error {
	seq, rev := rs.run.Seq, e.policy.Rev
	action, err := authz.Bind(action, []any{seq, rev, c.Attempt, c.Member, c.ClientID, events})
	if err != nil {
		return forbidden("%v", err)
	}

	// Propagate cancellation without exposing request values to the policy.
	ctx, cancel := context.WithCancel(e.authCtx)
	defer cancel()
	if c.Context != nil {
		if err := c.Context.Err(); err != nil {
			return err
		}
		defer context.AfterFunc(c.Context, cancel)()
	}
	policy := e.cfg.Authorize
	func() {
		e.mu.Unlock()
		defer e.mu.Lock()
		err = policy.Check(ctx, action)
	}()
	if c.Context != nil && c.Context.Err() != nil {
		return c.Context.Err()
	}
	if err != nil {
		return forbidden("%v", err)
	}
	if ctx.Err() != nil {
		return forbidden("authorization cancelled")
	}

	// The run sequence covers all task and membership events. A concurrent
	// change invalidates this decision, even if the task ID still exists.
	current, _, err := e.writer(rs.id, c)
	if err != nil {
		return err
	}
	if current != rs || current.run.Seq != seq || e.policy.Rev != rev {
		return conflict("run %s or policy changed during authorization; refresh and retry", rs.id)
	}
	return nil
}
