package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const testBinary = "/opt/sw/bin/swarm"

// rig is a temporary machine: a home directory, an environment that holds
// only what the test sets, stub CLIs and a record of every command run.
type rig struct {
	t       *testing.T
	home    string
	vars    map[string]string
	bins    []string // CLIs "on PATH"
	calls   []string
	envs    [][]string
	enabled bool // the fake systemd unit's state
}

func newRig(t *testing.T) *rig {
	home := t.TempDir()
	return &rig{t: t, home: home, vars: map[string]string{"HOME": home}}
}

// harnessDirs creates the default config directories of the named harnesses.
func (r *rig) harnessDirs(names ...string) {
	for _, h := range names {
		r.mkdir(map[string]string{
			"claude": ".claude", "codex": ".codex", "agy": ".gemini/config", "pi": ".pi/agent", "opencode": ".config/opencode",
		}[h])
	}
}

func (r *rig) path(rel string) string { return filepath.Join(r.home, rel) }

func (r *rig) mkdir(rel string) {
	r.t.Helper()
	if err := os.MkdirAll(r.path(rel), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) write(rel, body string) {
	r.t.Helper()
	r.mkdir(filepath.Dir(rel))
	if err := os.WriteFile(r.path(rel), []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) read(rel string) string {
	r.t.Helper()
	b, err := os.ReadFile(r.path(rel))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

func (r *rig) missing(rel string) bool {
	_, err := os.Lstat(r.path(rel))
	return errors.Is(err, fs.ErrNotExist)
}

func (r *rig) opts(mod ...func(*Options)) Options {
	o := Options{
		Getenv: func(k string) string { return r.vars[k] },
		Home:   r.home,
		LookPath: func(name string) (string, error) {
			if slices.Contains(r.bins, name) {
				return "/stub/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		Run:    r.run,
		Binary: testBinary,
	}
	for _, m := range mod {
		m(&o)
	}
	return o
}

func (r *rig) install(mod ...func(*Options)) (string, bool) {
	var out bytes.Buffer
	o := r.opts(mod...)
	o.Out = &out
	ok := Install(context.Background(), o)
	return strings.ReplaceAll(out.String(), r.home, "$HOME"), ok
}

func (r *rig) uninstall(mod ...func(*Options)) (string, bool) {
	var out bytes.Buffer
	o := r.opts(mod...)
	o.Out = &out
	ok := Uninstall(context.Background(), o)
	return strings.ReplaceAll(out.String(), r.home, "$HOME"), ok
}

func dry(o *Options)     { o.DryRun = true }
func force(o *Options)   { o.Force = true }
func service(o *Options) { o.Service = true }
func only(h ...string) func(*Options) {
	return func(o *Options) { o.Only = h }
}
func binary(p string) func(*Options) {
	return func(o *Options) { o.Binary = p }
}

// run stands in for the vendor CLIs.
func (r *rig) run(_ context.Context, c Cmd) ([]byte, error) {
	r.calls = append(r.calls, strings.Join(append([]string{filepath.Base(c.Path)}, c.Args...), " "))
	r.envs = append(r.envs, c.Env)
	switch filepath.Base(c.Path) {
	case "claude":
		return r.claude(c)
	case "systemctl":
		switch c.Args[1] {
		case "is-enabled":
			if !r.enabled {
				return []byte("disabled"), errors.New("exit status 1")
			}
		case "enable":
			r.enabled = true
		case "disable":
			r.enabled = false
		}
		return nil, nil
	}
	r.t.Fatalf("unexpected command %s", c.Path)
	return nil, nil
}

// claude imitates `claude mcp get|add|remove` on the user config of the
// profile its environment names, so the file the installer reads changes too.
func (r *rig) claude(c Cmd) ([]byte, error) {
	env := map[string]string{}
	for _, kv := range c.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	file := filepath.Join(env["HOME"], ".claude.json")
	if d := env["CLAUDE_CONFIG_DIR"]; d != "" {
		file = filepath.Join(d, ".claude.json")
	}
	if !strings.HasPrefix(file, r.home) {
		r.t.Fatalf("claude ran against %s, outside the test home", file)
	}
	cfg := map[string]map[string]any{}
	if b, err := os.ReadFile(file); err == nil {
		var doc struct {
			MCPServers map[string]map[string]any `json:"mcpServers"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			r.t.Fatal(err)
		}
		if doc.MCPServers != nil {
			cfg = doc.MCPServers
		}
	}
	name := c.Args[2]
	_, exists := cfg[name]
	switch c.Args[1] {
	case "get":
		if !exists {
			return []byte("No MCP server found"), errors.New("exit status 1")
		}
		return nil, nil
	case "remove":
		if !exists {
			return []byte("No MCP server found"), errors.New("exit status 1")
		}
		delete(cfg, name)
	case "add":
		i := slices.Index(c.Args, "--")
		name = c.Args[i-1]
		if _, ok := cfg[name]; ok {
			return []byte("already exists"), errors.New("exit status 1")
		}
		cfg[name] = map[string]any{"type": "stdio", "command": c.Args[i+1], "args": c.Args[i+2:], "env": map[string]any{}}
	}
	b, _ := json.MarshalIndent(map[string]any{"mcpServers": cfg, "numStartups": 3}, "", "  ")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		r.t.Fatal(err)
	}
	return nil, os.WriteFile(file, b, 0o600)
}

// snapshot maps every path under root to its contents (or link target).
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			m[rel] = "-> " + target
		case d.IsDir():
			m[rel+"/"] = ""
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			m[rel] = string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if got != string(want) {
		t.Errorf("%s differs from the golden file:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}
