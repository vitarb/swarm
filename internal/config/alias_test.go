package config

import (
	"strings"
	"testing"
)

func TestNodePriorityAliasesAndSummaryResolution(t *testing.T) {
	c := mustLoad(t, setup{machine: `
[node]
priority = 10
summary_model = "auto"

[node.harness.pi.aliases]
fast = "local/fast-model"
heavy = "local/heavy-model"

[defaults.pi]
model = "fast"
`})
	if c.Node.Priority != 10 {
		t.Fatalf("Node.Priority = %d, want 10", c.Node.Priority)
	}
	if got := c.Node.Harness.Pi.Aliases["fast"]; got != "local/fast-model" {
		t.Fatalf("Pi alias fast = %q", got)
	}
	// summary_model = "auto" resolves machine defaults.pi.model through Pi aliases.
	if got := c.NodeConfig().SummaryModel; got != "local/fast-model" {
		t.Fatalf("NodeConfig().SummaryModel = %q, want local/fast-model", got)
	}

	// Explicit alias in node.summary_model resolves to its concrete selector too.
	cExplicit := mustLoad(t, setup{machine: `
[node]
priority = -5
summary_model = "fast"

[node.harness.pi.aliases]
fast = "local/fast-model"
`})
	if cExplicit.Node.Priority != -5 {
		t.Fatalf("negative priority = %d, want -5", cExplicit.Node.Priority)
	}
	if got := cExplicit.NodeConfig().SummaryModel; got != "local/fast-model" {
		t.Fatalf("explicit alias SummaryModel = %q", got)
	}

	// Project defaults.pi.model cannot trigger summary_model = "auto".
	cProj := mustLoad(t, setup{
		machine: "[node.harness.pi.aliases]\nfast = \"local/fast-model\"\n",
		project: "[defaults.pi]\nmodel = \"fast\"\n",
	})
	if got := cProj.NodeConfig().SummaryModel; got != "" {
		t.Fatalf("project defaults.pi.model must not set SummaryModel, got %q", got)
	}

	// Validation rejects bad aliases, bad targets, and project-layer priority/aliases.
	bad := []struct {
		name string
		s    setup
		want string
	}{
		{"alias with slash", setup{machine: "[node.harness.pi.aliases]\n\"a/b\" = \"local/fast-model\""}, "single-segment name"},
		{"alias with wildcard", setup{machine: "[node.harness.pi.aliases]\n\"fast*\" = \"local/fast-model\""}, "single-segment name"},
		{"alias empty target", setup{machine: "[node.harness.pi.aliases]\nfast = \"\""}, "invalid target model"},
		{"alias wildcard target", setup{machine: "[node.harness.pi.aliases]\nfast = \"*\""}, "invalid target model"},
		{"alias whitespace target", setup{machine: "[node.harness.pi.aliases]\nfast = \"local/a b\""}, "invalid target model"},
		{"project priority rejected", setup{project: "[node]\npriority = 5"}, "machine configuration"},
		{"project aliases rejected", setup{project: "[node.harness.pi.aliases]\nfast = \"local/fast\""}, "machine configuration"},
		{"summary_model unresolved bare alias", setup{machine: "[node]\nsummary_model = \"missing\""}, "node.summary_model"},
	}
	for _, tc := range bad {
		_, err := tc.s.load(t)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want substring %q", tc.name, err, tc.want)
		}
	}
}
