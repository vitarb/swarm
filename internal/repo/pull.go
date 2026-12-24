package repo

import (
	"context"

	"github.com/vitarb/swarm/internal/model"
)

// Pull merges a result commit into a live workspace (`swarm pull`): the
// workspace as it is now and the result's tree are merged 3-way against the
// run base's tree, and the paths the merge changes are written into the
// workspace. Ignored files in the way are replaced: the workspace belongs
// to the worker. On conflict it returns a *ConflictError and writes nothing.
// It returns the paths written and the workspace's new tree; add result to
// ws.Pulled afterwards.
func (s *Store) Pull(ctx context.Context, ws Workspace, base, result model.GitHash) (Applied, error) {
	ours, set, err := s.snapshotWorkspace(ctx, ws, "pull", false)
	if err != nil {
		return Applied{}, err
	}
	defer s.dropHold(ours)
	plan, err := s.planMerge(ctx, ws.Dir, ours, set, ours.Tree, base, result, false)
	if err != nil {
		return Applied{}, err
	}
	return plan.applied(), s.write(ctx, plan)
}
