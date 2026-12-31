package server

import (
	"context"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/authz"
	"github.com/vitarb/swarm/internal/model"
)

// A placement reserves capacity. Only the assignment returned by Poll can
// start a worker. Share a decision across retransmissions of that exact
// assignment until acknowledgement, never across attempts or server restarts.
type dispatchCheck struct {
	action  authz.Action
	cancel  context.CancelFunc
	allowed bool
	failure error
	sent    *api.Assignment
}

func (e *Engine) dispatchAction(a *model.Attempt, asg api.Assignment) (authz.Action, error) {
	// BoardThrough is an observation watermark. Even a private message to
	// another worker advances it. Bind the actual board entries and omissions.
	asg.BoardThrough = 0
	return authz.Bind(authz.Action{
		Operation: authz.Dispatch, Run: asg.Run, Task: asg.Task.ID, Attempt: a.ID,
		Node: a.Node, Parent: asg.Task.Parent, Kind: asg.Task.Kind, Cause: a.Cause,
		Harness: asg.Task.Harness, ReadOnly: asg.Task.ReadOnly,
	}, []any{e.policy.Rev, a.SpecRev, asg})
}

// permitDispatch runs under mu. A slow policy must never hold up polls,
// including stop requests, inbox deliveries and other workers on this node.
func (e *Engine) permitDispatch(a *model.Attempt, asg *api.Assignment) bool {
	if e.authCtx.Err() != nil {
		return false
	}
	old := e.dispatch[a.ID]
	// Once offered, the node may already have launched it. Retransmit
	// exactly those inputs, even if peer or board snapshots have advanced.
	if old != nil && old.sent != nil {
		*asg = *old.sent
		return true
	}
	// Let an in-flight decision finish. Churn in peer information must
	// neither starve the check nor turn a refusal into another request.
	if old != nil && !old.allowed {
		return false
	}
	action, err := e.dispatchAction(a, *asg)
	if old != nil && err == nil && old.action == action {
		old.sent = asg
		return true
	}
	ctx, cancel := context.WithCancel(e.authCtx)
	check := &dispatchCheck{action: action, cancel: cancel}
	id := a.ID
	e.dispatch[id] = check
	go func() {
		defer cancel()
		if err == nil {
			err = e.cfg.Authorize.Check(ctx, action)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.dispatch[id] != check || ctx.Err() != nil {
			return
		}
		// The next poll recomputes the full binding before returning an
		// allowed assignment. Never turn a denial into a retryable failure.
		if err != nil {
			check.failure = err
			e.commit()
			return
		}
		check.allowed = true
		e.wakeNodes()
	}()
	return false
}

// settleDispatch runs before reconciliation. If the store is unavailable a
// denial stays fenced and the next commit retries the same terminal event.
func (e *Engine) settleDispatch() {
	for id, check := range e.dispatch {
		rs, a := e.attempt(id)
		if a == nil || e.nodes[a.Node] == nil || !offered(e.nodes[a.Node], a) {
			check.cancel()
			delete(e.dispatch, id)
			continue
		}
		fin := &model.AttemptFinished{Attempt: id}
		switch {
		case MustStop(rs.run, a):
			check.cancel()
			if check.sent != nil {
				// The node may be running it and must report the stop.
				delete(e.dispatch, id)
				continue
			}
			// No node can acknowledge this stop. Release the reserved slot.
			fin.Outcome = model.OutcomeStopped
			fin.Error = &model.Failure{Code: model.FailStopped, Message: "stopped before dispatch"}
		case check.failure == nil:
			continue
		default:
			// A refusal ends this attempt. Rechecking after each sibling
			// fails would ask for the same denied launches repeatedly.
			fin.Outcome = model.OutcomeFailed
			fin.Error = &model.Failure{Code: model.FailAuthorization, Message: check.failure.Error()}
		}
		if _, err := e.append(rs, model.Event{Actor: model.ActorSystem, Body: fin}); err != nil {
			e.log.Error("recording undispatched attempt", "attempt", id, "err", err)
			continue
		}
		delete(e.dispatch, id)
	}
}
