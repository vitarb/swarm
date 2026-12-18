package repo

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEmptySnapshot(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "store.git"))
	if err != nil {
		t.Fatal(err)
	}
	snap1, err := s.EmptySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap1.Tree != EmptyTree {
		t.Fatalf("Tree = %s, want %s", snap1.Tree, EmptyTree)
	}
	snap2, err := s.EmptySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap1.Commit != snap2.Commit {
		t.Fatalf("EmptySnapshot not deterministic: %s vs %s", snap1.Commit, snap2.Commit)
	}
}

func initDiffTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if err := (gitCmd{chdir: dir, args: args}).run(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "-A")
	run("commit", "-q", "-m", "init")
	return dir
}

func TestResolveTreeAndDiffTrees(t *testing.T) {
	ctx := context.Background()
	checkout := initDiffTestRepo(t, map[string]string{
		"a.txt": "hello\n",
		"b.txt": "keep\n",
	})
	// Modify a.txt and add c.txt without committing.
	if err := os.WriteFile(filepath.Join(checkout, "a.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "c.txt"), []byte("new file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, filepath.Join(t.TempDir(), "store.git"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := s.SnapshotCheckout(ctx, checkout, nil)
	if err != nil {
		t.Fatal(err)
	}
	fromTree, objDir, err := ResolveTree(ctx, checkout, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Reject option-like refs.
	if _, _, err := ResolveTree(ctx, checkout, "--all"); err == nil {
		t.Fatal("expected option-like ref to be rejected")
	}

	patch, changed, truncated, err := s.DiffTrees(ctx, objDir, fromTree, snap.Tree, DefaultMaxDiffBytes)
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatal("unexpected truncation")
	}
	if !strings.Contains(string(changed), "M\ta.txt") || !strings.Contains(string(changed), "A\tc.txt") {
		t.Fatalf("unexpected changed_files:\n%s", changed)
	}
	if !strings.Contains(string(patch), "+hello world") || !strings.Contains(string(patch), "+new file") {
		t.Fatalf("unexpected patch:\n%s", patch)
	}

	// Verify truncation adds explicit warning header.
	truncPatch, _, truncated, err := s.DiffTrees(ctx, objDir, fromTree, snap.Tree, 32)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || !bytes.HasPrefix(truncPatch, []byte("# WARNING: diff truncated")) {
		t.Fatalf("expected truncated patch with warning header, got truncated=%v:\n%s", truncated, truncPatch)
	}
}

func TestResultCollectsPatchPaths(t *testing.T) {
	ctx := context.Background()
	checkout := initDiffTestRepo(t, map[string]string{"a.go": "package p\n"})
	s, err := Open(ctx, filepath.Join(t.TempDir(), "store.git"))
	if err != nil {
		t.Fatal(err)
	}
	base, err := s.SnapshotCheckout(ctx, checkout, nil)
	if err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(t.TempDir(), "ws")
	if err := s.Checkout(ctx, base.Commit, wsDir, CheckoutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "z.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "a.go"), []byte("package p\nvar x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	p, _, err := s.Result(ctx, Workspace{Dir: wsDir, Start: base.Commit}, base.Commit, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Paths, []string{"a.go", "z.go"}) {
		t.Fatalf("Patch.Paths = %v, want [a.go z.go]", p.Paths)
	}
}
