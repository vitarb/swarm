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

	t.Run("TOCTOU symlink swap cannot escape workspace root", func(t *testing.T) {
		outside := t.TempDir()
		secret := filepath.Join(outside, "victim.txt")
		if err := os.WriteFile(secret, []byte("original\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ws2 := checkout(t, s, base, false)
		child2 := task(t, s, base, func(dir string) {
			writeFiles(t, dir, map[string]string{"sub/victim.txt": "pwned\n"})
		})
		writeFiles(t, ws2, map[string]string{"sub/keep.txt": "ok\n"})
		w2 := Workspace{Dir: ws2, Start: base}

		// Simulate a concurrent worker replacing ws2/sub with a symlink to
		// outside right after planMerge/staging completes and before rename.
		prev := writeTestHook
		writeTestHook = func(stage, rel string) error {
			if stage == "before-write" {
				if err := os.RemoveAll(filepath.Join(ws2, "sub")); err != nil {
					return err
				}
				return os.Symlink(outside, filepath.Join(ws2, "sub"))
			}
			return nil
		}
		defer func() { writeTestHook = prev }()

		_, err := s.Pull(ctx, w2, base, child2.Commit)
		if err == nil {
			t.Fatal("expected symlink-swap Pull to fail")
		}
		if got := readFile(t, secret); got != "original\n" {
			t.Fatalf("host file outside workspace was overwritten: got %q", got)
		}
	})

	t.Run("mid-write failure returns PartialWriteError with mutated paths", func(t *testing.T) {
		ws3 := checkout(t, s, base, false)
		child3 := task(t, s, base, func(dir string) {
			os.Remove(filepath.Join(dir, "c.txt"))
			writeFiles(t, dir, map[string]string{
				"a.txt": "updated-a\n",
				"z.txt": "added-z\n",
			})
		})
		w3 := Workspace{Dir: ws3, Start: base}

		prev := writeTestHook
		writeTestHook = func(stage, rel string) error {
			if stage == "before-rename" && rel == "z.txt" {
				return errors.New("injected disk error")
			}
			return nil
		}
		defer func() { writeTestHook = prev }()

		applied, err := s.Pull(ctx, w3, base, child3.Commit)
		var pwe *PartialWriteError
		if !errors.As(err, &pwe) {
			t.Fatalf("expected *PartialWriteError, got %T: %v", err, err)
		}
		if len(applied.Paths) != 0 {
			t.Fatalf("failed Pull returned non-empty Applied: %+v", applied)
		}
		if want := []string{"a.txt", "c.txt"}; !slices.Equal(pwe.Paths, want) {
			t.Fatalf("PartialWriteError.Paths = %v, want %v", pwe.Paths, want)
		}
		// Ensure private stage directory was cleaned up even on mid-write failure.
		ents, _ := os.ReadDir(ws3)
		for _, e := range ents {
			if len(e.Name()) > 12 && e.Name()[:13] == ".swarm-stage-" {
				t.Fatalf("leftover stage dir %q", e.Name())
			}
		}
	})

	t.Run("failure before first mutation is not a PartialWriteError", func(t *testing.T) {
		ws4 := checkout(t, s, base, false)
		child4 := task(t, s, base, edit(t, map[string]string{"a.txt": "new\n"}))
		w4 := Workspace{Dir: ws4, Start: base}
		prev := writeTestHook
		writeTestHook = func(stage, rel string) error {
			if stage == "before-write" {
				return errors.New("injected pre-write failure")
			}
			return nil
		}
		defer func() { writeTestHook = prev }()

		_, err := s.Pull(ctx, w4, base, child4.Commit)
		if err == nil {
			t.Fatal("expected error")
		}
		var pwe *PartialWriteError
		if errors.As(err, &pwe) {
			t.Fatalf("unexpected PartialWriteError before any mutation: %v", pwe)
		}
	})
}
