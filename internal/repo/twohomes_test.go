package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestTwoHomes moves a snapshot to a second store that has no access to the
// source, works on it there, and brings the result back: tree hashes agree
// on both sides and the patch applies with plain git apply.
func TestTwoHomes(t *testing.T) {
	ctx := context.Background()
	a, b := openStore(t), openStore(t)
	src := buildCorpus(t)
	base := snapshotCheckout(t, a, src)
	os.RemoveAll(src) // the second home must not need it

	transfer(t, a, b, base.Commit)
	if _, err := os.Stat(filepath.Join(b.Dir(), "objects", "info", "alternates")); err == nil {
		t.Fatal("store B borrows objects")
	}

	// The materialized directory snapshots back to the same tree.
	ws := checkout(t, b, base.Commit, true)
	same, patch := result(t, b, Workspace{Dir: ws, Start: base.Commit})
	if same.Tree != base.Tree || len(patch) != 0 || same.Bytes != 0 {
		t.Fatalf("unchanged workspace: tree %s (base %s), %d patch bytes", same.Tree, base.Tree, len(patch))
	}

	applyOps(t, ws, loadCorpus(t).Edits["mixed"])
	res, patch := result(t, b, Workspace{Dir: ws, Start: base.Commit})
	if res.Files == 0 || res.Insertions == 0 || res.Deletions == 0 {
		t.Fatalf("patch stats %+v", res)
	}

	transfer(t, b, a, res.Commit)
	if tree, err := a.TreeOf(ctx, res.Commit); err != nil || tree != res.Tree {
		t.Fatalf("A sees tree %s (%v), want %s", tree, err, res.Tree)
	}

	// Plain git apply on a checkout of the start tree yields the result tree.
	target := checkout(t, a, base.Commit, false)
	gitApply(t, target, patch)
	got, _ := result(t, a, Workspace{Dir: target, Start: base.Commit})
	// Same tree and parent: the result commit is the same on both machines.
	if got.Tree != res.Tree || got.Digest != res.Digest || got.Commit != res.Commit {
		t.Fatalf("applied tree %s / patch %s, want %s / %s", got.Tree, got.Digest, res.Tree, res.Digest)
	}
}
