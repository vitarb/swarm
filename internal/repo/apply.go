package repo

import (
	"context"

	"github.com/vitarb/swarm/internal/model"
)

// ApplyOptions controls Apply.
type ApplyOptions struct {
	DryRun bool // plan and report, write nothing
}

// Applied describes an Apply.
type Applied struct {
	Paths []string      // changed, added or deleted, sorted
	Tree  model.GitHash // tree of the checkout after the apply, as SnapshotCheckout would see it
	Exact bool          // Tree equals the result's tree, including after earlier applies
}

// Apply merges a result into the user's checkout: the checkout as it is now
// (a SnapshotCheckout, so local edits and earlier applies are kept) and the
// result's tree are merged 3-way against the run base's tree. It is all or
// nothing: any conflict, including a write that would replace something
// the snapshot did not see (an ignored or special file, a directory in the
// way), returns a *ConflictError and writes nothing. Changes land as
// ordinary working-tree changes; the index, HEAD, refs and config are
// never touched. Check the approved digest with VerifyPatch first.
func (s *Store) Apply(ctx context.Context, checkout string, base, result model.GitHash, opts ApplyOptions) (Applied, error) {
	ours, set, err := s.snapshotCheckout(ctx, checkout, nil, nil, false)
	if err != nil {
		return Applied{}, err
	}
	defer s.dropHold(ours)
	plan, err := s.planMerge(ctx, checkout, ours, set, base, result, true)
	if err != nil {
		return Applied{}, err
	}
	a := plan.applied()
	if opts.DryRun {
		return a, nil
	}
	return a, s.write(ctx, plan)
}
