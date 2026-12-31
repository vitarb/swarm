package repo

import (
	"context"
	"errors"
	"os"

	"github.com/vitarb/swarm/internal/model"
)

// ApplyOptions controls Apply.
type ApplyOptions struct {
	DryRun   bool     // plan and report, write nothing
	Expected *Applied // if set, require both checkout trees to match this preview
}

// Applied describes an Apply.
type Applied struct {
	Paths     []string      // changed, added or deleted, sorted
	InputTree model.GitHash // checkout tree before the apply (unset for Pull)
	Tree      model.GitHash // tree of the checkout after the apply, as SnapshotCheckout would see it
	Exact     bool          // Tree equals the result's tree, including after earlier applies
}

// Apply merges a result into the user's checkout: the checkout as it is now
// (a SnapshotCheckout, so local edits and earlier applies are kept) and the
// result's tree are merged 3-way against the run base's tree. Merge conflicts
// and preflight checks run before any destination path is modified and return
// a *ConflictError without writing. If a filesystem error happens after
// publication starts, Apply returns a *PartialWriteError naming every mutated
// destination path. Changes land as ordinary working-tree changes; the index,
// HEAD, refs and config are never touched. Check the approved digest with
// VerifyPatch first.
func (s *Store) Apply(ctx context.Context, checkout string, base, result model.GitHash, opts ApplyOptions) (Applied, error) {
	ours, set, err := s.snapshotCheckout(ctx, checkout, nil, nil, false)
	if err != nil {
		return Applied{}, err
	}
	defer s.dropHold(ours)
	dirRoot, err := os.OpenRoot(checkout)
	if err != nil {
		return Applied{}, err
	}
	defer dirRoot.Close()
	plan, err := s.planMerge(ctx, dirRoot, ours, set, ours.Tree, base, result, true)
	if err != nil {
		return Applied{}, err
	}
	a := plan.applied()
	a.InputTree = ours.Tree
	if want := opts.Expected; want != nil && (a.InputTree != want.InputTree || a.Tree != want.Tree) {
		return Applied{}, errors.New("checkout changed since the patch preview; review and re-apply")
	}
	if opts.DryRun {
		return a, nil
	}
	if err := s.write(ctx, dirRoot, plan); err != nil {
		return Applied{}, err
	}
	return a, nil
}

// ApplyPreview simulates sequential applies to one checkout. Only a clean
// merge advances its tree. The caller must close the preview after the batch.
type ApplyPreview struct {
	store  *Store
	rootFS *os.Root
	disk   Snapshot
	files  *fileset
	tree   model.GitHash
}

func (s *Store) BeginPreview(ctx context.Context, checkout string) (*ApplyPreview, error) {
	disk, files, err := s.snapshotCheckout(ctx, checkout, nil, nil, false)
	if err != nil {
		return nil, err
	}
	rootFS, err := os.OpenRoot(checkout)
	if err != nil {
		s.dropHold(disk)
		return nil, err
	}
	return &ApplyPreview{store: s, rootFS: rootFS, disk: disk, files: files, tree: disk.Tree}, nil
}

func (p *ApplyPreview) Close() {
	if p.rootFS != nil {
		p.rootFS.Close()
		p.rootFS = nil
	}
	p.store.dropHold(p.disk)
}

func (p *ApplyPreview) Apply(ctx context.Context, base, result model.GitHash) (Applied, error) {
	plan, err := p.store.planMerge(ctx, p.rootFS, p.disk, p.files, p.tree, base, result, true)
	if err != nil {
		return Applied{}, err
	}
	// The merge plan checks every proposed write against the original disk
	// but the operator needs the paths changed by this step alone.
	if p.tree != p.disk.Tree && plan.merged != p.tree {
		plan.changes, err = p.store.treeChanges(ctx, p.tree, plan.merged)
		if err != nil {
			return Applied{}, err
		}
	}
	a := plan.applied()
	a.InputTree = p.tree
	p.tree = plan.merged
	return a, nil
}
