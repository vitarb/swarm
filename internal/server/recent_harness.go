package server

import (
	"slices"

	"github.com/vitarb/swarm/internal/model"
)

// recentHarness returns the latest successful task-level choice for this
// repository. Observations are ordered by finish time across all worktrees,
// including after replay, and leave the index with their run. Caller holds e.mu.
func (e *Engine) recentHarness(repoKey string, eligible []string) string {
	if repoKey == "" || len(eligible) == 0 {
		return ""
	}
	for _, o := range slices.Backward(e.obs.order) {
		if o.repoKey != repoKey || o.scratch || o.role != "" || o.outcome != model.OutcomeDone || !slices.Contains(eligible, o.harness) {
			continue
		}
		run := e.runs[o.key.run].run
		a := run.Attempt(o.key.attempt)
		t := run.Task(a.Task)
		if t.Winner == a.ID && t.Spec.Parent == "" && t.Spec.HarnessExplicit {
			return o.harness
		}
	}
	return ""
}
