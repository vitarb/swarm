package server

import (
	"fmt"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Decision is the reconciler's answer for one run.
type Decision struct {
	// Events to append, in order, with Seq and Time left for the engine.
	Events []model.Event
	// Placements holds decision-time evidence for AttemptPlaced events emitted
	// in Events. Persisted by the engine only when Events actually commit.
	Placements map[model.AttemptID]*api.PlacementRecord
	// Pending says why each created attempt of the run is not placed. It is
	// filled only when Events is empty, that is at the fixed point.
	Pending map[model.TaskID]string
	// Starved is the run's created attempts that are starved now, each with
	// since when without a break: Cluster.Starved for the next call. Filled
	// only at the fixed point, like Pending.
	Starved map[model.AttemptID]time.Time
}

// Decide is the reconciler. It returns the next batch of events the rules of
// "Server internals" call for, earliest rule first; the engine applies them
// and calls again until a call returns none. Every event of a batch must be
// legal after the ones before it.
func Decide(run *model.Run, cl *Cluster, now time.Time) Decision {
	for _, rule := range []func(*model.Run) []model.Body{closeRule, cascadeRule, checksRule} {
		if b := rule(run); len(b) > 0 {
			return system(b)
		}
	}
	if b := lostRule(run, cl, now); len(b) > 0 {
		return system(b)
	}
	if b := exhaustedRule(run, cl); len(b) > 0 {
		return system(b)
	}
	if b := unneededRule(run); len(b) > 0 {
		return system(b)
	}
	queue := wants(run)
	plan := planRun(run, queue, cl, now)
	if b := unschedulableRule(run, queue, plan, cl.Starved, now); len(b) > 0 {
		return system(b)
	}
	if b := attemptsRule(run); len(b) > 0 {
		return system(b)
	}
	if b, recs := placeRule(run, plan); len(b) > 0 {
		d := system(b)
		d.Placements = recs
		return d
	}
	return Decision{Pending: pendingReasons(queue, plan), Starved: starvedSince(queue, plan, cl.Starved, now)}
}

func system(bodies []model.Body) Decision {
	d := Decision{Events: make([]model.Event, len(bodies))}
	for i, b := range bodies {
		d.Events[i] = model.Event{Actor: model.ActorSystem, Body: b}
	}
	return d
}

// Rule 1. A closed run cancels every task still in flight.
func closeRule(run *model.Run) []model.Body {
	if run.Status != model.StatusClosed {
		return nil
	}
	var out []model.Body
	for _, id := range run.Order {
		if !settled(run, run.Tasks[id]) {
			out = append(out, &model.TaskCancelled{Task: id, Reason: "run closed"})
		}
	}
	return out
}

// Rule 2. A settled task cancels its unsettled descendants; a cancelled task
// cancels the unsettled tasks that need it as an input, since they could
// never start. A failed input does not: it may still be retried.
func cascadeRule(run *model.Run) []model.Body {
	var out []model.Body
	seen := map[model.TaskID]bool{}
	cancel := func(id model.TaskID, reason string) {
		if !seen[id] && !settled(run, run.Tasks[id]) {
			seen[id] = true
			out = append(out, &model.TaskCancelled{Task: id, Reason: reason})
		}
	}
	for _, id := range run.Order {
		t := run.Tasks[id]
		if !settled(run, t) {
			continue
		}
		for _, d := range run.Descendants(id) {
			cancel(d, fmt.Sprintf("ancestor %s is %s", id, t.State))
		}
		if t.State == model.StateCancelled {
			for _, d := range run.Dependents(id) {
				cancel(d, fmt.Sprintf("input %s was cancelled", id))
			}
		}
	}
	return out
}

// settled reports whether nothing more will happen to the task on its own: a
// terminal state the reconciler will not retry.
func settled(run *model.Run, t *model.Task) bool {
	if !t.State.Terminal() {
		return false
	}
	_, owed := nextAttempt(run, t)
	return !owed
}

// eligibleForAutoChecks reports whether a task spec qualifies for automatic
// run-level post-completion checks. Shared between checksRule (scheduling) and
// assignment (surfacing verification ownership to eligible agents).
func eligibleForAutoChecks(run *model.Run, spec model.TaskSpec) bool {
	return !run.Spec.Workspace.Scratch &&
		spec.Kind == model.KindAgent &&
		!spec.ReadOnly &&
		!spec.SkipChecks &&
		len(run.Spec.Checks) > 0
}

// Rule 3. Each eligible done agent gets one run-owned task per check.
// required only decides whether a failure blocks applying, which is the
// client's to judge from the run spec.
func checksRule(run *model.Run) []model.Body {
	if run.Status != model.StatusOpen || run.Spec.Workspace.Scratch {
		return nil
	}
	var out []model.Body
	for _, id := range run.Order {
		t := run.Tasks[id]
		if t.State != model.StateDone || !eligibleForAutoChecks(run, t.Spec) {
			continue
		}
		var checkBase *model.Base
		if eff := run.EffectiveBase(t); eff.Commit != run.Base.Commit || eff.Tree != run.Base.Tree {
			b := eff
			checkBase = &b
		}
		for _, c := range run.Spec.Checks {
			cid := CheckTaskID(c.Name, id)
			if run.Tasks[cid] != nil {
				continue
			}
			spec := model.ResolveTask(&run.Spec, model.TaskSpec{
				ID: cid, Kind: model.KindCheck, Title: c.Name + " on " + string(id),
				Check: c.Name, From: []model.TaskID{id}, Base: checkBase,
			})
			out = append(out, &model.TaskDeclared{Spec: spec})
		}
	}
	return out
}

// Rule 6. A ready task with no live attempt gets its first attempt, a
// replacement for a lost one, or a retry after an infrastructure failure.
func attemptsRule(run *model.Run) []model.Body {
	var out []model.Body
	n := attemptCount(run)
	for _, id := range run.Order {
		t := run.Tasks[id]
		cause, ok := nextAttempt(run, t)
		if !ok {
			continue
		}
		from, ref, opt, ok := run.ResolveAttemptInputs(id, cause)
		if !ok {
			continue
		}
		n++
		out = append(out, &model.AttemptCreated{
			Task: id, Attempt: attemptID(run.ID, n), Cause: cause, SpecRev: t.SpecRev,
			From: from, Ref: ref, OptionalRef: opt,
		})
	}
	return out
}

// nextAttempt says whether the reconciler owes the task a new attempt, and
// why. Replacements and retries are bounded by policy.max_attempts.
func nextAttempt(run *model.Run, t *model.Task) (cause string, ok bool) {
	if run.Status != model.StatusOpen || t.Cancelled != nil || t.Winner != "" || t.Accepted != nil || t.Applied || t.Spec.Hold {
		return "", false
	}
	if anc, _ := run.SettledAncestor(t.Spec.ID); anc != "" {
		return "", false
	}
	a := t.GoverningAttempt()
	switch {
	case a == nil:
		_, _, _, ready := run.ResolveAttemptInputs(t.Spec.ID, model.CauseInitial)
		return model.CauseInitial, ready
	case a.Active() && a.Lost == nil:
		return "", false
	case !run.WithinAutoRetryBudget(t):
		return "", false
	case a.Active():
		return model.CauseLost, true
	case a.Result.Error != nil && a.Result.Error.Infra:
		return model.CauseRetry, true
	}
	return "", false
}

// Rule 7. Emit the scheduler's placements for this run along with their
// compact decision-time evidence.
func placeRule(run *model.Run, plan Plan) ([]model.Body, map[model.AttemptID]*api.PlacementRecord) {
	var out []model.Body
	var recs map[model.AttemptID]*api.PlacementRecord
	for _, p := range plan.Placed {
		if p.Run == run.ID {
			out = append(out, &model.AttemptPlaced{Attempt: p.Attempt, Node: p.Node, Epoch: p.Epoch, Model: p.Model})
			if p.Evidence != nil {
				if recs == nil {
					recs = map[model.AttemptID]*api.PlacementRecord{}
				}
				recs[p.Attempt] = p.Evidence
			}
		}
	}
	return out, recs
}

func pendingReasons(queue []Want, plan Plan) map[model.TaskID]string {
	var out map[model.TaskID]string
	for _, w := range queue {
		if m, ok := plan.Missed[w.Attempt]; ok {
			if out == nil {
				out = map[model.TaskID]string{}
			}
			out[w.Task] = m.Reason
		}
	}
	return out
}

// starvedSince carries forward the marks of the run's attempts that are still
// starved and marks the newly starved ones now. An attempt that is placed,
// finished or no longer starved loses its mark.
func starvedSince(queue []Want, plan Plan, marks map[model.AttemptID]time.Time, now time.Time) map[model.AttemptID]time.Time {
	var out map[model.AttemptID]time.Time
	for _, w := range queue {
		if m, ok := plan.Missed[w.Attempt]; ok && m.Starved {
			if out == nil {
				out = map[model.AttemptID]time.Time{}
			}
			since, ok := marks[w.Attempt]
			if !ok {
				since = now
			}
			out[w.Attempt] = since
		}
	}
	return out
}
