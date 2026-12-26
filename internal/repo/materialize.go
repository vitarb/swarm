package repo

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// CheckoutOptions controls Checkout.
type CheckoutOptions struct {
	// LocalGit creates a disposable local repository in the directory, so the
	// worker can run git status and git diff inside its workspace. It is
	// unrelated to the store and never part of a snapshot.
	LocalGit bool
	// Excludes are top-level directories (dependency mounts) the local
	// repository should not show as untracked.
	Excludes []string
	// BaseHead, BaseDirty, and HasFrom annotate the disposable local baseline
	// commit message for worker orientation without affecting canonical store
	// commits or patch digests.
	BaseHead  model.GitHash
	BaseDirty bool
	HasFrom   bool
	// BaseTree, when set alongside LocalGit, enables native upstream diff
	// orientation via refs/tags/swarm-base. When BaseTree differs from commit's
	// tree, LocalGit initializes a two-commit synthetic history (swarm-base at
	// BaseTree, HEAD at commit's tree) using store tree/blob object plumbing
	// without importing store commit history. When BaseTree equals commit's
	// tree, LocalGit retains one commit and points refs/tags/swarm-base at HEAD.
	BaseTree model.GitHash
}

// treeEntry is one blob of a tree listing.
type treeEntry struct {
	mode string // 100644, 100755 or 120000
	oid  string
	path string
}

// Checkout writes a commit's tree into dir, which must be empty or absent,
// as raw bytes (no smudge filters, no line-ending conversion), with the
// executable bit and symlinks.
func (s *Store) Checkout(ctx context.Context, commit model.GitHash, dir string, opts CheckoutOptions) error {
	if err := validHashes(commit); err != nil {
		return err
	}
	if opts.BaseTree != "" {
		if err := validHashes(opts.BaseTree); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	if names, err := os.ReadDir(dir); err != nil || len(names) > 0 {
		return fmt.Errorf("repo: checkout target %s is not empty (%v)", dir, err)
	}
	ents, err := s.listTree(ctx, string(commit))
	if err != nil {
		return err
	}
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer dirRoot.Close()
	if err := s.writeEntriesRoot(ctx, dirRoot, ents); err != nil {
		return err
	}
	if opts.LocalGit {
		return s.initLocalGit(ctx, commit, dir, opts)
	}
	return nil
}

// listTree lists every blob of a tree-ish, recursively.
func (s *Store) listTree(ctx context.Context, treeish string) ([]treeEntry, error) {
	out, err := s.git("ls-tree", "-r", "-z", "--full-tree", treeish).output(ctx)
	if err != nil {
		return nil, err
	}
	var ents []treeEntry
	for _, line := range splitZ(out) {
		meta, p, _ := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if len(f) != 3 || f[1] != "blob" {
			return nil, fmt.Errorf("repo: unsupported tree entry %q", line)
		}
		ents = append(ents, treeEntry{mode: f[0], oid: f[2], path: p})
	}
	return ents, nil
}

// writeEntriesRoot writes blobs directly into an empty rooted directory,
// streaming their contents from one `git cat-file --batch`.
func (s *Store) writeEntriesRoot(ctx context.Context, dirRoot *os.Root, ents []treeEntry) error {
	return s.streamBlobs(ctx, ents, func(i int, e treeEntry, r io.Reader, size int64) error {
		if !safePath(e.path) {
			return fmt.Errorf("repo: refusing tree path %q", e.path)
		}
		if err := mkdirAllNoSymlink(dirRoot, path.Dir(e.path), e.path); err != nil {
			return err
		}
		return createEntryRoot(dirRoot, e.path, e, r, size)
	})
}

// stageEntriesRoot streams all blobs from one `git cat-file --batch` into a
// private root-anchored staging directory and validates cmd.Wait() before any
// destination path is mutated. Returns stageDir and the staged paths (1:1 with
// ents) for ownership-aware cleanup.
func (s *Store) stageEntriesRoot(ctx context.Context, dirRoot *os.Root, ents []treeEntry) (string, []string, error) {
	stageDir := ".swarm-stage-" + randomHex()
	if err := dirRoot.Mkdir(stageDir, 0o700); err != nil {
		return "", nil, err
	}
	staged := make([]string, len(ents))
	err := s.streamBlobs(ctx, ents, func(i int, e treeEntry, r io.Reader, size int64) error {
		if !safePath(e.path) {
			return fmt.Errorf("repo: refusing tree path %q", e.path)
		}
		dst := path.Join(stageDir, fmt.Sprintf("%06d", i))
		staged[i] = dst
		return createEntryRoot(dirRoot, dst, e, r, size)
	})
	return stageDir, staged, err
}

func cleanupStageRoot(dirRoot *os.Root, stageDir string, staged []string) {
	for _, p := range staged {
		if p != "" {
			_ = dirRoot.Remove(p)
		}
	}
	_ = dirRoot.Remove(stageDir)
}

func (s *Store) streamBlobs(ctx context.Context, ents []treeEntry, writeFn func(i int, e treeEntry, r io.Reader, size int64) error) error {
	if len(ents) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	g := s.git("cat-file", "--batch")
	g.stdin = pr
	cmd := g.command(ctx)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		bw := bufio.NewWriter(pw)
		for _, e := range ents {
			bw.WriteString(e.oid + "\n")
		}
		pw.CloseWithError(bw.Flush())
	}()
	br := bufio.NewReaderSize(stdout, 256<<10)
	for i, e := range ents {
		if err = readBlobEntry(br, i, e, writeFn); err != nil {
			break
		}
	}
	if err != nil {
		cancel()
		pr.Close()
		cmd.Wait()
		return err
	}
	if werr := cmd.Wait(); werr != nil {
		return fmt.Errorf("repo: git cat-file: %v: %s", werr, stderr.String())
	}
	return nil
}

func readBlobEntry(br *bufio.Reader, i int, e treeEntry, writeFn func(i int, e treeEntry, r io.Reader, size int64) error) error {
	header, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("repo: reading blob %s: %w", e.oid, err)
	}
	f := strings.Fields(header)
	if len(f) != 3 || f[1] != "blob" {
		return fmt.Errorf("repo: blob %s for %q: %q", e.oid, e.path, strings.TrimSpace(header))
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil {
		return err
	}
	if err := writeFn(i, e, io.LimitReader(br, size), size); err != nil {
		return err
	}
	_, err = br.Discard(1) // the newline after the content
	return err
}

// createEntryRoot creates a new file or symlink at rel inside dirRoot with e's mode.
func createEntryRoot(dirRoot *os.Root, rel string, e treeEntry, r io.Reader, size int64) error {
	if e.mode == "120000" {
		target, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		return dirRoot.Symlink(string(target), rel)
	}
	perm := fs.FileMode(0o666)
	if e.mode == "100755" {
		perm = 0o777
	}
	f, err := dirRoot.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("repo: short blob for %q", e.path)
	}
	return err
}

// safePath rejects tree paths that could land outside the target directory
// or inside a .git directory. Git refuses to create such trees; a store may
// still receive one in a bundle.
func safePath(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." || part == ".git" {
			return false
		}
	}
	return true
}

// initLocalGit gives the workspace its own disposable repository so the worker
// can use git as usual: excluded directories are listed in info/exclude, and
// when BaseTree differs from commit's tree, two synthetic commits are created
// from store tree/blob objects alone (swarm-base -> baseline HEAD) so workers
// can inspect upstream changes with `git diff swarm-base..HEAD` and their own
// edits with `git diff HEAD`.
func (s *Store) initLocalGit(ctx context.Context, commit model.GitHash, dir string, opts CheckoutOptions) error {
	if opts.BaseTree != "" {
		startTree, err := s.TreeOf(ctx, commit)
		if err != nil {
			return err
		}
		if opts.BaseTree != startTree {
			return s.initLocalGitWithBase(ctx, opts.BaseTree, startTree, dir, opts)
		}
		if err := initLocalGitSingle(ctx, dir, opts); err != nil {
			return err
		}
		return gitCmd{chdir: dir, args: []string{"update-ref", "refs/tags/swarm-base", "HEAD"}}.run(ctx)
	}
	return initLocalGitSingle(ctx, dir, opts)
}

func initLocalGitRepo(ctx context.Context, dir string, excludes []string) error {
	if err := (gitCmd{chdir: dir, args: []string{"init", "-q", "--template=", "-b", "baseline"}}).run(ctx); err != nil {
		return err
	}
	var lines strings.Builder
	for _, n := range slices.Sorted(maps.Keys(excludeSet(excludes))) {
		lines.WriteString("/" + n + "/\n")
	}
	info := filepath.Join(dir, ".git", "info")
	if err := os.MkdirAll(info, 0o777); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(info, "exclude"), []byte(lines.String()), 0o666)
}

func initLocalGitSingle(ctx context.Context, dir string, opts CheckoutOptions) error {
	if err := initLocalGitRepo(ctx, dir, opts.Excludes); err != nil {
		return err
	}
	in := func(args ...string) error { return gitCmd{chdir: dir, args: args}.run(ctx) }
	if err := in("add", "-f", "-A"); err != nil {
		return err
	}
	return in("commit", "-q", "--allow-empty", "--no-verify", "-m", localGitCommitMessage(opts))
}

func (s *Store) initLocalGitWithBase(ctx context.Context, baseTree, startTree model.GitHash, dir string, opts CheckoutOptions) error {
	if err := initLocalGitRepo(ctx, dir, opts.Excludes); err != nil {
		return err
	}
	// List only tree and blob objects reachable from baseTree and startTree
	// (zero commit objects from the store are imported).
	objs, err := s.git("rev-list", "--objects", string(baseTree), string(startTree)).output(ctx)
	if err != nil {
		return fmt.Errorf("repo: listing baseline trees: %w", err)
	}
	if err := s.transferTreePack(ctx, objs, dir); err != nil {
		return err
	}
	in := func(args ...string) error { return gitCmd{chdir: dir, args: args}.run(ctx) }
	inOut := func(args ...string) (string, error) {
		out, err := gitCmd{chdir: dir, args: args}.output(ctx)
		return strings.TrimSpace(string(out)), err
	}
	baseCommit, err := inOut("commit-tree", string(baseTree), "-m", localGitBaseMessage(opts))
	if err != nil {
		return err
	}
	if err := in("update-ref", "refs/tags/swarm-base", baseCommit); err != nil {
		return err
	}
	headCommit, err := inOut("commit-tree", string(startTree), "-p", baseCommit, "-m", localGitCommitMessage(opts))
	if err != nil {
		return err
	}
	if err := in("update-ref", "refs/heads/baseline", headCommit); err != nil {
		return err
	}
	if err := in("read-tree", string(startTree)); err != nil {
		return err
	}
	// Refresh index stat metadata against the already-materialized worktree
	// without rewriting files.
	return in("update-index", "--refresh", "-q")
}

// transferTreePack streams a fast uncompressed-delta pack of the listed objects
// from s directly into dir's private local git repository.
func (s *Store) transferTreePack(ctx context.Context, objs []byte, dir string) error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	pr, pw := io.Pipe()
	packG := s.git("pack-objects", "--stdout", "-q", "--window=0", "--compression=1")
	packG.stdin = bytes.NewReader(objs)
	packG.stdout = pw
	packCmd := packG.command(pctx)
	var packStderr bytes.Buffer
	packCmd.Stderr = &packStderr

	idxG := gitCmd{chdir: dir, args: []string{"index-pack", "--stdin"}, stdin: pr, stdout: io.Discard}
	idxCmd := idxG.command(pctx)
	var idxStderr bytes.Buffer
	idxCmd.Stderr = &idxStderr

	if err := packCmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		return packG.wrap(err, &packStderr)
	}
	if err := idxCmd.Start(); err != nil {
		cancel()
		pw.Close()
		pr.Close()
		_ = packCmd.Wait()
		return idxG.wrap(err, &idxStderr)
	}

	packDone := make(chan error, 1)
	go func() {
		err := packCmd.Wait()
		pw.CloseWithError(err)
		packDone <- err
	}()

	idxErr := idxCmd.Wait()
	if idxErr != nil {
		cancel()
		pr.Close()
	}
	packErr := <-packDone
	pr.Close()

	if idxErr != nil {
		return fmt.Errorf("repo: indexing local baseline pack: %w", idxG.wrap(idxErr, &idxStderr))
	}
	if packErr != nil {
		return fmt.Errorf("repo: packing local baseline objects: %w", packG.wrap(packErr, &packStderr))
	}
	return nil
}

func localGitBaseMessage(opts CheckoutOptions) string {
	var parts []string
	if opts.BaseHead != "" {
		short := string(opts.BaseHead)
		if len(short) > 12 {
			short = short[:12]
		}
		parts = append(parts, "snapshot of "+short)
	}
	if opts.BaseDirty {
		parts = append(parts, "dirty tree")
	}
	if len(parts) == 0 {
		return "swarm-base"
	}
	return "swarm-base (" + strings.Join(parts, " + ") + ")"
}

func localGitCommitMessage(opts CheckoutOptions) string {
	var parts []string
	if opts.BaseHead != "" {
		short := string(opts.BaseHead)
		if len(short) > 12 {
			short = short[:12]
		}
		parts = append(parts, "snapshot of "+short)
	}
	if opts.BaseDirty {
		parts = append(parts, "dirty tree")
	}
	if opts.HasFrom {
		parts = append(parts, "merged inputs")
	}
	if len(parts) == 0 {
		return "baseline"
	}
	return "baseline (" + strings.Join(parts, " + ") + ")"
}
