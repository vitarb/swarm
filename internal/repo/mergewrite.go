package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// A merge into a directory (Pull into a workspace, Apply into a checkout)
// is planned completely before anything is written: the 3-way merge, the
// list of changed paths, and checks that every write is safe and clobbers
// nothing. Only then are the changes written.

// change is one path a merge changes: new content, or a deletion.
type change struct {
	treeEntry
	del bool
}

// mergePlan is theirs merged into a directory whose current content is ours.
type mergePlan struct {
	root       string
	oursSet    *fileset // what the "ours" snapshot saw
	resultTree model.GitHash
	merged     model.GitHash
	changes    []change // sorted by path
}

func (p *mergePlan) applied() Applied {
	out := Applied{Paths: make([]string, len(p.changes)), Tree: p.merged, Exact: p.merged == p.resultTree}
	for i, c := range p.changes {
		out.Paths[i] = c.path
	}
	return out
}

// planMerge merges result into ours, 3-way against base. For a preview,
// ours can include previous successful steps. Always check the cumulative
// change against disk, so file/directory swaps and ignored files are
// judged against the paths that actually exist. strict (Apply) makes
// anything on disk that the snapshot did not see a conflict when a write
// would replace it; otherwise (Pull) unseen files are replaced. Conflicts of
// either kind are a *ConflictError naming result.
func (s *Store) planMerge(ctx context.Context, root string, disk Snapshot, diskSet *fileset, ours, base, result model.GitHash, strict bool) (*mergePlan, error) {
	trees, err := s.trees(ctx, base, result)
	if err != nil {
		return nil, err
	}
	p := &mergePlan{root: filepath.Clean(root), oursSet: diskSet, resultTree: trees[1]}
	if p.merged, err = s.mergeTrees(ctx, trees[0], ours, trees[1]); err != nil {
		var ce *ConflictError
		if errors.As(err, &ce) {
			ce.Commit = result
		}
		return nil, err
	}
	if p.merged == ours {
		return p, nil
	}
	if p.changes, err = s.treeChanges(ctx, disk.Tree, p.merged); err != nil {
		return nil, err
	}
	if err := s.checkLinks(ctx, p); err != nil {
		return nil, err
	}
	conflicts, err := p.checkDisk(strict)
	if err != nil {
		return nil, err
	}
	if len(conflicts) > 0 {
		return nil, &ConflictError{Commit: result, Paths: conflicts}
	}
	return p, nil
}

// treeChanges lists what turns tree from into tree to, by path.
func (s *Store) treeChanges(ctx context.Context, from, to model.GitHash) ([]change, error) {
	out, err := s.git("diff-tree", "-r", "-z", "--no-renames", string(from), string(to)).output(ctx)
	if err != nil {
		return nil, err
	}
	var changes []change
	fields := splitZ(out)
	for i := 0; i+1 < len(fields); i += 2 {
		// ":oldmode newmode oldoid newoid status", then the path.
		meta, p := strings.Fields(fields[i]), fields[i+1]
		if len(meta) != 5 {
			return nil, fmt.Errorf("repo: unexpected diff-tree record %q", fields[i])
		}
		if !safePath(p) {
			return nil, fmt.Errorf("repo: refusing tree path %q", p)
		}
		changes = append(changes, change{treeEntry: treeEntry{mode: meta[1], oid: meta[3], path: p}, del: meta[4] == "D"})
	}
	slices.SortFunc(changes, func(a, b change) int { return strings.Compare(a.path, b.path) })
	return changes, nil
}

// checkLinks refuses symlinks the merge would write that a snapshot would
// not carry (absolute, escaping, into .git), judged against the directory's
// content after the merge.
func (s *Store) checkLinks(ctx context.Context, p *mergePlan) error {
	after := &fileset{files: maps.Clone(p.oursSet.files), links: maps.Clone(p.oursSet.links)}
	var written []string
	for _, c := range p.changes {
		after.remove(c.path)
		switch {
		case c.del:
		case c.mode == "120000":
			target, err := s.git("cat-file", "blob", c.oid).output(ctx)
			if err != nil {
				return err
			}
			after.links[c.path] = string(target)
			written = append(written, c.path)
		default:
			after.files[c.path] = 0
		}
	}
	after.dirs = parentDirs(after.paths())
	for _, l := range written {
		if reason, _ := checkLink(l, after.links[l], after); reason != "" {
			return fmt.Errorf("repo: refusing to write symlink %q -> %q: %s", l, after.links[l], reason)
		}
	}
	return nil
}

// checkDisk compares the planned writes with what is on disk. It returns
// the paths that conflict, or an error for a write that would go through a
// symlink.
func (p *mergePlan) checkDisk(strict bool) ([]string, error) {
	deleted := map[string]bool{}
	for _, c := range p.changes {
		if c.del {
			deleted[c.path] = true
		}
	}
	var conflicts []string
	dirOK := map[string]bool{}
	for _, c := range p.changes {
		if c.del {
			continue
		}
		bad, err := p.checkDestination(c.path, deleted, dirOK, strict)
		if err != nil {
			return nil, err
		}
		if bad != "" {
			conflicts = append(conflicts, bad)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(conflicts))), nil
}

// checkDestination checks parents before probing the leaf. A symlink in
// the way is refused: writing through it could land outside the directory.
func (p *mergePlan) checkDestination(rel string, deleted, ok map[string]bool, strict bool) (string, error) {
	var parents []string
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		parents = append(parents, d)
	}
	slices.Reverse(parents) // from the root down: Lstat follows symlinks above its last element
	for _, d := range parents {
		if deleted[d] {
			// A file or symlink becomes a new directory. Nothing underneath
			// it exists yet, and probing deeper could follow the old link.
			return "", nil
		}
		if ok[d] {
			continue
		}
		info, err := os.Lstat(filepath.Join(p.root, d))
		switch {
		case errors.Is(err, fs.ErrNotExist), err == nil && info.IsDir():
			ok[d] = true
		case err != nil:
			return "", err
		case info.Mode()&fs.ModeSymlink != 0:
			return "", fmt.Errorf("repo: refusing to write %q through symlink %q", rel, d)
		default:
			return d, nil // an unseen file where a directory must go
		}
	}
	return p.checkLeaf(rel, deleted, strict), nil
}

// checkLeaf returns rel if writing it would destroy something the merge did
// not account for: a directory still holding entries the merge does not
// delete, or (strict) any file the snapshot did not see.
func (p *mergePlan) checkLeaf(rel string, deleted map[string]bool, strict bool) string {
	full := filepath.Join(p.root, rel)
	info, err := os.Lstat(full)
	if err != nil {
		return "" // absent (or unreadable: the write will report it)
	}
	if info.IsDir() {
		if dirHoldsOthers(full, rel, deleted) {
			return rel
		}
		return ""
	}
	_, seenFile := p.oursSet.files[rel]
	_, seenLink := p.oursSet.links[rel]
	if strict && !seenFile && !seenLink {
		return rel
	}
	return ""
}

// dirHoldsOthers reports whether a directory contains anything but
// directories and the given deleted paths.
func dirHoldsOthers(full, rel string, deleted map[string]bool) bool {
	others := false
	filepath.WalkDir(full, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			others = true
			return filepath.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		sub, _ := filepath.Rel(full, p)
		if !deleted[path.Join(rel, filepath.ToSlash(sub))] {
			others = true
			return filepath.SkipAll
		}
		return nil
	})
	return others
}

// write carries out a checked plan: deletions, then directories they
// emptied, then new content via temporary files renamed into place.
func (s *Store) write(ctx context.Context, p *mergePlan) error {
	var writes []treeEntry
	for _, c := range p.changes {
		if !c.del {
			writes = append(writes, c.treeEntry)
			continue
		}
		if err := os.Remove(filepath.Join(p.root, c.path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, c := range p.changes {
		if c.del {
			pruneEmptyParents(p.root, c.path)
		}
	}
	return s.writeEntries(ctx, p.root, writes, true)
}

// pruneEmptyParents removes the parents of rel that are now empty, as git
// does after deleting a file; a directory still holding (ignored) files stays.
func pruneEmptyParents(root, rel string) {
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if os.Remove(filepath.Join(root, d)) != nil {
			return
		}
	}
}
