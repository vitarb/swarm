package repo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestPull(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	base := mergeBase(t, s)

	// A child, built on its own start, changes b.txt, adds a file and a
	// symlink, deletes c.txt and turns a.txt executable.
	child := task(t, s, base, func(dir string) {
		writeFiles(t, dir, map[string]string{"b.txt": "b1\nchild\nb3\n", "child/new.txt": "new\n"})
		os.Symlink("b.txt", filepath.Join(dir, "link"))
		os.Remove(filepath.Join(dir, "c.txt"))
		os.Chmod(filepath.Join(dir, "a.txt"), 0o755)
	})

	// The manager's workspace has its own edits, including an ignored file.
	ws := checkout(t, s, base, true)
	writeFiles(t, ws, map[string]string{
		"shared.txt":  "one\ntwo\nthree\nfour\nfive\nsix\nmanager\n",
		".gitignore":  "*.tmp\n",
		"scratch.tmp": "ignored\n",
	})
	w := Workspace{Dir: ws, Start: base}
	pulled, err := s.Pull(ctx, w, base, child.Commit)
	if err != nil {
		t.Fatal(err)
	}
	tree := pulled.Tree
	if want := []string{"a.txt", "b.txt", "c.txt", "child/new.txt", "link"}; !slices.Equal(pulled.Paths, want) {
		t.Errorf("paths %q, want %q", pulled.Paths, want)
	}
	if got := readFile(t, filepath.Join(ws, "b.txt")); got != "b1\nchild\nb3\n" {
		t.Errorf("b.txt = %q", got)
	}
	if got := readFile(t, filepath.Join(ws, "shared.txt")); got != "one\ntwo\nthree\nfour\nfive\nsix\nmanager\n" {
		t.Errorf("shared.txt = %q", got)
	}
	if target, _ := os.Readlink(filepath.Join(ws, "link")); target != "b.txt" {
		t.Errorf("link -> %q", target)
	}
	if _, err := os.Stat(filepath.Join(ws, "c.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("c.txt still there: %v", err)
	}
	if info, _ := os.Stat(filepath.Join(ws, "a.txt")); info.Mode()&0o100 == 0 {
		t.Errorf("a.txt mode %v", info.Mode())
	}
	if readFile(t, filepath.Join(ws, "scratch.tmp")) != "ignored\n" {
		t.Error("ignored file lost")
	}
	// The returned tree is what the workspace now snapshots to.
	if p, _ := result(t, s, w); p.Tree != tree {
		t.Errorf("workspace tree %s, pull returned %s", p.Tree, tree)
	}

	t.Run("conflict leaves the workspace alone", func(t *testing.T) {
		writeFiles(t, ws, map[string]string{"b.txt": "b1\nmanager\nb3\n"})
		other := task(t, s, base, edit(t, map[string]string{"b.txt": "b1\nother\nb3\n", "other.txt": "o\n"}))
		_, err := s.Pull(ctx, w, base, other.Commit)
		var ce *ConflictError
		if !errors.As(err, &ce) || !slices.Equal(ce.Paths, []string{"b.txt"}) {
			t.Fatalf("err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(ws, "other.txt")); err == nil {
			t.Error("conflicting pull wrote other.txt")
		}
	})
}
