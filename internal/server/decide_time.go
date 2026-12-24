package server

import (
	"fmt"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// Rule 4. Mark lost the attempts the server can no longer count on.
func lostRule(run *model.Run, cl *Cluster, now time.Time) []model.Body {
	var out []model.Body
	for _, id := range run.Order {
		for _, a := range run.Tasks[id].Attempts {
			if a.Lost != nil || (a.Phase != model.PhasePlaced && a.Phase != model.PhaseRunning) {
				continue
			}
			if why := lostReason(a, cl, now); why != "" {
				out = append(out, &model.AttemptLost{Attempt: a.ID, Reason: why})
			}
		}
	}
	return out
}

// Rule 4, second half. A lost attempt that no replacement is owed for,
// because the task used policy.max_attempts, is finished as failed so that
// whoever waits for the task gets an answer. Preserve last-known cumulative
// progress metrics as partial measurements rather than erasing them.
func exhaustedRule(run *model.Run, cl *Cluster) []model.Body {
	if run.Status != model.StatusOpen {
		return nil
	}
	var out []model.Body
	for _, id := range run.Order {
		t := run.Tasks[id]
		a := t.GoverningAttempt()
		if a == nil || !a.Active() || a.Lost == nil || t.Cancelled != nil || t.Winner != "" ||
			run.WithinAutoRetryBudget(t) {
			continue
		}
		fin := &model.AttemptFinished{
			Attempt: a.ID,
			Outcome: model.OutcomeFailed,
			Error:   &model.Failure{Code: model.FailLost, Message: a.Lost.Reason, Infra: true},
		}
		if cl != nil {
			if cum, ok := cl.LastProgress[a.ID]; ok && hasCumulative(cum) {
				if hasUsage(cum.Usage) {
					u := cum.Usage
					u.Partial = true
					fin.Usage = u
				}
				fin.Metrics = model.Metrics{
					Turns:         cum.Turns,
					ToolCalls:     cum.ToolCalls,
					ToolErrors:    cum.ToolErrors,
					CPUSeconds:    cum.CPUSeconds,
					PeakMemoryMiB: cum.PeakMemoryMiB,
					Partial:       true,
				}
			}
		}
		out = append(out, fin)
	}
	return out
}

// Rule 4, last part. A created attempt of a task that no longer needs it,
// because the task was cancelled or another attempt won while it waited for a
// node, is finished as stopped: nothing else would ever end it, and an active
// attempt keeps the run from closing.
func unneededRule(run *model.Run) []model.Body {
	var out []model.Body
	for _, id := range run.Order {
		t := run.Tasks[id]
		a := t.Current()
		if a == nil || a.Phase != model.PhaseCreated || t.State == model.StatePending {
			continue
		}
		out = append(out, &model.AttemptFinished{
			Attempt: a.ID,
			Outcome: model.OutcomeStopped,
			Error:   &model.Failure{Code: model.FailStopped, Message: fmt.Sprintf("never started: the task is %s", t.State)},
		})
	}
	return out
}

func lostReason(a *model.Attempt, cl *Cluster, now time.Time) string {
	t := cl.Timing
	n := cl.Nodes[a.Node]
	// Only an unacknowledged assignment times out: once the node holds it,
	// preparing the workspace may take as long as it needs and the lease
	// covers it.
	if a.Phase == model.PhasePlaced && (n == nil || !n.Acked[a.ID]) &&
		now.Sub(later(a.Placed, cl.Since)) > t.PlacedTimeout {
		return fmt.Sprintf("not acknowledged within %s", t.PlacedTimeout)
	}
	// A node the server has not heard from since it started counts as last
	// seen at the start.
	seen := cl.Since
	if n != nil {
		seen = later(n.LastSeen, cl.Since)
	}
	if now.Sub(seen) > t.Lease+t.LostTimeout {
		return fmt.Sprintf("node %s offline for over %s", a.Node, t.Lease+t.LostTimeout)
	}
	// The node reports everything it holds. It held this attempt once, or it
	// restarted since the placement, and now it does not report it.
	if _, held := n.report(a.ID); n != nil && n.Reported && !held && (n.Acked[a.ID] || a.Epoch < n.Info.Epoch) {
		return fmt.Sprintf("node %s no longer reports it", a.Node)
	}
	return ""
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// planRun runs the scheduler over every queued attempt of the cluster, this
// run's taken from the run itself, so that rules 5 and 7 see one plan.
func planRun(run *model.Run, queue []Want, cl *Cluster, now time.Time) Plan {
	if len(queue) == 0 {
		return Plan{}
	}
	for _, w := range cl.Queue {
		if w.Run != run.ID {
			queue = append(queue, w)
		}
	}
	holds := cl.holdings(run, now)
	for _, h := range cl.Holdings {
		if h.Run != run.ID {
			holds = append(holds, h)
		}
	}
	live := func(n *NodeState) bool { return n.Live(now, cl.Timing.Lease) }
	return PlaceWithOptions(queue, holds, offers(cl.Nodes, now, live), cl.MaxConcurrent, cl.Leases, PlaceOptions{
		Policy:    cl.Policy,
		Telemetry: cl.Telemetry,
		Now:       now,
		Since:     cl.Since,
	})
}

// Rule 5. A created attempt that has been starved without a break for
// policy.pending_timeout_seconds fails as unschedulable: nothing executing
// could make room for it all that time. A busy cluster never times a task
// out, and neither does a short gap in a node's lease.
func unschedulableRule(run *model.Run, queue []Want, plan Plan, starved map[model.AttemptID]time.Time, now time.Time) []model.Body {
	timeout := time.Duration(run.Spec.Policy.PendingTimeoutSeconds) * time.Second
	var out []model.Body
	for _, w := range queue {
		m, missed := plan.Missed[w.Attempt]
		since, marked := starved[w.Attempt]
		if !missed || !m.Starved || !marked || now.Sub(since) <= timeout {
			continue
		}
		out = append(out, &model.AttemptFinished{
			Attempt: w.Attempt,
			Outcome: model.OutcomeFailed,
			Error:   &model.Failure{Code: model.FailUnschedulable, Message: m.Reason},
		})
	}
	return out
}
