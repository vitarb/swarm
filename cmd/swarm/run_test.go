package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("swarm.toml", "[policy]\nmax_tasks = 7\n")
	write("sub/dir/.keep", "")
	write("bad/swarm.toml", "[server]\nlisten = \"0.0.0.0:1\"\n")
	home := t.TempDir()
	env := func(k string) string { return map[string]string{"HOME": home}[k] }

	tests := []struct {
		name     string
		args     []string
		cwd      string
		code     int
		stdout   string // substring; "" = no check
		stderr   string
		noStdout bool
	}{
		{name: "no args", args: nil, code: 2, stderr: "usage:", noStdout: true},
		{name: "help", args: []string{"help"}, code: 0, stdout: "config show"},
		{name: "unknown", args: []string{"frobnicate"}, code: 2, stderr: "unknown command \"frobnicate\"; `swarm help` lists the commands\n", noStdout: true},
		{name: "group alone", args: []string{"config"}, code: 0, stdout: "config show"},
		{name: "unknown sub", args: []string{"config", "nope"}, code: 2, stderr: "config check", noStdout: true},
		{name: "version", args: []string{"version"}, code: 0, stdout: "swarm dev"},
		{name: "--version", args: []string{"--version"}, code: 0, stdout: "swarm dev"},
		{name: "-v", args: []string{"-v"}, code: 0, stdout: "swarm dev"},
		{name: "help CMD", args: []string{"help", "spawn"}, code: 0, stderr: "swarm spawn: start an agent"},
		{name: "CMD -h", args: []string{"spawn", "-h"}, code: 0, stderr: "swarm spawn: start an agent"},
		{name: "inspect -h lists the views", args: []string{"inspect", "-h"}, code: 0, stderr: "views: status, prompt, diff, result, log, checks, files, history, handoff"},
		{name: "events -h names RUN", args: []string{"events", "-h"}, code: 0, stderr: "events RUN"},
		{name: "top -h explains navigation", args: []string{"top", "-h"}, code: 0, stderr: "Enter opens a run or agent. Esc goes back."},
		{name: "top -h explains fleet", args: []string{"top", "-h"}, code: 0, stderr: "Press f for Fleet in Runs or for the hosts working on an active run."},
		{name: "top interval", args: []string{"top", "--interval", "0s"}, code: 2, stderr: "--interval must be positive, got 0s", noStdout: true},
		{name: "version extra arg", args: []string{"version", "x"}, code: 2, stderr: "unexpected argument"},
		{name: "show discovers project", args: []string{"config", "show", "--origin"}, cwd: "sub/dir", code: 0,
			stdout: "# project: " + filepath.Join(repo, "swarm.toml")},
		{name: "show --set", args: []string{"config", "show", "--set", "policy.max_depth=3", "--set", "defaults.harness=pi"},
			code: 0, stdout: `harness = "pi"`},
		{name: "show --project relative", args: []string{"config", "show", "--project", "sub"}, cwd: "", code: 0, stdout: "max_tasks = 64"},
		{name: "show bad flag", args: []string{"config", "show", "--nope"}, code: 2, stderr: "flag provided but not defined"},
		{name: "show bad set", args: []string{"config", "show", "--set", "node.max_tasks=1"}, code: 1, stderr: "machine configuration"},
		{name: "check ok", args: []string{"config", "check"}, code: 0, stdout: "ok"},
		{name: "check bad project", args: []string{"config", "check", "--project", "bad"}, code: 1, stderr: "server.listen", noStdout: true},
		{name: "check positional", args: []string{"config", "check", "x"}, code: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tt.args, &stdout, &stderr, env, filepath.Join(repo, tt.cwd))
			if code != tt.code {
				t.Errorf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tt.code, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), tt.stdout) {
				t.Errorf("stdout lacks %q:\n%s", tt.stdout, stdout.String())
			}
			if !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stderr lacks %q:\n%s", tt.stderr, stderr.String())
			}
			if tt.noStdout && stdout.Len() > 0 {
				t.Errorf("unexpected stdout:\n%s", stdout.String())
			}
		})
	}
}
