package model

// Specs are the declarative half of the model. A spec is resolved once, from
// configuration layers and call arguments, and then stored in the event log
// (run.created, task.declared). Nothing re-reads configuration afterwards.

type TaskKind string

const (
	KindAgent TaskKind = "agent"
	KindCheck TaskKind = "check"
)

// Resources are the caps one attempt runs under.
type Resources struct {
	CPU            float64 `json:"cpu"`             // cores
	MemoryMiB      int     `json:"memory_mib"`      // hard limit, no swap
	PIDs           int     `json:"pids"`            // task limit
	TimeoutSeconds int     `json:"timeout_seconds"` // wall clock
}

// Placement restricts which nodes may run a task.
type Placement struct {
	Labels map[string]string `json:"labels,omitempty"` // every pair must match the node's labels
	Node   NodeID            `json:"node,omitempty"`   // pin to one node
}

type DepsMode string

const (
	DepsNone  DepsMode = "none"  // the workspace is the base tree and nothing else
	DepsBind  DepsMode = "bind"  // dependency directories are bound read-only from the origin checkout; pins the run to the origin node
	DepsSetup DepsMode = "setup" // a setup command runs in the workspace before every agent and check
)

// Setup installs a workspace's dependencies when Deps is DepsSetup. It runs
// in the sandbox under the task's limits; the shared package caches make it
// fast, and nothing it builds is cached on its own.
type Setup struct {
	Command string `json:"command"`
}

// Origin is the Lead's checkout. Only DepsBind needs it.
type Origin struct {
	Node NodeID `json:"node"`
	Path string `json:"path"`
}

type Workspace struct {
	Deps          DepsMode `json:"deps"`
	Scratch       bool     `json:"scratch,omitempty"`         // repo-less scratch workspace (empty tree, no checks/apply)
	BindDirs      []string `json:"bind_dirs,omitempty"`       // repo-relative dependency dirs, for DepsBind
	Setup         *Setup   `json:"setup,omitempty"`           // for DepsSetup
	Origin        *Origin  `json:"origin,omitempty"`          // for DepsBind
	AllowBinaries []string `json:"allow_binaries,omitempty"`  // host tools exposed in the sandbox, by name
	GitBaseline   bool     `json:"git_baseline"`              // give the worker a local one-commit .git
	IsolateCaches bool     `json:"isolate_caches,omitempty"`  // disable host shared package/build caches for hermetic runs
	RunBuildCache bool     `json:"run_build_cache,omitempty"` // share node-local ccache/go-build strictly within this run when IsolateCaches is set
}

// CheckSpec is a named command that gives evidence about a tree.
type CheckSpec struct {
	Name      string    `json:"name"`
	Command   string    `json:"command"`
	Required  bool      `json:"required"` // a failure blocks applying; every check runs after each successful agent task either way
	Offline   bool      `json:"offline"`  // run without network
	Resources Resources `json:"resources"`
}

// Policy holds a run's budgets and automation switches.
type Policy struct {
	MaxParallel           int `json:"max_parallel"`            // attempts of this run executing at once
	MaxTasks              int `json:"max_tasks"`               // agent tasks in the run, all levels
	MaxDepth              int `json:"max_depth"`               // 1 = only the Lead declares agent tasks
	MaxAttempts           int `json:"max_attempts"`            // attempts per task, counting automatic retries
	PendingTimeoutSeconds int `json:"pending_timeout_seconds"` // unplaceable for this long fails the task
}

// HarnessDefaults are the model settings used when a task names a harness and
// nothing more.
type HarnessDefaults struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// AutoHarness is a selection policy, never an executable worker.
const AutoHarness = "auto"

// NeedsWorker reports whether an agent must inherit the run's harness.
func (s *RunSpec) NeedsWorker(t TaskSpec) bool {
	return (t.Kind == "" || t.Kind == KindAgent) && t.Harness == "" && s.Roles[t.Role].Harness == ""
}

// Defaults fill the fields a task declaration leaves empty. They live in the
// run spec so that a task declared from inside a sandbox, where no project
// configuration is visible, resolves exactly like one declared by the Lead.
type Defaults struct {
	// HarnessReason records why an automatic default was fixed on first use.
	HarnessReason string                     `json:"harness_reason,omitempty"`
	Harness       string                     `json:"harness,omitempty"`
	Harnesses     map[string]HarnessDefaults `json:"harnesses,omitempty"`
	Resources     Resources                  `json:"resources"`
}

// RoleSpec is a named preset of agent execution defaults carried in RunSpec so
// the Lead and in-sandbox managers resolve roles identically. Zero fields fall
// back to the run's defaults.
type RoleSpec struct {
	Description string    `json:"description,omitempty"`
	Harness     string    `json:"harness,omitempty"`
	Model       string    `json:"model,omitempty"`
	Models      []string  `json:"models,omitempty"`
	Effort      string    `json:"effort,omitempty"`
	ReadOnly    *bool     `json:"read_only,omitempty"`
	MaxChildren *int      `json:"max_children,omitempty"`
	Resources   Resources `json:"resources,omitempty"`
	Placement   Placement `json:"placement,omitempty"`
}

// RunSpec fixes the run configuration at creation. An automatic worker
// default becomes concrete on first use and stays fixed thereafter.
type RunSpec struct {
	Goal      string              `json:"goal,omitempty"`
	Repo      string              `json:"repo,omitempty"`     // display name of the repository
	RepoKey   string              `json:"repo_key,omitempty"` // canonical repository identity shared across worktrees/hosts
	Session   string              `json:"session,omitempty"`  // groups the runs of one Lead session
	Defaults  Defaults            `json:"defaults"`
	Roles     map[string]RoleSpec `json:"roles,omitempty"`
	Checks    []CheckSpec         `json:"checks,omitempty"` // sorted by name
	Workspace Workspace           `json:"workspace"`
	Policy    Policy              `json:"policy"`
	Placement Placement           `json:"placement"`
}

// Check returns the run's check with the given name.
func (s *RunSpec) Check(name string) (CheckSpec, bool) {
	for _, c := range s.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return CheckSpec{}, false
}

// TaskSpec is declared work. Two relations tie tasks together and are never
// inferred from each other: Parent is the org tree (who declared the task; it
// drives budgets and cancellation), From, Ref and OptionalRef are the data
// graph (which results the task builds on).
type TaskSpec struct {
	ID           TaskID   `json:"id"`
	Kind         TaskKind `json:"kind"`
	Title        string   `json:"title,omitempty"`
	Role         string   `json:"role,omitempty"`
	Track        string   `json:"track,omitempty"`
	Stage        string   `json:"stage,omitempty"`
	Isolated     bool     `json:"isolated,omitempty"` // opt out of sibling peer awareness/broadcasts
	Hold         bool     `json:"hold,omitempty"`
	Parent       TaskID   `json:"parent,omitempty"`
	Base         *Base    `json:"base,omitempty"`          // optional checkpoint snapshot base
	From         []TaskID `json:"from,omitempty"`          // their patches, applied in order, make the start tree
	FromConflict string   `json:"from_conflict,omitempty"` // "fail" (default) or "ref" (demote conflicting inputs to /inputs/<id>/)
	Ref          []TaskID `json:"ref,omitempty"`           // their published files are visible under /inputs
	OptionalRef  []TaskID `json:"optional_ref,omitempty"`  // advisory inputs mounted best-effort once settled (usable, partial, absent, or cancelled)
	DiffBase     string   `json:"diff_base,omitempty"`     // git ref or "run_base" for checkout review diff context
	DiffInputs   []File   `json:"diff_inputs,omitempty"`   // immutable diff artifacts mounted under /inputs/_diff/
	InputFiles   []File   `json:"input_files,omitempty"`   // immutable read-only input files mounted under /inputs/_files/

	// Agent tasks.
	HarnessExplicit bool `json:"harness_explicit,omitempty"` // This revision carries a task-level choice, even when it matches the default.

	Harness        string    `json:"harness,omitempty"`
	Model          string    `json:"model,omitempty"`
	Models         []string  `json:"models,omitempty"`
	Effort         string    `json:"effort,omitempty"`
	Prompt         Digest    `json:"prompt,omitempty"`         // artifact holding the assignment text
	ReadOnly       bool      `json:"read_only,omitempty"`      // mount /workspace read-only, skip checks, produce no patch
	SkipChecks     bool      `json:"skip_checks,omitempty"`    // skip post-agent run checks (e.g. intermediate fan-out slices checked downstream)
	MaxChildren    int       `json:"max_children,omitempty"`   // agent tasks this task may declare; 0 = may not delegate
	ChildRole      string    `json:"child_role,omitempty"`     // default role inherited by agent children when omitted
	ChildResources Resources `json:"child_resources,omitzero"` // default partial resources inherited by agent children

	// Check tasks.
	Check   string `json:"check,omitempty"` // name, for display and for matching required checks
	Command string `json:"command,omitempty"`
	Offline bool   `json:"offline,omitempty"`

	Resources Resources `json:"resources"`
	Placement Placement `json:"placement"`
}

// Clone returns a deep copy of s so event bodies never alias mutable maps or slices.
func (s TaskSpec) Clone() TaskSpec {
	out := s
	if s.Base != nil {
		b := *s.Base
		out.Base = &b
	}
	if len(s.From) > 0 {
		out.From = append([]TaskID(nil), s.From...)
	} else {
		out.From = nil
	}
	if len(s.Ref) > 0 {
		out.Ref = append([]TaskID(nil), s.Ref...)
	} else {
		out.Ref = nil
	}
	if len(s.OptionalRef) > 0 {
		out.OptionalRef = append([]TaskID(nil), s.OptionalRef...)
	} else {
		out.OptionalRef = nil
	}
	if len(s.DiffInputs) > 0 {
		out.DiffInputs = append([]File(nil), s.DiffInputs...)
	} else {
		out.DiffInputs = nil
	}
	if len(s.InputFiles) > 0 {
		out.InputFiles = append([]File(nil), s.InputFiles...)
	} else {
		out.InputFiles = nil
	}
	if len(s.Models) > 0 {
		out.Models = append([]string(nil), s.Models...)
	} else {
		out.Models = nil
	}
	if len(s.Placement.Labels) > 0 {
		labels := make(map[string]string, len(s.Placement.Labels))
		for k, v := range s.Placement.Labels {
			labels[k] = v
		}
		out.Placement.Labels = labels
	} else {
		out.Placement.Labels = nil
	}
	return out
}
