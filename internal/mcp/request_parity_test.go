package mcp

import (
	"reflect"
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
			checkParameters(t, m.Type.In(1), tool.params)
		})
	}
	if len(seen) != reflect.TypeFor[client.Lead]().NumMethod() {
		t.Errorf("incomplete Lead method coverage: %v", seen)
	}
}

// Check nested batch tasks, flow slices and step resources against the same
// request types that the CLI sends. A matching field name alone doesn't
// guarantee that a valid MCP input will decode into its Go destination.
func checkParameters(t *testing.T, request reflect.Type, params []param) {
	t.Helper()
	fields := map[string]reflect.Type{}
	for _, field := range reflect.VisibleFields(request) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		// Leases and forced close are operator options. Flows require a
		// checkout. Child resource defaults come from flows or a JSON plan.
		if name == "-" || name == "lease" ||
			request == reflect.TypeFor[client.CloseRunRequest]() && name == "force" ||
			request == reflect.TypeFor[client.SpawnFlowRequest]() && name == "workspace" ||
			request == reflect.TypeFor[client.BatchTaskSpec]() && name == "child_resources" {
			continue
		}
		fields[name] = field.Type
	}
	for _, p := range params {
		typ, ok := fields[p.name]
		if !ok {
			t.Errorf("%s: unexpected or duplicate MCP parameter %q", request, p.name)
			continue
		}
		delete(fields, p.name)
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		var want kind
		switch typ {
		case reflect.TypeFor[bool]():
			want = kBool
		case reflect.TypeFor[string]():
			want = kString
		case reflect.TypeFor[int](), reflect.TypeFor[uint64]():
			want = kInt
		case reflect.TypeFor[float64]():
			want = kNumber
		case reflect.TypeFor[[]string]():
			want = kStrings
		case reflect.TypeFor[map[string]string]():
			want = kLabels
		default:
			switch {
			case typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.Struct:
				want = kObjects
			case typ.Kind() == reflect.Map && typ.Key().Kind() == reflect.String && typ.Elem().Kind() == reflect.Struct:
				want = kObjectMap
			default:
				t.Fatalf("%s.%s: unsupported request type %s", request, p.name, typ)
			}
			checkParameters(t, typ.Elem(), p.itemParams)
		}
		if p.kind != want {
			t.Errorf("%s.%s: MCP exposes %q, want %q for %s", request, p.name, p.kind, want, typ)
		}
	}
	for name := range fields {
		t.Errorf("%s: missing MCP parameter %q", request, name)
	}
}
