package repo

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// CheckoutOptions controls Checkout.
type CheckoutOptions struct {
	// LocalGit creates a one-commit repository in the directory, so the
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
	if err := s.writeEntries(ctx, dir, ents, false); err != nil {
		return err
	}
	if opts.LocalGit {
		return initLocalGit(ctx, dir, opts)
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

// writeEntries writes blobs into root, streaming their contents from one
// `git cat-file --batch`. With replace, each entry is written to a temporary
// name in its directory and renamed over whatever file, symlink or empty
// directory is there; otherwise the paths must be free.
func (s *Store) writeEntries(ctx context.Context, root string, ents []treeEntry, replace bool) error {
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
	for _, e := range ents {
		if err = readEntry(br, root, e, replace); err != nil {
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

// readEntry reads one cat-file response and writes it at e.path.
func readEntry(br *bufio.Reader, root string, e treeEntry, replace bool) error {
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
	if err := writeEntry(root, e, io.LimitReader(br, size), size, replace); err != nil {
		return err
	}
	_, err = br.Discard(1) // the newline after the content
	return err
}

// writeEntry creates one file or symlink, creating parent directories.
func writeEntry(root string, e treeEntry, r io.Reader, size int64, replace bool) error {
	if !safePath(e.path) {
		return fmt.Errorf("repo: refusing tree path %q", e.path)
	}
	full := filepath.Join(root, e.path)
	if err := os.MkdirAll(filepath.Dir(full), 0o777); err != nil {
		return err
	}
	dst := full
	if replace {
		dst = filepath.Join(filepath.Dir(full), ".swarm-write-"+randomHex())
	}
	if err := createEntry(dst, e, r, size); err != nil {
		os.Remove(dst)
		return err
	}
	if !replace {
		return nil
	}
	if info, err := os.Lstat(full); err == nil && info.IsDir() {
		os.Remove(full) // an empty directory the plan found in the way
	}
	if err := os.Rename(dst, full); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// createEntry creates a new file or symlink at p with e's mode.
func createEntry(p string, e treeEntry, r io.Reader, size int64) error {
	if e.mode == "120000" {
		target, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		return os.Symlink(string(target), p)
	}
	perm := fs.FileMode(0o666)
	if e.mode == "100755" {
		perm = 0o777
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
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

// initLocalGit gives the workspace its own one-commit repository so the
// worker can use git as usual: everything present is committed as
// "baseline", and excluded directories are listed in info/exclude.
func initLocalGit(ctx context.Context, dir string, opts CheckoutOptions) error {
	in := func(args ...string) error { return gitCmd{chdir: dir, args: args}.run(ctx) }
	if err := in("init", "-q", "--template=", "-b", "baseline"); err != nil {
		return err
	}
	var lines strings.Builder
	for _, n := range slices.Sorted(maps.Keys(excludeSet(opts.Excludes))) {
		lines.WriteString("/" + n + "/\n")
	}
	info := filepath.Join(dir, ".git", "info")
	if err := os.MkdirAll(info, 0o777); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(info, "exclude"), []byte(lines.String()), 0o666); err != nil {
		return err
	}
	if err := in("add", "-f", "-A"); err != nil {
		return err
	}
	return in("commit", "-q", "--allow-empty", "--no-verify", "-m", localGitCommitMessage(opts))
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
