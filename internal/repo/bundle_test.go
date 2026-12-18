package repo

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// storeState lists refs and object files, to prove a failed import changed
// nothing.
func storeState(t *testing.T, s *Store) string {
	t.Helper()
	refs, err := s.git("for-each-ref").output(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	filepath.WalkDir(filepath.Join(s.Dir(), "objects"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	return string(refs) + strings.Join(files, "\n")
}

func TestBundleFailures(t *testing.T) {
	ctx := context.Background()
	a := openStore(t)
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{"a.txt": strings.Repeat("payload\n", 2000), "b.bin": strings.Repeat("\x00\xff", 3000)})
	first := snapshotCheckout(t, a, dir)
	writeFiles(t, dir, map[string]string{"a.txt": "changed\n"})
	second := snapshotCheckout(t, a, dir, first.Commit)

	var full, incr bytes.Buffer
	if err := a.WriteBundle(ctx, &full, first.Commit); err != nil {
		t.Fatal(err)
	}
	if err := a.WriteBundle(ctx, &incr, second.Commit, first.Commit); err != nil {
		t.Fatal(err)
	}

	cases := map[string][]byte{
		"truncated":            full.Bytes()[:full.Len()*2/3],
		"truncated header":     full.Bytes()[:20],
		"garbage":              []byte("this is not a bundle\n\x00\x01\x02"),
		"empty":                nil,
		"corrupt pack":         flipByte(full.Bytes(), full.Len()-30),
		"missing prerequisite": incr.Bytes(),
		"incomplete":           commitOnlyBundle(t, a, first.Commit),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			b := openStore(t)
			before := storeState(t, b)
			if _, err := b.ReadBundle(ctx, bytes.NewReader(data)); err == nil {
				t.Fatal("bundle accepted")
			} else {
				t.Log(err)
			}
			if after := storeState(t, b); after != before {
				t.Fatalf("store changed:\n%s\n---\n%s", before, after)
			}
			// Still usable: the full bundle, then the incremental one.
			if tips, err := b.ReadBundle(ctx, bytes.NewReader(full.Bytes())); err != nil || tips[0] != first.Commit {
				t.Fatalf("full bundle after failure: %v %v", tips, err)
			}
			if _, err := b.ReadBundle(ctx, bytes.NewReader(incr.Bytes())); err != nil {
				t.Fatal(err)
			}
			if has, _ := b.Has(ctx, first.Commit, second.Commit); len(has) != 2 {
				t.Fatalf("has %v", has)
			}
		})
	}
}

// commitOnlyBundle is a well-formed bundle whose pack holds the commit but
// not its tree: only the completeness check can catch it.
func commitOnlyBundle(t *testing.T, s *Store, c model.GitHash) []byte {
	t.Helper()
	g := s.git("pack-objects", "--stdout", "-q")
	g.stdin = strings.NewReader(string(c) + "\n")
	pack, err := g.output(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(fmt.Sprintf("# v2 git bundle\n%s refs/heads/x\n\n", c)), pack...)
}

func flipByte(b []byte, i int) []byte {
	c := bytes.Clone(b)
	c[i] ^= 0xff
	return c
}

func TestReleaseDropsProtection(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{"a.txt": "a\n"})
	snap := snapshotCheckout(t, s, dir)
	if err := s.Release(ctx, snap.Commit); err != nil {
		t.Fatal(err)
	}
	if err := (gitCmd{gitDir: s.Dir(), args: []string{"gc", "-q", "--prune=now"}}).run(ctx); err != nil {
		t.Fatal(err)
	}
	if has, _ := s.Has(ctx, snap.Commit); len(has) != 0 {
		t.Fatal("released commit survived gc")
	}
}

// TestIncrementalBundle snapshots a ~5,000-file repository, changes one
// file, and checks that the second transfer is a few KiB.
func TestIncrementalBundle(t *testing.T) {
	ctx := context.Background()
	client, server := openStore(t), openStore(t)
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	files := map[string]string{}
	for i := range 5000 {
		files[fmt.Sprintf("pkg%02d/file%04d.go", i%50, i)] = fmt.Sprintf("package pkg%02d\n\n// file %d\nvar V%d = %d\n", i%50, i, i, i*i)
	}
	writeFiles(t, dir, files)

	start := time.Now()
	s1 := snapshotCheckout(t, client, dir)
	snap1 := time.Since(start)
	start = time.Now()
	fullSize := transfer(t, client, server, s1.Commit)
	send1 := time.Since(start)

	writeFiles(t, dir, map[string]string{"pkg07/file0007.go": "package pkg07\n\n// edited\n"})
	start = time.Now()
	s2 := snapshotCheckout(t, client, dir, s1.Commit)
	snap2 := time.Since(start)

	// Negotiation: the server reports which of the client's ancestry it has.
	candidates, err := client.Ancestry(ctx, s2.Commit, 64)
	if err != nil {
		t.Fatal(err)
	}
	have, err := server.Has(ctx, candidates...)
	if err != nil {
		t.Fatal(err)
	}
	if len(have) != 1 || have[0] != s1.Commit {
		t.Fatalf("negotiated have %v, want [%s]", have, s1.Commit)
	}
	start = time.Now()
	incrSize := transfer(t, client, server, s2.Commit)
	send2 := time.Since(start)

	t.Logf("5000 files: full bundle %d bytes (snapshot %v, transfer %v); one-file change %d bytes (snapshot %v, transfer %v)",
		fullSize, snap1.Round(time.Millisecond), send1.Round(time.Millisecond), incrSize, snap2.Round(time.Millisecond), send2.Round(time.Millisecond))
	if incrSize >= 32<<10 {
		t.Fatalf("incremental bundle is %d bytes", incrSize)
	}
	if tree, _ := server.TreeOf(ctx, s2.Commit); tree != s2.Tree {
		t.Fatalf("server tree %s, want %s", tree, s2.Tree)
	}
}
