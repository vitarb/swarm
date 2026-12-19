package repo

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// task runs a fake task in s: materialize start, apply edit, capture result.
func task(t *testing.T, s *Store, start model.GitHash, edit func(dir string)) model.Patch {
	t.Helper()
	ws := checkout(t, s, start, true)
	edit(ws)
	p, _ := result(t, s, Workspace{Dir: ws, Start: start})
	return p
}

func edit(t *testing.T, files map[string]string) func(string) {
	return func(dir string) { writeFiles(t, dir, files) }
}

func mergeBase(t *testing.T, s *Store) model.GitHash {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{
		"a.txt":      "a1\na2\na3\n",
		"b.txt":      "b1\nb2\nb3\n",
		"c.txt":      "c1\nc2\nc3\n",
		"shared.txt": "one\ntwo\nthree\nfour\nfive\nsix\nseven\n",
	})
	return snapshotCheckout(t, s, dir).Commit
}

func TestStartCommit(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	base := mergeBase(t, s)

	t.Run("no from is the base", func(t *testing.T) {
		if got, err := s.StartCommit(ctx, base); err != nil || got != base {
			t.Fatalf("got %s, %v", got, err)
		}
	})

	b := task(t, s, base, edit(t, map[string]string{"b.txt": "b1\nB2\nb3\n"}))
	t.Run("single from is that result exactly", func(t *testing.T) {
		if got, err := s.StartCommit(ctx, base, b.Commit); err != nil || got != b.Commit {
			t.Fatalf("got %s, %v", got, err)
		}
	})

	t.Run("diamond", func(t *testing.T) {
		// A from base; B and C from A; D starts from [B, C].
		a := task(t, s, base, edit(t, map[string]string{"a.txt": "a1\nA2\na3\n", "new-a.txt": "from A\n"}))
		b := task(t, s, a.Commit, edit(t, map[string]string{"b.txt": "b1\nB2\nb3\n", "shared.txt": "ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n"}))
		c := task(t, s, a.Commit, edit(t, map[string]string{"c.txt": "c1\nC2\nc3\n", "shared.txt": "one\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n"}))
		d, err := s.StartCommit(ctx, base, b.Commit, c.Commit)
		if err != nil {
			t.Fatal(err)
		}
		files := treeFiles(t, s, d)
		want := map[string]string{
			"a.txt":      "100644 a1\nA2\na3\n",
			"new-a.txt":  "100644 from A\n",
			"b.txt":      "100644 b1\nB2\nb3\n",
			"c.txt":      "100644 c1\nC2\nc3\n",
			"shared.txt": "100644 ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n",
		}
		for p, w := range want {
			if files[p] != w {
				t.Errorf("%s = %q, want %q", p, files[p], w)
			}
		}
		parents := commitParents(t, s, d)
		if !slices.Equal(parents, []model.GitHash{b.Commit, c.Commit}) {
			t.Errorf("parents %v, want [B C]", parents)
		}
		// Deterministic: the same merge again is the same commit.
		if again, _ := s.StartCommit(ctx, base, b.Commit, c.Commit); again != d {
			t.Errorf("second merge %s, first %s", again, d)
		}
	})

	t.Run("diamond siblings further editing parent-modified files merge cleanly", func(t *testing.T) {
		// Regression for false input_conflict when A edits files X and Y, then
		// parallel children B, C, E branch from A and each further edits a
		// disjoint file that A already modified (X, Y, and c.txt).
		a := task(t, s, base, edit(t, map[string]string{
			"a.txt": "a1\nA-base\na3\n",
			"b.txt": "b1\nB-base\nb3\n",
			"c.txt": "c1\nC-base\nc3\n",
		}))
		s1 := task(t, s, a.Commit, edit(t, map[string]string{"a.txt": "a1\nA-from-s1\na3\n"}))
		s2 := task(t, s, a.Commit, edit(t, map[string]string{"b.txt": "b1\nB-from-s2\nb3\n"}))
		s3 := task(t, s, a.Commit, edit(t, map[string]string{"c.txt": "c1\nC-from-s3\nc3\n"}))

		got, err := s.StartCommit(ctx, base, s1.Commit, s2.Commit, s3.Commit)
		if err != nil {
			t.Fatalf("StartCommit diamond failed: %v", err)
		}
		files := treeFiles(t, s, got)
		want := map[string]string{
			"a.txt": "100644 a1\nA-from-s1\na3\n",
			"b.txt": "100644 b1\nB-from-s2\nb3\n",
			"c.txt": "100644 c1\nC-from-s3\nc3\n",
		}
		for p, w := range want {
			if files[p] != w {
				t.Errorf("%s = %q, want %q", p, files[p], w)
			}
		}
		if ps := commitParents(t, s, got); !slices.Equal(ps, []model.GitHash{s1.Commit, s2.Commit, s3.Commit}) {
			t.Errorf("parents = %v, want [s1 s2 s3]", ps)
		}
		// StartCommitPartial must also keep all 3 with zero skipped conflicts!
		gotP, skipped, err := s.StartCommitPartial(ctx, base, s1.Commit, s2.Commit, s3.Commit)
		if err != nil || len(skipped) != 0 || gotP != got {
			t.Fatalf("StartCommitPartial = (%s, %+v, %v), want (%s, [], nil)", gotP, skipped, err, got)
		}
	})

	t.Run("conflict", func(t *testing.T) {
		x := task(t, s, base, edit(t, map[string]string{"shared.txt": "one\nTWO-x\nthree\nfour\nfive\nsix\nseven\n", "x.txt": "x\n"}))
		y := task(t, s, base, func(dir string) {
			writeFiles(t, dir, map[string]string{"shared.txt": "one\nTWO-y\nthree\nfour\nfive\nsix\nseven\n"})
			os.Remove(filepath.Join(dir, "c.txt"))
		})
		z := task(t, s, base, edit(t, map[string]string{"c.txt": "c1\nchanged\nc3\n"}))
		_, err := s.StartCommit(ctx, base, x.Commit, y.Commit)
		var ce *ConflictError
		if !errors.As(err, &ce) || !slices.Equal(ce.Paths, []string{"shared.txt"}) || ce.Commit != y.Commit {
			t.Fatalf("err = %v", err)
		}
		// modify/delete is a conflict too
		_, err = s.StartCommit(ctx, base, y.Commit, z.Commit)
		if !errors.As(err, &ce) || !slices.Equal(ce.Paths, []string{"c.txt"}) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("partial demotes conflicting input and keeps others", func(t *testing.T) {
		p1 := task(t, s, base, edit(t, map[string]string{"shared.txt": "one\nTWO-1\nthree\nfour\nfive\nsix\nseven\n", "core.txt": "core\n"}))
		p2 := task(t, s, base, edit(t, map[string]string{"shared.txt": "one\nTWO-2\nthree\nfour\nfive\nsix\nseven\n", "engine.txt": "eng\n"}))
		p3 := task(t, s, base, edit(t, map[string]string{"ui.txt": "ui\n"}))
		got, skipped, err := s.StartCommitPartial(ctx, base, p1.Commit, p2.Commit, p3.Commit)
		if err != nil {
			t.Fatal(err)
		}
		if len(skipped) != 1 || skipped[0].Index != 1 || skipped[0].Commit != p2.Commit || skipped[0].MergeBase != base || !slices.Equal(skipped[0].Paths, []string{"shared.txt"}) {
			t.Fatalf("skipped = %+v, want [index=1 p2 mb=base on shared.txt]", skipped)
		}
		// DiffPaths + WritePatchPaths literal pathspec & empty-path invariants.
		paths, err := s.DiffPaths(ctx, skipped[0].MergeBase, p2.Commit)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(paths, []string{"engine.txt", "shared.txt"}) {
			t.Fatalf("DiffPaths = %v, want [engine.txt shared.txt]", paths)
		}
		var emptyBuf bytes.Buffer
		if _, n, err := s.WritePatchPaths(ctx, skipped[0].MergeBase, p2.Commit, nil, &emptyBuf); err != nil || n != 0 || emptyBuf.Len() != 0 {
			t.Fatalf("empty WritePatchPaths wrote %d bytes (err=%v), want 0", n, err)
		}
		var cleanBuf bytes.Buffer
		if _, n, err := s.WritePatchPaths(ctx, skipped[0].MergeBase, p2.Commit, []string{"engine.txt"}, &cleanBuf); err != nil || n == 0 {
			t.Fatalf("clean WritePatchPaths failed: n=%d err=%v", n, err)
		}
		if strings.Contains(cleanBuf.String(), "shared.txt") || !strings.Contains(cleanBuf.String(), "engine.txt") {
			t.Fatalf("clean patch leaked conflicted file or missed clean file:\n%s", cleanBuf.String())
		}
		work := t.TempDir()
		if err := s.Checkout(ctx, got, work, CheckoutOptions{}); err != nil {
			t.Fatal(err)
		}
		cleanPatchFile := filepath.Join(t.TempDir(), "clean.patch")
		if err := os.WriteFile(cleanPatchFile, cleanBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if !CheckPatchApply(ctx, work, cleanPatchFile) {
			t.Fatalf("CheckPatchApply returned false for valid clean.patch")
		}
		var confBuf bytes.Buffer
		if _, n, err := s.WritePatchPaths(ctx, skipped[0].MergeBase, p2.Commit, []string{"shared.txt"}, &confBuf); err != nil || n == 0 {
			t.Fatalf("conflict WritePatchPaths failed: n=%d err=%v", n, err)
		}
		confPatchFile := filepath.Join(t.TempDir(), "conflicts.patch")
		if err := os.WriteFile(confPatchFile, confBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if CheckPatchApply(ctx, work, confPatchFile) {
			t.Fatalf("CheckPatchApply unexpectedly succeeded on conflicting patch")
		}
		files := treeFiles(t, s, got)
		if files["core.txt"] != "100644 core\n" || files["ui.txt"] != "100644 ui\n" || files["engine.txt"] != "" {
			t.Fatalf("unexpected merged files: %+v", files)
		}
		if ps := commitParents(t, s, got); !slices.Equal(ps, []model.GitHash{p1.Commit, p3.Commit}) {
			t.Errorf("parents = %v, want [p1 p3]", ps)
		}

		// Two distinct slices that happen to produce the exact same conflicting
		// commit must report distinct 0-based indices so downstream attribution
		// does not collapse them onto the first matching task.
		_, dupSkipped, err := s.StartCommitPartial(ctx, base, p1.Commit, p2.Commit, p2.Commit)
		if err != nil {
			t.Fatal(err)
		}
		if len(dupSkipped) != 2 || dupSkipped[0].Index != 1 || dupSkipped[1].Index != 2 {
			t.Fatalf("dupSkipped = %+v, want indices 1 and 2", dupSkipped)
		}
	})

	t.Run("chain merges clean", func(t *testing.T) {
		// C was built on B: merging [B, C] against the base is C's tree.
		c := task(t, s, b.Commit, edit(t, map[string]string{"c.txt": "c1\nC2\nc3\n"}))
		m, err := s.StartCommit(ctx, base, b.Commit, c.Commit)
		if err != nil {
			t.Fatal(err)
		}
		if tree, _ := s.TreeOf(ctx, m); tree != c.Tree {
			t.Fatalf("tree %s, want C's %s", tree, c.Tree)
		}
	})
}

func commitParents(t *testing.T, s *Store, c model.GitHash) []model.GitHash {
	t.Helper()
	out, err := s.git("rev-list", "--parents", "-n1", string(c)).output(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ps []model.GitHash
	for _, h := range strings.Fields(string(out))[1:] {
		ps = append(ps, model.GitHash(h))
	}
	return ps
}
