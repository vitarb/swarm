package ui

import (
	"cmp"
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// DecidingIndex follows the winner, even when a lost attempt returned
// after its replacement started. Before a winner the current attempt counts.
func (r Row) DecidingIndex() int {
	if r.Attempt != "" {
		for i, a := range r.Attempts {
			if a.ID == r.Attempt {
				return i
			}
		}
	}
	return len(r.Attempts) - 1
}

func (r Row) DecidingBar() Bar {
	if i := r.DecidingIndex(); i >= 0 {
		return r.Attempts[i]
	}
	return Bar{}
}

// Elapsed measures the deciding attempt against the same timestamps used
// by the timeline. Fall back to worker time if the start was never observed.
func (r Row) Elapsed(now time.Time) time.Duration {
	a := r.DecidingBar()
	end := cmp.Or(a.Finished, a.LostAt, r.Cancelled)
	if end.IsZero() && !r.Settled {
		end = now
	}
	if !a.Started.IsZero() && end.After(a.Started) {
		return end.Sub(a.Started)
	}
	return time.Duration(r.Seconds) * time.Second
}

func (c CheckRow) FailedRequired() bool {
	state := model.TaskState(c.State)
	return !c.Advisory && state.Terminal() && state != model.StateDone
}

// Status refines the task state for both dashboards. A finished agent can
// still have outstanding checks or a patch awaiting review.
func (r Row) Status() string {
	switch model.TaskState(r.State) {
	case model.StateDone:
		switch {
		case r.Applied:
			return "applied"
		case r.Attention == AttnCheck || slices.ContainsFunc(r.Checks, CheckRow.FailedRequired):
			return "check_failed"
		case !r.Settled:
			if slices.ContainsFunc(r.Checks, func(c CheckRow) bool { return c.Lost }) &&
				!slices.ContainsFunc(r.Checks, func(c CheckRow) bool { return !c.Lost && !c.Reconnecting && !model.TaskState(c.State).Terminal() }) {
				return "lost"
			}
			if slices.ContainsFunc(r.Checks, func(c CheckRow) bool { return c.Reconnecting }) &&
				!slices.ContainsFunc(r.Checks, func(c CheckRow) bool { return !c.Reconnecting && !c.Lost && !model.TaskState(c.State).Terminal() }) {
				return "reconnecting"
			}
			return "checking"
		case r.Attention == AttnUnapplied:
			return "review"
		}
	case model.StateRunning, model.StatePlaced:
		a := r.DecidingBar()
		switch {
		case a.Lost:
			return "lost"
		case a.Reconnecting:
			return "reconnecting"
		case len(r.Questions) > 0 || r.Attention == AttnQuestion:
			return "question"
		case a.Waiting || r.Activity != nil && r.Activity.Waiting:
			return "waiting"
		case r.State == string(model.StatePlaced):
			return "starting"
		}
	case model.StateBlocked:
		if r.ReadyGate {
			return "gate"
		}
		if r.Hold {
			return "held"
		}
	case model.StatePending:
		return "queued"
	}
	return r.State
}

// IsExecuting includes work starting on a node, excluding waits and loss.
func (r Row) IsExecuting() bool {
	if r.Settled {
		return false
	}
	switch r.Status() {
	case "running", "starting":
		return true
	}
	return false
}

// DefaultIndex is the shared landing point for Live and swarm top.
// On a finished run, prefer the last declared top-level agent with a
// result that brings multiple inputs together.
func (p *Page) DefaultIndex() int {
	rows := p.Agents
	if len(rows) == 0 {
		return -1
	}
	if i := slices.IndexFunc(rows, Row.IsExecuting); i >= 0 {
		return i
	}
	for _, a := range p.Attention {
		if i := slices.IndexFunc(rows, func(r Row) bool { return r.ID == a.Agent }); i >= 0 {
			return i
		}
	}
	if i := slices.IndexFunc(rows, func(r Row) bool { return !r.Settled }); i >= 0 {
		return i
	}
	for i, r := range slices.Backward(rows) {
		if r.Parent == "" && r.State == string(model.StateDone) && r.Result != "" && len(r.From)+len(r.Ref) > 1 {
			return i
		}
	}
	return 0
}

// Count only direct successors for which this is the last missing input.
// BlockedOn includes both tree inputs and read-only references.
func projectStatus(run *model.Run, rows []Row) {
	unblocks := make(map[model.TaskID]int)
	for _, row := range rows {
		if row.Settled || row.State != string(model.StateBlocked) {
			continue
		}
		if deps := run.Tasks[model.TaskID(row.ID)].BlockedOn; len(deps) == 1 {
			unblocks[deps[0]]++
		}
	}
	for i := range rows {
		r := &rows[i]
		r.DisplayState, r.Executing = r.Status(), r.IsExecuting()
		switch r.DisplayState {
		case "failed", "oom", "timed_out", "input_conflict", "check_failed", "lost":
			r.Failed = true
		default:
			r.Failed = false
		}
		if !r.Settled {
			r.Unblocks = unblocks[model.TaskID(r.ID)]
		}
	}
}
