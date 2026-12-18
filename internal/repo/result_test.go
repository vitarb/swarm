package repo

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// preload fills a store with n unrelated blobs, so git abbreviates object
// names with more digits than in a small store.
func preload(t *testing.T, s *Store, n int) {
	t.Helper()
	var in bytes.Buffer
	for i := range n {
		c := fmt.Sprintf("filler %d\n", i)
		fmt.Fprintf(&in, "blob\ndata %d\n%s\n", len(c), c)
	}
	in.WriteString("done\n")
	g := s.git("fast-import", "--quiet", "--done")
	g.stdin = &in
	if err := g.run(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestPatchBytesIndependentOfStoreSize produces the same result in a tiny
// store and in one holding 20,000 more objects: the patch bytes must match.
func TestPatchBytesIndependentOfStoreSize(t *testing.T) {
	src := buildCorpus(t)
	edits := loadCorpus(t).Edits["mixed"]
	small, big := openStore(t), openStore(t)
	preload(t, big, 20000)

	var patches, plain [2][]byte
	for i, s := range []*Store{small, big} {
		base := snapshotCheckout(t, s, src)
		ws := checkout(t, s, base.Commit, false)
		applyOps(t, ws, edits)
		var p model.Patch
		p, patches[i] = result(t, s, Workspace{Dir: ws, Start: base.Commit})
		// The same diff without --full-index, in the same store.
		out, err := s.git("diff", "--binary", string(base.Tree), string(p.Tree)).output(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		plain[i] = out
	}
	if !bytes.Equal(patches[0], patches[1]) {
		t.Fatal("patch bytes differ between a small and a large store")
	}
	if bytes.Equal(plain[0], plain[1]) {
		t.Fatal("premise: without --full-index the stores should disagree")
	}
}

func TestVerifyPatch(t *testing.T) {
	ctx := context.Background()
	a, b := openStore(t), openStore(t)
	base := mergeBase(t, a)
	res := task(t, a, base, edit(t, map[string]string{"a.txt": "changed\n", "new.bin": "\x00\x01"}))
	same := task(t, a, base, func(string) {})

	if err := a.VerifyPatch(ctx, base, res.Commit, res.Digest); err != nil {
		t.Fatal(err)
	}
	if err := a.VerifyPatch(ctx, base, same.Commit, same.Digest); err != nil {
		t.Fatalf("empty patch: %v", err)
	}
	if err := a.VerifyPatch(ctx, base, res.Commit, same.Digest); err == nil {
		t.Fatal("a different digest was accepted")
	}
	transfer(t, a, b, res.Commit)
	if err := b.VerifyPatch(ctx, base, res.Commit, res.Digest); err != nil {
		t.Fatalf("after a bundle: %v", err)
	}
}
