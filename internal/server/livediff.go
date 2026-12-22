package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

const liveDiffTimeout = 20 * time.Second

type liveDiffWaiter struct {
	attempt model.AttemptID
	node    model.NodeID
	ch      chan api.LiveDiffSubmission
}

func newLiveDiffID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "ld-" + hex.EncodeToString(b[:])
}

// abortLiveDiffsLocked unblocks any callers waiting on a live diff of attempt
// when the attempt finishes or is lost. Caller holds e.mu.
func (e *Engine) abortLiveDiffsLocked(aid model.AttemptID, reason string) {
	for id, w := range e.liveDiffs {
		if w.attempt != aid {
			continue
		}
		select {
		case w.ch <- api.LiveDiffSubmission{RequestID: id, Error: reason}:
		default:
		}
		delete(e.liveDiffs, id)
	}
}

// RequestLiveDiff asks the node running task's active attempt for a read-only
// working-tree diff and waits up to liveDiffTimeout for the response.
func (e *Engine) RequestLiveDiff(ctx context.Context, run model.RunID, c Caller, task model.TaskID, attemptN int) (api.LiveDiffResponse, error) {
	if err := e.Authorize(run, c, ActRead); err != nil {
		return api.LiveDiffResponse{}, err
	}
	e.mu.Lock()
	rs := e.runs[run]
	if rs == nil {
		e.mu.Unlock()
		return api.LiveDiffResponse{}, notFound("no run %s", run)
	}
	t := rs.run.Task(task)
	if t == nil {
		e.mu.Unlock()
		return api.LiveDiffResponse{}, notFound("no task %s in run %s", task, run)
	}
	var a *model.Attempt
	if attemptN > 0 {
		for _, cand := range t.Attempts {
			if cand.N == attemptN {
				a = cand
				break
			}
		}
		if a == nil {
			e.mu.Unlock()
			return api.LiveDiffResponse{}, notFound("task %s has no attempt %d", task, attemptN)
		}
	} else {
		a = rs.run.Deciding(t)
	}
	if a == nil || !a.Active() || a.Lost != nil || a.Node == "" {
		e.mu.Unlock()
		return api.LiveDiffResponse{}, conflict("task %s is %s and has no running attempt for live diff", task, t.State)
	}
	n := e.nodes[a.Node]
	if n == nil || !n.Live(e.now(), e.cfg.Lease) {
		e.mu.Unlock()
		return api.LiveDiffResponse{}, conflict("node %s running task %s is offline", a.Node, task)
	}
	reqID := newLiveDiffID()
	w := &liveDiffWaiter{
		attempt: a.ID,
		node:    a.Node,
		ch:      make(chan api.LiveDiffSubmission, 1),
	}
	e.liveDiffs[reqID] = w
	if conn := e.conns[a.Node]; conn != nil {
		conn.notify()
	}
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		delete(e.liveDiffs, reqID)
		e.mu.Unlock()
	}()

	timer := time.NewTimer(liveDiffTimeout)
	defer timer.Stop()
	select {
	case sub := <-w.ch:
		if sub.Error != "" {
			return api.LiveDiffResponse{}, conflict("live diff failed for %s: %s", task, sub.Error)
		}
		return api.LiveDiffResponse{
			Attempt:   a.ID,
			Diff:      sub.Diff,
			Truncated: sub.Truncated,
			Bytes:     sub.Bytes,
		}, nil
	case <-timer.C:
		return api.LiveDiffResponse{}, &api.Error{Code: api.CodeInternal, Message: "timed out waiting for node " + string(a.Node) + " to return live diff"}
	case <-e.quit:
		return api.LiveDiffResponse{}, &api.Error{Code: api.CodeInternal, Message: "server shutting down"}
	case <-ctx.Done():
		return api.LiveDiffResponse{}, ctx.Err()
	}
}

// SubmitLiveDiff delivers a node's computed live diff to any waiting caller.
func (e *Engine) SubmitLiveDiff(aid model.AttemptID, sub api.LiveDiffSubmission) error {
	if sub.RequestID == "" {
		return invalidf("request_id is required")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	w := e.liveDiffs[sub.RequestID]
	if w == nil {
		return nil // caller timed out or cancelled; idempotent ignore
	}
	if w.attempt != aid || (sub.Node != "" && w.node != sub.Node) {
		return forbidden("live diff request %s does not belong to attempt %s on node %s", sub.RequestID, aid, sub.Node)
	}
	select {
	case w.ch <- sub:
	default:
	}
	delete(e.liveDiffs, sub.RequestID)
	return nil
}
