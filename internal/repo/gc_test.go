package repo

import (
	"context"
	"encoding/hex"
	"math/rand/v2"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGCDropsReleased(t *testing.T) {
	gcPrune = "now"
	t.Cleanup(func() { gcPrune = "" })
	ctx := context.Background()
	s := openStore(t)
	kept := snapshotCheckout(t, s, writeCheckout(t, map[string]string{"a": "kept\n"}))
	gone := snapshotCheckout(t, s, writeCheckout(t, map[string]string{"b": "released only\n"}))
	if err := s.Release(ctx, gone.Commit); err != nil {
		t.Fatal(err)
	}
	if err := s.GC(ctx); err != nil {
		t.Fatal(err)
	}
	for _, oid := range []string{string(gone.Commit), string(gone.Tree)} {
		if err := exec.Command("git", "--git-dir", s.Dir(), "cat-file", "-e", oid).Run(); err == nil {
			t.Errorf("object %s survived gc", oid)
		}
	}
	if got := readFile(t, filepath.Join(checkout(t, s, kept.Commit, false), "a")); got != "kept\n" {
		t.Fatalf("kept commit checks out %q", got)
	}
}

func TestGCReKeptCommitSurvives(t *testing.T) {
	gcPrune = "now"
	t.Cleanup(func() { gcPrune = "" })
	ctx := context.Background()
	s := openStore(t)
	reused := snapshotCheckout(t, s, writeCheckout(t, map[string]string{"a": "reused\n"}))
	if err := s.Release(ctx, reused.Commit); err != nil {
		t.Fatal(err)
	}
	// Re-pin the released commit before GC (simulating commit reuse without re-uploading bundle).
	if err := s.Keep(ctx, reused.Commit, reused.Commit); err != nil {
		t.Fatal(err)
	}
	if err := s.GC(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(checkout(t, s, reused.Commit, false), "a")); got != "reused\n" {
		t.Fatalf("re-kept commit checks out %q", got)
	}
}

// writeCheckout is a fresh git checkout holding files.
func writeCheckout(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, files)
	return dir
}

// Clear leaves nothing Has could claim, and the store fills again from a
// later transfer as from nothing: the first commit after the clear arrives
// as a full bundle, the next one as an incremental one on top of it.
func TestClear(t *testing.T) {
	ctx := context.Background()
	server, node := openStore(t), openStore(t)
	noise := make([]byte, 64<<10)
	rand.NewChaCha8([32]byte{}).Read(noise)
	dir := writeCheckout(t, map[string]string{"a": "one\n", "big": hex.EncodeToString(noise)})
	first := snapshotCheckout(t, server, dir)
	full := transfer(t, server, node, first.Commit)
	if err := node.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := node.Has(ctx, first.Commit); err != nil || len(got) != 0 {
		t.Fatalf("Has after Clear = %v, %v", got, err)
	}
	if objs := allObjects(t, node); objs != "" {
		t.Fatalf("objects left after Clear:\n%s", objs)
	}
	writeFiles(t, dir, map[string]string{"a": "two\n"})
	second := snapshotCheckout(t, server, dir, first.Commit)
	if n := transfer(t, server, node, second.Commit); n < full {
		t.Fatalf("the first transfer after Clear sent %d bytes; a full one is %d", n, full)
	}
	writeFiles(t, dir, map[string]string{"a": "three\n"})
	third := snapshotCheckout(t, server, dir, second.Commit)
	if n := transfer(t, server, node, third.Commit); n >= full/4 {
		t.Fatalf("an incremental transfer sent %d bytes; a full one is %d", n, full)
	}
	if got := readFile(t, filepath.Join(checkout(t, node, third.Commit, false), "a")); got != "three\n" {
		t.Fatalf("checked out %q", got)
	}
}

func allObjects(t *testing.T, s *Store) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", s.Dir(), "cat-file", "--batch-all-objects", "--batch-check").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
