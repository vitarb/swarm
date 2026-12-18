package repo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// EmptyTree is git's canonical SHA-1 hash for an empty tree object.
const EmptyTree model.GitHash = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// EmptySnapshot creates (or reuses) a deterministic kept commit of git's
// canonical empty tree for repo-less scratch runs (workspace: "none").
func (s *Store) EmptySnapshot(ctx context.Context) (Snapshot, error) {
	return s.importFiles(ctx, s.dir, newFileset(), "scratch", nil, true)
}

// SnapshotCheckout snapshots a user's git checkout (the Lead's working tree)
// into a commit with the given parents: the paths tracked by the checkout's
// index plus untracked paths its ignore rules do not exclude, with the bytes
// currently on disk. Tracked files deleted from disk are absent. Paths with a
// .git component and top-level entries named in excludes are left out.
// Special files and unsafe symlinks are left out and listed in Skipped.
// Submodules and nested repositories are refused. The checkout, its index and its config are only read.
func (s *Store) SnapshotCheckout(ctx context.Context, dir string, excludes []string, parents ...model.GitHash) (Snapshot, error) {
	snap, _, err := s.snapshotCheckout(ctx, dir, excludes, parents, true)
	return snap, err
}

// snapshotCheckout also returns the file set the commit was made from; keep
// is as for importFiles.
func (s *Store) snapshotCheckout(ctx context.Context, dir string, excludes []string, parents []model.GitHash, keep bool) (Snapshot, *fileset, error) {
	paths, err := checkoutPaths(ctx, dir)
	if err != nil {
		return Snapshot{}, nil, err
	}
	files, err := statCheckout(dir, paths, excludeSet(excludes))
	if err != nil {
		return Snapshot{}, nil, err
	}
	snap, err := s.importFiles(ctx, dir, files, "snapshot", parents, keep)
	return snap, files, err
}

// checkoutPaths lists the index's paths and the untracked, not ignored ones.
func checkoutPaths(ctx context.Context, dir string) ([]string, error) {
	// Listing runs with the user's own git configuration, so the snapshot
	// holds what their `git status` shows (core.excludesFile included).
	// Only this step does: objects are created in the scrubbed environment.
	in := func(args ...string) ([]byte, error) { return gitCmd{chdir: dir, user: true, args: args}.output(ctx) }
	top, err := in("rev-parse", "--is-inside-work-tree", "--show-prefix")
	if err != nil {
		return nil, fmt.Errorf("repo: %s is not a git work tree: %w", dir, err)
	}
	if string(top) != "true\n\n" {
		return nil, fmt.Errorf("repo: %s is not the root of its git work tree", dir)
	}
	staged, err := in("ls-files", "--cached", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, e := range splitZ(staged) {
		meta, p, _ := strings.Cut(e, "\t")
		if strings.HasPrefix(meta, "160000 ") {
			return nil, fmt.Errorf("repo: snapshot does not support git submodules: %q", p)
		}
		paths = append(paths, p)
	}
	others, err := in("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	for _, p := range splitZ(others) {
		if strings.HasSuffix(p, "/") {
			return nil, fmt.Errorf("repo: snapshot does not support nested git repositories: %q", p)
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// statCheckout looks at each listed path on disk. (Git itself never lists
// untracked special files; tracked paths that became one are skipped here.) Missing paths, paths that
// are now directories and paths under a parent that is no longer a real
// directory are skipped; their replacements are listed as untracked.
func statCheckout(dir string, paths []string, excl map[string]bool) (*fileset, error) {
	files := newFileset()
	realDir := map[string]bool{}
	for _, p := range paths {
		for _, part := range strings.Split(p, "/") {
			if part == "" || part == "." || part == ".." {
				return nil, fmt.Errorf("repo: invalid path in checkout: %q", p)
			}
		}
		if hasGitPart(p) || topExcluded(p, excl) || !parentsAreDirs(dir, p, realDir) {
			continue
		}
		full := filepath.Join(dir, p)
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		switch m := info.Mode(); {
		case m.IsDir():
			continue
		case m&fs.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return nil, err
			}
			files.links[p] = target
		case m.IsRegular():
			files.files[p] = gitMode(m)
		default:
			files.skipSpecial(p, m)
		}
	}
	files.dirs = parentDirs(files.paths())
	return files, nil
}

// parentsAreDirs reports whether every parent of p is a real directory, not
// a symlink or a file; results are cached in known.
func parentsAreDirs(root, p string, known map[string]bool) bool {
	parts := strings.Split(p, "/")
	for i := 1; i < len(parts); i++ {
		d := strings.Join(parts[:i], "/")
		ok, seen := known[d]
		if !seen {
			info, err := os.Lstat(filepath.Join(root, d))
			ok = err == nil && info.IsDir()
			known[d] = ok
		}
		if !ok {
			return false
		}
	}
	return true
}
