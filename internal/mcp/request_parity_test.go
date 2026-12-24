package mcp

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/client"
)

// CLI and MCP share Lead requests. Catch new request fields missing from the
// MCP schema even when the tools/list golden has been intentionally updated.
func TestSharedRequestParameters(t *testing.T) {
	lead := &fakeLead{}
	seen := map[string]bool{}
	for _, tool := range leadTools(lead) {
		t.Run(tool.name, func(t *testing.T) {
			// Observe the actual method so there is no second tool registry.
			before := len(lead.Calls())
			if _, err := tool.run(t.Context(), &call{args: []byte("{}")}); err != nil {
				t.Fatal(err)
			}
			calls := lead.Calls()
			if len(calls) != before+1 {
				t.Fatalf("expected one Lead call, got %v", calls[before:])
			}
			method, _, _ := strings.Cut(calls[before], " ")
			if seen[method] {
				t.Errorf("multiple tools call Lead.%s", method)
			}
			seen[method] = true
			m, ok := reflect.TypeFor[client.Lead]().MethodByName(method)
			if !ok {
				t.Fatalf("missing Lead method %s", method)
			}
			var want, got []string
			for _, field := range reflect.VisibleFields(m.Type.In(1)) {
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				// Leases and forced close are operator CLI options. Flows
				// require a checkout and do not accept a workspace override.
				if name == "-" || name == "lease" || method == "CloseRun" && name == "force" ||
					method == "SpawnFlow" && name == "workspace" {
					continue
				}
				want = append(want, name)
			}
			for _, p := range tool.params {
				got = append(got, p.name)
			}
			slices.Sort(want)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("MCP exposes %v, Lead.%s expects %v", got, method, want)
			}
		})
	}
	if len(seen) != reflect.TypeFor[client.Lead]().NumMethod() {
		t.Errorf("incomplete Lead method coverage: %v", seen)
	}
}
