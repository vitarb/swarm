package node

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// TestSetupCommand: with deps = "setup" the command runs in the workspace
// before the agent and before its check; what it installs into an ignored
// directory is there for both and never enters the patch.
func TestSetupCommand(t *testing.T) {
	e := newEnv(t, false)
	e.node("n1")
	spec := testSpec()
	spec.Workspace = model.Workspace{Deps: model.DepsSetup,
		Setup: &model.Setup{Command: "mkdir -p deps && echo installed > deps/lib.txt && echo setup ran"}}
	spec.Checks = []model.CheckSpec{{Name: "deps", Command: "cat deps/lib.txt", Required: true, Resources: spec.Defaults.Resources}}
	b := e.base(map[string]string{"README": "base\n", ".gitignore": "deps/\n"})
	resp, err := e.lead.CreateRun(e.ctx, api.CreateRunRequest{Spec: spec, Base: b})
	if err != nil {
		t.Fatal(err)
	}
	run := resp.Run
	e.declare(run, agent("t1", "FAKE_WRITE:out.txt:x\n"))

	v := e.waitState(run, "t1", model.StateDone, model.StateFailed)
	a, f := result(t, v, "t1")
	if f.Outcome != model.OutcomeDone || f.Patch == nil || f.Patch.Files != 1 {
		t.Fatalf("t1: %s %+v %+v", f.Outcome, f.Error, f.Patch)
	}
	if p := e.artifact(f.Patch.Digest); strings.Contains(p, "deps/") || !strings.Contains(p, "out.txt") {
		t.Fatalf("patch:\n%s", p)
	}
	if out := e.log(a.ID, api.LogOutput); out != "setup ran\n" {
		t.Fatalf("output log %q", out)
	}

	check := server.CheckTaskID("deps", "t1")
	v = e.waitState(run, check, model.StateDone, model.StateFailed)
	_, f = result(t, v, check)
	if f.Outcome != model.OutcomeDone || !strings.Contains(e.artifact(f.Check.Log), "setup ran\ninstalled\n") {
		t.Fatalf("check: %s %+v %+v", f.Outcome, f.Check, f.Error)
	}
}

// TestSetupCommandFails: a failing setup fails the attempt with code setup,
// citing its output, and is not retried as an infrastructure failure.
func TestSetupCommandFails(t *testing.T) {
	e := newEnv(t, false)
	e.node("n1")
	spec := testSpec()
	spec.Policy.MaxAttempts = 2
	spec.Workspace = model.Workspace{Deps: model.DepsSetup, Setup: &model.Setup{Command: "echo 'npm ERR! missing lockfile'; exit 1"}}
	run := e.createRun(spec)
	e.declare(run, agent("t1", "FAKE_WRITE:out.txt:x\n"))
	v := e.waitState(run, "t1", model.StateFailed, model.StateDone)
	_, f := result(t, v, "t1")
	if f.Outcome != model.OutcomeFailed || f.Error == nil || f.Error.Code != model.FailSetup || f.Error.Infra ||
		f.Error.Message != "setup command failed (exit 1):\nnpm ERR! missing lockfile" {
		t.Fatalf("t1: %s %+v", f.Outcome, f.Error)
	}
	if f.Patch == nil || f.Patch.Bytes != 0 {
		t.Fatalf("the worker never ran, yet the patch is %+v", f.Patch)
	}
	if n := len(v.Run.Task("t1").Attempts); n != 1 {
		t.Fatalf("%d attempts", n)
	}
}
