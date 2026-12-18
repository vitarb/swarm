package repo

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// WriteBundle streams a git bundle of want to w, without the objects
// reachable from the have commits (a full bundle when have is empty). Every
// have must be present in this store; find them with the receiver's Has over
// this store's Ancestry. want must not be reachable from a have: git refuses
// an empty bundle.
func (s *Store) WriteBundle(ctx context.Context, w io.Writer, want model.GitHash, have ...model.GitHash) error {
	if err := validHashes(append([]model.GitHash{want}, have...)...); err != nil {
		return err
	}
	// A bundle names its tips by ref; the keep ref is that name, and
	// sending a commit is reason enough to keep it.
	if err := s.keep(ctx, want); err != nil {
		return err
	}
	args := []string{"bundle", "create", "-q", "-", keepPrefix + string(want)}
	for _, h := range have {
		args = append(args, "^"+string(h))
	}
	g := s.git(args...)
	g.stdout = w
	return g.run(ctx)
}

// ReadBundle verifies and imports a bundle and returns its tip commits, now
// protected. The pack is indexed into a quarantine directory and checked for
// completeness there; only then are its files moved into the store and the
// refs created. A corrupt or truncated stream or a missing prerequisite
// leaves the store as it was.
func (s *Store) ReadBundle(ctx context.Context, r io.Reader) ([]model.GitHash, error) {
	tmp, err := s.tempDir("bundle-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "in.bundle")
	if err := copyToFile(file, r); err != nil {
		return nil, err
	}
	quarantine := filepath.Join(tmp, "objects")
	if err := os.MkdirAll(filepath.Join(quarantine, "pack"), 0o777); err != nil {
		return nil, err
	}
	env := []string{
		"GIT_OBJECT_DIRECTORY=" + quarantine,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(s.dir, "objects"),
	}
	tips, err := s.unbundle(ctx, env, file)
	if err != nil {
		return nil, err
	}
	if err := s.checkComplete(ctx, env, tips); err != nil {
		return nil, err
	}
	if err := s.adoptPacks(quarantine); err != nil {
		return nil, err
	}
	return tips, s.keep(ctx, tips...)
}

// unbundle checks prerequisites and indexes the pack (verifying every
// object's checksum) into the quarantine; it returns the bundle's tips.
func (s *Store) unbundle(ctx context.Context, env []string, file string) ([]model.GitHash, error) {
	g := s.git("bundle", "unbundle", file)
	g.env = env
	out, err := g.output(ctx)
	if err != nil {
		return nil, fmt.Errorf("repo: bundle rejected: %w", err)
	}
	var tips []model.GitHash
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		oid, _, _ := strings.Cut(line, " ")
		if h := model.GitHash(oid); h.Valid() && !slices.Contains(tips, h) {
			tips = append(tips, h)
		}
	}
	if len(tips) == 0 {
		return nil, fmt.Errorf("repo: bundle has no tips")
	}
	return tips, nil
}

// checkComplete verifies that every tip is a commit and that everything it
// reaches is present, so the store keeps its invariant: a present commit is
// a complete one.
func (s *Store) checkComplete(ctx context.Context, env []string, tips []model.GitHash) error {
	types, err := s.objectTypes(ctx, env, tips)
	if err != nil {
		return err
	}
	for i, t := range types {
		if t != "commit" {
			return fmt.Errorf("repo: bundle tip %s is %s, not a commit", tips[i], t)
		}
	}
	args := []string{"rev-list", "--objects", "--quiet"}
	for _, t := range tips {
		args = append(args, string(t))
	}
	g := s.git(append(args, "--not", "--all")...)
	g.env = env
	if err := g.run(ctx); err != nil {
		return fmt.Errorf("repo: bundle is incomplete: %w", err)
	}
	return nil
}

// adoptPacks moves the quarantined pack files into the store. The .idx goes
// last: git finds a pack through its index, so a reader never sees an index
// without its pack.
func (s *Store) adoptPacks(quarantine string) error {
	names, err := filepath.Glob(filepath.Join(quarantine, "pack", "pack-*"))
	if err != nil {
		return err
	}
	slices.SortFunc(names, func(a, b string) int {
		return boolInt(strings.HasSuffix(a, ".idx")) - boolInt(strings.HasSuffix(b, ".idx"))
	})
	dst := filepath.Join(s.dir, "objects", "pack")
	if err := os.MkdirAll(dst, 0o777); err != nil {
		return err
	}
	for _, n := range names {
		if err := os.Rename(n, filepath.Join(dst, filepath.Base(n))); err != nil {
			return err
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// tempDir makes a scratch directory inside the store, on the same
// filesystem, so finished files can be renamed into place.
func (s *Store) tempDir(prefix string) (string, error) {
	base := filepath.Join(s.dir, "swarm-tmp")
	if err := os.MkdirAll(base, 0o777); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, prefix)
}

func copyToFile(name string, r io.Reader) error {
	f, err := os.Create(name)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
