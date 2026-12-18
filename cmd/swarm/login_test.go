package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/runtime"
)

func TestLoginCommand(t *testing.T) {
	root := t.TempDir()
	vars := map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
		"XDG_RUNTIME_DIR": filepath.Join(root, "run"),
		"PATH":            filepath.Join(root, "bin"),
	}
	env := func(k string) string { return vars[k] }
	machine := filepath.Join(vars["XDG_CONFIG_HOME"], "swarm", "swarm.toml")
	if err := os.MkdirAll(filepath.Dir(machine), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(machine, []byte("[defaults.agy]\nmodel = \"gemini-3-pro\"\n[node.harness.agy]\nbinary = \"/opt/agy/agy\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []harness.AgyLoginOptions
	var fail error
	defer func(f func(context.Context, harness.AgyLoginOptions) error, term func() bool) {
		agyLogin, stdioIsTerminal = f, term
	}(agyLogin, stdioIsTerminal)
	agyLogin = func(_ context.Context, o harness.AgyLoginOptions) error {
		got = append(got, o)
		return fail
	}
	stdioIsTerminal = func() bool { return true }

	for _, tc := range []struct {
		args           []string
		code           int
		stdout, stderr string
		calls          int
	}{
		{[]string{"login"}, exitUsage, "", "missing arguments", 0},
		{[]string{"login", "claude"}, exitOK, "claude needs no swarm login: claude, codex and pi use the login you already have on this machine; only agy needs `swarm login agy`.", "", 0},
		{[]string{"login", "nope"}, exitUsage, "", `unknown harness "nope"`, 0},
		{[]string{"login", "agy", "extra"}, exitUsage, "", "unexpected argument", 0},
		{[]string{"login", "agy"}, exitOK, "", "", 1},
		{[]string{"login", "agy", "--force"}, exitOK, "", "", 1},
	} {
		got = nil
		var stdout, stderr bytes.Buffer
		code := run(tc.args, &stdout, &stderr, env, root)
		if code != tc.code || !strings.Contains(stdout.String(), tc.stdout) || !strings.Contains(stderr.String(), tc.stderr) || len(got) != tc.calls {
			t.Errorf("%q: exit %d, %d calls\nstdout: %s\nstderr: %s", tc.args, code, len(got), stdout.String(), stderr.String())
		}
		if len(got) == 1 {
			o := got[0]
			if o.Binary != "/opt/agy/agy" || o.Model != "gemini-3-pro" || !o.Terminal || o.Force != slices.Contains(tc.args, "--force") ||
				o.Out != &stdout || o.Sandboxed == nil || o.Getenv("XDG_STATE_HOME") != vars["XDG_STATE_HOME"] {
				t.Errorf("%q: options = %+v", tc.args, o)
			}
		}
	}

	fail = errors.New("the AgY sign-in did not complete")
	var stderr bytes.Buffer
	if code := run([]string{"login", "agy"}, &bytes.Buffer{}, &stderr, env, root); code != exitError || !strings.Contains(stderr.String(), "swarm: the AgY sign-in did not complete") {
		t.Errorf("failure: exit %d, stderr %q", code, stderr.String())
	}
}

func TestAgySandbox(t *testing.T) {
	s := agySandbox(harness.AgySandboxRun{
		Home: "/state/home-1", Argv: []string{"/opt/swarm-agy/agy", "models"},
		Binds: []harness.Bind{{Source: "/usr/bin/agy", Target: "/opt/swarm-agy/agy"}, {Source: "/run/user/1/swarm-agy/bus", Target: "/run/swarm-agy/bus"}},
		Env:   map[string]string{"TERM": "xterm-256color"},
	})
	want := []runtime.Bind{{Source: "/usr/bin/agy", Target: "/opt/swarm-agy/agy"}, {Source: "/run/user/1/swarm-agy/bus", Target: "/run/swarm-agy/bus"}}
	if !s.HostNet || s.Offline || s.Home != "/state/home-1" || s.Workspace != "" || s.CPUs != 0 || !slices.Equal(s.Binds, want) ||
		!slices.Equal(s.Argv, []string{"/opt/swarm-agy/agy", "models"}) || s.Env["TERM"] != "xterm-256color" {
		t.Errorf("sandbox = %+v", s)
	}
}

func TestLastLine(t *testing.T) {
	if got := lastLine("a\nb\nreason"); got != "reason" {
		t.Errorf("lastLine = %q", got)
	}
	if got := lastLine("only"); got != "only" {
		t.Errorf("lastLine = %q", got)
	}
}
