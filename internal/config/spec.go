package config

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// CheckoutSpec resolves the workspace once for a new run and explains the
// dependency choice. Only the built-in default may drop an empty bind.
func (c *Config) CheckoutSpec(origin model.Origin) (model.RunSpec, string) {
	spec := c.RunSpec()
	spec.Workspace.Origin = &origin
	source, _ := c.Origin("workspace.deps")
	if source.Layer != LayerDefault || spec.Workspace.Deps != model.DepsBind {
		return spec, string(source.Layer) + " setting"
	}
	for _, name := range spec.Workspace.BindDirs {
		_, err := os.Lstat(filepath.Join(origin.Path, name))
		if err == nil {
			return spec, "found " + name
		}
		if !os.IsNotExist(err) {
			return spec, "cannot inspect " + name
		}
	}
	spec.Workspace.Deps = model.DepsNone
	return spec, "no bind directories present"
}

// ScratchSpec applies the machine's worker and cache settings without a checkout.
func (c *Config) ScratchSpec() model.RunSpec {
	spec := c.RunSpec()
	spec.Workspace = model.Workspace{
		Deps:          model.DepsNone,
		Scratch:       true,
		AllowBinaries: spec.Workspace.AllowBinaries,
		IsolateCaches: spec.Workspace.IsolateCaches,
		RunBuildCache: spec.Workspace.RunBuildCache,
	}
	spec.Checks = nil
	spec.Repo = "scratch"
	return spec
}

// RunSpec resolves the run sections into a spec. It is deterministic: checks
// are sorted by name and nothing aliases the Config. Goal, Repo and
// Workspace.Origin are the caller's to fill.
func (c *Config) RunSpec() model.RunSpec {
	d := c.Defaults
	spec := model.RunSpec{
		Defaults: model.Defaults{
			Harness: d.Harness,
			Resources: model.Resources{
				CPU:            d.CPU,
				MemoryMiB:      d.MemoryMiB,
				PIDs:           d.PIDs,
				TimeoutSeconds: d.TimeoutSeconds,
			},
		},
		Workspace: model.Workspace{
			Deps:          c.Workspace.Deps,
			BindDirs:      cloneList(c.Workspace.BindDirs),
			AllowBinaries: cloneList(c.Workspace.AllowBinaries),
			GitBaseline:   c.Workspace.GitBaseline,
			IsolateCaches: c.Workspace.IsolateCaches,
			RunBuildCache: c.Workspace.RunBuildCache,
		},
		Policy: model.Policy{
			MaxParallel:           c.Policy.MaxParallel,
			MaxTasks:              c.Policy.MaxTasks,
			MaxDepth:              c.Policy.MaxDepth,
			MaxAttempts:           c.Policy.MaxAttempts,
			PendingTimeoutSeconds: c.Policy.PendingTimeoutSeconds,
		},
		Placement: model.Placement{
			Node:   model.NodeID(c.Placement.Node),
			Labels: cloneLabels(c.Placement.Labels),
		},
	}
	for name, h := range d.All() {
		if h.Model == "" && h.Effort == "" {
			continue
		}
		if spec.Defaults.Harnesses == nil {
			spec.Defaults.Harnesses = map[string]model.HarnessDefaults{}
		}
		spec.Defaults.Harnesses[name] = model.HarnessDefaults{Model: h.Model, Effort: h.Effort}
	}
	if c.Workspace.Deps == model.DepsSetup {
		spec.Workspace.Setup = &model.Setup{Command: c.Workspace.Setup.Command}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Roles)) {
		role := c.Roles[name]
		if spec.Roles == nil {
			spec.Roles = map[string]model.RoleSpec{}
		}
		var ro *bool
		if role.ReadOnly != nil {
			v := *role.ReadOnly
			ro = &v
		}
		var mc *int
		if role.MaxChildren != nil {
			v := *role.MaxChildren
			mc = &v
		}
		spec.Roles[name] = model.RoleSpec{
			Description: role.Description,
			Harness:     role.Harness,
			Model:       role.Model,
			Models:      cloneList(role.Models),
			Effort:      role.Effort,
			ReadOnly:    ro,
			MaxChildren: mc,
			Resources: model.Resources{
				CPU:            or(role.CPU, 0),
				MemoryMiB:      or(role.MemoryMiB, 0),
				PIDs:           or(role.PIDs, 0),
				TimeoutSeconds: or(role.TimeoutSeconds, 0),
			},
			Placement: model.Placement{
				Node:   model.NodeID(role.Node),
				Labels: cloneLabels(role.Labels),
			},
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Checks)) {
		ch := c.Checks[name]
		// A check inherits the default caps it does not set.
		r := spec.Defaults.Resources
		r.CPU = or(ch.CPU, r.CPU)
		r.MemoryMiB = or(ch.MemoryMiB, r.MemoryMiB)
		r.PIDs = or(ch.PIDs, r.PIDs)
		r.TimeoutSeconds = or(ch.TimeoutSeconds, r.TimeoutSeconds)
		spec.Checks = append(spec.Checks, model.CheckSpec{
			Name:      name,
			Command:   ch.Command,
			Required:  ch.Required,
			Offline:   ch.Offline,
			Resources: r,
		})
	}
	return spec
}

func or[T any](p *T, def T) T {
	if p != nil {
		return *p
	}
	return def
}

// cloneList and cloneLabels copy, and turn empty into nil so equal
// configurations give equal specs.
func cloneList(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return slices.Clone(s)
}

func cloneLabels(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

// NodeConfig resolves auto (and Pi model aliases) only from the operator's
// machine config. A project, call override, bare model name or provider
// wildcard cannot choose what a node will run in the background.
func (c *Config) NodeConfig() Node {
	n := c.Node
	if n.SummaryModel == "auto" {
		n.SummaryModel = ""
		if o, _ := c.Origin("defaults.pi.model"); o.Layer == LayerMachine {
			m := resolvePiAlias(c.Defaults.Pi.Model, n.Harness.Pi.Aliases)
			if exactSelector(m) {
				n.SummaryModel = m
			}
		}
	} else if n.SummaryModel != "" {
		if m := resolvePiAlias(n.SummaryModel, n.Harness.Pi.Aliases); exactSelector(m) {
			n.SummaryModel = m
		}
	}
	return n
}

func resolvePiAlias(modelName string, aliases map[string]string) string {
	if target, ok := aliases[modelName]; ok && target != "" {
		return target
	}
	return modelName
}

func exactSelector(m string) bool {
	provider, id, _ := strings.Cut(m, "/")
	return provider != "" && id != "" && !strings.ContainsAny(m, "* \t\r\n")
}

// validate checks what model.RunSpec.Validate cannot: required check
// commands, the harness names only config knows, and the machine sections.
func (c *Config) validate() error {
	fail := func(key, format string, args ...any) error {
		return fmt.Errorf("%s: %s: %s", c.leaves[key].origin.where(), key, fmt.Sprintf(format, args...))
	}
	if err := c.requireCommands(); err != nil {
		return err
	}
	if err := c.validateRoles(fail); err != nil {
		return err
	}
	if c.Workspace.Deps == model.DepsSetup && c.Workspace.Setup.Command == "" {
		return fmt.Errorf(`%s: workspace.deps = "setup" needs the command that installs the dependencies: set [workspace.setup] command`,
			c.leaves["workspace.deps"].origin.where())
	}
	if c.Defaults.Harness != model.AutoHarness && !ValidHarness(c.Defaults.Harness) {
		return fail("defaults.harness", "%q is not one of auto, claude, codex, agy, pi", c.Defaults.Harness)
	}
	if c.Defaults.WaitStallSeconds < 0 {
		return fail("defaults.wait_stall_seconds", "must not be negative")
	}
	if u, err := url.Parse(c.Client.Server); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fail("client.server", "%q is not an http:// or https:// URL", c.Client.Server)
	}
	if _, port, err := net.SplitHostPort(c.Server.Listen); err != nil || !validPort(port) {
		return fail("server.listen", "%q is not a host:port address", c.Server.Listen)
	}
	if c.Server.RetentionHours < 1 {
		return fail("server.retention_hours", "must be at least 1")
	}
	for name, h := range c.Server.Harness.All() {
		if h.MaxConcurrent < 0 {
			return fail("server.harness."+name+".max_concurrent", "must not be negative")
		}
	}
	n := c.Node
	if m := n.SummaryModel; m != "" && m != "auto" && !exactSelector(resolvePiAlias(m, n.Harness.Pi.Aliases)) {
		return fail("node.summary_model", "want auto, an exact Pi provider/model (or Pi alias to one), or an empty string, got %q", m)
	}
	switch {
	case n.Name != "" && !model.ValidName(n.Name):
		return fail("node.name", "%q is not a valid node name (lowercase letters, digits, '.', '_', '-')", n.Name)
	case n.MaxTasks < 1:
		return fail("node.max_tasks", "must be at least 1")
	case n.CPU < 0:
		return fail("node.cpu", "must not be negative")
	case n.MemoryMiB < 0:
		return fail("node.memory_mib", "must not be negative")
	case n.CPUOvercommit < 1:
		return fail("node.cpu_overcommit", "must be at least 1.0")
	}
	for _, entry := range n.ROMounts {
		src, dst, hasDst := strings.Cut(entry, ":")
		if src == "" || (!strings.HasPrefix(src, "/") && !strings.HasPrefix(src, "~/")) {
			return fail("node.ro_mounts", "entry %q source must be absolute or start with ~/", entry)
		}
		if hasDst && !strings.HasPrefix(dst, "/") {
			return fail("node.ro_mounts", "entry %q target must be an absolute path", entry)
		}
	}
	for _, port := range n.LoopbackPorts {
		if port < 1 || port > 65535 {
			return fail("node.loopback_ports", "port %d must be in 1..65535", port)
		}
	}
	for _, note := range n.BriefNotes {
		if strings.TrimSpace(note) == "" {
			return fail("node.brief_notes", "entries must be non-empty")
		}
		if strings.ContainsAny(note, "\r\n") {
			return fail("node.brief_notes", "entry %q must be a single line", note)
		}
	}
	return nil
}

func (c *Config) validateRoles(fail func(key, format string, args ...any) error) error {
	for _, name := range slices.Sorted(maps.Keys(c.roles)) {
		if !model.ValidName(name) {
			key := joinKey([]string{"roles", name})
			return fmt.Errorf("%s: [%s]: %q is not a valid role name", c.roles[name].where(), key, name)
		}
		r := c.Roles[name]
		if r.Harness == "" && r.Model == "" && len(r.Models) == 0 && r.Effort == "" &&
			r.ReadOnly == nil && r.MaxChildren == nil &&
			r.CPU == nil && r.MemoryMiB == nil && r.PIDs == nil && r.TimeoutSeconds == nil &&
			r.Node == "" && len(r.Labels) == 0 {
			key := joinKey([]string{"roles", name})
			return fmt.Errorf("%s: [%s] has no settings", c.roles[name].where(), key)
		}
		if r.Model != "" && len(r.Models) > 0 {
			return fail(joinKey([]string{"roles", name, "models"}), "cannot set both model and models")
		}
		if r.Harness != "" && !ValidHarness(r.Harness) {
			return fail(joinKey([]string{"roles", name, "harness"}), "%q is not one of claude, codex, agy, pi", r.Harness)
		}
	}
	return nil
}

func validPort(s string) bool {
	p, err := strconv.Atoi(s)
	return err == nil && p > 0 && p < 65536
}
