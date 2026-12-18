package repo

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// treeFiles returns path -> "mode content" for every blob of a commit or tree.
func treeFiles(t *testing.T, s *Store, treeish model.GitHash) map[string]string {
	t.Helper()
	ctx := context.Background()
	ents, err := s.listTree(ctx, string(treeish))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range ents {
		out, err := s.git("cat-file", "blob", e.oid).output(ctx)
		if err != nil {
			t.Fatal(err)
		}
		files[e.path] = e.mode + " " + string(out)
	}
	return files
}

func TestSnapshotCheckoutContent(t *testing.T) {
	s := openStore(t)
	src := buildCorpus(t)
	snap := snapshotCheckout(t, s, src)
	files := treeFiles(t, s, snap.Commit)

	want := map[string]string{
		"a.txt":                         "100644 alpha\nbeta on disk\ngamma\n", // disk wins over the index
		"win.crlf":                      "100644 line one\r\nline two\r\n",     // no eol conversion
		"mixed.txt":                     "100644 dos\r\nunix\n",
		"data.up":                       "100644 lower case stays lower\n", // clean filter not run
		"run.sh":                        "100755 #!/bin/sh\necho run\n",
		"empty":                         "100644 ",
		"staged.txt":                    "100644 staged, never committed\n",
		"untracked.txt":                 "100644 untracked\n",
		"forced.log":                    "100644 tracked although ignored\n",
		"sub/keep.log":                  "100644 re-included by nested .gitignore\n",
		"swap1/now-dir.txt":             "100644 swap1 is a directory now\n",
		"swap2":                         "100644 swap2 is a file now\n",
		"vendor/lib/code.c":             "100644 int main(void) { return 0; }\n",
		"link-file":                     "120000 a.txt",
		"link-dir":                      "120000 deep/a",
		"dangling":                      "120000 nowhere/file",
		"sub/up":                        "120000 ../a.txt",
		"new-link":                      "120000 b.txt",
		"日本語.txt":                       "100644 nihongo\n",
		"unicode/naïve café.txt":        "100644 unicode name\n",
		"dir with space/file name.txt":  "100644 spaces\n",
		"deep/a/b/c/d/e/f/g/h/leaf.txt": "100644 deep leaf\n",
	}
	for p, w := range want {
		if files[p] != w {
			t.Errorf("%s = %q, want %q", p, files[p], w)
		}
	}
	for _, p := range []string{"gone.txt", "debug.log", "build/out.o", "sub/local.tmp", "local-only",
		"abs-link", "sub/escape", "swap1", "swap2/inner.txt", "vendor/lib/.git/config"} {
		if _, ok := files[p]; ok {
			t.Errorf("%s must not be in the snapshot", p)
		}
	}
	if len(snap.Skipped) != 2 {
		t.Errorf("skipped %v, want abs-link and sub/escape", snap.Skipped)
	}
}

// TestSnapshotLeavesCheckoutAlone checks that the user's repository, index
// and config are byte-for-byte and mtime-for-mtime unchanged.
func TestSnapshotLeavesCheckoutAlone(t *testing.T) {
	src := buildCorpus(t)
	before := fingerprint(t, filepath.Join(src, ".git"))
	snapshotCheckout(t, openStore(t), src)
	if after := fingerprint(t, filepath.Join(src, ".git")); after != before {
		t.Fatal("snapshot modified the checkout's .git directory")
	}
}

func fingerprint(t *testing.T, root string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s %v %d %d\n", p, info.Mode(), info.Size(), info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			h.Write(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestSnapshotCheckoutRefusals(t *testing.T) {
	ctx := context.Background()
	newRepo := func(t *testing.T) string {
		dir := t.TempDir()
		mustGit(t, dir, "init", "-q")
		writeFiles(t, dir, map[string]string{"a.txt": "a\n"})
		return dir
	}
	cases := map[string]func(t *testing.T, dir string){
		"nested repository": func(t *testing.T, dir string) {
			inner := filepath.Join(dir, "inner")
			os.Mkdir(inner, 0o755)
			mustGit(t, inner, "init", "-q")
			writeFiles(t, inner, map[string]string{"x": "x\n"})
		},
		"submodule": func(t *testing.T, dir string) {
			mustGit(t, dir, "update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,sub")
		},
		"symlink into .git": func(t *testing.T, dir string) {
			os.Symlink(".git/config", filepath.Join(dir, "evil"))
		},
		"symlink loop": func(t *testing.T, dir string) {
			os.Symlink("l2", filepath.Join(dir, "l1"))
			os.Symlink("l1", filepath.Join(dir, "l2"))
		},
		"not the work tree root": func(t *testing.T, dir string) {
			os.Mkdir(filepath.Join(dir, "sub"), 0o755)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := newRepo(t)
			setup(t, dir)
			if name == "not the work tree root" {
				dir = filepath.Join(dir, "sub")
			}
			s := openStore(t)
			_, err := s.SnapshotCheckout(ctx, dir, nil)
			if err == nil {
				t.Fatal("snapshot succeeded")
			}
			t.Log(err)
		})
	}
}

func TestSnapshotCheckoutExcludes(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{"a.txt": "a\n", "node_modules/x/index.js": "x\n", "src/node_modules/y": "y\n"})
	s := openStore(t)
	snap, err := s.SnapshotCheckout(context.Background(), dir, []string{"node_modules/"})
	if err != nil {
		t.Fatal(err)
	}
	files := treeFiles(t, s, snap.Commit)
	if _, ok := files["node_modules/x/index.js"]; ok || len(files) != 2 {
		t.Fatalf("files %v: want a.txt and src/node_modules/y", keysOf(files))
	}
}

// TestSpecialFilesSkipped checks that sockets and FIFOs never fail a
// snapshot: they are left out and reported, in a workspace (ignored
// directory or not) and in a user's checkout.
func TestSpecialFilesSkipped(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{"a.txt": "a\n", "fifo": "tracked, then replaced\n", ".gitignore": "cache/\n"})
	mustGit(t, dir, "add", "-A")
	base := snapshotCheckout(t, s, dir)

	os.Remove(filepath.Join(dir, "fifo"))
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
		t.Skip(err)
	}
	snap, err := s.SnapshotCheckout(ctx, dir, nil)
	if err != nil || len(snap.Skipped) != 1 || !strings.Contains(snap.Skipped[0], `"fifo"`) {
		t.Fatalf("checkout: %v, skipped %v", err, snap.Skipped)
	}

	ws := checkout(t, s, base.Commit, false)
	syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o644)
	os.Mkdir(filepath.Join(ws, "cache"), 0o755)
	l, err := net.Listen("unix", filepath.Join(ws, "cache", "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p, skipped, err := s.Result(ctx, Workspace{Dir: ws, Start: base.Commit}, base.Commit, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 2 || p.Tree != base.Tree {
		t.Fatalf("skipped %v, tree %s (base %s)", skipped, p.Tree, base.Tree)
	}
}

// TestCheckoutListingUsesUserConfig checks that a user's own ignore
// settings (core.excludesFile in ~/.gitconfig and ~/.config/git/ignore)
// decide what a checkout snapshot holds, as `git status` would.
func TestCheckoutListingUsesUserConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	os.Unsetenv("GIT_CONFIG_GLOBAL") // read ~/.gitconfig, as git status does
	writeFiles(t, home, map[string]string{
		".gitconfig":         "[core]\n\texcludesFile = ~/global-ignore\n",
		"global-ignore":      "*.secret\n",
		".config/git/ignore": "*.xdg\n",
	})
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	writeFiles(t, dir, map[string]string{"a.txt": "a\n", "key.secret": "s\n", "x.xdg": "x\n"})
	s := openStore(t)
	// core.excludesFile replaces the default ~/.config/git/ignore, in git too.
	files := treeFiles(t, s, snapshotCheckout(t, s, dir).Commit)
	if _, ok := files["key.secret"]; ok || len(files) != 2 {
		t.Fatalf("with core.excludesFile: %v, want a.txt and x.xdg", keysOf(files))
	}
	os.Remove(filepath.Join(home, ".gitconfig"))
	files = treeFiles(t, s, snapshotCheckout(t, s, dir).Commit)
	if _, ok := files["x.xdg"]; ok || len(files) != 2 {
		t.Fatalf("with ~/.config/git/ignore: %v, want a.txt and key.secret", keysOf(files))
	}
}

// TestPulledPathsAreTracked checks that a file a pull brought in survives
// the next result even when the workspace's ignore rules match it.
func TestPulledPathsAreTracked(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	base := mergeBase(t, s)
	child := task(t, s, base, edit(t, map[string]string{"gen/out.gen": "generated by the child\n"}))

	ws := checkout(t, s, base, true)
	writeFiles(t, ws, map[string]string{".gitignore": "*.gen\n"})
	w := Workspace{Dir: ws, Start: base}
	if _, err := s.Pull(ctx, w, base, child.Commit); err != nil {
		t.Fatal(err)
	}
	if p, _ := result(t, s, w); treeFiles(t, s, p.Tree)["gen/out.gen"] != "" {
		t.Fatal("without Pulled the ignored file should be dropped (test premise)")
	}
	w.Pulled = []model.GitHash{child.Commit}
	p, _ := result(t, s, w)
	if got := treeFiles(t, s, p.Tree)["gen/out.gen"]; got != "100644 generated by the child\n" {
		t.Fatalf("gen/out.gen = %q", got)
	}
}

func keysOf[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestConcurrentResults captures several workspaces into one store at once,
// as a node does for parallel attempts.
func TestConcurrentResults(t *testing.T) {
	s := openStore(t)
	base := mergeBase(t, s)
	const n = 8
	dirs := make([]string, n)
	for i := range dirs {
		dirs[i] = checkout(t, s, base, false)
		writeFiles(t, dirs[i], map[string]string{"a.txt": fmt.Sprintf("worker %d\n", i)})
	}
	trees := make([]model.GitHash, n)
	errs := make(chan error, n)
	for i := range dirs {
		go func() {
			p, _, err := s.Result(context.Background(), Workspace{Dir: dirs[i], Start: base}, base, io.Discard)
			trees[i] = p.Tree
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for i := range dirs {
		if files := treeFiles(t, s, trees[i]); files["a.txt"] != fmt.Sprintf("100644 worker %d\n", i) {
			t.Errorf("worker %d: a.txt = %q", i, files["a.txt"])
		}
	}
}
