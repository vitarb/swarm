package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A configuration that exercises every value kind, quoting and every layer.
var rich = setup{
	machine: `
[node]
name = "box-1"
cpu = 7.25
labels = { zone = "eu", "odd key" = "v\"q" }
[node.harness.claude]
extra_args = ["--verbose", "a\tb"]
[node.model."local/heavy-model"]
max_concurrent = 1
[roles.scout]
description = "Fast local recon"
harness = "pi"
model = "local/fast-model"
read_only = true
timeout_seconds = 600
[checks.slow]
command = "sleep 1"
`,
	project: `
[defaults]
harness = "codex"
[defaults.codex]
model = "gpt"
[checks."a.b"]
command = "echo \"hi\"\nthere \\ done"
required = true
pids = 64
[workspace]
deps = "setup"
bind_dirs = []
[workspace.setup]
command = "npm ci"
[placement.labels]
gpu = "a100"
`,
	overrides: []string{"policy.max_depth=2", "checks.slow.timeout_seconds=5"},
}

func TestShowRoundTrip(t *testing.T) {
	c := mustLoad(t, rich)
	var out bytes.Buffer
	if err := c.Show(&out, ShowOptions{}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "swarm.toml")
	if err := os.WriteFile(file, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := Load(Options{Env: mapEnv(map[string]string{"SWARM_CONFIG": file})})
	if err != nil {
		t.Fatalf("shown config does not load: %v\n%s", err, out.String())
	}
	if got, want := values(again), values(c); !reflect.DeepEqual(got, want) {
		t.Errorf("round trip changed values:\n got %v\nwant %v", got, want)
	}
	if got, want := again.RunSpec(), c.RunSpec(); !reflect.DeepEqual(got, want) {
		t.Errorf("round trip changed the spec:\n got %+v\nwant %+v", got, want)
	}
	var second bytes.Buffer
	if err := again.Show(&second, ShowOptions{}); err != nil {
		t.Fatal(err)
	}
	if second.String() != out.String() {
		t.Errorf("show is not stable:\n%s\n---\n%s", out.String(), second.String())
	}
}

func values(c *Config) map[string]any {
	m := map[string]any{}
	for k, l := range c.leaves {
		m[k] = l.value
	}
	return m
}

func TestShowOrigins(t *testing.T) {
	opts, machine, project := rich.options(t)
	c, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := c.Show(&out, ShowOptions{Origin: true}); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		`max_tasks = 4 `, `# default`,
		`name = "box-1"`, `# machine: ` + machine,
		`[checks."a.b"]`, `harness = "codex"`, `# project: ` + project,
		`max_depth = 2`, `# call`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	// Every key line carries an origin.
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line != "" && !strings.HasPrefix(line, "[") && !strings.Contains(line, "  # ") {
			t.Errorf("line without origin: %q", line)
		}
	}
	// Schema order: sections appear as Config declares them, checks by name.
	order := []string{"[client]", "[server]", "[node]", "[node.harness.claude]", "[defaults]",
		`[checks."a.b"]`, "[checks.slow]", "[workspace]", "[workspace.setup]", "[policy]", "[placement]"}
	last := -1
	for _, h := range order {
		i := strings.Index(text, "\n"+h+"\n")
		if h == "[client]" {
			i = strings.Index(text, h)
		}
		if i <= last {
			t.Errorf("%s out of order", h)
		}
		last = i
	}
}
