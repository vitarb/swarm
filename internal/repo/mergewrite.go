package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// A merge into a directory (Pull into a workspace, Apply into a checkout)
// is planned completely before anything is written: the 3-way merge, the
// list of changed paths, and checks that every write is safe and clobbers
// nothing. All disk reads and writes execute through one os.Root anchored at
// the target directory so concurrent symlink swaps cannot escape the root.
// New blobs are streamed and staged before any destructive deletion or rename.

// change is one path a merge changes: new content, or a deletion.
type change struct {
	treeEntry
	del bool
}

// mergePlan is theirs merged into a directory whose current content is ours.
type mergePlan struct {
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

// writeTestHook is a package-private test seam for injecting deterministic
// failures or concurrent mutations at write boundaries ("before-write",
// "before-delete", "before-rename"). Nil in production.
var writeTestHook func(stage, rel string) error

// planMerge merges result into ours, 3-way against base. For a preview,
// ours can include previous successful steps. Always check the cumulative
// change against disk through dirRoot, so file/directory swaps and ignored
// files are judged against the paths that actually exist. strict (Apply) makes
// anything on disk that the snapshot did not see a conflict when a write
// would replace it; otherwise (Pull) unseen files are replaced. Conflicts of
// either kind are a *ConflictError naming result.
func (s *Store) planMerge(ctx context.Context, dirRoot *os.Root, disk Snapshot, diskSet *fileset, ours, base, result model.GitHash, strict bool) (*mergePlan, error) {
	trees, err := s.trees(ctx, base, result)
	if err != nil {
		return nil, err
	}
	p := &mergePlan{oursSet: diskSet, resultTree: trees[1]}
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
	conflicts, err := p.checkDisk(dirRoot, strict)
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

// checkDisk compares the planned writes with what is on disk through dirRoot.
// It returns the paths that conflict, or an error for a write that would go
// through a symlink or an unexpected stat/traversal failure.
func (p *mergePlan) checkDisk(dirRoot *os.Root, strict bool) ([]string, error) {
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
			if err := checkNoSymlinkParents(dirRoot, c.path); err != nil {
				return nil, err
			}
			continue
		}
		bad, err := p.checkDestination(dirRoot, c.path, deleted, dirOK, strict)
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
// the way is refused: writing through it could land outside the intended path.
func (p *mergePlan) checkDestination(dirRoot *os.Root, rel string, deleted, ok map[string]bool, strict bool) (string, error) {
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
		info, err := dirRoot.Lstat(d)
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
	return p.checkLeaf(dirRoot, rel, deleted, strict)
}

// checkLeaf returns rel if writing it would destroy something the merge did
// not account for: a directory still holding entries the merge does not
// delete, or (strict) any file the snapshot did not see.
func (p *mergePlan) checkLeaf(dirRoot *os.Root, rel string, deleted map[string]bool, strict bool) (string, error) {
	info, err := dirRoot.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		others, err := dirHoldsOthers(dirRoot, rel, deleted)
		if err != nil {
			return "", err
		}
		if others {
			return rel, nil
		}
		return "", nil
	}
	_, seenFile := p.oursSet.files[rel]
	_, seenLink := p.oursSet.links[rel]
	if strict && !seenFile && !seenLink {
		return rel, nil
	}
	return "", nil
}

// dirHoldsOthers reports whether a directory inside dirRoot contains anything
// but directories and the given deleted paths.
func dirHoldsOthers(dirRoot *os.Root, rel string, deleted map[string]bool) (bool, error) {
	others := false
	var walkErr error
	err := fs.WalkDir(dirRoot.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			walkErr = err
			return fs.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		if !deleted[p] {
			others = true
			return fs.SkipAll
		}
		return nil
	})
	if walkErr != nil {
		return false, walkErr
	}
	if err != nil {
		return false, err
	}
	return others, nil
}

// checkNoSymlinkParents verifies that no existing parent component of rel
// inside dirRoot is a symlink.
func checkNoSymlinkParents(dirRoot *os.Root, rel string) error {
	var parents []string
	for d := path.Dir(rel); d != "." && d != ""; d = path.Dir(d) {
		parents = append(parents, d)
	}
	slices.Reverse(parents)
	for _, d := range parents {
		info, err := dirRoot.Lstat(d)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("repo: refusing to operate on %q through symlink %q", rel, d)
		}
		if !info.IsDir() {
			return fmt.Errorf("repo: parent %q of %q is not a directory", d, rel)
		}
	}
	return nil
}

// mkdirAllNoSymlink creates each directory component of dir inside dirRoot,
// refusing to traverse through any symlink component.
func mkdirAllNoSymlink(dirRoot *os.Root, dir, rel string) error {
	if dir == "." || dir == "" {
		return nil
	}
	var cur string
	for _, part := range strings.Split(dir, "/") {
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		info, err := dirRoot.Lstat(cur)
		switch {
		case err == nil && info.IsDir():
			continue
		case err == nil && info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("repo: refusing to write %q through symlink %q", rel, cur)
		case err == nil:
			return fmt.Errorf("repo: parent %q of %q is not a directory", cur, rel)
		case errors.Is(err, fs.ErrNotExist):
			if merr := dirRoot.Mkdir(cur, 0o777); merr != nil {
				if errors.Is(merr, fs.ErrExist) {
					info2, lerr := dirRoot.Lstat(cur)
					if lerr == nil && info2.IsDir() {
						continue
					}
					if lerr == nil && info2.Mode()&fs.ModeSymlink != 0 {
						return fmt.Errorf("repo: refusing to write %q through symlink %q", rel, cur)
					}
				}
				return merr
			}
		default:
			return err
		}
	}
	return nil
}

// write carries out a checked plan inside dirRoot: first stream and stage all
// new blobs inside a private root-anchored staging directory so any Git stream
// or staging failure leaves destination paths completely untouched; then apply
// deletions, prune emptied parents, and rename staged entries into place while
// recording every mutated destination path for *PartialWriteError reporting.
func (s *Store) write(ctx context.Context, dirRoot *os.Root, p *mergePlan) error {
	if len(p.changes) == 0 {
		return nil
	}
	var writes []treeEntry
	for _, c := range p.changes {
		if !c.del {
			writes = append(writes, c.treeEntry)
		}
	}

	var stageDir string
	var staged []string
	if len(writes) > 0 {
		var err error
		stageDir, staged, err = s.stageEntriesRoot(ctx, dirRoot, writes)
		if stageDir != "" {
			defer cleanupStageRoot(dirRoot, stageDir, staged)
		}
		if err != nil {
			return err
		}
	}

	if writeTestHook != nil {
		if err := writeTestHook("before-write", ""); err != nil {
			return err
		}
	}

	var mutated []string
	failWrite := func(err error) error {
		if len(mutated) == 0 {
			return err
		}
		paths := slices.Clone(mutated)
		slices.Sort(paths)
		paths = slices.Compact(paths)
		return &PartialWriteError{Paths: paths, Err: err}
	}

	for _, c := range p.changes {
		if !c.del {
			continue
		}
		if writeTestHook != nil {
			if err := writeTestHook("before-delete", c.path); err != nil {
				return failWrite(err)
			}
		}
		if err := checkNoSymlinkParents(dirRoot, c.path); err != nil {
			return failWrite(err)
		}
		err := dirRoot.Remove(c.path)
		if err == nil {
			mutated = append(mutated, c.path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return failWrite(err)
		}
	}
	for _, c := range p.changes {
		if c.del {
			pruneEmptyParentsRoot(dirRoot, c.path)
		}
	}

	for i, e := range writes {
		if writeTestHook != nil {
			if err := writeTestHook("before-rename", e.path); err != nil {
				return failWrite(err)
			}
		}
		if err := mkdirAllNoSymlink(dirRoot, path.Dir(e.path), e.path); err != nil {
			return failWrite(err)
		}
		if info, err := dirRoot.Lstat(e.path); err == nil && info.IsDir() {
			if rerr := dirRoot.Remove(e.path); rerr != nil {
				return failWrite(rerr)
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return failWrite(err)
		}
		if err := dirRoot.Rename(staged[i], e.path); err != nil {
			return failWrite(err)
		}
		staged[i] = "" // published; no longer owned by stage cleanup
		mutated = append(mutated, e.path)
	}
	return nil
}

// pruneEmptyParentsRoot removes the parents of rel inside dirRoot that are now
// empty, as git does after deleting a file; a directory still holding files stays.
func pruneEmptyParentsRoot(dirRoot *os.Root, rel string) {
	for d := path.Dir(rel); d != "." && d != ""; d = path.Dir(d) {
		if dirRoot.Remove(d) != nil {
			return
		}
	}
}
