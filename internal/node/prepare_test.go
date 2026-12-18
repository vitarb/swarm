package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// TestPrepareBindDeps: on the origin node, deps = bind mounts the existing
// dependency directories read-only into the workspace, excludes every named
// one, and points VIRTUAL_ENV at the bound .venv.
func TestPrepareBindDeps(t *testing.T) {
	origin := t.TempDir()
	for _, d := range []string{".venv", "node_modules"} {
		if err := os.Mkdir(filepath.Join(origin, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	n := &Node{o: Options{Self: "/bin/swarm", Getenv: os.Getenv}, id: "n1", root: t.TempDir(), ctx: context.Background(), log: testLogger(t, "n1")}
	as := api.Assignment{Run: "r-1", Attempt: "r-1-1",
		Task: model.TaskSpec{ID: "t1", Kind: model.KindCheck, Command: "true", Resources: model.Resources{CPU: 2, TimeoutSeconds: 60}},
		Workspace: model.Workspace{Deps: model.DepsBind, BindDirs: []string{".venv", "node_modules", "target"},
			Origin: &model.Origin{Node: "n1", Path: origin}},
	}
	a := n.newAttempt(as)
	if err := a.create(); err != nil {
		t.Fatal(err)
	}
	d := a.deps()
	if !slices.Equal(d.excludes, []string{".venv", "node_modules", "target"}) || d.env["VIRTUAL_ENV"] != "/workspace/.venv" {
		t.Fatalf("deps %+v", d)
	}
	job, unit, err := a.prepare(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	want := []runtime.Bind{
		{Source: filepath.Join(origin, ".venv"), Target: "/workspace/.venv"},
		{Source: filepath.Join(origin, "node_modules"), Target: "/workspace/node_modules"},
	}
	if !slices.Equal(job.Sandbox.Binds, want) {
		t.Fatalf("binds %+v", job.Sandbox.Binds)
	}
	env := job.Sandbox.Env
	if env[spool.RunEnv] != "r-1" || env[spool.TaskEnv] != "t1" || env[spool.AttemptEnv] != "r-1-1" || env[spool.SocketEnv] != "" {
		t.Fatalf("identity env %v", env)
	}
	if unit.Resources.TimeoutSeconds != 60 || unit.Argv[1] != "_supervise" || unit.StopPost[1] != "_finish" {
		t.Fatalf("unit %+v", unit)
	}

	// Another node runs the task without the bind.
	n.id = "n2"
	if d := a.deps(); len(d.binds) != 0 {
		t.Fatalf("binds on a node that is not the origin: %+v", d.binds)
	}
}

func TestPrepareWrapsHarnessFailureAsPrepareError(t *testing.T) {
	n := &Node{
		o:    Options{Self: "/bin/swarm", Getenv: func(string) string { return "" }},
		id:   "n1",
		root: t.TempDir(),
		ctx:  context.Background(),
		log:  testLogger(t, "n1"),
	}
	as := api.Assignment{
		Run: "r-1", Attempt: "r-1-1",
		Task: model.TaskSpec{ID: "t1", Kind: model.KindAgent, Harness: "nonexistent-harness"},
	}
	a := n.newAttempt(as)
	if err := a.create(); err != nil {
		t.Fatal(err)
	}
	_, _, err := a.prepare(context.Background(), deps{})
	var pe *prepareError
	if !errors.As(err, &pe) {
		t.Fatalf("prepare err = %T (%v), want *prepareError", err, err)
	}
}
