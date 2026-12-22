// Package config resolves swarm's layered configuration: built-in defaults,
// the machine file, the project's swarm.toml and call overrides, later layers
// winning per key. Machine sections ([client], [server], [node]) describe this
// computer and are refused in the project file and in call overrides; run
// sections resolve into a model.RunSpec.
package config

import (
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/vitarb/swarm/internal/model"
)

// AppName names the binary and its configuration and state directories.
const AppName = "swarm"

// Config is the effective configuration. The exported fields are the typed
// view; the schema in schema.go is derived from their toml tags.
type Config struct {
	Client    Client                `toml:"client"`
	Server    Server                `toml:"server"`
	Node      Node                  `toml:"node"`
	Defaults  Defaults              `toml:"defaults"`
	Roles     map[string]Role       `toml:"roles"`
	Flows     map[string]FlowPreset `toml:"flows"`
	Checks    map[string]Check      `toml:"checks"`
	Workspace Workspace             `toml:"workspace"`
	Policy    Policy                `toml:"policy"`
	Placement Placement             `toml:"placement"`

	leaves       map[string]leaf   // effective value and origin of every set key
	checks       map[string]Origin // each [checks.<name>] table and the layer that introduced it
	roles        map[string]Origin // each [roles.<name>] table and the layer that introduced it
	flows        map[string]Origin // each [flows.<name>] table and the layer that introduced it
	serverModels map[string]Origin // each [server.models.<key>] table and the layer that introduced it
	stateDir     string
}

// BuiltInFlowSpec defines static metadata for one canonical built-in DAG flow.
type BuiltInFlowSpec struct {
	Name        string
	ShortPrefix string
	Description string
	Steps       []string
	ScratchOK   bool
	DefaultGate bool
}

// BuiltInFlowSpecs is the canonical registry of built-in DAG flows.
var BuiltInFlowSpecs = []BuiltInFlowSpec{
	{
		Name:        "plan-review",
		ShortPrefix: "plan",
		Description: "Author plan -> independent review -> gated revise (read-only; works in repo or scratch)",
		Steps:       []string{"plan", "review", "revise"},
		ScratchOK:   true,
		DefaultGate: true,
	},
	{
		Name:        "implement-review",
		ShortPrefix: "impl",
		Description: "Implement (or parallel slices + integrate) -> read-only review -> gated fix",
		Steps:       []string{"impl", "integrate", "review", "fix"},
		ScratchOK:   false,
		DefaultGate: true,
	},
	{
		Name:        "implement-accept",
		ShortPrefix: "impl",
		Description: "Implement (or parallel slices -> fused or optional integrate) -> writable frontier acceptance review & surgical fix",
		Steps:       []string{"impl", "integrate", "accept"},
		ScratchOK:   false,
		DefaultGate: false,
	},
	{
		Name:        "implement-concurrent",
		ShortPrefix: "own",
		Description: "Writable frontier owner starts at t=0, delegates independent slices to workers (or works solo), pulls incrementally, and owns final acceptance (optional downstream finalize step when roles.finalize is set)",
		Steps:       []string{"impl", "accept", "finalize"},
		ScratchOK:   false,
		DefaultGate: false,
	},
	{
		Name:        "compare-judge",
		ShortPrefix: "cmp",
		Description: "Parallel isolated options -> judge verdict (read-only; works in repo or scratch)",
		Steps:       []string{"option", "judge"},
		ScratchOK:   true,
		DefaultGate: false,
	},
}

// BuiltInFlows lists the canonical built-in DAG flow names.
var BuiltInFlows = []string{"plan-review", "implement-review", "implement-accept", "implement-concurrent", "compare-judge"}

// BuiltInFlowByName returns the static spec for a canonical built-in flow.
func BuiltInFlowByName(name string) (BuiltInFlowSpec, bool) {
	for _, f := range BuiltInFlowSpecs {
		if f.Name == name {
			return f, true
		}
	}
	return BuiltInFlowSpec{}, false
}

// FlowPreset binds a built-in DAG flow to reusable role and gate defaults
// ([flows.<name>]). No conditional graph syntax is accepted here.
type FlowPreset struct {
	Flow        string            `toml:"flow"`
	Description string            `toml:"description"`
	Gate        *bool             `toml:"gate"`
	Roles       map[string]string `toml:"roles"`
}

type Client struct {
	Server    string `toml:"server"`
	TokenFile string `toml:"token_file"`
}

type Server struct {
	Listen         string                  `toml:"listen"`
	RetentionHours int                     `toml:"retention_hours"`
	Node           bool                    `toml:"node"`
	RequireAuth    bool                    `toml:"require_auth"`
	Harness        ByHarness[HarnessLimit] `toml:"harness"`
	Models         map[string]ModelProfile `toml:"models"`
	Scheduler      SchedulerConfig         `toml:"scheduler"`
}

// ModelProfile declares the operational 4-axis profile (quality, speed tier,
// billing/cost) for one canonical "<harness>:<selector>" model identity.
// Live capacity is always derived from fleet state rather than duplicated here.
type ModelProfile struct {
	QualityTier string   `toml:"quality_tier"` // standard | strong | frontier | apex
	SpeedTier   string   `toml:"speed_tier"`   // slow | medium | fast | very_fast
	Billing     string   `toml:"billing"`      // local | subscription | metered | unknown
	CostTier    string   `toml:"cost_tier"`    // free | low | frontier | apex
	FreshInput  *float64 `toml:"fresh_input"`  // USD per 1M uncached input tokens (metered)
	CacheRead   *float64 `toml:"cache_read"`   // USD per 1M cache read tokens (metered)
	CacheWrite  *float64 `toml:"cache_write"`  // USD per 1M cache write tokens (metered)
	Output      *float64 `toml:"output"`       // USD per 1M output tokens (metered)
	Source      string   `toml:"source"`       // tariff provenance label
	AsOf        string   `toml:"as_of"`        // quoted ISO date YYYY-MM-DD
}

// SchedulerConfig controls optional ETA scoring and bounded voluntary waiting.
type SchedulerConfig struct {
	Mode           string  `toml:"mode"`             // shadow | rank_fit | wait
	MaxWaitSeconds int     `toml:"max_wait_seconds"` // policy cap on voluntary deferral
	ETAMargin      float64 `toml:"eta_margin"`       // global-minimum uncertainty band (>= 1.0)
}

type HarnessLimit struct {
	MaxConcurrent int `toml:"max_concurrent"`
}

type Node struct {
	Name          string                 `toml:"name"`
	SummaryModel  string                 `toml:"summary_model"`
	AutoUpdate    bool                   `toml:"auto_update"`
	MaxTasks      int                    `toml:"max_tasks"`
	Priority      int                    `toml:"priority"`
	CPU           float64                `toml:"cpu"`
	MemoryMiB     int                    `toml:"memory_mib"`
	CPUOvercommit float64                `toml:"cpu_overcommit"`
	Toolchains    bool                   `toml:"toolchains"`
	Caches        bool                   `toml:"caches"`
	ROMounts      []string               `toml:"ro_mounts"`
	LoopbackPorts []int                  `toml:"loopback_ports"`
	BriefNotes    []string               `toml:"brief_notes"`
	Labels        map[string]string      `toml:"labels"`
	Harness       ByHarness[NodeHarness] `toml:"harness"`
	Model         map[string]ModelLimit  `toml:"model"`
}

type ModelLimit struct {
	MaxConcurrent    int      `toml:"max_concurrent"`
	SpeedTier        string   `toml:"speed_tier"`
	GPUSlots         []string `toml:"gpu_slots"`
	GPUUnconstrained bool     `toml:"gpu_unconstrained"`
}

type NodeHarness struct {
	Binary    string   `toml:"binary"`
	ExtraArgs []string `toml:"extra_args"`
	// MaxConcurrent caps how many attempts of this harness run at once on
	// this node; 0 means no limit.
	MaxConcurrent int `toml:"max_concurrent"`
	// Aliases maps logical single-segment model names (e.g. "fast") to this
	// node's concrete model selector (e.g. "local/fast-coder").
	Aliases map[string]string `toml:"aliases"`
}

type Defaults struct {
	Harness          string  `toml:"harness"`
	CPU              float64 `toml:"cpu"`
	MemoryMiB        int     `toml:"memory_mib"`
	PIDs             int     `toml:"pids"`
	TimeoutSeconds   int     `toml:"timeout_seconds"`
	WaitStallSeconds int     `toml:"wait_stall_seconds"`
	// Embedded so the tables sit directly under [defaults], as [defaults.claude].
	ByHarness[HarnessModel]
}

type HarnessModel struct {
	Model  string `toml:"model"`
	Effort string `toml:"effort"`
}

// Role is a named preset of agent execution defaults ([roles.<name>]).
// Optional scalar pointers distinguish explicit false/0 from omitted.
type Role struct {
	Description    string            `toml:"description"`
	Harness        string            `toml:"harness"`
	Model          string            `toml:"model"`
	Models         []string          `toml:"models"`
	Effort         string            `toml:"effort"`
	ReadOnly       *bool             `toml:"read_only"`
	MaxChildren    *int              `toml:"max_children"`
	CPU            *float64          `toml:"cpu"`
	MemoryMiB      *int              `toml:"memory_mib"`
	PIDs           *int              `toml:"pids"`
	TimeoutSeconds *int              `toml:"timeout_seconds"`
	Node           string            `toml:"node"`
	Labels         map[string]string `toml:"labels"`
}

// Check resources are pointers because an absent value inherits [defaults].
type Check struct {
	Command        string   `toml:"command"`
	Required       bool     `toml:"required"`
	Offline        bool     `toml:"offline"`
	CPU            *float64 `toml:"cpu"`
	MemoryMiB      *int     `toml:"memory_mib"`
	PIDs           *int     `toml:"pids"`
	TimeoutSeconds *int     `toml:"timeout_seconds"`
}

type Workspace struct {
	Deps          model.DepsMode `toml:"deps"`
	BindDirs      []string       `toml:"bind_dirs"`
	AllowBinaries []string       `toml:"allow_binaries"`
	GitBaseline   bool           `toml:"git_baseline"`
	IsolateCaches bool           `toml:"isolate_caches"`
	RunBuildCache bool           `toml:"run_build_cache"`
	Setup         Setup          `toml:"setup"`
}

type Setup struct {
	Command string `toml:"command"`
}

type Policy struct {
	MaxParallel           int `toml:"max_parallel"`
	MaxTasks              int `toml:"max_tasks"`
	MaxDepth              int `toml:"max_depth"`
	MaxAttempts           int `toml:"max_attempts"`
	PendingTimeoutSeconds int `toml:"pending_timeout_seconds"`
}

type Placement struct {
	Node   string            `toml:"node"`
	Labels map[string]string `toml:"labels"`
}

// ByHarness holds one value per supported harness. Fixed fields rather than a
// map make an unknown harness name an unknown table.
type ByHarness[T any] struct {
	Claude T `toml:"claude"`
	Codex  T `toml:"codex"`
	Agy    T `toml:"agy"`
	Pi     T `toml:"pi"`
}

// All yields every harness name with its value, in a fixed order.
func (b ByHarness[T]) All() iter.Seq2[string, T] {
	return func(yield func(string, T) bool) {
		_ = yield("claude", b.Claude) && yield("codex", b.Codex) &&
			yield("agy", b.Agy) && yield("pi", b.Pi)
	}
}

// Layer names where a value came from, lowest precedence first.
type Layer string

const (
	LayerDefault Layer = "default"
	LayerMachine Layer = "machine"
	LayerProject Layer = "project"
	LayerCall    Layer = "call"
)

// Origin is where an effective value was set. File is empty for the built-in
// defaults and for call overrides.
type Origin struct {
	Layer Layer
	File  string
}

// String is the form `config show --origin` prints.
func (o Origin) String() string {
	if o.File == "" {
		return string(o.Layer)
	}
	return string(o.Layer) + ": " + o.File
}

// where describes the origin for error messages.
func (o Origin) where() string {
	switch o.Layer {
	case LayerDefault:
		return "built-in defaults"
	case LayerCall:
		return "call override"
	}
	return fmt.Sprintf("%s file %s", o.Layer, o.File)
}

// Origin reports which layer set a dotted key, such as "policy.max_tasks" or
// "checks.test.command".
func (c *Config) Origin(key string) (Origin, bool) {
	l, ok := c.leaves[key]
	return l.origin, ok
}

// TokenFile is the client's token path, defaulting to <state dir>/token.
func (c *Config) TokenFile() string {
	if c.Client.TokenFile != "" || c.stateDir == "" {
		return c.Client.TokenFile
	}
	return filepath.Join(c.stateDir, "token")
}

// Options say where Load finds its layers.
type Options struct {
	// Env looks up environment variables (os.Getenv in production). Nil means
	// an empty environment, so no machine file is read.
	Env func(string) string
	// ProjectFile is the project's swarm.toml (see FindProjectFile); empty
	// means no project layer. A missing file is not an error.
	ProjectFile string
	// Overrides are call overrides, "dotted.key=value", applied in order.
	Overrides []string
}

// Load reads every layer, merges them and checks the result.
func Load(opts Options) (*Config, error) {
	env := opts.Env
	if env == nil {
		env = func(string) string { return "" }
	}
	c := &Config{
		leaves:       map[string]leaf{},
		checks:       map[string]Origin{},
		roles:        map[string]Origin{},
		flows:        map[string]Origin{},
		serverModels: map[string]Origin{},
		stateDir:     StateDir(env),
	}

	if err := c.merge(Origin{Layer: LayerDefault}, defaultTOML); err != nil {
		return nil, err
	}
	machineFile := MachineFile(env)
	projectFile := opts.ProjectFile
	if machineFile != "" && projectFile != "" && samePath(machineFile, projectFile) {
		projectFile = ""
	}
	for _, o := range []Origin{
		{Layer: LayerMachine, File: machineFile},
		{Layer: LayerProject, File: projectFile},
	} {
		if o.File == "" {
			continue
		}
		data, err := readOptional(o.File)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", o.where(), err)
		}
		if err := c.merge(o, data); err != nil {
			return nil, err
		}
	}
	for _, kv := range opts.Overrides {
		if err := c.mergeOverride(kv); err != nil {
			return nil, err
		}
	}

	c.populate()
	if err := c.validate(); err != nil {
		return nil, err
	}
	if err := c.validateServerPolicy(); err != nil {
		return nil, err
	}
	if err := c.validateNodeHarness(); err != nil {
		return nil, err
	}
	if err := c.validateFlows(); err != nil {
		return nil, err
	}
	spec := c.RunSpec()
	if err := spec.Validate(); err != nil {
		return nil, c.explain(err)
	}
	return c, nil
}

// validateNodeHarness checks the per-node harness, alias, and model limits:
// max_concurrent must not be negative (0 means no limit), and aliases must map
// valid single-segment names to non-empty model selectors.
func (c *Config) validateNodeHarness() error {
	for name, h := range c.Node.Harness.All() {
		if h.MaxConcurrent < 0 {
			return fmt.Errorf("%s: node.harness.%s.max_concurrent: must not be negative",
				c.leaves["node.harness."+name+".max_concurrent"].origin.where(), name)
		}
		if len(h.Aliases) > 0 {
			aliasKey := "node.harness." + name + ".aliases"
			origin := c.leaves[aliasKey].origin.where()
			for _, alias := range slices.Sorted(maps.Keys(h.Aliases)) {
				if !model.ValidName(alias) {
					return fmt.Errorf("%s: %s: alias %q is not a valid single-segment name (lowercase letters, digits, '.', '_', '-')",
						origin, aliasKey, alias)
				}
				target := h.Aliases[alias]
				if target == "" || target == "*" || strings.IndexFunc(target, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
					return fmt.Errorf("%s: %s.%s: invalid target model %q",
						origin, aliasKey, alias, target)
				}
			}
		}
	}
	for _, selector := range slices.Sorted(maps.Keys(c.Node.Model)) {
		ml := c.Node.Model[selector]
		baseKey := joinKey([]string{"node", "model", selector})
		if strings.TrimSpace(selector) == "" {
			return fmt.Errorf("%s: model selector must not be empty", baseKey)
		}
		if ml.MaxConcurrent < 0 {
			key := joinKey([]string{"node", "model", selector, "max_concurrent"})
			return fmt.Errorf("%s: %s: must not be negative",
				c.leaves[key].origin.where(), key)
		}
		if ml.SpeedTier != "" && !ValidSpeedTier(ml.SpeedTier) {
			key := joinKey([]string{"node", "model", selector, "speed_tier"})
			return fmt.Errorf("%s: %s: %q must be one of slow, medium, fast, very_fast",
				c.leaves[key].origin.where(), key, ml.SpeedTier)
		}
		if ml.GPUUnconstrained && len(ml.GPUSlots) > 0 {
			return fmt.Errorf("%s: cannot set both gpu_slots and gpu_unconstrained = true", baseKey)
		}
		for _, slot := range ml.GPUSlots {
			s := strings.TrimSpace(slot)
			if s == "" || strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
				return fmt.Errorf("%s: invalid gpu_slots entry %q", baseKey, slot)
			}
		}
	}
	// Detect contradictory alias-derived speed_tier or gpu_slots overrides on the same concrete target.
	type aliasOverride struct {
		alias string
		speed string
		slots []string
		uncon bool
	}
	byTarget := map[string]aliasOverride{}
	for _, h := range c.Node.Harness.All() {
		for _, alias := range slices.Sorted(maps.Keys(h.Aliases)) {
			ml, ok := c.Node.Model[alias]
			if !ok || (ml.SpeedTier == "" && len(ml.GPUSlots) == 0 && !ml.GPUUnconstrained) {
				continue
			}
			target := h.Aliases[alias]
			// If an exact override exists on target, it deterministically wins.
			if exact, hasExact := c.Node.Model[target]; hasExact && (exact.SpeedTier != "" || len(exact.GPUSlots) > 0 || exact.GPUUnconstrained) {
				continue
			}
			normSlots := slices.Clone(ml.GPUSlots)
			slices.Sort(normSlots)
			if prev, exists := byTarget[target]; exists {
				if prev.speed != ml.SpeedTier || prev.uncon != ml.GPUUnconstrained || !slices.Equal(prev.slots, normSlots) {
					return fmt.Errorf("node.model: aliases %q and %q both map to %q with conflicting speed_tier/gpu_slots; set an explicit override on %q",
						prev.alias, alias, target, target)
				}
			} else {
				byTarget[target] = aliasOverride{alias: alias, speed: ml.SpeedTier, slots: normSlots, uncon: ml.GPUUnconstrained}
			}
		}
	}
	return nil
}

// ValidQualityTier reports whether s is a valid operational quality tier.
func ValidQualityTier(s string) bool {
	return s == "standard" || s == "strong" || s == "frontier" || s == "apex"
}

// ValidSpeedTier reports whether s is a valid coarse speed tier.
func ValidSpeedTier(s string) bool {
	return s == "slow" || s == "medium" || s == "fast" || s == "very_fast"
}

// ValidBilling reports whether s is a valid operational billing category.
func ValidBilling(s string) bool {
	return s == "local" || s == "subscription" || s == "metered" || s == "unknown"
}

// ValidCostTier reports whether s is a valid ordinal cost/quota tier.
func ValidCostTier(s string) bool {
	return s == "free" || s == "low" || s == "frontier" || s == "apex"
}

// ValidSchedulerMode reports whether s is a valid scheduler ETA mode.
func ValidSchedulerMode(s string) bool {
	return s == "shadow" || s == "rank_fit" || s == "wait"
}

func (c *Config) validateServerPolicy() error {
	sc := c.Server.Scheduler
	if sc.Mode != "" && !ValidSchedulerMode(sc.Mode) {
		key := "server.scheduler.mode"
		return fmt.Errorf("%s: %s: %q must be one of shadow, rank_fit, wait", c.leaves[key].origin.where(), key, sc.Mode)
	}
	if sc.MaxWaitSeconds < 0 {
		key := "server.scheduler.max_wait_seconds"
		return fmt.Errorf("%s: %s: must not be negative", c.leaves[key].origin.where(), key)
	}
	if sc.ETAMargin != 0 && (math.IsNaN(sc.ETAMargin) || math.IsInf(sc.ETAMargin, 0) || sc.ETAMargin < 1.0) {
		key := "server.scheduler.eta_margin"
		return fmt.Errorf("%s: %s: must be finite and >= 1.0", c.leaves[key].origin.where(), key)
	}
	for _, keyName := range slices.Sorted(maps.Keys(c.serverModels)) {
		origin := c.serverModels[keyName]
		tblKey := joinKey([]string{"server", "models", keyName})
		h, sel, ok := strings.Cut(keyName, ":")
		if !ok || !slices.Contains([]string{"claude", "codex", "agy", "pi"}, h) || strings.TrimSpace(sel) == "" ||
			strings.IndexFunc(sel, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return fmt.Errorf("%s: [%s]: key must be \"<harness>:<canonical_selector>\" with harness in claude, codex, agy, pi", origin.where(), tblKey)
		}
		p, exists := c.Server.Models[keyName]
		if !exists || (p.QualityTier == "" && p.SpeedTier == "" && p.Billing == "" && p.CostTier == "" &&
			p.FreshInput == nil && p.CacheRead == nil && p.CacheWrite == nil && p.Output == nil && p.Source == "" && p.AsOf == "") {
			return fmt.Errorf("%s: [%s]: model profile table must not be empty", origin.where(), tblKey)
		}
		if p.QualityTier != "" && !ValidQualityTier(p.QualityTier) {
			return fmt.Errorf("%s: [%s].quality_tier: %q must be one of standard, strong, frontier, apex", origin.where(), tblKey, p.QualityTier)
		}
		if p.SpeedTier != "" && !ValidSpeedTier(p.SpeedTier) {
			return fmt.Errorf("%s: [%s].speed_tier: %q must be one of slow, medium, fast, very_fast", origin.where(), tblKey, p.SpeedTier)
		}
		if p.Billing != "" && !ValidBilling(p.Billing) {
			return fmt.Errorf("%s: [%s].billing: %q must be one of local, subscription, metered, unknown", origin.where(), tblKey, p.Billing)
		}
		if p.CostTier != "" && !ValidCostTier(p.CostTier) {
			return fmt.Errorf("%s: [%s].cost_tier: %q must be one of free, low, frontier, apex", origin.where(), tblKey, p.CostTier)
		}
		hasRate := false
		for _, rate := range []struct {
			name string
			val  *float64
		}{
			{"fresh_input", p.FreshInput},
			{"cache_read", p.CacheRead},
			{"cache_write", p.CacheWrite},
			{"output", p.Output},
		} {
			if rate.val == nil {
				continue
			}
			hasRate = true
			if math.IsNaN(*rate.val) || math.IsInf(*rate.val, 0) || *rate.val < 0 {
				return fmt.Errorf("%s: [%s].%s: must be finite and >= 0", origin.where(), tblKey, rate.name)
			}
		}
		if p.Billing == "local" && hasRate {
			return fmt.Errorf("%s: [%s]: local models have $0 marginal operational cost; omit USD token rates (keep benchmark normalization in swarm-benchmarks)", origin.where(), tblKey)
		}
		if p.AsOf != "" {
			if _, err := time.Parse("2006-01-02", p.AsOf); err != nil {
				return fmt.Errorf("%s: [%s].as_of: %q must be an ISO date YYYY-MM-DD", origin.where(), tblKey, p.AsOf)
			}
		}
	}
	return nil
}

// validateFlows checks every [flows.<name>] preset table: valid name, known
// built-in base flow, and valid step/role names.
func (c *Config) validateFlows() error {
	for _, name := range slices.Sorted(maps.Keys(c.flows)) {
		key := joinKey([]string{"flows", name})
		origin := c.flows[name]
		if !model.ValidName(name) {
			return fmt.Errorf("%s: [%s]: preset name %q is not a valid name", origin.where(), key, name)
		}
		fp := c.Flows[name]
		if fp.Flow == "" {
			return fmt.Errorf("%s: [%s]: flow is required (one of %s)", origin.where(), key, strings.Join(BuiltInFlows, ", "))
		}
		spec, ok := BuiltInFlowByName(fp.Flow)
		if !ok {
			return fmt.Errorf("%s: [%s]: unknown built-in flow %q (want one of %s)",
				c.leaves[joinKey([]string{"flows", name, "flow"})].origin.where(), key, fp.Flow, strings.Join(BuiltInFlows, ", "))
		}
		for _, step := range slices.Sorted(maps.Keys(fp.Roles)) {
			role := fp.Roles[step]
			if !model.ValidName(step) {
				return fmt.Errorf("%s: [%s]: invalid step name %q in roles", origin.where(), key, step)
			}
			if !slices.Contains(spec.Steps, step) {
				return fmt.Errorf("%s: [%s]: flow %q has no step %q (valid steps: %s)",
					origin.where(), key, fp.Flow, step, strings.Join(spec.Steps, ", "))
			}
			if role != "" && !model.ValidName(role) {
				return fmt.Errorf("%s: [%s]: invalid role name %q for step %q", origin.where(), key, role, step)
			}
		}
	}
	return nil
}

// explain says which file set the key a spec validation error is about, in
// the words of the refusal alone. The spec names keys like config does, with
// resources nested one level deeper and check names unquoted.
func (c *Config) explain(err error) error {
	msg := strings.ReplaceAll(model.Reason(err), ".resources.", ".")
	ls := slices.Collect(maps.Values(c.leaves))
	slices.SortFunc(ls, func(a, b leaf) int { return len(b.key) - len(a.key) }) // longest first
	for _, l := range ls {
		for _, k := range []string{l.key, strings.Join(l.path, ".")} {
			i := strings.Index(msg, k)
			if i < 0 {
				continue
			}
			if rest := msg[i+len(k):]; rest != "" && (rest[0] == '_' || rest[0] == '.' || unicode.IsLetter(rune(rest[0]))) {
				continue // a longer key, such as defaults.harnesses
			}
			return fmt.Errorf("%s: %s", l.origin.where(), msg)
		}
	}
	return errors.New(msg)
}
