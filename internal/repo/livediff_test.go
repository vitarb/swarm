package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveDiffReadOnlyAndBounded(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	src := t.TempDir()
	for name, body := range map[string]string{
		".gitignore": "*.tmp\n",
		"a.txt":      "line1\n",
		"del.txt":    "bye\n",
	} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"add", "."},
		{"commit", "-m", "init"},
	} {
		if err := (gitCmd{chdir: src, args: args}).run(ctx); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	base, err := st.SnapshotCheckout(ctx, src, nil)
	if err != nil {
		t.Fatal(err)
	}

	work := t.TempDir()
	if err := st.Checkout(ctx, base.Commit, work, CheckoutOptions{LocalGit: true}); err != nil {
		t.Fatal(err)
	}
	ws := Workspace{Dir: work, Start: base.Commit}

	// Clean workspace produces empty diff.
	diff, trunc, total, err := st.LiveDiff(ctx, ws, base.Commit, 0)
	if err != nil {
		t.Fatalf("clean LiveDiff: %v", err)
	}
	if diff != "" || trunc || total != 0 {
		t.Fatalf("clean LiveDiff = (%q, %v, %d), want empty", diff, trunc, total)
	}

	// Mutate workspace: modify, delete, add untracked, add ignored.
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(work, "del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte("hello-new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "scratch.tmp"), []byte("ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	diff, trunc, total, err = st.LiveDiff(ctx, ws, base.Commit, 0)
	if err != nil {
		t.Fatalf("dirty LiveDiff: %v", err)
	}
	if trunc || total != int64(len(diff)) {
		t.Fatalf("unbounded LiveDiff trunc=%v total=%d len=%d", trunc, total, len(diff))
	}
	for _, want := range []string{"+line2", "new.txt", "+hello-new", "del.txt"} {
		if !strings.Contains(diff, want) {
			t.Errorf("LiveDiff missing %q:\n%s", want, diff)
		}
	}
	if strings.Contains(diff, "scratch.tmp") {
		t.Errorf("LiveDiff leaked ignored file:\n%s", diff)
	}

	// Bounded maxBytes truncates cleanly while reporting full totalBytes.
	short, trunc, shortTotal, err := st.LiveDiff(ctx, ws, base.Commit, 64)
	if err != nil {
		t.Fatalf("bounded LiveDiff: %v", err)
	}
	if !trunc || len(short) != 64 || shortTotal != total {
		t.Fatalf("bounded LiveDiff = (len=%d, trunc=%v, total=%d), want (64, true, %d)", len(short), trunc, shortTotal, total)
	}

	// Verify zero leftover scratch refs in the object store.
	refs, err := st.git("for-each-ref", "--format=%(refname)", tmpPrefix).output(ctx)
	if err != nil {
		t.Fatalf("for-each-ref: %v", err)
	}
	if strings.TrimSpace(string(refs)) != "" {
		t.Fatalf("LiveDiff left temporary refs behind: %q", string(refs))
	}
}
