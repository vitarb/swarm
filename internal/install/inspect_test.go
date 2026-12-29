package install

import (
	"os"
	"strings"
	"testing"
)

func TestInspectLifecycle(t *testing.T) {
	r := newRig(t)
	r.bins = []string{"claude", "codex", "pi"}
	r.harnessDirs("agy")
	before := snapshot(t, r.home)
	status := Inspect(r.opts(only("pi"), force, service))
	if len(status) != len(Harnesses) {
		t.Fatal(status)
	}
	for i, s := range status {
		if s.Harness != Harnesses[i] || s.Available != (s.Harness != "agy" && s.Harness != "opencode") || s.Detected != (s.Harness != "opencode") || s.Installed || s.ManagedMCP || s.Conflict || s.Hooks != (s.Harness == "opencode") {
			t.Errorf("fresh: %+v", s)
		}
	}
	if !mapsEqual(before, snapshot(t, r.home)) || len(r.calls) > 0 {
		t.Fatal("inspection ran commands or wrote files")
	}
	r.bins = Harnesses
	if out, ok := r.install(); !ok {
		t.Fatal(out)
	}
	for _, s := range Inspect(r.opts()) {
		if !s.Available || !s.Detected || !s.Installed || !s.ManagedMCP || !s.Hooks || s.Conflict || s.Detail != "" {
			t.Errorf("installed: %+v", s)
		}
	}
	r.calls = nil
	before = snapshot(t, r.home)
	for _, s := range Inspect(r.opts(binary("/moved/swarm"))) {
		if s.Installed || s.CurrentBinary || !s.ManagedMCP || s.Conflict || s.Hooks != (s.Harness == "opencode") {
			t.Errorf("moved: %+v", s)
		}
	}
	if !mapsEqual(before, snapshot(t, r.home)) || len(r.calls) > 0 {
		t.Fatal("inspecting moved binary ran commands or wrote files")
	}
	if out, ok := r.uninstall(); !ok {
		t.Fatal(out)
	}
	for _, s := range Inspect(r.opts()) {
		if s.Installed || s.ManagedMCP || s.Conflict || s.Hooks != (s.Harness == "opencode") {
			t.Errorf("uninstalled: %+v", s)
		}
	}
}

func TestInspectConflicts(t *testing.T) {
	r := newRig(t)
	r.bins = Harnesses
	if out, ok := r.install(); !ok {
		t.Fatal(out)
	}
	r.write(".claude.json", `{"mcpServers":{"swarm":{"type":"stdio","command":"`+testBinary+`","args":["mcp","--lead-harness","claude"],"extra":"secret"}}}`)
	r.write(codexFile, "secret==#")
	r.write(agyFile, `{"mcpServers":{"swarm":{"command":"secret"}}}`)
	r.write(piSkill, "secret")
	r.write(opencodeFile, "{secret}")
	for _, s := range Inspect(r.opts(force)) {
		if s.Installed || !s.Conflict || s.Detail == "" || strings.Contains(s.Detail, "secret") {
			t.Errorf("custom config incorrectly reported: %+v", s)
		}
	}
}

func TestInspectHookConflict(t *testing.T) {
	r := newRig(t)
	r.bins = Harnesses
	if out, ok := r.install(); !ok {
		t.Fatal(out)
	}
	r.write(".claude/settings.json", "[]")
	r.write(".codex/hooks.json", `{"hooks":42}`)
	r.write(".gemini/config/hooks.json", `{"swarm":{"custom":true}}`)
	r.write(".pi/agent/extensions/swarm-context.js", "custom")
	for _, skip := range []bool{false, true} {
		o := r.opts()
		o.NoHooks = skip
		for _, s := range Inspect(o) {
			if s.Harness == "opencode" {
				continue
			}
			if !s.Installed || s.Conflict == skip || s.Hooks {
				t.Errorf("skip=%t: %+v", skip, s)
			}
		}
	}
}

func TestSkipLink(t *testing.T) {
	r := newRig(t)
	r.vars["PATH"] = r.path(".local/bin")
	const path = ".local/bin/swarm"
	skip := func(o *Options) { o.SkipLink = true }
	if out, ok := r.install(skip); !ok || !r.missing(path) {
		t.Fatalf("unexpected link: %s", out)
	}
	r.install()
	r.uninstall(skip)
	if got, err := os.Readlink(r.path(path)); err != nil || got != testBinary {
		t.Errorf("link changed: %s %v", got, err)
	}
}

func TestRequireAll(t *testing.T) {
	r := newRig(t)
	strict := func(o *Options) { o.RequireAll = true }
	r.write(piSkill, "keep me")
	if out, ok := r.install(only("pi"), strict); ok {
		t.Fatalf("accepted foreign skill: %s", out)
	}
	if out, ok := r.uninstall(only("pi"), strict); ok || r.read(piSkill) != "keep me" {
		t.Fatalf("foreign skill removal: %s", out)
	}
	r.bins = []string{"claude"}
	if out, ok := r.install(only("claude"), strict); !ok {
		t.Fatal(out)
	}
	r.bins = nil
	if err := os.RemoveAll(r.path(".claude")); err != nil {
		t.Fatal(err)
	}
	if out, ok := r.uninstall(only("claude"), strict); ok {
		t.Fatalf("accepted missing Claude CLI: %s", out)
	}
	for _, s := range Inspect(r.opts()) {
		if s.Harness == "claude" && (s.Available || !s.ManagedMCP || s.Installed) {
			t.Fatalf("orphaned MCP registration not detected: %+v", s)
		}
	}
}

func TestInspectCurrentBinaryAndRoot(t *testing.T) {
	r := newRig(t)
	r.bins = Harnesses
	r.vars["CODEX_HOME"] = r.path("custom")
	r.write("bin/swarm", "")
	if err := os.Symlink(r.path("bin/swarm"), r.path("alias")); err != nil {
		t.Fatal(err)
	}
	if out, ok := r.install(binary(r.path("bin/swarm"))); !ok {
		t.Fatal(out)
	}
	r.write(piSkill, skillMarker+"\nold content")
	for _, s := range Inspect(r.opts(binary(r.path("alias")))) {
		if !s.CurrentBinary || !s.ManagedMCP || s.Installed || s.Conflict {
			t.Errorf("binary alias: %+v", s)
		}
		if s.Harness == "codex" && s.Root != r.path("custom") {
			t.Errorf("profile root: %+v", s)
		}
	}
	for _, s := range Inspect(r.opts(binary(r.path("bin/swarm")))) {
		if !s.CurrentBinary || s.Installed != (s.Harness != "pi") {
			t.Errorf("binary with stale skill: %+v", s)
		}
	}
}

func TestSkipHarnessesRemovesOnlyService(t *testing.T) {
	r := newRig(t)
	r.bins = []string{"systemctl", "pi"}
	if out, ok := r.install(service); !ok {
		t.Fatal(out)
	}
	before := r.read(piFile)
	if out, ok := r.uninstall(func(o *Options) { o.SkipLink, o.SkipHarnesses = true, true }); !ok {
		t.Fatal(out)
	}
	if r.enabled || !r.missing(".config/systemd/user/swarm.service") || r.read(piFile) != before || r.missing(piSkill) {
		t.Fatal("expected service removal without changing assistant files")
	}
}
