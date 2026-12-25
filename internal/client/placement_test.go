package client

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/config"
	"github.com/vitarb/swarm/internal/model"
)

// A registered origin with a broken sandbox must not steal work from a
// healthy worker, including the required check on the worker's result.
func TestPortableDefaultOnSecondNode(t *testing.T) {
	e := newEnv(t, map[string]string{"swarm.toml": "[checks.output]\ncommand = \"test -f out\"\nrequired = true\n"})
	writeFile(t, config.MachineFile(e.getenv), "[node]\nname = \"home\"\n")
	s := e.session("lead")
	if _, err := e.api.Register(e.ctx, "home", api.NodeInfo{
		Protocol: api.ProtocolVersion, Epoch: 1, CPU: 4, MemoryMiB: 8192,
		Harnesses: map[string]api.HarnessStatus{"fake": {Installed: true, Ready: true}},
		Problems:  []string{"sandbox unavailable"},
	}); err != nil {
		t.Fatal(err)
	}
	e.startNode("remote")
	e.waitForNode("remote")
	ag, err := s.Spawn(e.ctx, SpawnRequest{Task: "FAKE_WRITE:out:ok", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(e.ctx, WaitRequest{IDs: []string{ag.ID}, TimeoutSeconds: 30})
	if err != nil || len(res.Settled) != 1 {
		t.Fatalf("wait: %+v %v", res, err)
	}
	got := res.Settled[0]
	if got.Node != "remote" || got.Patch == nil || len(got.Checks) != 1 || got.Checks[0].State != "done" {
		t.Fatalf("remote result: %+v", got)
	}
	if _, err := s.Apply(e.ctx, ApplyRequest{ID: got.ID, ExpectedSHA: got.Patch.SHA}); err != nil {
		t.Fatal(err)
	}
	if body := readFile(t, filepath.Join(e.repo, "out")); body != "ok\n" {
		t.Errorf("out = %q", body)
	}
}

func TestDefaultWorkspaceFollowsLocalDependencies(t *testing.T) {
	e := newEnv(t, map[string]string{"swarm.toml": "[defaults]\nharness = \"claude\"\n", ".gitignore": ".venv/\n"})
	s := e.session("lead")
	spawn := func(from ...string) *model.Run {
		t.Helper()
		a, err := s.Spawn(e.ctx, SpawnRequest{Task: "one", From: from})
		if err != nil {
			t.Fatal(err)
		}
		v, err := e.api.Run(e.ctx, model.RunID(a.Run), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return v.Run
	}
	portable := spawn()
	if portable.Spec.Workspace.Deps != model.DepsNone {
		t.Errorf("no bind inputs: got %+v", portable.Spec.Workspace)
	}
	if err := os.Mkdir(filepath.Join(e.repo, ".venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Adding .venv changes workspace deps (none -> bind): implicit spawn refuses
	// rather than silently fragmenting into a second run.
	_, err := s.Spawn(e.ctx, SpawnRequest{Task: "one"})
	mustErr(t, err, "different run configuration", "workspace", string(portable.ID))
	// Explicit new_run: true starts the bound run deliberately.
	boundAg, err := s.Spawn(e.ctx, SpawnRequest{NewRun: true, Task: "one"})
	if err != nil {
		t.Fatal(err)
	}
	boundView, err := e.api.Run(e.ctx, model.RunID(boundAg.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	bound := boundView.Run
	if bound.ID == portable.ID || bound.Base.Tree != portable.Base.Tree || bound.Spec.Workspace.Deps != model.DepsBind {
		t.Fatalf("same tree with .venv must start a bound run, got %s %+v", bound.ID, bound.Spec.Workspace)
	}
	_, err = s.Spawn(e.ctx, SpawnRequest{Task: "ambiguous"})
	mustErr(t, err, "multiple open repo runs", string(portable.ID), string(bound.ID))
	if got, err := s.Spawn(e.ctx, SpawnRequest{Run: string(bound.ID), Task: "bound follow-up"}); err != nil || got.Run != string(bound.ID) {
		t.Fatalf("explicit bound follow-up = %+v (%v)", got, err)
	}
	if spawn("a1").ID != portable.ID {
		t.Error("from should keep the original portable run")
	}
}

func TestCheckoutIdentityAcrossNodes(t *testing.T) {
	e := newEnv(t, map[string]string{"swarm.toml": "[workspace]\ndeps = \"bind\"\n[defaults]\nharness = \"claude\"\n"})
	open := func(node, session string) *Session {
		t.Helper()
		cfg, err := config.Load(config.Options{ProjectFile: filepath.Join(e.repo, "swarm.toml")})
		if err != nil {
			t.Fatal(err)
		}
		cfg.Node.Name = node
		s, err := Open(e.ctx, Options{Dir: e.repo, Config: cfg, API: e.api, Session: session, Getenv: e.getenv})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if open("one", "").ID() == open("two", "").ID() {
		t.Error("same path on two nodes shares an implicit session")
	}
	var first string
	for _, name := range []string{"one", "two"} {
		s := open(name, "team")
		if s.ID() != "team" {
			t.Fatalf("explicit session changed to %s", s.ID())
		}
		a, err := s.Spawn(e.ctx, SpawnRequest{Task: "work"})
		if err != nil {
			t.Fatal(err)
		}
		v, err := e.api.Run(e.ctx, model.RunID(a.Run), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if a.Run == first || v.Run.Spec.Workspace.Origin.Node != model.NodeID(name) {
			t.Errorf("%s reused a run from another machine: %s %+v", name, a.Run, v.Run.Spec.Workspace.Origin)
		}
		first = a.Run
	}
}
