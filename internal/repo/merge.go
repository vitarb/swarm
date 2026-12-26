package repo

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// ConflictError is a merge that did not resolve cleanly.
type ConflictError struct {
	Index     int           // 0-based index into results that failed to merge
	Commit    model.GitHash // the input that failed to merge
	MergeBase model.GitHash // exact merge-base commit used when merging this input
	Paths     []string      // conflicted paths, sorted
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("repo: merging %s conflicts in %s", e.Commit, strings.Join(e.Paths, ", "))
}

// PartialWriteError reports that an I/O or filesystem error stopped a write
// after one or more destination paths had already been modified on disk.
type PartialWriteError struct {
	Paths []string // sorted unique paths modified before failure
	Err   error
}

func (e *PartialWriteError) Error() string {
	return fmt.Sprintf("repo: write failed after modifying %d path(s) (%s): %v",
		len(e.Paths), strings.Join(e.Paths, ", "), e.Err)
}

func (e *PartialWriteError) Unwrap() error { return e.Err }

// StartCommit returns the commit a task starts from. With no results it is
// base; with one, that result exactly; with several, the results merged in
// order using each pair's nearest common ancestor in the commit graph (falling
// back to base when inputs share no common ancestor), in a merge commit whose
// parents are the results. No working directory is involved. A conflict returns
// a *ConflictError.
func (s *Store) StartCommit(ctx context.Context, base model.GitHash, results ...model.GitHash) (model.GitHash, error) {
	switch len(results) {
	case 0:
		return base, validHashes(base)
	case 1:
		return results[0], validHashes(results[0])
	}
	if _, err := s.trees(ctx, append([]model.GitHash{base}, results...)...); err != nil {
		return "", err
	}
	cur := results[0]
	var merged model.GitHash
	for i, r := range results[1:] {
		mb := s.mergeBaseCommit(ctx, base, cur, r)
		next, err := s.mergeTrees(ctx, mb, cur, r)
		if err != nil {
			if ce, ok := err.(*ConflictError); ok {
				ce.Index = i + 1
				ce.Commit = r
				ce.MergeBase = mb
			}
			return "", err
		}
		merged = next
		if i < len(results)-2 {
			cur, err = s.commitTreeRaw(ctx, merged, "merge", []model.GitHash{cur, r})
			if err != nil {
				return "", err
			}
		}
	}
	return s.commitTree(ctx, merged, "merge", results)
}

// StartCommitPartial merges results onto base like StartCommit, but when a
// later input conflicts with the accumulated tree it is skipped (returned in
// skipped with its conflicting paths) instead of failing the merge. The
// returned commit has only the inputs that merged cleanly as its parents.
func (s *Store) StartCommitPartial(ctx context.Context, base model.GitHash, results ...model.GitHash) (model.GitHash, []ConflictError, error) {
	switch len(results) {
	case 0:
		return base, nil, validHashes(base)
	case 1:
		return results[0], nil, validHashes(results[0])
	}
	if _, err := s.trees(ctx, append([]model.GitHash{base}, results...)...); err != nil {
		return "", nil, err
	}
	cur := results[0]
	var merged model.GitHash
	kept := []model.GitHash{results[0]}
	var skipped []ConflictError
	for i, r := range results[1:] {
		mb := s.mergeBaseCommit(ctx, base, cur, r)
		next, err := s.mergeTrees(ctx, mb, cur, r)
		if err != nil {
			if ce, ok := err.(*ConflictError); ok {
				skipped = append(skipped, ConflictError{Index: i + 1, Commit: r, MergeBase: mb, Paths: ce.Paths})
				continue
			}
			return "", nil, err
		}
		merged = next
		kept = append(kept, r)
		if i < len(results)-2 {
			cur, err = s.commitTreeRaw(ctx, merged, "merge", []model.GitHash{cur, r})
			if err != nil {
				return "", nil, err
			}
		}
	}
	if len(kept) == 1 {
		return kept[0], skipped, nil
	}
	c, err := s.commitTree(ctx, merged, "merge", kept)
	return c, skipped, err
}

// mergeBaseCommit returns the nearest common ancestor commit of a and b,
// falling back to fallback when they share no commit-graph ancestor.
func (s *Store) mergeBaseCommit(ctx context.Context, fallback, a, b model.GitHash) model.GitHash {
	out, err := s.git("merge-base", string(a), string(b)).output(ctx)
	if err == nil {
		if mb := model.GitHash(bytes.TrimSpace(out)); mb.Valid() {
			return mb
		}
	}
	return fallback
}

// mergeTrees merges two commits/trees 3-way against base and returns the resulting tree.
func (s *Store) mergeTrees(ctx context.Context, base, ours, theirs model.GitHash) (model.GitHash, error) {
	g := s.git("merge-tree", "--write-tree", "-z", "--name-only", "--no-messages",
		"--merge-base="+string(base), string(ours), string(theirs))
	out, err := g.output(ctx)
	fields := splitZ(out)
	if err != nil && exitCode(err) != 1 || len(fields) == 0 {
		return "", fmt.Errorf("repo: merge-tree: %v", err)
	}
	if err == nil {
		return model.GitHash(fields[0]), nil
	}
	// Exit 1: the first field is the tree with conflict markers, then the
	// conflicted paths.
	paths := slices.Compact(slices.Sorted(slices.Values(fields[1:])))
	return "", &ConflictError{Paths: paths}
}

// commitTreeRaw creates a commit object without creating a keep ref (used for
// intermediate multi-way merge steps so git merge-base preserves ancestry).
func (s *Store) commitTreeRaw(ctx context.Context, tree model.GitHash, msg string, parents []model.GitHash) (model.GitHash, error) {
	args := []string{"commit-tree", string(tree), "-m", msg}
	for _, p := range parents {
		args = append(args, "-p", string(p))
	}
	out, err := s.git(args...).output(ctx)
	if err != nil {
		return "", err
	}
	return model.GitHash(bytes.TrimSpace(out)), nil
}

// commitTree creates (and protects) a commit of tree with the given parents.
func (s *Store) commitTree(ctx context.Context, tree model.GitHash, msg string, parents []model.GitHash) (model.GitHash, error) {
	c, err := s.commitTreeRaw(ctx, tree, msg, parents)
	if err != nil {
		return "", err
	}
	return c, s.keep(ctx, c)
}
