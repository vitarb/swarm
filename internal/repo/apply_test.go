package repo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

const tenLines = "L1\nL2\nL3\nL4\nL5\nL6\nL7\nL8\nL9\nL10\n"

// userCheckout is a small committed repository standing in for the Lead's
// checkout, with its base snapshot.
func userCheckout(t *testing.T, s *Store) (string, model.GitHash) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{
		"a.txt":      tenLines,
		"b.txt":      "bravo\n",
		".gitignore": "*.log\nbuild/\n",
	})
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", "init")
	return dir, snapshotCheckout(t, s, dir).Commit
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func applyResult(t *testing.T, s *Store, dir string, base, res model.GitHash) Applied {
	t.Helper()
	a, err := s.Apply(context.Background(), dir, base, res, ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// TestApplyExact applies each corpus result to an untouched corpus
// checkout: binary, mode, symlink retarget, delete, rename, file<->directory
// swaps and type changes all land, and the checkout then snapshots to the
// result's tree. The user's index, HEAD and config are untouched.
func TestApplyExact(t *testing.T) {
	corpus := loadCorpus(t)
	for _, name := range []string{"mixed", "typechange"} {
		t.Run(name, func(t *testing.T) {
			s := openStore(t)
			src := buildCorpus(t)
			base := snapshotCheckout(t, s, src)
			ws := checkout(t, s, base.Commit, false)
			applyOps(t, ws, corpus.Edits[name])
			res, _ := result(t, s, Workspace{Dir: ws, Start: base.Commit})

			head := gitOut(t, src, "rev-parse", "HEAD")
			gitDir := fingerprint(t, filepath.Join(src, ".git"))
			a := applyResult(t, s, src, base.Commit, res.Commit)
			if fingerprint(t, filepath.Join(src, ".git")) != gitDir {
				t.Fatal("apply touched the user's .git")
			}
			if !a.Exact || a.Tree != res.Tree || len(a.Paths) == 0 {
				t.Fatalf("applied %+v, want exact %s", a, res.Tree)
			}
			if got := snapshotCheckout(t, s, src); got.Tree != res.Tree {
				t.Fatalf("checkout now snapshots to %s, want %s", got.Tree, res.Tree)
			}
			if gitOut(t, src, "rev-parse", "HEAD") != head {
				t.Fatal("HEAD moved")
			}
			status := gitOut(t, src, "status", "--porcelain=v2", "--branch")
			if !strings.Contains(status, "1 A. N... 000000 100644 100644") || !strings.Contains(status, "# branch.head main") {
				t.Fatalf("staged file or branch lost:\n%s", status)
			}
		})
	}
}

func TestApplyMerges(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	dir, base := userCheckout(t, s)
	res := task(t, s, base, edit(t, map[string]string{"a.txt": strings.Replace(tenLines, "L9", "L9 result", 1)}))

	// Unrelated local edits and an edit to another hunk of the same file.
	writeFiles(t, dir, map[string]string{
		"b.txt": "bravo local\n",
		"a.txt": strings.Replace(tenLines, "L1\n", "L1 local\n", 1),
	})
	a := applyResult(t, s, dir, base, res.Commit)
	if a.Exact || !slices.Equal(a.Paths, []string{"a.txt"}) {
		t.Fatalf("applied %+v", a)
	}
	want := strings.Replace(strings.Replace(tenLines, "L1\n", "L1 local\n", 1), "L9", "L9 result", 1)
	if got := readFile(t, filepath.Join(dir, "a.txt")); got != want {
		t.Errorf("a.txt = %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "b.txt")); got != "bravo local\n" {
		t.Errorf("b.txt = %q", got)
	}

	t.Run("overlapping edits conflict and write nothing", func(t *testing.T) {
		other := task(t, s, base, edit(t, map[string]string{"a.txt": strings.Replace(tenLines, "L1\n", "L1 other\n", 1), "c.txt": "c\n"}))
		before := fingerprint(t, dir)
		_, err := s.Apply(ctx, dir, base, other.Commit, ApplyOptions{})
		var ce *ConflictError
		if !errors.As(err, &ce) || !slices.Equal(ce.Paths, []string{"a.txt"}) || ce.Commit != other.Commit {
			t.Fatalf("err = %v", err)
		}
		if fingerprint(t, dir) != before {
			t.Fatal("conflicting apply changed the checkout")
		}
	})
}

func TestApplyAfterPredecessor(t *testing.T) {
	s := openStore(t)
	dir, base := userCheckout(t, s)
	first := task(t, s, base, edit(t, map[string]string{"one.txt": "1\n"}))
	ws := Workspace{Dir: checkout(t, s, first.Commit, true), Start: first.Commit}
	writeFiles(t, ws.Dir, map[string]string{"two.txt": "2\n"})
	both, _, err := s.Result(t.Context(), ws, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The parent preserves the chain, but a digest that approves only the
	// second file must not authorize both files.
	if !slices.Equal(commitParents(t, s, both.Commit), []model.GitHash{first.Commit}) {
		t.Fatal("the result lost its start commit")
	}
	increment, _ := result(t, s, ws)
	if err := s.VerifyPatch(t.Context(), base, both.Commit, increment.Digest); err == nil {
		t.Fatal("a partial review authorized a cumulative patch")
	}
	applyResult(t, s, dir, base, first.Commit)
	if a := applyResult(t, s, dir, base, both.Commit); !a.Exact || a.Tree != both.Tree || !slices.Equal(a.Paths, []string{"two.txt"}) {
		t.Fatalf("after predecessor: %+v, want exact %s", a, both.Tree)
	}
}

// TestApplySequence applies two results one after the other: the checkout
// ends at their merge.
func TestApplySequence(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	dir, base := userCheckout(t, s)
	r1 := task(t, s, base, edit(t, map[string]string{"a.txt": strings.Replace(tenLines, "L2", "L2 one", 1), "one.txt": "1\n"}))
	r2 := task(t, s, base, edit(t, map[string]string{"a.txt": strings.Replace(tenLines, "L8", "L8 two", 1), "two.txt": "2\n"}))
	applyResult(t, s, dir, base, r1.Commit)
	a := applyResult(t, s, dir, base, r2.Commit)
	merge, err := s.StartCommit(ctx, base, r1.Commit, r2.Commit)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := s.TreeOf(ctx, merge)
	if a.Tree != want || snapshotCheckout(t, s, dir).Tree != want {
		t.Fatalf("after two applies %s, merge of both %s", a.Tree, want)
	}
}

// TestApplyRenameCarriesLocalEdit: a rename whose source the user has edited
// since the snapshot is not refused; the 3-way merge carries the edit into
// the renamed file.
func TestApplyRenameCarriesLocalEdit(t *testing.T) {
	s := openStore(t)
	dir, base := userCheckout(t, s)
	res := task(t, s, base, func(ws string) {
		os.Rename(filepath.Join(ws, "a.txt"), filepath.Join(ws, "moved.txt"))
	})
	writeFiles(t, dir, map[string]string{"a.txt": strings.Replace(tenLines, "L5", "L5 local", 1)})
	applyResult(t, s, dir, base, res.Commit)
	if got := readFile(t, filepath.Join(dir, "moved.txt")); !strings.Contains(got, "L5 local") {
		t.Fatalf("moved.txt = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(dir, "a.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a.txt still there")
	}
}

// TestApplyNeverClobbers: a result may not replace what the snapshot did not
// see (ignored files, a directory of ignored files) nor write through a
// symlink that leads outside the checkout.
func TestApplyNeverClobbers(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	dir, base := userCheckout(t, s)
	// The worker stops ignoring *.log and build/, and adds both paths.
	res := task(t, s, base, edit(t, map[string]string{".gitignore": "\n", "out.log": "from result\n", "build": "a file now\n"}))
	writeFiles(t, dir, map[string]string{"out.log": "local, ignored\n", "build/cache.o": "ignored\n"})

	before := fingerprint(t, dir)
	_, err := s.Apply(ctx, dir, base, res.Commit, ApplyOptions{})
	var ce *ConflictError
	if !errors.As(err, &ce) || !slices.Equal(ce.Paths, []string{"build", "out.log"}) {
		t.Fatalf("err = %v", err)
	}
	if fingerprint(t, dir) != before {
		t.Fatal("refused apply changed the checkout")
	}

	t.Run("symlinked directory leading outside", func(t *testing.T) {
		outside := t.TempDir()
		res := task(t, s, base, edit(t, map[string]string{"ext/pwn.sh": "pwn\n"}))
		os.Symlink(outside, filepath.Join(dir, "ext"))
		defer os.Remove(filepath.Join(dir, "ext"))
		_, err := s.Apply(ctx, dir, base, res.Commit, ApplyOptions{})
		if err == nil || !strings.Contains(err.Error(), "through symlink") {
			t.Fatalf("err = %v", err)
		}
		if names, _ := os.ReadDir(outside); len(names) != 0 {
			t.Fatalf("wrote outside: %v", names)
		}
	})

	t.Run("result carrying an escaping symlink", func(t *testing.T) {
		baseTree, err := s.TreeOf(ctx, base)
		if err != nil {
			t.Fatal(err)
		}
		// A link no snapshot would carry, as a hostile bundle could.
		tree := mktree(t, s, baseTree, "evil", "../../outside")
		c, err := s.commitTree(ctx, tree, "evil", []model.GitHash{base})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Apply(ctx, dir, base, c, ApplyOptions{}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err = %v", err)
		}
	})
}

// mktree adds a symlink at the root of tree.
func mktree(t *testing.T, s *Store, tree model.GitHash, name, target string) model.GitHash {
	t.Helper()
	ctx := context.Background()
	g := s.git("hash-object", "-w", "--stdin")
	g.stdin = strings.NewReader(target)
	blob, err := g.output(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ls, err := s.git("ls-tree", string(tree)).output(ctx)
	if err != nil {
		t.Fatal(err)
	}
	g = s.git("mktree")
	g.stdin = strings.NewReader(string(ls) + "120000 blob " + strings.TrimSpace(string(blob)) + "\t" + name + "\n")
	out, err := g.output(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return model.GitHash(strings.TrimSpace(string(out)))
}

func TestApplyDryRun(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	dir, base := userCheckout(t, s)
	res := task(t, s, base, func(ws string) {
		writeFiles(t, ws, map[string]string{"a.txt": "rewritten\n", "new/file.txt": "n\n"})
		os.Remove(filepath.Join(ws, "b.txt"))
	})
	before := fingerprint(t, dir)
	dry, err := s.Apply(ctx, dir, base, res.Commit, ApplyOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if fingerprint(t, dir) != before {
		t.Fatal("dry run wrote")
	}
	real := applyResult(t, s, dir, base, res.Commit)
	if !slices.Equal(dry.Paths, real.Paths) || dry.Tree != real.Tree || dry.Exact != real.Exact {
		t.Fatalf("dry run %+v, real %+v", dry, real)
	}
	if !slices.Equal(real.Paths, []string{"a.txt", "b.txt", "new/file.txt"}) || !real.Exact {
		t.Fatalf("applied %+v", real)
	}
}

func TestApplyPreservesPartialStagingAfterDryRun(t *testing.T) {
	s := openStore(t)
	dir, base := userCheckout(t, s)
	res := task(t, s, base, edit(t, map[string]string{
		"a.txt": strings.Replace(tenLines, "L9", "worker", 1),
	}))
	dry, err := s.Apply(t.Context(), dir, base, res.Commit, ApplyOptions{DryRun: true})
	if err != nil || !dry.Exact {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}

	// While reviewing, the user stages one edit and continues typing.
	staged := strings.Replace(tenLines, "L1\n", "staged\n", 1)
	writeFiles(t, dir, map[string]string{"a.txt": staged})
	mustGit(t, dir, "add", "a.txt")
	working := strings.Replace(staged, "L3", "unstaged", 1)
	writeFiles(t, dir, map[string]string{"a.txt": working})

	if got := applyResult(t, s, dir, base, res.Commit); got.Exact {
		t.Fatal("apply reported the reviewed tree despite intervening edits")
	}
	if got := gitOut(t, dir, "show", ":a.txt"); got != staged {
		t.Fatalf("index = %q, want %q", got, staged)
	}
	want := strings.Replace(working, "L9", "worker", 1)
	if got := readFile(t, filepath.Join(dir, "a.txt")); got != want {
		t.Fatalf("worktree = %q, want %q", got, want)
	}
}

func TestApplyPreviewCumulativeDiskGuards(t *testing.T) {
	ctx := t.Context()
	s := openStore(t)
	dir, base := userCheckout(t, s)
	writeFiles(t, dir, map[string]string{"build/local.o": "unseen\n"})
	first := task(t, s, base, func(ws string) {
		if err := os.Remove(filepath.Join(ws, "b.txt")); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, ws, map[string]string{"b.txt/inner": "now a directory\n"})
	})
	conflict := task(t, s, base, edit(t, map[string]string{".gitignore": "\n", "build": "a file\n"}))
	next := task(t, s, first.Commit, edit(t, map[string]string{"b.txt/sub/later": "new\n"}))
	before := fingerprint(t, dir)
	preview, err := s.BeginPreview(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer preview.Close()
	if _, err := preview.Apply(ctx, base, first.Commit); err != nil {
		t.Fatal(err)
	}
	var ce *ConflictError
	if _, err := preview.Apply(ctx, base, conflict.Commit); !errors.As(err, &ce) || !slices.Equal(ce.Paths, []string{"build"}) {
		t.Fatalf("expected ignored directory conflict, got %v", err)
	}
	got, err := preview.Apply(ctx, first.Commit, next.Commit)
	if err != nil || !slices.Equal(got.Paths, []string{"b.txt/sub/later"}) || !got.Exact {
		t.Fatalf("cumulative preview: %+v %v", got, err)
	}
	if fingerprint(t, dir) != before {
		t.Fatal("preview touched the checkout")
	}
	applyResult(t, s, dir, base, first.Commit)
	real := applyResult(t, s, dir, first.Commit, next.Commit)
	if got.Tree != real.Tree || !slices.Equal(got.Paths, real.Paths) || got.Exact != real.Exact {
		t.Fatalf("preview %+v, real %+v", got, real)
	}
}
