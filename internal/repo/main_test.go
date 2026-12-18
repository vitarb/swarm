package repo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// TestMain gives every test a temporary HOME and a git environment that
// never reads the real user's or system's config.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "repo-test-home-")
	if err != nil {
		panic(err)
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "XDG_") {
			os.Unsetenv(k)
		}
	}
	for k, v := range map[string]string{
		"HOME":                home,
		"XDG_CONFIG_HOME":     filepath.Join(home, ".config"),
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_AUTHOR_NAME":     "corpus",
		"GIT_AUTHOR_EMAIL":    "corpus@local",
		"GIT_AUTHOR_DATE":     "@1000000000 +0000",
		"GIT_COMMITTER_NAME":  "corpus",
		"GIT_COMMITTER_EMAIL": "corpus@local",
		"GIT_COMMITTER_DATE":  "@1000000000 +0000",
	} {
		os.Setenv(k, v)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// corpusOp is one step of testdata/corpus.json.
type corpusOp struct {
	Op     string   `json:"op"`
	Path   string   `json:"path"`
	Text   *string  `json:"text"`
	B64    string   `json:"b64"`
	Exec   bool     `json:"exec"`
	Target string   `json:"target"`
	From   string   `json:"from"`
	To     string   `json:"to"`
	Args   []string `json:"args"`
}

type corpusFile struct {
	Repo  []corpusOp            `json:"repo"`
	Edits map[string][]corpusOp `json:"edits"`
}

func loadCorpus(t *testing.T) corpusFile {
	t.Helper()
	var c corpusFile
	readJSON(t, "testdata/corpus.json", &c)
	return c
}

func readJSON(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// applyOps interprets corpus operations in root, exactly as they were applied
// when testdata/golden.json was recorded.
func applyOps(t *testing.T, root string, ops []corpusOp) {
	t.Helper()
	for _, op := range ops {
		if err := applyOp(root, op); err != nil {
			t.Fatalf("op %+v: %v", op, err)
		}
	}
}

func applyOp(root string, op corpusOp) error {
	p := filepath.Join(root, op.Path)
	switch op.Op {
	case "git":
		return testGit(root, op.Args...)
	case "rename":
		to := filepath.Join(root, op.To)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		return os.Rename(filepath.Join(root, op.From), to)
	case "write":
		data := []byte{}
		if op.Text != nil {
			data = []byte(*op.Text)
		} else {
			var err error
			if data, err = base64.StdEncoding.DecodeString(op.B64); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return err
		}
		return os.Chmod(p, execPerm(op.Exec))
	case "symlink":
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.Symlink(op.Target, p)
	case "remove":
		return os.RemoveAll(p)
	case "chmod":
		return os.Chmod(p, execPerm(op.Exec))
	}
	return fmt.Errorf("unknown op %q", op.Op)
}

func execPerm(x bool) os.FileMode {
	if x {
		return 0o755
	}
	return 0o644
}

// testGit runs git in dir with the test environment (not the package's).
func testGit(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v: %v: %s", args, err, out)
	}
	return nil
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if err := testGit(dir, args...); err != nil {
		t.Fatal(err)
	}
}

// buildCorpus materializes the shared corpus as a user checkout.
func buildCorpus(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	applyOps(t, src, loadCorpus(t).Repo)
	return src
}

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "store.git"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func snapshotCheckout(t *testing.T, s *Store, dir string, parents ...model.GitHash) Snapshot {
	t.Helper()
	snap, err := s.SnapshotCheckout(context.Background(), dir, nil, parents...)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func checkout(t *testing.T, s *Store, commit model.GitHash, localGit bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws")
	if err := s.Checkout(context.Background(), commit, dir, CheckoutOptions{LocalGit: localGit}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func result(t *testing.T, s *Store, ws Workspace) (model.Patch, []byte) {
	t.Helper()
	var buf bytes.Buffer
	p, _, err := s.Result(context.Background(), ws, ws.Start, &buf)
	if err != nil {
		t.Fatal(err)
	}
	return p, buf.Bytes()
}

// transfer moves want from one store to another the way two machines do:
// the receiver's Has picks the haves out of the sender's ancestry.
func transfer(t *testing.T, from, to *Store, want model.GitHash) int {
	t.Helper()
	ctx := context.Background()
	candidates, err := from.Ancestry(ctx, want, 64)
	if err != nil {
		t.Fatal(err)
	}
	have, err := to.Has(ctx, candidates...)
	if err != nil {
		t.Fatal(err)
	}
	if len(have) > 0 && have[0] == want {
		return 0
	}
	var buf bytes.Buffer
	if err := from.WriteBundle(ctx, &buf, want, have...); err != nil {
		t.Fatal(err)
	}
	n := buf.Len()
	tips, err := to.ReadBundle(ctx, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(tips) != 1 || tips[0] != want {
		t.Fatalf("bundle tips %v, want %s", tips, want)
	}
	return n
}

// writeFiles creates files (path -> content) under root.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
