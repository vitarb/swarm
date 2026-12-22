package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

const maxPatchPaths = 64

// SnapshotWorkspace captures a running workspace into a kept commit anchored at
// ws.Start without computing a diff patch.
func (s *Store) SnapshotWorkspace(ctx context.Context, ws Workspace) (Snapshot, error) {
	snap, _, err := s.snapshotWorkspace(ctx, ws, "child-base", true)
	return snap, err
}

// Result snapshots ws with its start commit as parent. The patch covers the
// full change from the run base, including any results ws started from.
// The second value lists unsafe symlinks and special files left out.
func (s *Store) Result(ctx context.Context, ws Workspace, base model.GitHash, patch io.Writer) (model.Patch, []string, error) {
	baseTree, err := s.TreeOf(ctx, base)
	if err != nil {
		return model.Patch{}, nil, err
	}
	snap, _, err := s.snapshotWorkspace(ctx, ws, "result", true)
	if err != nil {
		return model.Patch{}, nil, err
	}
	p := model.Patch{Commit: snap.Commit, Tree: snap.Tree}
	if p.Digest, p.Bytes, err = s.writePatch(ctx, baseTree, snap.Tree, patch); err != nil {
		return model.Patch{}, nil, err
	}
	if snap.Tree != baseTree {
		if err := s.diffStat(ctx, baseTree, snap.Tree, &p); err != nil {
			return model.Patch{}, nil, err
		}
	}
	return p, snap.Skipped, nil
}

// LiveDiff computes a strictly read-only unified diff of ws against base
// without mutating ws.Dir or leaving kept refs in the object store. When
// maxBytes > 0, the captured diff text is bounded to maxBytes while totalBytes
// still reports the full patch size.
func (s *Store) LiveDiff(ctx context.Context, ws Workspace, base model.GitHash, maxBytes int64) (diff string, truncated bool, totalBytes int64, err error) {
	baseTree, err := s.TreeOf(ctx, base)
	if err != nil {
		return "", false, 0, err
	}
	snap, _, err := s.snapshotWorkspace(ctx, ws, "live-diff", false)
	if err != nil {
		return "", false, 0, err
	}
	defer s.dropHold(snap)
	if snap.Tree == baseTree {
		return "", false, 0, nil
	}
	cw := &cappedBuffer{limit: maxBytes}
	_, totalBytes, err = s.writePatch(ctx, baseTree, snap.Tree, cw)
	if err != nil {
		return "", false, 0, err
	}
	return cw.buf.String(), cw.truncated, totalBytes, nil
}

type cappedBuffer struct {
	limit     int64
	buf       bytes.Buffer
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return c.buf.Write(p)
	}
	rem := c.limit - int64(c.buf.Len())
	if rem > 0 {
		take := min(int64(len(p)), rem)
		c.buf.Write(p[:take])
	}
	if int64(len(p)) > rem {
		c.truncated = true
	}
	return len(p), nil
}

// VerifyPatch checks the approved SHA-256 against the same base and result
// commits that Apply will merge into the checkout.
func (s *Store) VerifyPatch(ctx context.Context, base, result model.GitHash, digest model.Digest) error {
	trees, err := s.trees(ctx, base, result)
	if err != nil {
		return err
	}
	got, _, err := s.writePatch(ctx, trees[0], trees[1], io.Discard)
	if err != nil {
		return err
	}
	if got != digest {
		return fmt.Errorf("repo: result %s has patch %s, not the approved %s", result, got, digest)
	}
	return nil
}

// WritePatch streams `git diff --binary --full-index` from one tree to another
// and returns its SHA-256 and byte length.
func (s *Store) WritePatch(ctx context.Context, fromTree, toTree model.GitHash, w io.Writer) (model.Digest, int64, error) {
	if err := validHashes(fromTree, toTree); err != nil {
		return "", 0, err
	}
	return s.writePatch(ctx, fromTree, toTree, w)
}

// DiffPaths returns all sorted, deduplicated changed paths between two commits
// or trees using uncapped, NUL-delimited `--no-renames --name-only -z` output
// (preserving both rename endpoints and deletions).
func (s *Store) DiffPaths(ctx context.Context, from, to model.GitHash) ([]string, error) {
	if err := validHashes(from, to); err != nil {
		return nil, err
	}
	if from == to {
		return nil, nil
	}
	out, err := s.git("diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", string(from), string(to)).output(ctx)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range splitZ(out) {
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// WritePatchPaths streams a binary, full-index diff restricted strictly to
// literal pathspecs in paths. An empty paths slice always produces 0 bytes
// (never the entire diff).
func (s *Store) WritePatchPaths(ctx context.Context, from, to model.GitHash, paths []string, w io.Writer) (model.Digest, int64, error) {
	if err := validHashes(from, to); err != nil {
		return "", 0, err
	}
	h := sha256.New()
	count := &countWriter{}
	if from != to && len(paths) > 0 {
		args := make([]string, 0, 9+len(paths))
		args = append(args, "--literal-pathspecs", "diff", "--no-ext-diff", "--no-renames", "--binary", "--full-index", string(from), string(to), "--")
		args = append(args, paths...)
		g := s.git(args...)
		if w == nil {
			w = io.Discard
		}
		g.stdout = io.MultiWriter(w, h, count)
		if err := g.run(ctx); err != nil {
			return "", 0, err
		}
	}
	return model.Digest(hex.EncodeToString(h.Sum(nil))), count.n, nil
}

// CheckPatchApply reports whether patchFile applies cleanly to workDir via
// `git apply --check` without modifying any files.
func CheckPatchApply(ctx context.Context, workDir, patchFile string) bool {
	if workDir == "" || patchFile == "" {
		return false
	}
	g := gitCmd{
		chdir: workDir,
		env:   []string{"GIT_CEILING_DIRECTORIES=" + filepath.Dir(workDir)},
		args:  []string{"apply", "--check", patchFile},
	}
	return g.run(ctx) == nil
}

// writePatch streams `git diff --binary --full-index` from one tree to
// another and returns its SHA-256 and size. --full-index makes the bytes
// independent of how many objects the store holds:
// abbreviated hashes grow with the object count.
func (s *Store) writePatch(ctx context.Context, from, to model.GitHash, w io.Writer) (model.Digest, int64, error) {
	h := sha256.New()
	count := &countWriter{}
	if from != to {
		g := s.git("diff", "--no-ext-diff", "--binary", "--full-index", string(from), string(to))
		if w == nil {
			w = io.Discard
		}
		g.stdout = io.MultiWriter(w, h, count)
		if err := g.run(ctx); err != nil {
			return "", 0, err
		}
	}
	return model.Digest(hex.EncodeToString(h.Sum(nil))), count.n, nil
}

// diffStat fills the file count, line counts, and changed paths (sorted,
// capped at maxPatchPaths). Renames count as a delete and an add, so both
// paths appear in the changed-file list; binary files count as changed files
// without lines.
func (s *Store) diffStat(ctx context.Context, from, to model.GitHash, p *model.Patch) error {
	out, err := s.git("diff", "--no-ext-diff", "--no-renames", "--numstat", "-z", string(from), string(to)).output(ctx)
	if err != nil {
		return err
	}
	var paths []string
	for _, rec := range splitZ(out) {
		f := strings.SplitN(rec, "\t", 3)
		if len(f) != 3 {
			continue
		}
		p.Files++
		ins, _ := strconv.Atoi(f[0]) // "-" for binary files
		del, _ := strconv.Atoi(f[1])
		p.Insertions += ins
		p.Deletions += del
		if f[2] != "" {
			paths = append(paths, f[2])
		}
	}
	if len(paths) > 0 {
		slices.Sort(paths)
		if len(paths) > maxPatchPaths {
			paths = paths[:maxPatchPaths]
		}
		p.Paths = paths
	}
	return nil
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(b []byte) (int, error) {
	c.n += int64(len(b))
	return len(b), nil
}
