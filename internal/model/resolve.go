package model

import (
	"maps"
	"slices"
)

// ResolveOptions carries explicit presence-aware overrides for fields whose
// zero value (false or 0) differs from "omitted" when a role provides defaults.
type ResolveOptions struct {
	ReadOnly    *bool
	MaxChildren *int
}

// ResolveTask fills what a declaration left empty from the task's role (if any)
// and the run's defaults, so that the spec stored in task.declared is complete.
// It never fails; the caller validates the result.
func ResolveTask(run *RunSpec, in TaskSpec) TaskSpec {
	var opts ResolveOptions
	if in.ReadOnly {
		v := true
		opts.ReadOnly = &v
	}
	if in.MaxChildren != 0 {
		v := in.MaxChildren
		opts.MaxChildren = &v
	}
	return ResolveTaskWith(run, in, opts)
}

// ApplyChildDefaults fills omitted execution and resource fields on a child
// agent task from its authenticated parent's frozen ChildRole and
// ChildResources before ResolveTaskWith runs.
//
// Independent per-field precedence:
//   - Execution: explicit child role/harness > parent.ChildRole > run defaults.
//     When a child specifies only model/models without role or harness, it
//     inherits parent.ChildRole (preserving its harness/authority defaults)
//     while keeping the explicit child model override.
//   - Resources: explicit child field > parent.ChildResources > selected role > run defaults.
func ApplyChildDefaults(parent *TaskSpec, in TaskSpec) TaskSpec {
	out := in.Clone()
	if parent == nil {
		return out
	}
	if out.Kind != "" && out.Kind != KindAgent {
		return out
	}
	if out.Role == "" && out.Harness == "" && parent.ChildRole != "" {
		out.Role = parent.ChildRole
	}
	if out.Track == "" && parent.Track != "" {
		out.Track = parent.Track
	}
	if parent.Isolated {
		out.Isolated = true
	}
	out.Resources = fillResources(out.Resources, parent.ChildResources)
	return out
}

// PropagateChildDefaults fills omitted downstream ChildRole and sparse
// ChildResources on a resolved delegating child (Depth-2 sub-lead) AFTER
// ResolveTaskWith has computed its effective MaxChildren from explicit
// overrides and role defaults. Never inherits MaxChildren itself.
func PropagateChildDefaults(parent *TaskSpec, resolved TaskSpec) TaskSpec {
	if parent == nil || (resolved.Kind != "" && resolved.Kind != KindAgent) || resolved.MaxChildren <= 0 {
		return resolved
	}
	out := resolved.Clone()
	if out.ChildRole == "" && parent.ChildRole != "" {
		out.ChildRole = parent.ChildRole
	}
	out.ChildResources = fillResources(out.ChildResources, parent.ChildResources)
	return out
}

// ResolveTaskWith resolves a TaskSpec using presence-aware overrides with
// strict precedence:
//
//	explicit field > run.Roles[in.Role] > run.Defaults.Harnesses[harness] > run.Defaults / run.Placement
func ResolveTaskWith(run *RunSpec, in TaskSpec, opts ResolveOptions) TaskSpec {
	out := in.Clone()
	if out.Kind == "" {
		out.Kind = KindAgent
	}
	var role RoleSpec
	var hasRole bool
	if out.Kind == KindAgent && out.Role != "" {
		role, hasRole = run.Roles[out.Role]
	}
	switch out.Kind {
	case KindAgent:
		if out.Harness == "" && hasRole {
			out.Harness = role.Harness
		}
		if out.Harness == "" {
			out.Harness = run.Defaults.Harness
		}
		// Only inherit role model/effort when the role didn't pin a different harness.
		roleMatchesHarness := hasRole && (role.Harness == "" || role.Harness == out.Harness)
		hd := run.Defaults.Harnesses[out.Harness]
		if out.Model != "" {
			out.Models = nil
		} else if len(out.Models) == 0 && roleMatchesHarness {
			if len(role.Models) > 0 {
				out.Models = slices.Clone(role.Models)
			} else {
				out.Model = role.Model
			}
		}
		if out.Model == "" && len(out.Models) == 0 {
			out.Model = hd.Model
		}
		if out.Effort == "" && roleMatchesHarness {
			out.Effort = role.Effort
		}
		if out.Effort == "" {
			out.Effort = hd.Effort
		}
		switch {
		case opts.ReadOnly != nil:
			out.ReadOnly = *opts.ReadOnly
		case hasRole && role.ReadOnly != nil:
			out.ReadOnly = *role.ReadOnly
		default:
			out.ReadOnly = false
		}
		switch {
		case opts.MaxChildren != nil:
			out.MaxChildren = *opts.MaxChildren
		case hasRole && role.MaxChildren != nil:
			out.MaxChildren = *role.MaxChildren
		default:
			out.MaxChildren = 0
		}
		if hasRole {
			out.Resources = fillResources(out.Resources, role.Resources)
		}
	case KindCheck:
		if c, ok := run.Check(out.Check); ok && out.Command == "" {
			out.Command = c.Command
			out.Offline = out.Offline || c.Offline
			out.Resources = fillResources(out.Resources, c.Resources)
		}
	}
	out.Resources = fillResources(out.Resources, run.Defaults.Resources)
	if len(out.Placement.Labels) == 0 && out.Placement.Node == "" {
		if hasRole && (len(role.Placement.Labels) > 0 || role.Placement.Node != "") {
			out.Placement = Placement{Labels: maps.Clone(role.Placement.Labels), Node: role.Placement.Node}
		} else {
			out.Placement = Placement{Labels: maps.Clone(run.Placement.Labels), Node: run.Placement.Node}
		}
	}
	return out
}

// fillResources replaces each zero field of r with the field of def.
func fillResources(r, def Resources) Resources {
	if r.CPU == 0 {
		r.CPU = def.CPU
	}
	if r.MemoryMiB == 0 {
		r.MemoryMiB = def.MemoryMiB
	}
	if r.PIDs == 0 {
		r.PIDs = def.PIDs
	}
	if r.TimeoutSeconds == 0 {
		r.TimeoutSeconds = def.TimeoutSeconds
	}
	return r
}
