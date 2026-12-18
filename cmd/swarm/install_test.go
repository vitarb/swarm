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
