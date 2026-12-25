package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// setup writes the machine and project files (skipped when empty) into a
// temporary directory and returns load options pointing at them.
type setup struct {
	machine, project string
	overrides        []string
}

func (s setup) options(t *testing.T) (Options, string, string) {
	t.Helper()
	dir := t.TempDir()
	machine := filepath.Join(dir, "home", ".config", AppName, "swarm.toml")
	project := filepath.Join(dir, "repo", "swarm.toml")
	for path, body := range map[string]string{machine: s.machine, project: s.project} {
		if body == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOME": filepath.Join(dir, "home")}
	return Options{Env: mapEnv(env), ProjectFile: project, Overrides: s.overrides}, machine, project
}

func (s setup) load(t *testing.T) (*Config, error) {
	t.Helper()
	opts, _, _ := s.options(t)
	return Load(opts)
}

func mapEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func mustLoad(t *testing.T, s setup) *Config {
	t.Helper()
	c, err := s.load(t)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDefaultsSetEveryKey(t *testing.T) {
	c, err := Load(Options{})
	if err != nil {
		t.Fatal(err)
	}
	var visit func(e *entry, path []string)
	visit = func(e *entry, path []string) {
		for _, f := range e.fields {
			p := append(path[:len(path):len(path)], f.name)
			switch {
			case f.named: // [checks.<name>]: none by default
			case f.kind == kTable:
				visit(f, p)
			case !f.optional:
				if o, ok := c.Origin(joinKey(p)); !ok || o.Layer != LayerDefault {
					t.Errorf("%s: not set by swarm.default.toml", joinKey(p))
				}
			}
		}
	}
	visit(schema, nil)
}

func TestDefaultRunSpec(t *testing.T) {
	c, err := Load(Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := model.RunSpec{
		Defaults: model.Defaults{
			Harness:   "auto",
			Resources: model.Resources{CPU: 1, MemoryMiB: 4096, PIDs: 256, TimeoutSeconds: 1800},
		},
		Workspace: model.Workspace{
			Deps: model.DepsBind, BindDirs: []string{"node_modules", ".venv"},
			AllowBinaries: []string{"uv"}, GitBaseline: true,
		},
		Policy: model.Policy{
			MaxParallel: 4, MaxTasks: 64, MaxDepth: 3, MaxAttempts: 2,
			PendingTimeoutSeconds: 600,
		},
	}
	if got := c.RunSpec(); !reflect.DeepEqual(got, want) {
		t.Errorf("RunSpec() =\n%+v\nwant\n%+v", got, want)
	}
}

func TestCheckoutSpec(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(root, "loop")); err != nil {
		t.Fatal(err)
	}
	origin := model.Origin{Node: "home", Path: root}
	for _, tt := range []struct {
		config string
		want   model.DepsMode
	}{
		{`bind_dirs = ["vendor"]`, model.DepsBind},
		{`bind_dirs = ["absent"]`, model.DepsNone},
		{`bind_dirs = ["loop/vendor"]`, model.DepsBind}, // cannot inspect
		{`deps = "bind"`, model.DepsBind},               // explicit without any present
		{"deps = \"none\"\nbind_dirs = [\"vendor\"]", model.DepsNone},
		{"deps = \"setup\"\nbind_dirs = [\"vendor\"]\n[workspace.setup]\ncommand = \"install\"", model.DepsSetup},
	} {
		c := mustLoad(t, setup{project: "[workspace]\n" + tt.config})
		spec, why := c.CheckoutSpec(origin)
		if spec.Workspace.Deps != tt.want || *spec.Workspace.Origin != origin {
			t.Errorf("%s: got %+v (%s), want %s on %+v", tt.config, spec.Workspace, why, tt.want, origin)
		}
	}
}

func TestPrecedenceAndOrigin(t *testing.T) {
	tests := []struct {
		name  string
		setup setup
		key   string
		want  any
		layer Layer
	}{
		{"default", setup{}, "defaults.cpu", 1.0, LayerDefault},
		{"default harness", setup{}, "defaults.harness", "auto", LayerDefault},
		{"explicit harness", setup{machine: "defaults.harness = 'claude'"}, "defaults.harness", "claude", LayerMachine},
		{"project opts into auto", setup{machine: "defaults.harness = 'codex'", project: "defaults.harness = 'auto'"}, "defaults.harness", "auto", LayerProject},
		{"default wait_stall_seconds", setup{}, "defaults.wait_stall_seconds", int64(0), LayerDefault},
		{"machine wait_stall_seconds", setup{machine: "[defaults]\nwait_stall_seconds = 180"}, "defaults.wait_stall_seconds", int64(180), LayerMachine},
		{"machine over default", setup{machine: "[defaults]\ncpu = 2"}, "defaults.cpu", 2.0, LayerMachine},
		{"project over machine", setup{machine: "[defaults]\ncpu = 2", project: "[defaults]\ncpu = 3.5"}, "defaults.cpu", 3.5, LayerProject},
		{"call over project", setup{project: "[defaults]\ncpu = 3", overrides: []string{"defaults.cpu=4"}}, "defaults.cpu", 4.0, LayerCall},
		{"later call wins", setup{overrides: []string{"defaults.cpu=4", "defaults.cpu=5"}}, "defaults.cpu", 5.0, LayerCall},
		{"title selector", setup{machine: "[node]\nsummary_model = 'local/qwen4'"}, "node.summary_model", "local/qwen4", LayerMachine},
		{"machine-only from machine", setup{machine: "[node]\nmax_tasks = 9"}, "node.max_tasks", int64(9), LayerMachine},
		{"untouched key keeps default", setup{project: "[policy]\nmax_tasks = 3"}, "policy.max_depth", int64(3), LayerDefault},
		{"array replaced whole", setup{machine: `[workspace]` + "\n" + `bind_dirs = ["a", "b"]`, project: `[workspace]` + "\n" + `bind_dirs = ["c"]`},
			"workspace.bind_dirs", []string{"c"}, LayerProject},
		{"labels replaced whole", setup{machine: "[placement.labels]\na = \"1\"\nb = \"2\"", project: "[placement]\nlabels = { c = \"3\" }"},
			"placement.labels", map[string]string{"c": "3"}, LayerProject},
		{"check key from project", setup{project: "[checks.test]\ncommand = \"go test\"\ntimeout_seconds = 5", overrides: []string{"checks.test.timeout_seconds=9"}},
			"checks.test.command", "go test", LayerProject},
		{"check key from call", setup{project: "[checks.test]\ncommand = \"go test\"\ntimeout_seconds = 5", overrides: []string{"checks.test.timeout_seconds=9"}},
			"checks.test.timeout_seconds", int64(9), LayerCall},
		{"check merged across files", setup{machine: "[checks.test]\ncommand = \"make test\"", project: "[checks.test]\nrequired = true"},
			"checks.test.command", "make test", LayerMachine},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, machine, project := tt.setup.options(t)
			c, err := Load(opts)
			if err != nil {
				t.Fatal(err)
			}
			l, ok := c.leaves[tt.key]
			if !ok {
				t.Fatalf("%s not set", tt.key)
			}
			if !reflect.DeepEqual(l.value, tt.want) {
				t.Errorf("%s = %#v, want %#v", tt.key, l.value, tt.want)
			}
			wantFile := map[Layer]string{LayerMachine: machine, LayerProject: project}[tt.layer]
			if want := (Origin{tt.layer, wantFile}); l.origin != want {
				t.Errorf("origin of %s = %v, want %v", tt.key, l.origin, want)
			}
		})
	}
}

func TestOriginString(t *testing.T) {
	tests := []struct {
		o    Origin
		want string
	}{
		{Origin{Layer: LayerDefault}, "default"},
		{Origin{LayerMachine, "/m/swarm.toml"}, "machine: /m/swarm.toml"},
		{Origin{LayerProject, "/p/swarm.toml"}, "project: /p/swarm.toml"},
		{Origin{Layer: LayerCall}, "call"},
	}
	for _, tt := range tests {
		if got := tt.o.String(); got != tt.want {
			t.Errorf("%#v.String() = %q, want %q", tt.o, got, tt.want)
		}
	}
}

func TestErrors(t *testing.T) {
	const machineFile, projectFile = "@machine", "@project" // replaced by the real paths
	tests := []struct {
		name  string
		setup setup
		want  []string // substrings of the error
	}{
		{"unknown key", setup{machine: "[node]\nmax_task = 3"}, []string{"machine file " + machineFile, "unknown key node.max_task"}},
		{"unknown top-level table", setup{project: "[polcy]\nmax_tasks = 1"}, []string{"project file " + projectFile, "unknown table [polcy]"}},
		{"unknown harness table", setup{project: "[defaults.gpt]\nmodel = \"x\""}, []string{projectFile, "unknown table [defaults.gpt]"}},
		{"unknown check key", setup{project: "[checks.t]\ncommand = \"x\"\ncmd = \"y\""}, []string{projectFile, "unknown key checks.t.cmd"}},
		{"wrong type", setup{project: "[policy]\nmax_tasks = \"many\""}, []string{projectFile, "policy.max_tasks: expected an integer, got a string"}},
		{"float for int", setup{project: "[policy]\nmax_tasks = 2.5"}, []string{"policy.max_tasks: expected an integer, got a float"}},
		{"array element", setup{project: "[workspace]\nbind_dirs = [1]"}, []string{"workspace.bind_dirs: expected an array of strings"}},
		{"label value", setup{project: "[placement.labels]\ngpu = 1"}, []string{"placement.labels: expected a table of strings"}},
		{"table for leaf", setup{project: "[defaults]\ncpu = { a = 1 }"}, []string{"defaults.cpu: expected a number, got a table"}},
		{"leaf for table", setup{project: "defaults = 3"}, []string{"defaults: expected a table, got an integer"}},
		{"non-finite float", setup{project: "[defaults]\ncpu = nan"}, []string{"defaults.cpu: expected a finite number"}},
		{"syntax error has line", setup{project: "[policy]\nmax_tasks = = 1"}, []string{projectFile, "line 2"}},
		{"machine key in project", setup{project: "[server]\nlisten = \"0.0.0.0:1\""}, []string{"project file " + projectFile, "server.listen", "machine configuration"}},
		{"machine labels in project", setup{project: "[node.labels]\ngpu = \"x\""}, []string{projectFile, "node.labels", "machine configuration"}},
		{"machine key in call", setup{overrides: []string{"node.max_tasks=3"}}, []string{"call override", "node.max_tasks", "machine configuration"}},
		{"call unknown key", setup{overrides: []string{"policy.max_task=3"}}, []string{"call override", "unknown key policy.max_task"}},
		{"call wrong type", setup{overrides: []string{"policy.max_tasks=lots"}}, []string{"call override", "policy.max_tasks: expected an integer, got a string"}},
		{"call without =", setup{overrides: []string{"policy.max_tasks"}}, []string{"expected key=value"}},
		{"call bad key", setup{overrides: []string{"policy..x=1"}}, []string{"invalid key"}},
		{"call multi-line", setup{overrides: []string{"policy.max_tasks=1\ndefaults.cpu=2"}}, []string{"one line"}},
		{"unknown harness", setup{overrides: []string{"defaults.harness=gpt"}}, []string{"call override", `defaults.harness: "gpt" is not one of`}},
		{"check without command", setup{project: "[checks.lint]\nrequired = true"}, []string{"project file " + projectFile, "[checks.lint] has no command"}},
		{"empty check table", setup{machine: "[checks.lint]", project: "[checks.lint]\nrequired = true"}, []string{"machine file " + machineFile, "[checks.lint] has no command"}},
		{"command emptied later", setup{project: "[checks.lint]\ncommand = \"x\"", overrides: []string{`checks.lint.command=""`}}, []string{projectFile, "[checks.lint] has no command"}},
		{"server.node in project", setup{project: "[server]\nnode = false"}, []string{projectFile, "server.node", "machine configuration"}},
		{"spec error names its file", setup{project: "[defaults]\npids = 3"}, []string{"project file " + projectFile + ": "}},
		{"spec error names call", setup{overrides: []string{"policy.max_tasks=0"}}, []string{"call override: "}},
		{"spec error in a quoted check names its file", setup{project: "[checks.\"a.b\"]\ncommand = \"x\"\npids = 3"},
			[]string{"project file " + projectFile + ": checks.a.b.pids must be at least 16, got 3"}},
		{"every unknown key at once", setup{project: "[defaults]\nharnes = \"codex\"\ntimeout = 60\n[checks.x]\ncommand = \"make\"\ncmd = \"y\"\n[polcy]\nmax_tasks = 1"},
			[]string{"project file " + projectFile + ":\n",
				"\n  unknown key checks.x.cmd (did you mean checks.x.command?)",
				"\n  unknown key defaults.harnes (did you mean defaults.harness?)",
				"\n  unknown key defaults.timeout (did you mean defaults.timeout_seconds?)",
				"\n  unknown table [polcy] (did you mean [policy]?)"}},
		{"unknown key and wrong type together", setup{project: "[policy]\nmax_task = 3\nmax_depth = \"deep\""},
			[]string{"unknown key policy.max_task (did you mean policy.max_tasks?)", "policy.max_depth: expected an integer"}},
		{"setup without a command", setup{project: "[workspace]\ndeps = \"setup\""},
			[]string{"project file " + projectFile + `: workspace.deps = "setup" needs the command that installs the dependencies: set [workspace.setup] command`}},
		{"bad listen", setup{machine: "[server]\nlisten = \"nope\""}, []string{machineFile, "server.listen"}},
		{"bad listen port", setup{machine: "[server]\nlisten = \"127.0.0.1:99999\""}, []string{"server.listen"}},
		{"bad server url", setup{machine: "[client]\nserver = \"ftp://h:1\""}, []string{machineFile, "client.server"}},
		{"summary in project", setup{project: "[node]\nsummary_model='local/qwen4'"}, []string{"node.summary_model", "machine configuration"}},
		{"summary in call", setup{overrides: []string{"node.summary_model=local/qwen4"}}, []string{"node.summary_model", "machine configuration"}},
		{"summary wildcard", setup{machine: "[node]\nsummary_model='local/*'"}, []string{"node.summary_model", "local/*"}},
		{"bare summary alias", setup{machine: "[node]\nsummary_model='qwen4'"}, []string{"node.summary_model", "qwen4"}},
		{"bad node name", setup{machine: "[node]\nname = \"Big Box\""}, []string{"node.name"}},
		{"zero max_tasks", setup{machine: "[node]\nmax_tasks = 0"}, []string{"node.max_tasks: must be at least 1"}},
		{"negative max_concurrent", setup{machine: "[server.harness.pi]\nmax_concurrent = -1"}, []string{"server.harness.pi.max_concurrent"}},
		{"negative node max_concurrent", setup{machine: "[node.harness.codex]\nmax_concurrent = -1"}, []string{"node.harness.codex.max_concurrent", "must not be negative"}},
		{"low overcommit", setup{machine: "[node]\ncpu_overcommit = 0.5"}, []string{"node.cpu_overcommit"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, machine, project := tt.setup.options(t)
			_, err := Load(opts)
			if err == nil {
				t.Fatal("Load succeeded, want an error")
			}
			if strings.HasPrefix(err.Error(), "model:") || strings.Contains(err.Error(), " model:") || strings.Contains(err.Error(), "built-in defaults, ") {
				t.Errorf("error %q has a package prefix or lists every layer", err)
			}
			r := strings.NewReplacer(machineFile, machine, projectFile, project)
			for _, w := range tt.want {
				if w = r.Replace(w); !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

func TestOverrideValues(t *testing.T) {
	tests := []struct {
		override, key string
		want          any
	}{
		{"defaults.harness=codex", "defaults.harness", "codex"},
		{`defaults.harness="codex"`, "defaults.harness", "codex"},
		{" policy.max_tasks = 7 ", "policy.max_tasks", int64(7)},
		{"defaults.cpu=2", "defaults.cpu", 2.0},
		{"defaults.cpu=0.5", "defaults.cpu", 0.5},
		{"workspace.git_baseline=false", "workspace.git_baseline", false},
		{"workspace.isolate_caches=true", "workspace.isolate_caches", true},
		{"workspace.run_build_cache=true", "workspace.run_build_cache", true},
		{`workspace.bind_dirs=["x", "y"]`, "workspace.bind_dirs", []string{"x", "y"}},
		{"workspace.bind_dirs=[]", "workspace.bind_dirs", []string{}},
		{`placement.labels={gpu="a100"}`, "placement.labels", map[string]string{"gpu": "a100"}},
		{"checks.t.command=go test ./... -run 'A|B'", "checks.t.command", "go test ./... -run 'A|B'"},
		{"checks.t.command=a=b", "checks.t.command", "a=b"},
		{`checks."a.b".command=x`, `checks."a.b".command`, "x"},
		{"defaults.claude.model=", "defaults.claude.model", ""},
	}
	for _, tt := range tests {
		t.Run(tt.override, func(t *testing.T) {
			c := mustLoad(t, setup{overrides: []string{tt.override}})
			l, ok := c.leaves[tt.key]
			if !ok {
				t.Fatalf("%s not set", tt.key)
			}
			if !reflect.DeepEqual(l.value, tt.want) || l.origin.Layer != LayerCall {
				t.Errorf("%s = %#v (%v), want %#v (call)", tt.key, l.value, l.origin, tt.want)
			}
		})
	}
}

func TestNodeHarnessMaxConcurrent(t *testing.T) {
	c := mustLoad(t, setup{machine: "[node.harness.pi]\nmax_concurrent = 3"})
	if got := c.Node.Harness.Pi.MaxConcurrent; got != 3 {
		t.Errorf("node.harness.pi.max_concurrent = %d, want 3", got)
	}
	for name := range c.Node.Harness.All() {
		want := LayerDefault // only pi was overridden by the machine layer
		if name == "pi" {
			want = LayerMachine
		}
		if o, ok := c.Origin("node.harness." + name + ".max_concurrent"); !ok || o.Layer != want {
			t.Errorf("node.harness.%s.max_concurrent origin = %v, want %v", name, o, want)
		}
	}
}

func TestChecksInheritDefaults(t *testing.T) {
	c := mustLoad(t, setup{project: `
[defaults]
cpu = 2
memory_mib = 4096
pids = 100
timeout_seconds = 900

[checks.test]
command = "go test ./..."
required = true
timeout_seconds = 60

[checks.lint]
command = "go vet ./..."
offline = true
cpu = 0.5
memory_mib = 512
pids = 50
`})
	want := []model.CheckSpec{
		{Name: "lint", Command: "go vet ./...", Offline: true,
			Resources: model.Resources{CPU: 0.5, MemoryMiB: 512, PIDs: 50, TimeoutSeconds: 900}},
		{Name: "test", Command: "go test ./...", Required: true,
			Resources: model.Resources{CPU: 2, MemoryMiB: 4096, PIDs: 100, TimeoutSeconds: 60}},
	}
	if got := c.RunSpec().Checks; !reflect.DeepEqual(got, want) {
		t.Errorf("checks =\n%+v\nwant\n%+v", got, want)
	}
}

func TestRunSpecShape(t *testing.T) {
	tests := []struct {
		name  string
		setup setup
		check func(t *testing.T, s model.RunSpec)
	}{
		{"harnesses only when set", setup{project: "[defaults.codex]\neffort = \"high\"\n[defaults.pi]\nmodel = \"m\""},
			func(t *testing.T, s model.RunSpec) {
				want := map[string]model.HarnessDefaults{"codex": {Effort: "high"}, "pi": {Model: "m"}}
				if !reflect.DeepEqual(s.Defaults.Harnesses, want) {
					t.Errorf("harnesses = %v, want %v", s.Defaults.Harnesses, want)
				}
			}},
		{"setup nil unless deps=setup", setup{project: "[workspace.setup]\ncommand = \"npm ci\""},
			func(t *testing.T, s model.RunSpec) {
				if s.Workspace.Setup != nil {
					t.Errorf("setup = %+v, want nil", s.Workspace.Setup)
				}
			}},
		{"setup with deps=setup", setup{project: "[workspace]\ndeps = \"setup\"\n[workspace.setup]\ncommand = \"npm ci\""},
			func(t *testing.T, s model.RunSpec) {
				want := &model.Setup{Command: "npm ci"}
				if !reflect.DeepEqual(s.Workspace.Setup, want) {
					t.Errorf("setup = %+v, want %+v", s.Workspace.Setup, want)
				}
			}},
		{"placement", setup{project: "[placement]\nnode = \"box\"\nlabels = { gpu = \"a100\" }"},
			func(t *testing.T, s model.RunSpec) {
				want := model.Placement{Node: "box", Labels: map[string]string{"gpu": "a100"}}
				if !reflect.DeepEqual(s.Placement, want) {
					t.Errorf("placement = %+v, want %+v", s.Placement, want)
				}
			}},
		{"empty list is nil", setup{overrides: []string{"workspace.bind_dirs=[]"}},
			func(t *testing.T, s model.RunSpec) {
				if s.Workspace.BindDirs != nil {
					t.Errorf("bind_dirs = %#v, want nil", s.Workspace.BindDirs)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := mustLoad(t, tt.setup)
			s := c.RunSpec()
			tt.check(t, s)
			if again := c.RunSpec(); !reflect.DeepEqual(s, again) {
				t.Error("RunSpec is not deterministic")
			}
		})
	}
}

func TestTypedFields(t *testing.T) {
	c := mustLoad(t, setup{machine: `
[node]
labels = { zone = "a" }
[node.harness.codex]
binary = "/opt/codex"
extra_args = ["--x"]
[checks.t]
command = "true"
cpu = 3
`})
	if !c.Server.Node {
		t.Error("server.node defaults to true")
	}
	if c.Node.Labels["zone"] != "a" || c.Node.Harness.Codex.Binary != "/opt/codex" ||
		!reflect.DeepEqual(c.Node.Harness.Codex.ExtraArgs, []string{"--x"}) || c.Node.MaxTasks != 4 {
		t.Errorf("node = %+v", c.Node)
	}
	if c.Node.Harness.Codex.MaxConcurrent != 0 {
		t.Errorf("node.harness.codex.max_concurrent = %d, want the default 0", c.Node.Harness.Codex.MaxConcurrent)
	}
	if ch := c.Checks["t"]; ch.CPU == nil || *ch.CPU != 3 || ch.PIDs != nil {
		t.Errorf("check = %+v", ch)
	}
}

func TestPaths(t *testing.T) {
	tests := []struct {
		env            map[string]string
		machine, state string
	}{
		{map[string]string{"HOME": "/h"}, "/h/.config/swarm/swarm.toml", "/h/.local/state/swarm"},
		{map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "/xc", "XDG_STATE_HOME": "/xs"}, "/xc/swarm/swarm.toml", "/xs/swarm"},
		{map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "/xc", "SWARM_CONFIG": "/c.toml", "SWARM_STATE_DIR": "/s"}, "/c.toml", "/s"},
		{map[string]string{}, "", ""},
	}
	for _, tt := range tests {
		if got := MachineFile(mapEnv(tt.env)); got != tt.machine {
			t.Errorf("MachineFile(%v) = %q, want %q", tt.env, got, tt.machine)
		}
		if got := StateDir(mapEnv(tt.env)); got != tt.state {
			t.Errorf("StateDir(%v) = %q, want %q", tt.env, got, tt.state)
		}
	}
}

func TestTokenFile(t *testing.T) {
	c, err := Load(Options{Env: mapEnv(map[string]string{"SWARM_STATE_DIR": "/s", "SWARM_CONFIG": "/nonexistent/swarm.toml"})})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.TokenFile(); got != "/s/token" {
		t.Errorf("TokenFile() = %q, want /s/token", got)
	}
}

func TestFindProjectFile(t *testing.T) {
	root := t.TempDir()
	mk := func(rel string) string {
		p := filepath.Join(root, rel)
		if strings.HasSuffix(rel, "/") { // a directory
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			return p
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mk("swarm.toml") // above the repository: never reached
	mk("repo/.git/")
	repoFile := mk("repo/swarm.toml")
	nestedFile := mk("repo/sub/swarm.toml")
	mk("repo/sub/deep/dir/")
	mk("repo/lib/x/")
	mk("bare/.git/")
	mk("bare/a/b/")

	tests := []struct{ start, want string }{
		{"repo", repoFile},
		{"repo/lib/x", repoFile},
		{"repo/sub/deep/dir", nestedFile},
		{"bare/a/b", ""},
	}
	for _, tt := range tests {
		if got := FindProjectFile(filepath.Join(root, tt.start)); got != tt.want {
			t.Errorf("FindProjectFile(%s) = %q, want %q", tt.start, got, tt.want)
		}
	}
	// When FindProjectFile walks up outside a git repo and hits SWARM_CONFIG,
	// Load must not re-parse the machine file as a project file.
	machine := filepath.Join(root, "swarm.toml")
	if err := os.WriteFile(machine, []byte("[server]\nlisten = \"127.0.0.1:8743\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "scratch")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Options{
		Env:         mapEnv(map[string]string{"SWARM_CONFIG": machine}),
		ProjectFile: FindProjectFile(outside),
	}); err != nil {
		t.Fatalf("Load rejected machine file discovered by FindProjectFile: %v", err)
	}
}
func TestNodeTitleModel(t *testing.T) {
	const local = "[defaults.pi]\nmodel='local/fast'\n"
	for _, tt := range []struct {
		name   string
		source setup
		want   string
	}{
		{"no default", setup{}, ""},
		{"machine", setup{machine: local}, "local/fast"},
		{"opt out", setup{machine: local + "[node]\nsummary_model=''"}, ""},
		{"explicit", setup{machine: local + "[node]\nsummary_model='other/fast'"}, "other/fast"},
		{"bare", setup{machine: "[defaults.pi]\nmodel='fast'"}, ""},
		{"provider", setup{machine: "[defaults.pi]\nmodel='local/*'"}, ""},
		{"project", setup{project: local}, ""},
		{"call", setup{overrides: []string{"defaults.pi.model=local/fast"}}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := mustLoad(t, tt.source)
			if got := c.NodeConfig().SummaryModel; got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRolesAndNodeModelLimits(t *testing.T) {
	c := mustLoad(t, setup{
		machine: `
[node.model."local/heavy-model"]
max_concurrent = 1
[roles.scout]
description = "Machine scout"
harness = "pi"
model = "local/fast-model"
read_only = true
max_children = 2
memory_mib = 2048
`,
		project: `
[roles.scout]
read_only = false
max_children = 0
timeout_seconds = 300
[roles.reviewer]
harness = "codex"
read_only = true
node = "worker-1"
labels = { tier = "cloud" }
`,
	})
	if got := c.Node.Model["local/heavy-model"].MaxConcurrent; got != 1 {
		t.Fatalf("model limit = %d, want 1", got)
	}
	spec := c.RunSpec()
	scout, ok := spec.Roles["scout"]
	if !ok {
		t.Fatal("missing scout role in RunSpec")
	}
	if scout.Harness != "pi" || scout.Model != "local/fast-model" ||
		scout.ReadOnly == nil || *scout.ReadOnly != false ||
		scout.MaxChildren == nil || *scout.MaxChildren != 0 ||
		scout.Resources.MemoryMiB != 2048 || scout.Resources.TimeoutSeconds != 300 {
		t.Fatalf("unexpected merged scout role: %+v", scout)
	}
	rev := spec.Roles["reviewer"]
	if rev.Harness != "codex" || rev.ReadOnly == nil || !*rev.ReadOnly || rev.Placement.Node != "worker-1" || rev.Placement.Labels["tier"] != "cloud" {
		t.Fatalf("unexpected reviewer role: %+v", rev)
	}
	// Ensure roles did not pollute checks tracking.
	if len(c.Checks) != 0 {
		t.Fatalf("roles leaked into checks: %+v", c.Checks)
	}

	// Reject invalid configurations.
	bad := []struct {
		name string
		s    setup
		want string
	}{
		{"empty role", setup{project: `[roles.empty]`}, "[roles.empty] has no settings"},
		{"description-only role", setup{project: "[roles.empty]\ndescription = \"only desc\""}, "[roles.empty] has no settings"},
		{"auto is not a role harness", setup{project: "roles.x.harness = 'auto'"}, "roles.x.harness"},
		{"bad role harness", setup{project: "[roles.x]\nharness = \"bogus\""}, "roles.x.harness"},
		{"bad role name", setup{project: "[roles.\"Bad Role\"]\nharness = \"pi\""}, "not a valid role name"},
		{"negative node model limit", setup{machine: "[node.model.\"a/b\"]\nmax_concurrent = -1"}, `node.model."a/b".max_concurrent`},
		{"project node model limit rejected", setup{project: "[node.model.\"a/b\"]\nmax_concurrent = 1"}, "machine configuration"},
		{"empty project node model table rejected", setup{project: `[node.model."a/b"]`}, "machine configuration"},
	}
	for _, tc := range bad {
		_, err := tc.s.load(t)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestHTTPSServerAndAutoUpdateConfig(t *testing.T) {
	c := mustLoad(t, setup{machine: "[client]\nserver = \"https://swarm.example.com\"\n"})
	if c.Client.Server != "https://swarm.example.com" {
		t.Fatalf("https server = %q", c.Client.Server)
	}
	if !c.Node.AutoUpdate {
		t.Fatal("node.auto_update should default to true")
	}
	c2 := mustLoad(t, setup{machine: "[node]\nauto_update = false\n"})
	if c2.Node.AutoUpdate {
		t.Fatal("node.auto_update = false was ignored")
	}
	edited := SetInt([]byte("[node]\nname = \"n1\"\n"), "node", "max_tasks", 6)
	c3 := mustLoad(t, setup{machine: string(edited)})
	if c3.Node.MaxTasks != 6 || c3.Node.Name != "n1" {
		t.Fatalf("SetInt machine config = %+v", c3.Node)
	}
}

func TestRoleModelsConfigAndValidation(t *testing.T) {
	c := mustLoad(t, setup{
		machine: `
[roles.worker]
description = "Warm-first local coder"
harness = "pi"
models = ["mistral", "qwen4"]
effort = "high"
`,
	})
	spec := c.RunSpec()
	w := spec.Roles["worker"]
	if w.Model != "" || !slices.Equal(w.Models, []string{"mistral", "qwen4"}) {
		t.Fatalf("worker role = %+v", w)
	}
	var buf bytes.Buffer
	if err := c.Show(&buf, ShowOptions{}); err != nil {
		t.Fatalf("Show(): %v", err)
	}
	if rendered := buf.String(); !strings.Contains(rendered, `models = ["mistral", "qwen4"]`) {
		t.Fatalf("Show() missing role models:\n%s", rendered)
	}

	bad := []struct {
		name string
		s    setup
		want string
	}{
		{"model and models together", setup{machine: "[roles.w]\nharness = \"pi\"\nmodel = \"mistral\"\nmodels = [\"qwen4\"]"}, "cannot set both model and models"},
		{"duplicate models", setup{machine: "[roles.w]\nharness = \"pi\"\nmodels = [\"mistral\", \"mistral\"]"}, "duplicate"},
		{"empty model entry", setup{machine: "[roles.w]\nharness = \"pi\"\nmodels = [\"mistral\", \"\"]"}, "invalid model entry"},
	}
	for _, tc := range bad {
		_, err := tc.s.load(t)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want substring %q", tc.name, err, tc.want)
		}
	}
}
