package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/install"
)

// Use a disposable client-only machine. Uninstall must never probe or stop
// the developer's server, even when an installed executable is present.
func managedMachine(t *testing.T) (*machine, *cli, string) {
	t.Helper()
	m := newMachine(t, t.TempDir())
	c := &cli{cwd: m.home, env: m.env, stdout: io.Discard, stderr: io.Discard}
	m.file(m.conf(), "[client]\nserver = \"https://hub.invalid\"\n")
	src := filepath.Join(m.home, "staged-release")
	m.file(src, "release-contents")
	oldBin, oldRun := installBinary, installRun
	t.Cleanup(func() { installBinary, installRun = oldBin, oldRun })
	installBinary = func() (string, error) { return userBinary(c), nil }
	installRun = func(_ context.Context, cmd install.Cmd) ([]byte, error) {
		t.Fatalf("unexpected vendor command %q", cmd.Path)
		return nil, nil
	}
	return m, c, src
}

func placeRelease(t *testing.T, c *cli, src string) *installReceipt {
	t.Helper()
	unlock, err := lockInstallation(c)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if other, err := lockInstallation(c); err == nil {
		other()
		t.Fatal("permitted parallel installers")
	}
	r, err := placeBinary(c, src, false)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestManagedPlacement(t *testing.T) {
	m, c, src := managedMachine(t)
	preview, err := placeBinary(c, src, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Dir(userBinary(c)), receiptPath(c)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("preview created %s: %v", path, err)
		}
	}
	r := placeRelease(t, c, src)
	if r.Binary != preview.Binary || r.SHA256 != preview.SHA256 || r.SHA256 != hashFileSHA256(src) || r.Version != version {
		t.Fatalf("unexpected receipt %+v, preview %+v", r, preview)
	}
	for path, mode := range map[string]os.FileMode{r.Binary: 0755, receiptPath(c): 0600} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("wrong permissions on %s: %v %v", path, info, err)
		}
	}
	before, _ := os.Stat(r.Binary)
	placeRelease(t, c, src)
	if after, err := os.Stat(r.Binary); err != nil || !os.SameFile(before, after) {
		t.Fatalf("reinstall replaced same release: %v", err)
	}
	m.file(src, "different release")
	if _, err := placeBinary(c, src, false); err == nil || !strings.Contains(err.Error(), "upgrade") {
		t.Fatalf("bootstrap silently upgraded existing release: %v", err)
	}
	if _, err := managedReceipt(c); err != nil {
		t.Fatal(err)
	}
}

func TestManagedPlacementConflicts(t *testing.T) {
	for _, kind := range []string{"file", "symlink", "linked bin dir", "worker node", "invalid receipt", "linked receipt"} {
		t.Run(kind, func(t *testing.T) {
			m, c, src := managedMachine(t)
			dst := userBinary(c)
			unlock, err := lockInstallation(c)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			switch kind {
			case "file":
				m.file(dst, "already here")
			case "symlink":
				if err := os.Symlink(src, dst); err != nil {
					t.Fatal(err)
				}
			case "linked bin dir":
				if err := os.Remove(filepath.Dir(dst)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(t.TempDir(), filepath.Dir(dst)); err != nil {
					t.Fatal(err)
				}
			case "worker node":
				m.file(m.nodeToken(), "enrolled")
			case "invalid receipt":
				m.file(receiptPath(c), "{}")
			case "linked receipt":
				m.file(m.token(), "token")
				if err := os.Symlink(m.token(), receiptPath(c)); err != nil {
					t.Fatal(err)
				}
			}
			for _, dry := range []bool{true, false} {
				if _, err := placeBinary(c, src, dry); err == nil {
					t.Fatalf("accepted %s, dry=%v", kind, dry)
				}
			}
			if m.read(src) != "release-contents" || kind == "file" && m.read(dst) != "already here" {
				t.Fatal("modified existing installation")
			}
		})
	}
}

func TestManagedModifiedExecutable(t *testing.T) {
	m, c, src := managedMachine(t)
	r := placeRelease(t, c, src)
	m.file(r.Binary, "user replacement")
	if _, err := placeBinary(c, src, false); err == nil {
		t.Fatal("overwrote user executable")
	}
	if code, out := m.sh("uninstall", "--all"); code == 0 || !strings.Contains(out, "changed") {
		t.Fatalf("uninstall accepted modified executable: %d %s", code, out)
	}
	if m.read(r.Binary) != "user replacement" || m.read(receiptPath(c)) == "" {
		t.Fatal("deleted user executable or receipt")
	}
}

func TestManagedUninstall(t *testing.T) {
	m, c, src := managedMachine(t)
	r := placeRelease(t, c, src)
	r.Profile = filepath.Join(m.home, ".bashrc")
	m.file(r.Profile, "# mine\n")
	if err := addPath(r.Profile); err != nil {
		t.Fatal(err)
	}
	r.Harnesses = map[string]bool{"codex": true}
	if err := r.save(c); err != nil {
		t.Fatal(err)
	}
	userConfig := filepath.Join(m.home, ".codex", "config.toml")
	const userText = "# user preference\nmodel = 'user-model'\n"
	m.file(userConfig, userText)
	for name, binary := range map[string]string{"codex": r.Binary, "pi": filepath.Join(m.home, "other", "swarm")} {
		o := integrationOptions(c, binary)
		o.Only = []string{name}
		if !install.Install(t.Context(), o) {
			t.Fatalf("%s install failed", name)
		}
	}
	skill := filepath.Join(m.home, ".codex/skills/swarm/SKILL.md")
	other := filepath.Join(m.home, ".pi/agent/mcp.json")
	if m.read(other) == "" {
		t.Fatalf("missing unrelated integration %s", other)
	}
	history := filepath.Join(filepath.Dir(m.token()), "events")
	m.file(history, "history")
	m.file(m.token(), "operator")
	preserved := map[string]string{
		other: m.read(other), m.conf(): m.read(m.conf()),
		m.token(): "operator", history: "history", userConfig: userText,
	}
	if code, out := m.sh("uninstall", "--all", "--dry-run"); code != 0 || !strings.Contains(out, r.Binary) || !strings.Contains(out, r.Profile) {
		t.Fatalf("preview: %d %s", code, out)
	}
	if !strings.Contains(m.read(r.Profile), pathMarker) || !exists(skill) || !exists(r.Binary) || !exists(receiptPath(c)) {
		t.Fatal("uninstall preview changed managed files")
	}
	if code, out := m.sh("uninstall", "--all"); code != 0 {
		t.Fatalf("uninstall: %d %s", code, out)
	}
	if m.read(r.Profile) != "# mine\n" {
		t.Fatal("profile was not restored")
	}
	for _, path := range []string{r.Binary, receiptPath(c), skill} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expected removal of %s, got %v", path, err)
		}
	}
	for path, want := range preserved {
		if m.read(path) != want {
			t.Errorf("changed unrelated file %s", path)
		}
	}
}

// The lower-level install commands can change preferences between setup
// and upgrade. An old receipt must not resurrect an integration or hook.
func TestManagedIntegrationChanges(t *testing.T) {
	m, c, src := managedMachine(t)
	r := placeRelease(t, c, src)
	root := filepath.Join(m.home, "codex-profile")
	m.vars["CODEX_HOME"] = root
	check := func(wantInstalled, wantHooks bool, cmd ...string) {
		t.Helper()
		if code, out := m.sh(cmd...); code != 0 {
			t.Fatalf("%v: %d %s", cmd, code, out)
		}
		cur, err := managedReceipt(c)
		if err != nil {
			t.Fatal(err)
		}
		hooks, installed := cur.Harnesses["codex"]
		wantRoot := ""
		if wantInstalled {
			wantRoot = root
		}
		if installed != wantInstalled || hooks != wantHooks || cur.Roots["codex"] != wantRoot {
			t.Fatalf("receipt after %v: %+v", cmd, cur)
		}
	}
	check(true, true, "install", "--harness", "codex")
	check(true, true, "uninstall", "--dry-run", "--harness", "codex")
	check(false, false, "uninstall", "--harness", "codex")
	check(true, false, "install", "--harness", "codex", "--no-hooks")

	before := m.read(receiptPath(c))
	m.vars["CODEX_HOME"] = filepath.Join(m.home, "other-profile")
	stage := filepath.Join(m.home, "new")
	m.file(stage, "different release")
	err := replaceManaged(c, stage, "v0.3.0", func(*cli, string) (func() error, error) {
		t.Fatal("restarted despite mismatched profile")
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), root) {
		t.Fatalf("expected original profile in refusal, got %v", err)
	}
	if exists(m.env("CODEX_HOME")) || m.read(r.Binary) != m.read(src) || m.read(receiptPath(c)) != before {
		t.Fatal("modified files after changing CODEX_HOME")
	}
}

func TestManagedClaudeRegistrationLocation(t *testing.T) {
	m, c, src := managedMachine(t)
	r := placeRelease(t, c, src)
	global := filepath.Join(m.home, ".claude.json")
	m.file(global, `{"mcpServers":{"swarm":{"type":"stdio","command":"`+r.Binary+`","args":["mcp","--lead-harness","claude"]}}}`)
	o := integrationOptions(c, r.Binary)
	o.Only = []string{"claude"}
	if err := r.record(c, o, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Harnesses["claude"]; !ok {
		t.Fatal("missing Claude registration")
	}
	// Same skill directory, different MCP configuration location.
	m.vars["CLAUDE_CONFIG_DIR"] = filepath.Join(m.home, ".claude")
	if code, out := m.sh("uninstall", "--all"); code == 0 || !strings.Contains(out, "profile changed") || !exists(r.Binary) {
		t.Fatalf("lost the executable behind %s: %d %s", global, code, out)
	}
}
