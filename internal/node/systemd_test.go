package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/runtime"
)

// realSystemd skips unless this machine can run real units and sandboxes,
// as the production host checks judge it: a systemd user manager, delegated
// cgroup controllers, and user namespaces that are not blocked (Ubuntu 24.04
// AppArmor, Docker's default seccomp profile).
func realSystemd(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("real systemd tests are skipped in -short mode")
	}
	for _, tool := range []string{"systemd-run", "systemctl", "bwrap", "pasta"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, f := range runtime.CheckHost(ctx) {
		if f.Level == runtime.LevelFail && slices.Contains([]string{"systemd", "cgroup-v2", "bwrap", "pasta"}, f.Name) {
			t.Skipf("this host cannot run the test: %s: %s", f.Name, f.Detail)
		}
	}
}

// buildSwarm builds cmd/swarm: units run it as their supervisor and
// finalizer, and sandboxes as the fake harness.
func buildSwarm(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "swarm")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/vitarb/swarm/cmd/swarm")
	// The build caches live under the real HOME; TestMain moved it away.
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "HOME="+buildHome, "XDG_CACHE_HOME=", "XDG_CONFIG_HOME=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// TestSystemd runs the node with the real runtime: systemd units, bwrap and
// pasta, the fake harness inside the sandbox. Every unit carries this test's
// tag and is stopped at the end.
func TestSystemd(t *testing.T) {
	realSystemd(t)
	bin := buildSwarm(t)
	e := newEnv(t, false)
	rt := runtime.NewSystemd()
	o := e.nodeOptions("sd", nodeDir(t))
	o.Runtime, o.Unconfined, o.Self = rt, false, bin
	prefix := runtime.UnitPrefix(dirTag(o.Dir))
	t.Cleanup(func() {
		units, _ := rt.Active(context.Background(), prefix)
		for _, u := range units {
			rt.Stop(context.Background(), u)
		}
	})

	// An orphan of this node, from before it started.
	orphan := runtime.UnitName(dirTag(o.Dir), "r-orphan-1")
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	// The runtime limit stops it even if this test dies before its cleanup.
	if err := rt.Launch(e.ctx, runtime.Unit{Name: orphan, Argv: []string{sleep, "300"},
		Resources: model.Resources{TimeoutSeconds: 120}}); err != nil {
		t.Fatal(err)
	}
	n := e.startNode(o)
	eventually(t, "the orphan unit to be stopped", func() bool {
		units, err := rt.Active(e.ctx, orphan)
		return err == nil && len(units) == 0
	})

	res := func(mib, timeout int) model.Resources {
		return model.Resources{CPU: 1, MemoryMiB: mib, PIDs: 256, TimeoutSeconds: timeout}
	}
	run := e.createRun(testSpec())
	e.declare(run,
		api.TaskRequest{ID: "ok", Prompt: "FAKE_WRITE:hello.txt:from the sandbox\nFAKE_PUBLISH:p.txt:pub\nFAKE_RESULT:fine\n", Resources: res(256, 120)},
		api.TaskRequest{ID: "oom", Prompt: "FAKE_OOM\nFAKE_SLEEP:30\n", Resources: res(128, 120)},
		api.TaskRequest{ID: "slow", Prompt: "FAKE_SLEEP:60\n", Resources: res(256, 3)},
		api.TaskRequest{ID: "cancel", Prompt: "FAKE_SLEEP:60\n", Resources: res(256, 120)},
		api.TaskRequest{ID: "restart", Prompt: "FAKE_STDERR:before\nFAKE_WRITE:r.txt:r\nFAKE_SLEEP:8\nFAKE_STDERR:after\nFAKE_RESULT:kept\n", Resources: res(256, 120)},
	)

	// The agent stops mid-attempt and a new one takes over.
	rid := e.newestAttempt(run, "restart", api.StageRunning)
	e.waitLog(rid, api.LogStderr, "before")
	n.stop()
	e.startNode(o)

	cid := e.newestAttempt(run, "cancel", api.StageRunning)
	if _, err := e.lead.CancelTask(e.ctx, run, "cancel", api.CancelRequest{}); err != nil {
		t.Fatal(err)
	}

	want := map[model.TaskID]model.Outcome{
		"ok": model.OutcomeDone, "oom": model.OutcomeOOM, "slow": model.OutcomeTimedOut, "restart": model.OutcomeDone,
	}
	for task, outcome := range want {
		v := e.waitFor(run, string(task)+" to finish", func(v *api.RunView) bool {
			tk := v.Run.Task(task)
			return len(tk.Attempts) > 0 && tk.Attempts[len(tk.Attempts)-1].Result != nil
		})
		_, f := result(t, v, task)
		if f.Outcome != outcome {
			t.Errorf("%s: %s (%+v), want %s", task, f.Outcome, f.Error, outcome)
		}
	}
	if f := e.waitFinished(run, cid); f.Outcome != model.OutcomeStopped {
		t.Errorf("cancel: %s (%+v)", f.Outcome, f.Error)
	}

	v := e.waitState(run, "ok", model.StateDone)
	_, f := result(t, v, "ok")
	if err := e.leadStore.Fetch(e.ctx, e.lead, f.Patch.Commit); err != nil {
		t.Fatal(err)
	}
	if err := e.leadStore.VerifyPatch(e.ctx, v.Run.Base.Commit, f.Patch.Commit, f.Patch.Digest); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.artifact(f.Patch.Digest), "+from the sandbox") || strings.TrimSpace(e.artifact(f.Result)) != "fine" || len(f.Published) != 1 {
		t.Fatalf("ok: patch %+v, published %+v", f.Patch, f.Published)
	}

	ra, rf := result(t, v, "restart")
	stderr := e.log(ra.ID, api.LogStderr)
	if strings.Count(stderr, "before") != 1 || strings.Count(stderr, "after") != 1 || rf.Patch == nil || rf.Patch.Files != 1 {
		t.Fatalf("restart: stderr %q, patch %+v", stderr, rf.Patch)
	}
	noDuplicateLines(t, e.log(ra.ID, api.LogStream))

	eventually(t, "every unit of this node to end", func() bool {
		units, err := rt.Active(e.ctx, prefix)
		return err == nil && len(units) == 0
	})
}
