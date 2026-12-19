package repo

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCheckoutLocalGitTwoCommitOrientation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)

	// Build a rich base snapshot covering CRLF + .gitattributes, exec bits,
	// symlinks, deletions, and a path that will morph from file to directory.
	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, src, "init", "-q")
	writeFiles(t, src, map[string]string{
		".gitattributes": "* text=auto\n",
		"crlf.txt":       "line1\r\nline2\r\n",
		"run.sh":         "#!/bin/sh\necho base\n",
		"deleted.txt":    "gone soon\n",
		"morph":          "was a file\n",
		"keep.txt":       "unchanged\n",
	})
	if err := os.Chmod(filepath.Join(src, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("keep.txt", filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}
	baseSnap := snapshotCheckout(t, s, src)

	// Simulate an upstream worker modifying every edge case.
	upPatch := task(t, s, baseSnap.Commit, func(dir string) {
		writeFiles(t, dir, map[string]string{
			"crlf.txt": "line1\r\nline2-upstream\r\n",
			"run.sh":   "#!/bin/sh\necho upstream\n",
			"added.go": "package p\n",
		})
		if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "deleted.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "morph")); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, dir, map[string]string{"morph/nested.txt": "now a dir\n"})
		if err := os.Remove(filepath.Join(dir, "link.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("added.go", filepath.Join(dir, "link.txt")); err != nil {
			t.Fatal(err)
		}
	})

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	// 1. Two-commit local git when BaseTree != startTree.
	wsTwo := filepath.Join(t.TempDir(), "ws-two")
	if err := s.Checkout(ctx, upPatch.Commit, wsTwo, CheckoutOptions{
		LocalGit:  true,
		Excludes:  []string{"node_modules"},
		BaseHead:  baseSnap.Commit,
		BaseDirty: true,
		HasFrom:   true,
		BaseTree:  baseSnap.Tree,
	}); err != nil {
		t.Fatalf("Checkout two-commit: %v", err)
	}

	// Excluded dir placed later (like a bind mount) must stay ignored by git status.
	writeFiles(t, wsTwo, map[string]string{"node_modules/pkg/index.js": "module.exports = 1;\n"})

	if st := runGit(wsTwo, "status", "--short"); st != "" {
		t.Fatalf("expected clean git status, got:\n%s", st)
	}
	if dh := runGit(wsTwo, "diff", "HEAD"); dh != "" {
		t.Fatalf("expected empty git diff HEAD, got:\n%s", dh)
	}
	if cnt := strings.TrimSpace(runGit(wsTwo, "rev-list", "--all", "--count")); cnt != "2" {
		t.Fatalf("rev-list count = %q, want 2", cnt)
	}

	// Only 2 synthetic commits exist in the local object store (no store commits leaked).
	allObjs := strings.Fields(runGit(wsTwo, "cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)"))
	var commits []string
	for i := 0; i+1 < len(allObjs); i += 2 {
		if allObjs[i+1] == "commit" {
			commits = append(commits, allObjs[i])
		}
	}
	if len(commits) != 2 {
		t.Fatalf("commit objects = %v, want exactly 2 synthetic commits", commits)
	}
	if slices.Contains(commits, string(baseSnap.Commit)) || slices.Contains(commits, string(upPatch.Commit)) {
		t.Fatalf("store commits leaked into workspace .git: %v (base=%s up=%s)", commits, baseSnap.Commit, upPatch.Commit)
	}

	// swarm-base..HEAD captures every upstream file change accurately.
	changed := strings.Fields(runGit(wsTwo, "diff", "--name-only", "swarm-base..HEAD"))
	slices.Sort(changed)
	wantChanged := []string{"added.go", "crlf.txt", "deleted.txt", "link.txt", "morph", "morph/nested.txt", "run.sh"}
	if !slices.Equal(changed, wantChanged) {
		t.Fatalf("diff --name-only swarm-base..HEAD = %v, want %v", changed, wantChanged)
	}

	// Raw CRLF bytes survived checkout untouched.
	if raw := readFile(t, filepath.Join(wsTwo, "crlf.txt")); raw != "line1\r\nline2-upstream\r\n" {
		t.Fatalf("crlf.txt = %q, want raw CRLF bytes", raw)
	}

	// Downstream edit produces identical canonical capture patch digest as 1-commit checkout.
	wsOne := filepath.Join(t.TempDir(), "ws-one")
	if err := s.Checkout(ctx, upPatch.Commit, wsOne, CheckoutOptions{
		LocalGit: true,
		Excludes: []string{"node_modules"},
	}); err != nil {
		t.Fatalf("Checkout one-commit: %v", err)
	}
	writeFiles(t, wsTwo, map[string]string{"accept_fix.go": "package p\nfunc Fix() {}\n"})
	writeFiles(t, wsOne, map[string]string{"accept_fix.go": "package p\nfunc Fix() {}\n"})
	// Verify downstream agent sees only its own edit in git diff HEAD / status.
	if st := strings.TrimSpace(runGit(wsTwo, "status", "--short")); st != "?? accept_fix.go" {
		t.Fatalf("post-edit status = %q, want ?? accept_fix.go", st)
	}
	var bufTwo, bufOne bytes.Buffer
	pTwo, _, err := s.Result(ctx, Workspace{Dir: wsTwo, Start: upPatch.Commit, Excludes: []string{"node_modules"}}, baseSnap.Commit, &bufTwo)
	if err != nil {
		t.Fatalf("Result wsTwo: %v", err)
	}
	pOne, _, err := s.Result(ctx, Workspace{Dir: wsOne, Start: upPatch.Commit, Excludes: []string{"node_modules"}}, baseSnap.Commit, &bufOne)
	if err != nil {
		t.Fatalf("Result wsOne: %v", err)
	}
	if pTwo.Digest != pOne.Digest || pTwo.Tree != pOne.Tree || pTwo.Commit != pOne.Commit {
		t.Fatalf("capture mismatch: two=%+v one=%+v", pTwo, pOne)
	}

	// 2. Equal trees (BaseTree == startTree): retain 1 commit and point swarm-base at HEAD.
	wsEq := filepath.Join(t.TempDir(), "ws-eq")
	if err := s.Checkout(ctx, baseSnap.Commit, wsEq, CheckoutOptions{
		LocalGit: true,
		BaseTree: baseSnap.Tree,
	}); err != nil {
		t.Fatalf("Checkout equal-tree: %v", err)
	}
	if cnt := strings.TrimSpace(runGit(wsEq, "rev-list", "--all", "--count")); cnt != "1" {
		t.Fatalf("equal-tree rev-list count = %q, want 1", cnt)
	}
	headOID := strings.TrimSpace(runGit(wsEq, "rev-parse", "HEAD"))
	tagOID := strings.TrimSpace(runGit(wsEq, "rev-parse", "refs/tags/swarm-base"))
	if headOID == "" || headOID != tagOID {
		t.Fatalf("equal-tree swarm-base=%q != HEAD=%q", tagOID, headOID)
	}
	if st := runGit(wsEq, "status", "--short"); st != "" {
		t.Fatalf("equal-tree status = %q, want empty", st)
	}
}
