package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/install"
)

// TestInstallSmoke runs install and uninstall through the command table
// against a temporary home with an empty PATH, so no vendor CLI can run.
func TestInstallSmoke(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{".codex", ".pi/agent"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	vars := map[string]string{"HOME": home}
	env := func(k string) string { return vars[k] }
	oldBin, oldRun := installBinary, installRun
	t.Cleanup(func() { installBinary, installRun = oldBin, oldRun })
	installBinary = func() (string, error) { return "/opt/sw/bin/swarm", nil }
	installRun = func(_ context.Context, c install.Cmd) ([]byte, error) {
		t.Fatalf("ran %s", c.Path)
		return nil, nil
	}
	sh := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb, env, home)
		return code, out.String(), errb.String()
	}

	if code, _, stderr := sh("install", "--harness", "nope"); code != exitUsage || !strings.Contains(stderr, `unknown harness "nope"`) {
		t.Errorf("bad harness: %d %s", code, stderr)
	}
	code, out, stderr := sh("install")
	if code != exitOK || stderr != "" {
		t.Fatalf("install: %d\n%s%s", code, out, stderr)
	}
	for _, want := range []string{
		"claude   -       not found (pass --harness claude to set it up anyway)",
		"codex    mcp     registered swarm in ~/.codex/config.toml",
		"pi       skill   wrote ~/.pi/agent/skills/swarm/SKILL.md",
		"opencode -       not found (pass --harness opencode to set it up anyway)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("install output lacks %q:\n%s", want, out)
		}
	}
	if code, out, _ := sh("install"); code != exitOK || strings.Contains(out, "registered") || strings.Contains(out, "wrote") {
		t.Errorf("second install: %d\n%s", code, out)
	}
	if code, out, _ := sh("uninstall"); code != exitOK || !strings.Contains(out, "removed swarm from ~/.pi/agent/mcp.json") {
		t.Errorf("uninstall: %d\n%s", code, out)
	}
	for _, f := range []string{".codex/config.toml", ".pi/agent/mcp.json", ".pi/agent/skills/swarm"} {
		if _, err := os.Stat(filepath.Join(home, f)); !os.IsNotExist(err) {
			t.Errorf("%s left after uninstall", f)
		}
	}
}

func TestDisconnectOneKeepsSharedServiceAndLink(t *testing.T) {
	r := newJoinRig(t)
	m := newMachine(t, r.stubs)
	local := filepath.Join(m.home, ".local", "bin")
	m.vars["PATH"] += string(os.PathListSeparator) + local
	if code, out := m.sh("install", "--service", "--harness", "codex,pi"); code != 0 {
		t.Fatal(out)
	}
	r.takeCalls()
	if code, out := m.sh("uninstall", "--harness", "codex"); code != 0 {
		t.Fatal(out)
	}
	if calls := r.takeCalls(); len(calls) != 0 {
		t.Errorf("disconnect changed systemd: %q", calls)
	}
	if _, err := os.Readlink(filepath.Join(local, "swarm")); err != nil {
		t.Error(err)
	}
	if exists(filepath.Join(m.home, ".codex", "config.toml")) || !exists(filepath.Join(m.home, ".pi", "agent", "mcp.json")) {
		t.Error("incorrect registrations after disconnect")
	}
}

func TestEmptyHarnessNeverSelectsAll(t *testing.T) {
	m := newMachine(t, t.TempDir())
	m.file(m.conf(), "[client]\nserver = \"http://127.0.0.1:1\"\n")
	for _, cmd := range []string{"install", "uninstall", "setup"} {
		if code, out := m.sh(cmd, "--dry-run", "--harness", ""); code != exitUsage {
			t.Errorf("%s accepted an empty assistant selector (%d): %s", cmd, code, out)
		}
	}
}
