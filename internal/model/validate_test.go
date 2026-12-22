package model

import (
	"errors"
	"math"
	"testing"
)

func TestRunSpecValidate(t *testing.T) {
	cases := []struct {
		name string
		edit func(*RunSpec)
		ok   bool
	}{
		{"test spec", func(*RunSpec) {}, true},
		{"no default harness", func(s *RunSpec) { s.Defaults.Harness = "" }, true},
		{"no checks", func(s *RunSpec) { s.Checks = nil }, true},
		{"setup with a command", func(s *RunSpec) {
			s.Workspace = Workspace{Deps: DepsSetup, Setup: &Setup{Command: "npm ci"}}
		}, true},
		{"bind", func(s *RunSpec) { s.Workspace = Workspace{Deps: DepsBind, BindDirs: []string{"node_modules"}} }, true},
		{"minimum resources", func(s *RunSpec) {
			s.Defaults.Resources = Resources{CPU: 0.5, MemoryMiB: 128, PIDs: 16, TimeoutSeconds: 1}
		}, true},
		{"scratch workspace", func(s *RunSpec) {
			s.Workspace = Workspace{Deps: DepsNone, Scratch: true}
		}, true},
		{"valid role", func(s *RunSpec) {
			s.Roles = map[string]RoleSpec{"scout": {Harness: "pi", ReadOnly: ptr(true), Resources: Resources{MemoryMiB: 512}}}
		}, true},

		{"scratch with bind", func(s *RunSpec) {
			s.Workspace = Workspace{Deps: DepsBind, Scratch: true}
		}, false},
		{"scratch with git_baseline", func(s *RunSpec) {
			s.Workspace = Workspace{Deps: DepsNone, Scratch: true, GitBaseline: true}
		}, false},
		{"scratch with origin", func(s *RunSpec) {
			s.Workspace = Workspace{Deps: DepsNone, Scratch: true, Origin: &Origin{Node: "n1", Path: "/tmp"}}
		}, false},
		{"empty role", func(s *RunSpec) {
			s.Roles = map[string]RoleSpec{"empty": {Description: "no settings"}}
		}, false},
		{"bad role name", func(s *RunSpec) {
			s.Roles = map[string]RoleSpec{"Bad Role": {Harness: "pi"}}
		}, false},
		{"role negative max_children", func(s *RunSpec) {
			s.Roles = map[string]RoleSpec{"r": {MaxChildren: ptr(-1)}}
		}, false},
		{"role bad partial memory", func(s *RunSpec) {
			s.Roles = map[string]RoleSpec{"r": {Resources: Resources{MemoryMiB: 64}}}
		}, false},

		{"deps empty", func(s *RunSpec) { s.Workspace.Deps = "" }, false},
		{"deps unknown", func(s *RunSpec) { s.Workspace.Deps = "copy" }, false},
		{"setup without setup", func(s *RunSpec) { s.Workspace.Deps = DepsSetup }, false},
		{"setup without command", func(s *RunSpec) { s.Workspace = Workspace{Deps: DepsSetup, Setup: &Setup{}} }, false},
		{"bind with setup", func(s *RunSpec) { s.Workspace = Workspace{Deps: DepsBind, Setup: &Setup{Command: "x"}} }, false},
		{"none with setup", func(s *RunSpec) { s.Workspace.Setup = &Setup{Command: "x"} }, false},
		{"max_parallel 0", func(s *RunSpec) { s.Policy.MaxParallel = 0 }, false},
		{"max_tasks 0", func(s *RunSpec) { s.Policy.MaxTasks = 0 }, false},
		{"max_depth 0", func(s *RunSpec) { s.Policy.MaxDepth = 0 }, false},
		{"max_attempts 0", func(s *RunSpec) { s.Policy.MaxAttempts = 0 }, false},
		{"pending timeout negative", func(s *RunSpec) { s.Policy.PendingTimeoutSeconds = -1 }, false},
		{"cpu 0", func(s *RunSpec) { s.Defaults.Resources.CPU = 0 }, false},
		{"cpu NaN", func(s *RunSpec) { s.Defaults.Resources.CPU = math.NaN() }, false},
		{"memory 127", func(s *RunSpec) { s.Defaults.Resources.MemoryMiB = 127 }, false},
		{"pids 15", func(s *RunSpec) { s.Defaults.Resources.PIDs = 15 }, false},
		{"timeout 0", func(s *RunSpec) { s.Defaults.Resources.TimeoutSeconds = 0 }, false},
		{"default harness malformed", func(s *RunSpec) { s.Defaults.Harness = "Claude Code" }, false},
		{"harness defaults key malformed", func(s *RunSpec) { s.Defaults.Harnesses[""] = HarnessDefaults{} }, false},
		{"check name malformed", func(s *RunSpec) { s.Checks[0].Name = "Lint" }, false},
		{"check names repeat", func(s *RunSpec) { s.Checks[1].Name = "lint" }, false},
		{"checks unsorted", func(s *RunSpec) { s.Checks[0], s.Checks[1] = s.Checks[1], s.Checks[0] }, false},
		{"check without command", func(s *RunSpec) { s.Checks[1].Command = "" }, false},
		{"check resources", func(s *RunSpec) { s.Checks[1].Resources.MemoryMiB = 64 }, false},
	}
	for _, c := range cases {
		spec := testRunSpec()
		c.edit(&spec)
		err := spec.Validate()
		if c.ok && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", c.name, err)
		}
	}
}

func TestTaskSpecValidate(t *testing.T) {
	agent := func(edit func(*TaskSpec)) TaskSpec { s := agentSpec("a", 1); edit(&s); return s }
	check := func(edit func(*TaskSpec)) TaskSpec { s := checkSpec("c", "a"); edit(&s); return s }
	cases := []struct {
		name string
		spec TaskSpec
		ok   bool
	}{
		{"agent", agent(func(*TaskSpec) {}), true},
		{"agent with inputs and parent", agent(func(s *TaskSpec) { s.Parent, s.From, s.Ref = "p", []TaskID{"x", "y"}, []TaskID{"z"} }), true},
		{"check", check(func(*TaskSpec) {}), true},
		{"check with no name", check(func(s *TaskSpec) { s.Check = "" }), true},

		{"id malformed", agent(func(s *TaskSpec) { s.ID = "A" }), false},
		{"id empty", agent(func(s *TaskSpec) { s.ID = "" }), false},
		{"id reserved", agent(func(s *TaskSpec) { s.ID = AddrSystem }), false},
		{"parent is self", agent(func(s *TaskSpec) { s.Parent = "a" }), false},
		{"kind empty", agent(func(s *TaskSpec) { s.Kind = "" }), false},
		{"kind unknown", agent(func(s *TaskSpec) { s.Kind = "bot" }), false},
		{"agent without harness", agent(func(s *TaskSpec) { s.Harness = "" }), false},
		{"agent with bad prompt", agent(func(s *TaskSpec) { s.Prompt = "abc" }), false},
		{"agent with negative max_children", agent(func(s *TaskSpec) { s.MaxChildren = -1 }), false},
		{"agent with a command", agent(func(s *TaskSpec) { s.Command = "make" }), false},
		{"agent with a check name", agent(func(s *TaskSpec) { s.Check = "test" }), false},
		{"agent offline", agent(func(s *TaskSpec) { s.Offline = true }), false},
		{"check without command", check(func(s *TaskSpec) { s.Command = "" }), false},
		{"check with harness", check(func(s *TaskSpec) { s.Harness = "claude" }), false},
		{"check with model", check(func(s *TaskSpec) { s.Model = "opus" }), false},
		{"check with effort", check(func(s *TaskSpec) { s.Effort = "high" }), false},
		{"check with prompt", check(func(s *TaskSpec) { s.Prompt = dg("p") }), false},
		{"check with max_children", check(func(s *TaskSpec) { s.MaxChildren = 1 }), false},
		{"check name malformed", check(func(s *TaskSpec) { s.Check = "Unit Tests" }), false},
		{"resources", agent(func(s *TaskSpec) { s.Resources.PIDs = 0 }), false},
		{"from self", agent(func(s *TaskSpec) { s.From = []TaskID{"x", "a"} }), false},
		{"ref self", agent(func(s *TaskSpec) { s.Ref = []TaskID{"a"} }), false},
		{"from twice", agent(func(s *TaskSpec) { s.From = []TaskID{"x", "x"} }), false},
		{"ref twice", agent(func(s *TaskSpec) { s.Ref = []TaskID{"x", "y", "x"} }), false},
		{"in from and ref", agent(func(s *TaskSpec) { s.From, s.Ref = []TaskID{"x"}, []TaskID{"x"} }), false},
		{"diff_base with from", agent(func(s *TaskSpec) { s.From = []TaskID{"x"}; s.DiffBase = "HEAD~1" }), false},
		{"diff_inputs traversal", agent(func(s *TaskSpec) { s.DiffInputs = []File{{Path: "../x", Digest: dg("d"), Size: 1}} }), false},
		{"input_files valid with from", agent(func(s *TaskSpec) {
			s.From = []TaskID{"x"}
			s.InputFiles = []File{{Path: "spec.md", Digest: dg("f1"), Size: 12}}
		}), true},
		{"input_files traversal", agent(func(s *TaskSpec) { s.InputFiles = []File{{Path: "../x", Digest: dg("d"), Size: 1}} }), false},
		{"input_files duplicate", agent(func(s *TaskSpec) {
			s.InputFiles = []File{{Path: "a.md", Digest: dg("d1"), Size: 1}, {Path: "a.md", Digest: dg("d2"), Size: 2}}
		}), false},
		{"check with input_files", check(func(s *TaskSpec) { s.InputFiles = []File{{Path: "a.md", Digest: dg("d"), Size: 1}} }), false},
		{"stage non-printable", agent(func(s *TaskSpec) { s.Stage = "build\nnext" }), false},
		{"check with hold", check(func(s *TaskSpec) { s.Hold = true }), false},
		{"check with role", check(func(s *TaskSpec) { s.Role = "scout" }), false},
	}
	for _, c := range cases {
		err := c.spec.Validate()
		if c.ok && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", c.name, err)
		}
	}
}

func TestValidateDoesNotModifyInputs(t *testing.T) {
	s := agentSpec("a", 0)
	s.From = make([]TaskID, 1, 4)
	s.From[0] = "x"
	s.Ref = []TaskID{"y"}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := s.From[:2]; got[1] != "" {
		t.Fatalf("Validate wrote into from's spare capacity: %v", got)
	}
}
