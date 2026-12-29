package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

// Re-enter the real CLI for the installer's stdio MCP probe without another
// build. The staged executable below forwards its arguments after "--".
func TestSetupCLIMCPChild(t *testing.T) {
	if len(os.Args) > 3 && os.Args[2] == "--" && os.Args[3] == "mcp" {
		os.Args = os.Args[2:]
		main()
	}
}

func TestSetupCLI(t *testing.T) {
	m, c, src := managedMachine(t)
	// A client-only installation with a ready worker needs neither an
	// authenticated assistant nor systemd, cgroups or a running user daemon.
	url, token := testServer(t)
	client, err := api.New(url, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Register(t.Context(), "worker", api.NodeInfo{
		Protocol: api.ProtocolVersion, Epoch: 1, CPU: 4, MemoryMiB: 8192,
		Harnesses: map[string]api.HarnessStatus{"codex": {Installed: true, Ready: true}},
	}); err != nil {
		t.Fatal(err)
	}
	m.file(m.conf(), fmt.Sprintf("[client]\nserver = %q\n[server]\nnode = false\n", url))
	m.file(m.token(), token)
	m.vars["SHELL"] = "/bin/bash"
	profile := filepath.Join(m.home, ".bashrc")
	m.file(profile, "# user profile\n")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for file, script := range map[string]string{
		src:                                   "exec /usr/bin/env -i HOME=" + shellQuote(m.home) + " " + shellQuote(exe) + ` -test.run=^TestSetupCLIMCPChild$ -- "$@"`,
		filepath.Join(m.env("PATH"), "git"):   `[ "$1" = --version ] && echo 'git version 2.50.0'`,
		filepath.Join(m.env("PATH"), "codex"): "exit 1",
	} {
		m.file(file, "#!/bin/sh\n"+script+"\n")
		if err := os.Chmod(file, 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", m.env("PATH"))
	installBinary = func() (string, error) { return src, nil }
	runJSON := func(want int, flags ...string) setupReport {
		t.Helper()
		code, body := m.sh(append([]string{"setup", "--json"}, flags...)...)
		var report setupReport
		if err := json.Unmarshal([]byte(body), &report); err != nil || code != want {
			t.Fatalf("setup %v: exit %d, want %d: %s", flags, code, want, body)
		}
		return report
	}

	// Non-terminal callers must opt in to writes, and --dry-run must win
	// even when a script always supplies --yes.
	if code, text := m.sh("setup", "--install-binary"); code != exitError || !strings.Contains(text, "--yes") || !strings.Contains(text, "--dry-run") {
		t.Fatalf("noninteractive setup (%d): %s", code, text)
	}
	report := runJSON(exitOK, "--install-binary", "--yes", "--dry-run")
	if !report.DryRun || report.Readiness != "preview" || report.MCP || !slices.Equal(report.Selected, []string{"codex"}) {
		t.Fatalf("unexpected preview: %+v", report)
	}
	for _, path := range []string{userBinary(c), receiptPath(c), filepath.Join(m.home, ".codex")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("setup wrote %s before consent: %v", path, err)
		}
	}

	first := runJSON(exitOK, "--install-binary", "--yes", "--no-hooks")
	installBinary = func() (string, error) { return userBinary(c), nil }
	second := runJSON(exitOK, "--yes")
	for pass, result := range []setupReport{first, second} {
		if result.Readiness != "ready" || !result.MCP || result.Binary != userBinary(c) || !slices.Equal(result.Selected, []string{"codex"}) {
			t.Fatalf("setup pass %d: %+v", pass, result)
		}
		if strings.Contains(strings.Join(result.Next, "\n"), "/hooks") {
			t.Errorf("setup pass %d prompted for a disabled hook: %v", pass, result.Next)
		}
	}
	r, err := managedReceipt(c)
	if err != nil {
		t.Fatal(err)
	}
	if hooks, ok := r.Harnesses["codex"]; !ok || hooks || exists(filepath.Join(m.home, ".codex/hooks.json")) {
		t.Errorf("setup --yes lost --no-hooks preference: %+v", r.Harnesses)
	}
	if m.read(profile) != "# user profile\n" {
		t.Error("setup --yes edited the shell profile")
	}
	path := filepath.Join(m.home, ".codex/config.toml")
	if !strings.Contains(m.read(path), userBinary(c)) || m.read(filepath.Join(m.home, ".codex/skills/swarm/SKILL.md")) == "" {
		t.Fatal("missing Codex registration or skill")
	}

	// A working MCP server and one connected assistant must not mask a
	// second, explicitly requested CLI that is missing from PATH.
	partial := runJSON(exitError, "--yes", "--harness", "codex,pi")
	steps := strings.Join(partial.Next, "\n")
	if !partial.MCP || partial.Readiness != "action_required" || !strings.Contains(steps, "pi CLI not found") || !strings.Contains(steps, "Restart codex to") {
		t.Fatalf("missing assistant: %+v", partial)
	}

	custom := "[mcp_servers.swarm]\ncommand = 'my-wrapper'\n"
	m.file(path, custom)
	blocked := runJSON(exitError, "--yes", "--harness", "codex")
	if blocked.MCP || blocked.Readiness == "ready" || blocked.Error == "" || m.read(path) != custom {
		t.Fatalf("setup failed to respect custom registration: %+v", blocked)
	}
}
