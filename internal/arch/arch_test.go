// Package arch holds no code: its test enforces the layer boundaries from
// docs/architecture.md over the module's real import graph.
package arch

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/harness"
	"github.com/vitarb/swarm/internal/install"
	"github.com/vitarb/swarm/internal/mcp"
	"github.com/vitarb/swarm/internal/stream"
)

const module = "github.com/vitarb/swarm"

// anything stands for every package of the module other than the rule's own.
const anything = "*"

// rules is the architecture doc's layer table as import restrictions. Names
// are relative to github.com/vitarb/swarm/internal/ and cover subpackages.
var rules = []struct {
	pkgs    []string
	deny    []string
	stdOnly bool // nothing outside the standard library either
}{
	{pkgs: []string{"model"}, deny: []string{anything}, stdOnly: true},
	{pkgs: []string{"stream", "scrub"}, deny: []string{anything}},
	{pkgs: []string{"api", "authz", "config", "store"}, deny: []string{"server", "node", "inference", "runtime", "repo", "harness", "stream", "scrub", "client", "mcp", "ui", "tui", "install"}},
	{pkgs: []string{"harness", "stream"}, deny: []string{"server", "node", "store", "api", "client", "mcp", "runtime", "repo", "config"}},
	{pkgs: []string{"node", "inference", "runtime", "repo", "scrub"}, deny: []string{"server", "store"}},
	{pkgs: []string{"server"}, deny: []string{"node", "inference", "runtime"}},
	{pkgs: []string{"client", "mcp"}, deny: []string{"server", "store", "node", "inference", "runtime", "harness", "stream", "ui", "tui", "install"}},
	{pkgs: []string{"ui", "tui"}, deny: []string{"server", "store", "node", "runtime", "harness", "stream", "mcp"}},
	{pkgs: []string{"scaletest"}, deny: []string{"server", "store", "node", "runtime", "client", "mcp", "ui", "tui", "install"}},
	{pkgs: []string{"install"}, deny: []string{"server", "node", "store", "runtime", "repo", "harness", "stream", "api", "client", "mcp", "ui"}},
}

type pkgInfo struct {
	standard bool
	deps     []string // transitive, from go list
}

// graph lists every package the module builds, with its transitive imports.
func graph(t *testing.T) map[string]pkgInfo {
	t.Helper()
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not on PATH")
	}
	// -e: a package another change has broken still lists its imports.
	out, err := exec.Command(gobin, "list", "-e", "-deps",
		"-f", `{{.ImportPath}}|{{.Standard}}|{{join .Deps " "}}`, module+"/...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	g := map[string]pkgInfo{}
	for line := range strings.Lines(strings.TrimSpace(string(out))) {
		path, rest, _ := strings.Cut(strings.TrimSpace(line), "|")
		std, deps, _ := strings.Cut(rest, "|")
		g[path] = pkgInfo{standard: std == "true", deps: strings.Fields(deps)}
	}
	return g
}

func within(pkg, root string) bool { return pkg == root || strings.HasPrefix(pkg, root+"/") }

func TestLayerBoundaries(t *testing.T) {
	g := graph(t)
	var names []string
	for _, r := range rules {
		names = append(names, r.pkgs...)
	}
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		root := module + "/internal/" + name
		t.Run(name, func(t *testing.T) {
			var pkgs []string
			for p := range g {
				if within(p, root) {
					pkgs = append(pkgs, p)
				}
			}
			if len(pkgs) == 0 {
				t.Skipf("%s does not exist yet", root)
			}
			slices.Sort(pkgs)
			for _, r := range rules {
				if !slices.Contains(r.pkgs, name) {
					continue
				}
				for _, p := range pkgs {
					for _, dep := range g[p].deps {
						if why := violation(g, root, dep, r.deny, r.stdOnly); why != "" {
							t.Errorf("%s imports %s (%s)", p, dep, why)
						}
					}
				}
			}
		})
	}
}

// TestViolation checks the rules independently of the current package graph.
func TestViolation(t *testing.T) {
	g := map[string]pkgInfo{"fmt": {standard: true}}
	tests := []struct {
		root, dep string
		deny      []string
		stdOnly   bool
		bad       bool
	}{
		{"github.com/vitarb/swarm/internal/model", "fmt", []string{anything}, true, false},
		{"github.com/vitarb/swarm/internal/model", "github.com/vitarb/swarm/internal/config", []string{anything}, true, true},
		{"github.com/vitarb/swarm/internal/model", "github.com/x/y", []string{anything}, true, true},
		{"github.com/vitarb/swarm/internal/stream", "github.com/vitarb/swarm/internal/stream/claude", []string{anything}, false, false},
		{"github.com/vitarb/swarm/internal/stream", "github.com/x/y", []string{anything}, false, false},
		{"github.com/vitarb/swarm/internal/server", "github.com/vitarb/swarm/internal/node/spool", []string{"node", "inference", "runtime"}, false, true},
		{"github.com/vitarb/swarm/internal/server", "github.com/vitarb/swarm/internal/nodes", []string{"node"}, false, false},
		{"github.com/vitarb/swarm/internal/harness", "github.com/vitarb/swarm/internal/model", []string{"server", "config"}, false, false},
	}
	for _, tt := range tests {
		if got := violation(g, tt.root, tt.dep, tt.deny, tt.stdOnly) != ""; got != tt.bad {
			t.Errorf("violation(%s -> %s) = %v, want %v", tt.root, tt.dep, got, tt.bad)
		}
	}
}

// violation says why root may not depend on dep, or "" if it may.
func violation(g map[string]pkgInfo, root, dep string, deny []string, stdOnly bool) string {
	inModule := within(dep, module)
	for _, d := range deny {
		if d == anything && inModule && !within(dep, root) {
			return "must import nothing from the module"
		}
		if d != anything && within(dep, module+"/internal/"+d) {
			return "layer boundary: never imports internal/" + d
		}
	}
	if stdOnly && !inModule && !g[dep].standard {
		return "standard library only"
	}
	return ""
}

// The adapter, config and stream layers have separate import boundaries.
// A worker must be selectable, launchable and observable under the same name.
func TestWorkerHarnesses(t *testing.T) {
	var configured []string
	for name := range (config.ByHarness[struct{}]{}).All() {
		configured = append(configured, name)
		adapter, ok := harness.Get(name, nil)
		if !ok || adapter.Name() != name || adapter.Driver().Name() != name {
			t.Errorf("missing or mismatched worker adapter or driver for %q", name)
		}
	}
	slices.Sort(configured)
	for layer, names := range map[string][]string{"adapter": harness.Names, "stream": stream.Harnesses[:]} {
		if !slices.Equal(configured, slices.Sorted(slices.Values(names))) {
			t.Errorf("config workers %v differ from %s workers %v", configured, layer, names)
		}
	}
}

// Codex auto-approvals live in internal/install while MCP tools live in
// internal/mcp; verify they stay aligned and apply_patch is never auto-approved.
func TestCodexApprovedToolsMatchMCP(t *testing.T) {
	lead := mcp.LeadToolNames()
	approved := install.CodexApproved()
	for _, name := range approved {
		if !slices.Contains(lead, name) {
			t.Errorf("codexApproved contains unknown MCP tool %q (not in %v)", name, lead)
		}
		if name == "apply_patch" {
			t.Errorf("codexApproved must never include apply_patch")
		}
	}
	if !slices.Contains(approved, "interrupt_agent") {
		t.Errorf("codexApproved missing interrupt_agent")
	}
}

// Every top-level internal/<pkg> package (other than arch itself) must appear
// in rules so new packages cannot bypass boundary enforcement silently.
func TestAllInternalPackagesCovered(t *testing.T) {
	g := graph(t)
	covered := map[string]bool{"arch": true}
	for _, r := range rules {
		for _, name := range r.pkgs {
			covered[name] = true
		}
	}
	prefix := module + "/internal/"
	for p := range g {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		top, _, _ := strings.Cut(strings.TrimPrefix(p, prefix), "/")
		if !covered[top] {
			t.Errorf("internal/%s has no entry in internal/arch rules", top)
		}
	}
}
