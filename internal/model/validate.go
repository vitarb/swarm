package model

import (
	"path"
	"slices"
	"strings"
	"unicode"
)

// Minimums below which an attempt cannot do useful work. They catch unit
// mistakes (MiB vs GiB) rather than tune anything.
const (
	minMemoryMiB = 128
	minPIDs      = 16
	maxStageLen  = 64
)

// Validate reports the first problem that makes the spec unusable. Every error
// wraps ErrInvalid.
func (s *RunSpec) Validate() error {
	if err := s.Defaults.validate(); err != nil {
		return err
	}
	if err := validateRoles(s.Roles); err != nil {
		return err
	}
	if err := validateChecks(s.Checks); err != nil {
		return err
	}
	if err := s.Workspace.validate(); err != nil {
		return err
	}
	return s.Policy.validate()
}

func (d *Defaults) validate() error {
	if d.Harness != "" && !ValidName(d.Harness) {
		return invalid("defaults.harness %q is not a valid name", d.Harness)
	}
	for name := range d.Harnesses {
		if !ValidName(name) {
			return invalid("defaults.harnesses: %q is not a valid name", name)
		}
	}
	return d.Resources.validate("defaults.resources")
}

func validateRoles(roles map[string]RoleSpec) error {
	names := make([]string, 0, len(roles))
	for name := range roles {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !ValidName(name) {
			return invalid("roles: %q is not a valid name", name)
		}
		r := roles[name]
		if r.Harness == "" && r.Model == "" && len(r.Models) == 0 && r.Effort == "" &&
			r.ReadOnly == nil && r.MaxChildren == nil &&
			r.Resources == (Resources{}) && r.Placement.Node == "" && len(r.Placement.Labels) == 0 {
			return invalid("roles.%s: empty role has no settings", name)
		}
		if r.Harness == AutoHarness || (r.Harness != "" && !ValidName(r.Harness)) {
			return invalid("roles.%s: harness %q is not a valid name", name, r.Harness)
		}
		if err := validateModelList("roles."+name, r.Model, r.Models); err != nil {
			return err
		}
		if r.MaxChildren != nil && *r.MaxChildren < 0 {
			return invalid("roles.%s: max_children may not be negative", name)
		}
		if r.Placement.Node != "" && !ValidName(string(r.Placement.Node)) {
			return invalid("roles.%s: placement.node %q is not a valid name", name, r.Placement.Node)
		}
		if err := r.Resources.validatePartial("roles." + name + ".resources"); err != nil {
			return err
		}
	}
	return nil
}

func validateChecks(checks []CheckSpec) error {
	for i, c := range checks {
		if !ValidName(c.Name) {
			return invalid("checks[%d]: name %q is not a valid name", i, c.Name)
		}
		if i > 0 && checks[i-1].Name >= c.Name {
			return invalid("checks: %q must come after %q and be unique", c.Name, checks[i-1].Name)
		}
		if c.Command == "" {
			return invalid("checks.%s: command is empty", c.Name)
		}
		if err := c.Resources.validate("checks." + c.Name + ".resources"); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) validate() error {
	if w.Scratch {
		switch {
		case w.Deps != DepsNone:
			return invalid("workspace: scratch requires deps = none")
		case w.Origin != nil:
			return invalid("workspace: scratch takes no origin")
		case w.Setup != nil:
			return invalid("workspace: scratch takes no setup")
		case len(w.BindDirs) > 0:
			return invalid("workspace: scratch takes no bind_dirs")
		case w.GitBaseline:
			return invalid("workspace: scratch takes no git_baseline")
		}
		return nil
	}
	switch w.Deps {
	case DepsSetup:
		if w.Setup == nil || w.Setup.Command == "" {
			return invalid("workspace: deps = %q needs a setup command", w.Deps)
		}
	case DepsNone, DepsBind:
		if w.Setup != nil {
			return invalid("workspace: deps = %q takes no setup", w.Deps)
		}
	default:
		return invalid("workspace.deps %q is not one of none, bind, setup", w.Deps)
	}
	for _, dir := range w.BindDirs {
		if !ValidBindDir(dir) {
			return invalid("workspace.bind_dirs entry %q must be a clean repo-relative path (not .git)", dir)
		}
	}
	return nil
}

func (p *Policy) validate() error {
	for _, f := range []struct {
		name string
		v    int
	}{
		{"max_parallel", p.MaxParallel},
		{"max_tasks", p.MaxTasks},
		{"max_depth", p.MaxDepth},
		{"max_attempts", p.MaxAttempts},
		{"pending_timeout_seconds", p.PendingTimeoutSeconds},
	} {
		if f.v < 1 {
			return invalid("policy.%s must be at least 1, got %d", f.name, f.v)
		}
	}
	return nil
}

func (r *Resources) validate(where string) error {
	switch {
	case !(r.CPU > 0): // also rejects NaN
		return invalid("%s.cpu must be positive, got %v", where, r.CPU)
	case r.MemoryMiB < minMemoryMiB:
		return invalid("%s.memory_mib must be at least %d, got %d", where, minMemoryMiB, r.MemoryMiB)
	case r.PIDs < minPIDs:
		return invalid("%s.pids must be at least %d, got %d", where, minPIDs, r.PIDs)
	case r.TimeoutSeconds <= 0:
		return invalid("%s.timeout_seconds must be positive, got %d", where, r.TimeoutSeconds)
	}
	return nil
}

func (r *Resources) validatePartial(where string) error {
	switch {
	case r.CPU != 0 && !(r.CPU > 0): // also rejects NaN
		return invalid("%s.cpu must be positive, got %v", where, r.CPU)
	case r.MemoryMiB != 0 && r.MemoryMiB < minMemoryMiB:
		return invalid("%s.memory_mib must be at least %d, got %d", where, minMemoryMiB, r.MemoryMiB)
	case r.PIDs != 0 && r.PIDs < minPIDs:
		return invalid("%s.pids must be at least %d, got %d", where, minPIDs, r.PIDs)
	case r.TimeoutSeconds != 0 && r.TimeoutSeconds <= 0:
		return invalid("%s.timeout_seconds must be positive, got %d", where, r.TimeoutSeconds)
	}
	return nil
}

// Validate reports the first problem that makes a resolved task spec unusable.
// Every error wraps ErrInvalid. Whether parent, from and ref name existing
// tasks is the fold's question, not the spec's.
func (s *TaskSpec) Validate() error {
	if !ValidName(string(s.ID)) {
		return invalid("task id %q is not a valid name", s.ID)
	}
	if ReservedTaskID(s.ID) {
		return invalid("task id %q is reserved", s.ID)
	}
	if s.Parent == s.ID {
		return invalid("task %s: parent is the task itself", s.ID)
	}
	if s.Base != nil {
		if err := s.Base.validate(); err != nil {
			return invalid("task %s: %s", s.ID, Reason(err))
		}
	}
	if s.Track != "" {
		if len(s.Track) > maxStageLen {
			return invalid("task %s: track exceeds %d bytes", s.ID, maxStageLen)
		}
		for _, r := range s.Track {
			if !unicode.IsPrint(r) {
				return invalid("task %s: track contains non-printable character", s.ID)
			}
		}
	}
	if s.Stage != "" {
		if len(s.Stage) > maxStageLen {
			return invalid("task %s: stage exceeds %d bytes", s.ID, maxStageLen)
		}
		for _, r := range s.Stage {
			if !unicode.IsPrint(r) {
				return invalid("task %s: stage contains non-printable character", s.ID)
			}
		}
	}
	var err error
	switch s.Kind {
	case KindAgent:
		err = s.validateAgent()
	case KindCheck:
		err = s.validateCheck()
	default:
		err = invalid("task %s: kind %q is not one of agent, check", s.ID, s.Kind)
	}
	if err != nil {
		return err
	}
	if err := s.validateInputs(); err != nil {
		return err
	}
	return s.Resources.validate("task " + string(s.ID) + " resources")
}

func (s *TaskSpec) validateAgent() error {
	switch {
	case s.Role != "" && !ValidName(s.Role):
		return invalid("agent task %s: role %q is not a valid name", s.ID, s.Role)
	case s.ChildRole != "" && !ValidName(s.ChildRole):
		return invalid("agent task %s: child_role %q is not a valid name", s.ID, s.ChildRole)
	case s.Harness == AutoHarness || !ValidName(s.Harness):
		return invalid("agent task %s: harness %q is not a valid name", s.ID, s.Harness)
	case !s.Prompt.Valid():
		return invalid("agent task %s: prompt %q is not a sha256 digest", s.ID, s.Prompt)
	case s.MaxChildren < 0:
		return invalid("agent task %s: max_children may not be negative", s.ID)
	case s.FromConflict != "" && s.FromConflict != "fail" && s.FromConflict != "ref":
		return invalid("agent task %s: from_conflict %q must be \"fail\" or \"ref\"", s.ID, s.FromConflict)
	case (s.DiffBase != "" || len(s.DiffInputs) > 0) && len(s.From) > 0:
		return invalid("agent task %s: diff_base is only supported on tasks without from dependencies", s.ID)
	case s.Check != "" || s.Command != "" || s.Offline:
		return invalid("agent task %s: check, command and offline are for check tasks", s.ID)
	}
	if err := s.ChildResources.validatePartial("agent task " + string(s.ID) + " child_resources"); err != nil {
		return err
	}
	if err := validateModelList("agent task "+string(s.ID), s.Model, s.Models); err != nil {
		return err
	}
	if err := validateTaskFiles(s.ID, "diff_inputs", s.DiffInputs); err != nil {
		return err
	}
	if err := validateTaskFiles(s.ID, "input_files", s.InputFiles); err != nil {
		return err
	}
	return nil
}

func validateTaskFiles(id TaskID, field string, files []File) error {
	if len(files) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		if !ValidRelPath(f.Path) {
			return invalid("agent task %s: %s path %q is not a safe relative path", id, field, f.Path)
		}
		if _, dup := seen[f.Path]; dup {
			return invalid("agent task %s: duplicate %s path %q", id, field, f.Path)
		}
		seen[f.Path] = struct{}{}
		if !f.Digest.Valid() {
			return invalid("agent task %s: %s %q has invalid digest %q", id, field, f.Path, f.Digest)
		}
		if f.Size < 0 {
			return invalid("agent task %s: %s %q has negative size %d", id, field, f.Path, f.Size)
		}
	}
	return nil
}

func (s *TaskSpec) validateCheck() error {
	switch {
	case s.Command == "":
		return invalid("check task %s: command is empty", s.ID)
	case s.Check != "" && !ValidName(s.Check):
		return invalid("check task %s: check %q is not a valid name", s.ID, s.Check)
	case s.Role != "" || s.ChildRole != "" || s.ChildResources != (Resources{}) || s.Isolated || s.Hold || s.DiffBase != "" || len(s.DiffInputs) > 0 || len(s.InputFiles) > 0 ||
		s.Harness != "" || s.Model != "" || len(s.Models) > 0 || s.Effort != "" || s.Prompt != "" || s.ReadOnly || s.SkipChecks || s.MaxChildren != 0:
		return invalid("check task %s: agent-only fields are not allowed on check tasks", s.ID)
	}
	return nil
}

func validateModelList(where, single string, models []string) error {
	if single != "" && len(models) > 0 {
		return invalid("%s: cannot set both model and models", where)
	}
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	for _, m := range models {
		if m == "" || m == "*" || strings.IndexFunc(m, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return invalid("%s: invalid model entry %q in models", where, m)
		}
		if _, dup := seen[m]; dup {
			return invalid("%s: duplicate model %q in models", where, m)
		}
		seen[m] = struct{}{}
	}
	return nil
}

// ValidRelPath reports whether p is a clean, non-empty, slash-separated
// relative path that stays beneath its target directory.
func ValidRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return false
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != p {
		return false
	}
	return true
}

// ValidBindDir reports whether p is a safe repo-relative path for bind_dirs
// (no traversal, absolute path, backslash, NUL, or .git).
func ValidBindDir(p string) bool {
	if !ValidRelPath(p) {
		return false
	}
	return p != ".git" && !strings.HasPrefix(p, ".git/")
}

// validateInputs rejects a task that names itself or names any task twice
// across from, ref and optional_ref: a task in multiple lists would be applied
// or mounted twice for no gain.
func (s *TaskSpec) validateInputs() error {
	deps := s.deps()
	for i, d := range deps {
		if d == s.ID {
			return invalid("task %s: from/ref/optional_ref names the task itself", s.ID)
		}
		if slices.Contains(deps[:i], d) {
			return invalid("task %s: from/ref/optional_ref names %s twice", s.ID, d)
		}
	}
	return nil
}

// deps returns all data-graph dependencies: from, ref, and optional_ref.
// Used for cycle detection, existence checks, and live-ancestor validation.
func (s *TaskSpec) deps() []TaskID {
	out := make([]TaskID, 0, len(s.From)+len(s.Ref)+len(s.OptionalRef))
	out = append(out, s.From...)
	out = append(out, s.Ref...)
	out = append(out, s.OptionalRef...)
	return out
}

// requiredDeps returns only required dependencies (from and ref), excluding
// optional_ref. Used for cancellation cascade so cancelling an optional
// producer never cancels downstream consumers.
func (s *TaskSpec) requiredDeps() []TaskID {
	out := make([]TaskID, 0, len(s.From)+len(s.Ref))
	out = append(out, s.From...)
	out = append(out, s.Ref...)
	return out
}
