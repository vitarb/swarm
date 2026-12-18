package harness

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as the fake harness CLI so tests can run it as a real
// process (exit codes, signals).
func TestMain(m *testing.M) {
	if os.Getenv("SWARM_FAKE_HARNESS_CHILD") == "1" {
		os.Exit(RunFake(os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// testEnv is a fake host: its own HOME, PATH, XDG directories. Nothing in
// it points at the real environment.
type testEnv struct {
	t    *testing.T
	vars map[string]string
	home string
	bin  string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	root := t.TempDir()
	// Unix socket paths are limited to 108 bytes; keep the runtime dir short.
	rt, err := os.MkdirTemp("", "hrt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(rt) })
	e := &testEnv{t: t, home: filepath.Join(root, "home"), bin: filepath.Join(root, "bin")}
	mkdir(t, e.home)
	mkdir(t, e.bin)
	e.vars = map[string]string{
		"HOME":            e.home,
		"PATH":            e.bin,
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
		"XDG_RUNTIME_DIR": rt,
		"USER":            "tester",
	}
	return e
}

func (e *testEnv) getenv(k string) string { return e.vars[k] }

// request makes an attempt with its own home, directory and prompt file.
func (e *testEnv) request(model, effort string, timeout time.Duration) Request {
	e.t.Helper()
	dir := filepath.Join(e.t.TempDir(), "attempt")
	mkdir(e.t, filepath.Join(dir, "home"))
	prompt := filepath.Join(dir, "prompt")
	writeFile(e.t, prompt, "do the thing\n", 0o600)
	return Request{
		Model: model, Effort: effort, Timeout: timeout,
		Home: filepath.Join(dir, "home"), Dir: dir, Prompt: prompt,
		Getenv: e.getenv,
	}
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p, content string, mode os.FileMode) {
	t.Helper()
	mkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func writeJSON(t *testing.T, p string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, string(b), 0o600)
}

// elf writes a dummy executable that starts with the ELF magic.
func elf(t *testing.T, p string) {
	t.Helper()
	writeFile(t, p, "\x7fELF-not-really", 0o755)
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	mkdir(t, filepath.Dir(link))
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, p string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func assertMode(t *testing.T, p string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != want {
		t.Errorf("%s mode = %o, want %o", p, st.Mode().Perm(), want)
	}
}

// fakeJWT is an unsigned token with an exp claim.
func fakeJWT(exp time.Time) string {
	claims, _ := json.Marshal(map[string]any{"exp": exp.Unix(), "sub": "fake-user"})
	return "fakeheader." + base64.RawURLEncoding.EncodeToString(claims) + ".fakesig"
}

// after returns the argument following flag, or "" when absent.
func after(argv []string, flag string) string {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func has(argv []string, s string) bool { return contains(argv, s) }

func mustErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want an error containing %q, got nil", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not contain %q", err, p)
		}
	}
}

func roughly(t *testing.T, got, want time.Duration) {
	t.Helper()
	if d := got - want; d < -5*time.Second || d > 5*time.Second {
		t.Errorf("duration = %s, want about %s", got, want)
	}
}

func TestClampToLogin(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name      string
		expires   time.Time
		requested time.Duration
		want      time.Duration
		warn      bool
		err       bool
	}{
		{"plenty", now.Add(2 * time.Hour), time.Hour, time.Hour, false, false},
		{"clamped", now.Add(10 * time.Minute), 30 * time.Minute, 9 * time.Minute, true, false},
		{"no budget", now.Add(10 * time.Minute), 0, 9 * time.Minute, false, false},
		{"too short", now.Add(90 * time.Second), 30 * time.Minute, 0, false, true},
		{"just over floor", now.Add(185 * time.Second), time.Hour, 125 * time.Second, true, false},
		{"expired", now.Add(-time.Hour), time.Hour, 0, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, warn, err := clampToLogin(c.expires, c.requested, "Test", "run `test`")
			if c.err {
				mustErr(t, err, "Test login expires in", "run `test`")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			roughly(t, got, c.want)
			if (warn != "") != c.warn {
				t.Errorf("warning = %q, want present=%v", warn, c.warn)
			}
		})
	}
}

func TestGet(t *testing.T) {
	for _, n := range Names {
		a, ok := Get(n, nil)
		if !ok || a.Name() != n || a.Driver().Name() != n {
			t.Errorf("Get(%q) = %v, %v", n, a, ok)
		}
	}
	if _, ok := Get("fake", nil); ok {
		t.Error("fake offered without SWARM_FAKE_HARNESS")
	}
	if _, ok := Get("fake", func(string) string { return "" }); ok {
		t.Error("fake offered with SWARM_FAKE_HARNESS unset")
	}
	a, ok := Get("fake", func(k string) string { return map[string]string{"SWARM_FAKE_HARNESS": "1"}[k] })
	if !ok || a.Driver().Name() != "claude" {
		t.Errorf("Get(fake) = %v, %v", a, ok)
	}
	if _, ok := Get("nope", nil); ok {
		t.Error("unknown harness offered")
	}
}

func TestPlanJSON(t *testing.T) {
	p := Plan{
		Argv: []string{"/opt/x", "--flag"}, Env: map[string]string{"A": "1"},
		Binds: []Bind{{Source: "/h", Target: "/opt/x"}, {Source: "/s", Target: "/run/s", Writable: true}},
		Stdin: "/a/stdin", Secrets: []string{"fake-secret"}, Timeout: 90 * time.Second, Warnings: []string{"w"},
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var back Plan
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	b2, _ := json.Marshal(back)
	if string(b) != string(b2) {
		t.Errorf("round trip changed the plan:\n%s\n%s", b, b2)
	}
}

func TestReadLoginMessages(t *testing.T) {
	dir := t.TempDir()
	_, err := readLogin(filepath.Join(dir, "missing.json"), "Thing", "thing")
	mustErr(t, err, "sign in with the official thing CLI")
	writeFile(t, filepath.Join(dir, "bad.json"), "{not json", 0o644)
	_, err = readLogin(filepath.Join(dir, "bad.json"), "Thing", "thing")
	mustErr(t, err, "not valid JSON")
	writeFile(t, filepath.Join(dir, "list.json"), "[1]", 0o644)
	_, err = readLogin(filepath.Join(dir, "list.json"), "Thing", "thing")
	mustErr(t, err, "JSON object")
	// Broad permissions are no longer refused: this is not a security boundary.
	writeFile(t, filepath.Join(dir, "ok.json"), `{"a":1}`, 0o644)
	if _, err := readLogin(filepath.Join(dir, "ok.json"), "Thing", "thing"); err != nil {
		t.Fatal(err)
	}
}

func TestFindBinaryLocalBin(t *testing.T) {
	e := newTestEnv(t)
	elf(t, filepath.Join(e.home, ".local", "bin", "tool"))
	p, err := findBinary("tool", e.getenv)
	if err != nil || p != filepath.Join(e.home, ".local", "bin", "tool") {
		t.Fatalf("findBinary = %q, %v", p, err)
	}
	_, err = findBinary("absent", e.getenv)
	mustErr(t, err, "install the official absent CLI")
}
