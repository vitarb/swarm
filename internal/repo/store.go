// Package repo is everything swarm does with git trees: snapshot a directory
// into a commit, move commits between machines as incremental bundles, build
// a task's start tree, materialize it as files and capture a result as a
// commit plus a patch.
//
// A Store is a bare repository used as an object store. The client's snapshot
// cache, the server's store and a node's cache are the same thing. Its HEAD
// stays unborn and it has no branches: every commit swarm wants to keep is
// protected from gc by a ref refs/swarm/keep/<commit>.
package repo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

const (
	keepPrefix = "refs/swarm/keep/"
	tmpPrefix  = "refs/swarm/tmp/"
)

// Store is a bare git repository used as a content-addressed object store.
// It is safe for concurrent use: every operation is a separate git process
// and ref updates are atomic.
type Store struct {
	dir string
}

// Open opens the store at dir, creating the bare repository if missing.
//
// The object format is SHA-1. Moving to SHA-256 means --object-format=sha256
// here, on every store that exchanges bundles with this one (bundles do not
// convert), and nothing else: model.GitHash already accepts 64 hex digits.
func Open(ctx context.Context, dir string) (*Store, error) {
	s := &Store{dir: dir}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return s, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// An empty template: no sample hooks, no machine-dependent files.
	init := gitCmd{args: []string{"init", "-q", "--bare", "--template=", "--object-format=sha1", dir}}
	if err := init.run(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Dir is the store's git directory.
func (s *Store) Dir() string { return s.dir }

func (s *Store) git(args ...string) gitCmd {
	return gitCmd{gitDir: s.dir, args: args}
}

// Has returns the given commits that are present in the store, in input
// order. A present commit is complete: the store only ever gains whole
// closures (fast-import, checked bundles), and loses objects only to GC,
// which keeps everything a surviving unreachable object reaches (git's rule
// for objects within the grace period), or to Clear, which leaves nothing.
func (s *Store) Has(ctx context.Context, commits ...model.GitHash) ([]model.GitHash, error) {
	if err := validHashes(commits...); err != nil {
		return nil, err
	}
	if len(commits) == 0 {
		return nil, nil
	}
	types, err := s.objectTypes(ctx, nil, commits)
	if err != nil {
		return nil, err
	}
	var have []model.GitHash
	for i, c := range commits {
		if types[i] == "commit" {
			have = append(have, c)
		}
	}
	return have, nil
}

// objectTypes returns the type of each object, or "missing".
func (s *Store) objectTypes(ctx context.Context, env []string, oids []model.GitHash) ([]string, error) {
	var in bytes.Buffer
	for _, o := range oids {
		in.WriteString(string(o) + "\n")
	}
	g := s.git("cat-file", "--batch-check=%(objectname) %(objecttype)")
	g.stdin, g.env = &in, env
	out, err := g.output(ctx)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(oids) {
		return nil, fmt.Errorf("repo: cat-file returned %d lines for %d objects", len(lines), len(oids))
	}
	types := make([]string, len(lines))
	for i, l := range lines {
		_, types[i], _ = strings.Cut(l, " ")
	}
	return types, nil
}

// Ancestry returns commit and up to max-1 of its ancestors, newest first.
// A sender offers this list to the receiver's Has to find the haves for an
// incremental bundle.
func (s *Store) Ancestry(ctx context.Context, commit model.GitHash, max int) ([]model.GitHash, error) {
	if err := validHashes(commit); err != nil {
		return nil, err
	}
	out, err := s.git("rev-list", "--topo-order", "--max-count="+strconv.Itoa(max), string(commit)).output(ctx)
	if err != nil {
		return nil, err
	}
	var list []model.GitHash
	for _, l := range strings.Fields(string(out)) {
		list = append(list, model.GitHash(l))
	}
	return list, nil
}

// TreeOf returns the tree of a commit.
func (s *Store) TreeOf(ctx context.Context, commit model.GitHash) (model.GitHash, error) {
	trees, err := s.trees(ctx, commit)
	if err != nil {
		return "", err
	}
	return trees[0], nil
}

// trees resolves the tree of each commit with one git process.
func (s *Store) trees(ctx context.Context, commits ...model.GitHash) ([]model.GitHash, error) {
	if err := validHashes(commits...); err != nil {
		return nil, err
	}
	args := []string{"rev-parse"}
	for _, c := range commits {
		args = append(args, string(c)+"^{commit}^{tree}")
	}
	out, err := s.git(args...).output(ctx)
	if err != nil {
		return nil, err
	}
	f := strings.Fields(string(out))
	if len(f) != len(commits) {
		return nil, fmt.Errorf("repo: cannot resolve trees of %v", commits)
	}
	trees := make([]model.GitHash, len(f))
	for i, t := range f {
		trees[i] = model.GitHash(t)
	}
	return trees, nil
}

// Keep protects commits from gc by creating refs/swarm/keep/<commit>.
// Duplicate hashes are collapsed; invalid hashes return an error.
func (s *Store) Keep(ctx context.Context, commits ...model.GitHash) error {
	if len(commits) == 0 {
		return nil
	}
	if err := validHashes(commits...); err != nil {
		return err
	}
	uniq := slices.Clone(commits)
	slices.Sort(uniq)
	uniq = slices.Compact(uniq)
	return s.keep(ctx, uniq...)
}

// keep protects commits from gc.
func (s *Store) keep(ctx context.Context, commits ...model.GitHash) error {
	var in bytes.Buffer
	for _, c := range commits {
		fmt.Fprintf(&in, "update %s%s %s\n", keepPrefix, c, c)
	}
	return s.updateRefs(ctx, &in)
}

// Release drops gc protection for commits, for retention. Commits still
// reachable from a protected commit stay; the rest go at the next gc.
func (s *Store) Release(ctx context.Context, commits ...model.GitHash) error {
	if err := validHashes(commits...); err != nil {
		return err
	}
	var in bytes.Buffer
	for _, c := range commits {
		fmt.Fprintf(&in, "delete %s%s\n", keepPrefix, c)
	}
	return s.updateRefs(ctx, &in)
}

// gcPrune is git gc's expiry for unreachable objects; empty keeps git's
// default of two weeks. Tests set it to "now".
var gcPrune = ""

// GC repacks the store and drops objects no kept commit reaches. It keeps
// git's two-week grace for unreachable objects, so a bundle being imported at
// the same moment is never at risk.
func (s *Store) GC(ctx context.Context) error {
	args := []string{"gc", "--quiet"}
	if gcPrune != "" {
		args = append(args, "--prune="+gcPrune)
	}
	return s.git(args...).run(ctx)
}

// Clear empties a store that is only a cache: every ref swarm made is
// deleted and gc drops every object at once, with no grace. Nothing is left
// that Has could claim, so the next transfer simply sends everything again.
// Only for a store no one else is using at that moment: an import or
// snapshot running at the same time would lose its objects.
func (s *Store) Clear(ctx context.Context) error {
	out, err := s.git("for-each-ref", "--format=delete %(refname)", "refs/swarm/").output(ctx)
	if err != nil {
		return err
	}
	if err := s.updateRefs(ctx, bytes.NewBuffer(out)); err != nil {
		return err
	}
	return s.git("gc", "--quiet", "--prune=now").run(ctx)
}

func (s *Store) updateRefs(ctx context.Context, in *bytes.Buffer) error {
	if in.Len() == 0 {
		return nil
	}
	g := s.git("update-ref", "--stdin")
	g.stdin = in
	return g.run(ctx)
}

// validHashes rejects anything that is not a full object name, so no input
// can be read by git as an option or a revision expression.
func validHashes(hs ...model.GitHash) error {
	for _, h := range hs {
		if !h.Valid() {
			return fmt.Errorf("repo: invalid git hash %q", h)
		}
	}
	return nil
}
