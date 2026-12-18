package repo

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// Workspace is a directory materialized from a start commit, as a worker
// leaves it. It is not a repository; a .git at its root is the worker's
// convenience baseline and never part of a snapshot.
type Workspace struct {
	Dir      string
	Start    model.GitHash   // the commit the workspace was materialized from
	Pulled   []model.GitHash // results pulled into it since; their paths count as tracked
	Excludes []string        // top-level names left out, such as dependency directories
}

// Python bytecode and tool caches a worker's test runs leave behind; kept
// only where the start tree already has them.
var (
	cacheDirs     = map[string]bool{"__pycache__": true, ".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true}
	cacheSuffixes = []string{".pyc", ".pyo"}
)

// snapshotWorkspace snapshots ws into a commit whose parent is the start
// commit: the tracked paths (those of the start tree and of every pulled
// result) as they are now, plus new paths that the ignore files present in
// the workspace do not exclude. It also returns the file set; keep is as for
// importFiles.
func (s *Store) snapshotWorkspace(ctx context.Context, ws Workspace, msg string, keep bool) (Snapshot, *fileset, error) {
	tracked := map[string]bool{}
	for _, c := range append([]model.GitHash{ws.Start}, ws.Pulled...) {
		if err := s.treePaths(ctx, c, tracked); err != nil {
			return Snapshot{}, nil, err
		}
	}
	osRoot, err := os.OpenRoot(ws.Dir)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("repo: opening workspace root: %w", err)
	}
	defer osRoot.Close()
	files := newFileset()
	w := walker{osRoot: osRoot, tracked: tracked, trackedDirs: parentDirs(keys(tracked)), excl: excludeSet(ws.Excludes), out: files}
	if err := w.walk(""); err != nil {
		return Snapshot{}, nil, err
	}
	if err := s.dropIgnored(ctx, ws.Dir, files, tracked); err != nil {
		return Snapshot{}, nil, err
	}
	snap, err := s.importFiles(ctx, ws.Dir, files, msg, []model.GitHash{ws.Start}, keep)
	return snap, files, err
}

type walker struct {
	osRoot      *os.Root
	tracked     map[string]bool
	trackedDirs map[string]bool
	excl        map[string]bool
	out         *fileset
}

// walk records the directory rel and everything below it using descriptor-rooted
// traversal so concurrent symlink swaps cannot escape the workspace.
func (w *walker) walk(rel string) error {
	dirPath := rel
	if dirPath == "" {
		dirPath = "."
	}
	d, err := w.osRoot.Open(dirPath)
	if err != nil {
		return fmt.Errorf("repo: unreadable directory in workspace: %w", err)
	}
	ents, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return fmt.Errorf("repo: unreadable directory in workspace: %w", err)
	}
	for _, de := range ents {
		name := de.Name()
		p := path.Join(rel, name)
		if name == ".git" || (rel == "" && w.excl[name]) {
			continue
		}
		switch t := de.Type(); {
		case t&fs.ModeSymlink != 0:
			target, err := w.osRoot.Readlink(p)
			if err != nil {
				return err
			}
			w.out.links[p] = target
		case t.IsDir():
			if cacheDirs[name] && !w.trackedDirs[p] {
				continue
			}
			w.out.dirs[p] = true
			if err := w.walk(p); err != nil {
				return err
			}
		case t.IsRegular():
			if hasCacheSuffix(name) && !w.tracked[p] {
				continue
			}
			info, err := de.Info()
			if err != nil {
				return err
			}
			w.out.files[p] = gitMode(info.Mode())
		default:
			w.out.skipSpecial(p, t)
		}
	}
	return nil
}

func hasCacheSuffix(name string) bool {
	for _, s := range cacheSuffixes {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// dropIgnored removes untracked paths that the workspace's ignore files
// exclude. The store serves as the git directory, so neither the worker's
// .git nor any per-user ignore file takes part: the result depends on the
// workspace alone.
func (s *Store) dropIgnored(ctx context.Context, dir string, files *fileset, tracked map[string]bool) error {
	var in bytes.Buffer
	for _, p := range files.paths() {
		if !tracked[p] {
			in.WriteString(p + "\x00")
		}
	}
	if in.Len() == 0 {
		return nil
	}
	g := s.git("--work-tree="+dir, "check-ignore", "--no-index", "--stdin", "-z")
	g.config = []string{"core.excludesFile=/dev/null"}
	g.stdin = &in
	out, err := g.output(ctx)
	if err != nil && exitCode(err) != 1 { // 1: nothing ignored
		return err
	}
	for _, p := range splitZ(out) {
		files.remove(p)
	}
	return nil
}

// treePaths adds the file and symlink paths of a commit's tree to set.
func (s *Store) treePaths(ctx context.Context, commit model.GitHash, set map[string]bool) error {
	if err := validHashes(commit); err != nil {
		return err
	}
	out, err := s.git("ls-tree", "-r", "-z", "--name-only", string(commit)).output(ctx)
	if err != nil {
		return err
	}
	for _, p := range splitZ(out) {
		set[p] = true
	}
	return nil
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
