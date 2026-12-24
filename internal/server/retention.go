package server

import (
	"slices"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// Pruned is what a retention sweep removed: the runs, their attempts (whose
// logs are stored per attempt), and the artifacts and commits that only the
// pruned runs referred to.
type Pruned struct {
	Runs      []model.RunID
	Attempts  []model.AttemptID
	Artifacts []model.Digest
	Commits   []model.GitHash
}

// sweep applies retention at most once per sweepInterval: close idle open
// runs, prune closed quiet ones, forget long-offline nodes. The caller holds
// e.mu and commits afterwards.
func (e *Engine) sweep() Pruned {
	now := e.now()
	if e.cfg.Retention <= 0 || now.Sub(e.swept) < sweepInterval {
		return Pruned{}
	}
	e.swept = now
	var gone []*runState
	for _, rs := range e.order {
		if now.Sub(rs.lastEvent()) <= e.cfg.Retention {
			continue
		}
		switch {
		case rs.run.Status == model.StatusOpen && !hasActive(rs.run):
			ev := model.Event{Actor: model.ActorSystem, Body: &model.RunClosed{Reason: "idle"}}
			if _, err := e.append(rs, ev); err != nil {
				e.log.Error("retention: close idle run", "run", rs.id, "err", err)
			}
		case rs.run.Status == model.StatusClosed && !e.pruneBlocked:
			// Keep deletion candidates until all logs can be read, so we
			// can identify shared objects before dropping their references.
			// Whatever a node still holds of it is answered with Unknown.
			if err := e.st.Delete(rs.id); err != nil {
				e.log.Error("retention: delete run", "run", rs.id, "err", err)
				continue
			}
			gone = append(gone, rs)
		}
	}
	e.forgetNodes(now)
	return e.prune(gone)
}

func (rs *runState) lastEvent() time.Time { return rs.events[len(rs.events)-1].Time }

// hasActive reports whether any attempt of the run is waiting for a node or
// on one. A lost attempt does not count: its node may never come back, and
// it must not keep the run alive for ever.
func hasActive(run *model.Run) bool {
	for _, t := range run.Tasks {
		for _, a := range t.ActiveAttempts() {
			if a.Lost == nil {
				return true
			}
		}
	}
	return false
}

// prune drops runs already deleted from the store from every engine map and
// wakes their readers, and works out what only they referred to.
func (e *Engine) prune(gone []*runState) Pruned {
	var p Pruned
	if len(gone) == 0 {
		return p
	}
	dropped := map[*runState]bool{}
	var arts []model.Digest
	var commits []model.GitHash
	for _, rs := range gone {
		dropped[rs] = true
		delete(e.runs, rs.id)
		e.obs.evictRun(rs.id)
		e.feeds.remove(rs.id)
		p.Runs = append(p.Runs, rs.id)
		for _, t := range rs.run.Tasks {
			for _, a := range t.Attempts {
				delete(e.attempts, a.ID)
				if _, ok := e.placements[a.ID]; ok {
					delete(e.placements, a.ID)
					if err := e.st.DeletePlacement(string(a.ID)); err != nil {
						e.log.Error("retention: delete placement record", "attempt", a.ID, "err", err)
					}
				}
				p.Attempts = append(p.Attempts, a.ID)
			}
		}
		a, c := rs.run.Refs()
		arts, commits = append(arts, a...), append(commits, c...)
	}
	e.order = slices.DeleteFunc(e.order, func(rs *runState) bool { return dropped[rs] })
	keepA, keepC := e.retainedRefs()
	p.Artifacts = unshared(arts, keepA)
	p.Commits = unshared(commits, keepC)
	slices.Sort(p.Runs)
	slices.Sort(p.Attempts)
	return p
}

// retainedRefs includes logs that decoded but failed replay. Their shared
// objects must survive expiration of other runs, including during the recheck.
func (e *Engine) retainedRefs() (map[model.Digest]bool, map[model.GitHash]bool) {
	keepA, keepC := map[model.Digest]bool{}, map[model.GitHash]bool{}
	for _, rs := range e.order {
		a, c := rs.run.Refs()
		for _, d := range a {
			keepA[d] = true
		}
		for _, h := range c {
			keepC[h] = true
		}
	}
	for _, d := range e.skippedArtifacts {
		keepA[d] = true
	}
	for _, h := range e.skippedCommits {
		keepC[h] = true
	}
	return keepA, keepC
}

// unshared returns the sorted, distinct members of refs not in keep.
func unshared[T ~string](refs []T, keep map[T]bool) []T {
	slices.Sort(refs)
	refs = slices.Compact(refs)
	return slices.DeleteFunc(refs, func(r T) bool { return keep[r] })
}

// FilterUnreferenced rechecks candidate artifacts and commits against all
// currently live runs under Engine.mu so concurrent writes cannot have newly
// referenced content pruned after Tick() unlocked.
func (e *Engine) FilterUnreferenced(artifacts []model.Digest, commits []model.GitHash) ([]model.Digest, []model.GitHash) {
	if len(artifacts) == 0 && len(commits) == 0 {
		return nil, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pruneBlocked {
		return nil, nil
	}
	keepA, keepC := e.retainedRefs()
	return unshared(slices.Clone(artifacts), keepA), unshared(slices.Clone(commits), keepC)
}

// forgetNodes drops nodes offline for longer than the retention period that
// hold no attempt the server still counts on. A record the store refuses to
// delete leaves the node registered: the next sweep tries again.
func (e *Engine) forgetNodes(now time.Time) {
	for id, n := range e.nodes {
		if now.Sub(n.LastSeen.Add(e.cfg.Lease)) <= e.cfg.Retention || e.holdsAny(id) {
			continue
		}
		if err := e.st.DeleteNode(id); err != nil {
			e.log.Error("retention: forget node", "node", id, "err", err)
			continue
		}
		e.conns[id].notify()
		delete(e.nodes, id)
		delete(e.conns, id)
	}
}

// holdsAny reports whether an unfinished attempt that is not lost is placed
// on the node.
func (e *Engine) holdsAny(node model.NodeID) bool {
	for _, rs := range e.order {
		for _, t := range rs.run.Tasks {
			for _, a := range t.ActiveAttempts() {
				if a.Node == node && a.Lost == nil {
					return true
				}
			}
		}
	}
	return false
}
