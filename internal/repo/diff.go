package repo

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// DefaultMaxDiffBytes bounds generated diff_base patches mounted under
// /inputs/_diff/diff.patch so huge binary/generated diffs never blow out agent
// context or artifact storage.
const DefaultMaxDiffBytes = 1 << 20 // 1 MiB

// ResolveTree verifies rev in checkoutDir and returns its immutable git tree
// hash along with the checkout's git objects directory (suitable for
// GIT_ALTERNATE_OBJECT_DIRECTORIES).
func ResolveTree(ctx context.Context, checkoutDir, rev string) (tree model.GitHash, objectsDir string, err error) {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return "", "", fmt.Errorf("repo: empty git ref")
	}
	if strings.HasPrefix(rev, "-") {
		return "", "", fmt.Errorf("repo: git ref %q must not start with '-'", rev)
	}
	out, err := gitCmd{
		chdir: checkoutDir,
		user:  true,
		args:  []string{"rev-parse", "--verify", "--end-of-options", rev + "^{tree}"},
	}.output(ctx)
	if err != nil {
		return "", "", fmt.Errorf("repo: resolve %q: %w", rev, err)
	}
	tree = model.GitHash(strings.TrimSpace(string(out)))
	if !tree.Valid() {
		return "", "", fmt.Errorf("repo: %q did not resolve to a valid tree hash (%q)", rev, tree)
	}
	objOut, err := gitCmd{
		chdir: checkoutDir,
		user:  true,
		args:  []string{"rev-parse", "--git-path", "objects"},
	}.output(ctx)
	if err != nil {
		return "", "", fmt.Errorf("repo: locate objects dir for %s: %w", checkoutDir, err)
	}
	objectsDir = strings.TrimSpace(string(objOut))
	if !filepath.IsAbs(objectsDir) {
		objectsDir = filepath.Join(checkoutDir, objectsDir)
	}
	return tree, objectsDir, nil
}

// DiffTrees computes a byte-preserving unified diff and name-status summary
// between two immutable git tree hashes. When alternateObjectsDir is non-empty,
// git reads missing objects (such as fromTree from a user checkout) via
// GIT_ALTERNATE_OBJECT_DIRECTORIES without copying them into s.
func (s *Store) DiffTrees(ctx context.Context, alternateObjectsDir string, fromTree, toTree model.GitHash, maxPatchBytes int) (patch, changedFiles []byte, truncated bool, err error) {
	if !fromTree.Valid() || !toTree.Valid() {
		return nil, nil, false, fmt.Errorf("repo: invalid tree hashes (%q -> %q)", fromTree, toTree)
	}
	if fromTree == toTree {
		return nil, nil, false, nil
	}
	if maxPatchBytes <= 0 {
		maxPatchBytes = DefaultMaxDiffBytes
	}
	var env []string
	if alternateObjectsDir != "" {
		env = []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + alternateObjectsDir}
	}

	nsCmd := s.git("diff", "--no-ext-diff", "--no-renames", "--name-status", string(fromTree), string(toTree))
	nsCmd.env = env
	changedFiles, err = nsCmd.output(ctx)
	if err != nil {
		return nil, nil, false, err
	}

	bw := &boundedWriter{limit: maxPatchBytes}
	diffCmd := s.git("diff", "--no-ext-diff", "--binary", "--full-index", string(fromTree), string(toTree))
	diffCmd.env = env
	diffCmd.stdout = bw
	if err := diffCmd.run(ctx); err != nil {
		return nil, nil, false, err
	}
	if bw.total > int64(maxPatchBytes) {
		truncated = true
		header := fmt.Sprintf("# WARNING: diff truncated at %d bytes (full diff was %d bytes); see changed_files.txt for complete file list.\n",
			bw.buf.Len(), bw.total)
		patch = append([]byte(header), bw.buf.Bytes()...)
		return patch, changedFiles, true, nil
	}
	return bw.buf.Bytes(), changedFiles, false, nil
}

type boundedWriter struct {
	limit int
	total int64
	buf   bytes.Buffer
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	w.total += int64(len(p))
	rem := w.limit - w.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			w.buf.Write(p)
		} else {
			w.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}
