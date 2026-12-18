package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// These tests launch real transient units named swarm-test-<random>-a1 and
// stop each one they start. They never list, stop or touch anything else.

// runConfined runs the fake harness on prompt in a real unit, supervised
// and finalized by this test binary, and returns once the unit is gone.
// edit, if not nil, changes the job first.
func runConfined(t *testing.T, prompt string, res model.Resources, edit func(*spool.Job)) spool.Dir {
	t.Helper()
	requireConfinement(t)
	bin := testBinary(t)
	d := spool.Dir(t.TempDir())
	if err := d.Create(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, d.Prompt(), prompt)
	job := spool.Job{
		Attempt: "a1", Kind: model.KindAgent, Harness: "claude", Stdin: d.Prompt(), Resources: res,
		Sandbox: runtime.Sandbox{
			Workspace: d.Work(), Home: d.Home(), Publish: d.Publish(),
			SwarmBinary: bin, CPUs: res.CPU,
			Env:  map[string]string{"GORACE": raceEnv[len("GORACE="):]},
			Argv: []string{runtime.SandboxSwarm, "_fake-harness"},
		},
	}
	if edit != nil {
		edit(&job)
	}
	if err := spool.WriteJSON(d.Job(), job); err != nil {
		t.Fatal(err)
	}

	b := make([]byte, 5)
	_, _ = rand.Read(b)
	tag := "test-" + hex.EncodeToString(b)
	name := runtime.UnitName(tag, "a1")
	rt := runtime.NewSystemd()
	if err := rt.Launch(context.Background(), runtime.Unit{
		Name:      name,
		Argv:      []string{bin, "_supervise", string(d)},
		StopPost:  []string{bin, "_finish", string(d)},
		Env:       []string{raceEnv},
		Resources: res,
	}); err != nil {
		t.Fatal(err)
	}
	// Registered after t.TempDir, so it runs before the directory goes.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := rt.Stop(ctx, name); err != nil {
			t.Errorf("cleanup stop %s: %v", name, err)
		}
	})
	waitFor(t, name+" to finish", 30*time.Second, func() bool {
		names, err := rt.Active(context.Background(), runtime.UnitPrefix(tag))
		if err != nil {
			t.Fatal(err)
		}
		return !slices.Contains(names, name)
	})
	return d
}

// hostFindings runs the production host checks once per test binary.
var hostFindings = sync.OnceValue(func() []runtime.Finding {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return runtime.CheckHost(ctx)
})

// requireConfinement skips in -short mode, and where the host checks say
// this machine cannot run real units and sandboxes: no systemd user
// manager, undelegated cgroup controllers, or user namespaces blocked
// (Ubuntu 24.04 AppArmor, Docker's default seccomp profile).
func requireConfinement(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("real systemd and sandbox tests are skipped in -short mode")
	}
	lookOrSkip(t, "systemd-run", "systemctl", "bwrap", "pasta")
	for _, f := range hostFindings() {
		if f.Level == runtime.LevelFail && slices.Contains([]string{"systemd", "cgroup-v2", "bwrap", "pasta"}, f.Name) {
			t.Skipf("this host cannot run the test: %s: %s", f.Name, f.Detail)
		}
	}
}

func lookOrSkip(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skipf("%s not available: %v", n, err)
		}
	}
}

func readFinal(t *testing.T, d spool.Dir) spool.Final {
	t.Helper()
	var f spool.Final
	if err := spool.ReadJSON(d.Final(), &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestConfinedRun(t *testing.T) {
	t.Parallel()
	d := runConfined(t, "FAKE_WRITE:hello.txt:hi from the sandbox\nFAKE_RESULT:confined ok\n",
		model.Resources{CPU: 1, MemoryMiB: 512, PIDs: 128, TimeoutSeconds: 60}, nil)
	r := readResult(t, d)
	wantOutcome(t, r, model.OutcomeDone, "")
	if r.Exit == nil || *r.Exit != 0 || !r.Answer || r.OOM {
		t.Errorf("result %+v", r)
	}
	if got := readFile(t, d.Answer()); got != "confined ok\n" {
		t.Errorf("answer %q", got)
	}
	if m := r.Metrics; m.CPUSeconds <= 0 || m.PeakMemoryMiB <= 0 || m.ToolCalls != 1 {
		t.Errorf("metrics %+v", m)
	}
	if got := readFile(t, filepath.Join(d.Work(), "hello.txt")); got != "hi from the sandbox\n" {
		t.Errorf("workspace file %q", got)
	}
	var points []string
	for line := range strings.Lines(readFile(t, d.Log(api.LogSamples))) {
		var s runtime.Sample
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatalf("sample %q: %v", line, err)
		}
		points = append(points, s.Point)
	}
	if len(points) < 2 || points[0] != "start" || points[len(points)-1] != "exit" {
		t.Errorf("sample points %q", points)
	}
	f := readFinal(t, d)
	if f.ServiceResult != "success" || f.ExitCode != "exited" || f.ExitStatus != "0" || f.OOM || f.CPUSeconds <= 0 || f.PeakMemoryMiB <= 0 {
		t.Errorf("final %+v", f)
	}
}

func TestConfinedOOM(t *testing.T) {
	t.Parallel()
	// The fake allocates 512 MiB.
	d := runConfined(t, "FAKE_OOM\n", model.Resources{CPU: 1, MemoryMiB: 192, PIDs: 128, TimeoutSeconds: 60}, nil)
	f := readFinal(t, d)
	var r spool.Result
	err := spool.ReadJSON(d.Result(), &r)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	t.Logf("result %+v, final %+v", r, f)
	if !r.OOM && !f.OOM && f.ServiceResult != "oom-kill" {
		t.Errorf("no OOM recorded: result %+v, final %+v", r, f)
	}
	if r.Outcome == model.OutcomeDone {
		t.Error("an OOM-killed worker was judged done")
	}
}

func TestConfinedRuntimeMax(t *testing.T) {
	t.Parallel()
	d := runConfined(t, "FAKE_SLEEP:30\n", model.Resources{CPU: 1, MemoryMiB: 512, PIDs: 128, TimeoutSeconds: 2}, nil)
	if f := readFinal(t, d); f.ServiceResult != "timeout" {
		t.Errorf("final %+v, want service result timeout", f)
	}
	var r spool.Result
	switch err := spool.ReadJSON(d.Result(), &r); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		t.Fatal(err)
	case r.Outcome != "" || r.Exit != nil:
		t.Errorf("result %+v: a terminated run has no outcome or exit", r)
	}
}

// The setup command runs in the sandbox, in /workspace, before the worker,
// and within the unit's time limit.
func TestConfinedSetup(t *testing.T) {
	t.Parallel()
	res := model.Resources{CPU: 1, MemoryMiB: 512, PIDs: 128, TimeoutSeconds: 60}
	d := runConfined(t, "FAKE_RESULT:after setup\n", res, setupCommand(`echo "in $(pwd) home $HOME"; mkdir -p deps && touch deps/marker`))
	wantOutcome(t, readResult(t, d), model.OutcomeDone, "")
	if got := readFile(t, d.Log(api.LogOutput)); got != "in /workspace home /worker\n" {
		t.Errorf("output log %q", got)
	}
	if _, err := os.Stat(filepath.Join(d.Work(), "deps", "marker")); err != nil {
		t.Error(err)
	}

	res.TimeoutSeconds = 2
	d = runConfined(t, "FAKE_RESULT:never\n", res, setupCommand("sleep 30"))
	if f := readFinal(t, d); f.ServiceResult != "timeout" {
		t.Errorf("final %+v, want service result timeout", f)
	}
	if _, err := os.Stat(d.Answer()); err == nil {
		t.Error("the worker ran")
	}
}

func setupCommand(cmd string) func(*spool.Job) {
	return func(j *spool.Job) { j.Setup = cmd }
}

// An offline check is offline for its own command only: its setup runs
// online, with the online environment, so `npm ci` and the like still work.
func TestConfinedOfflineCheckSetupOnline(t *testing.T) {
	t.Parallel()
	// The network interfaces the command sees (an offline one has only lo)
	// and an environment variable only offline commands get.
	const probe = `echo "$0 interfaces=$(grep -c : /proc/net/dev) GOPROXY=${GOPROXY:-unset}"`
	d := runConfined(t, "", model.Resources{CPU: 1, MemoryMiB: 512, PIDs: 128, TimeoutSeconds: 60}, func(j *spool.Job) {
		j.Kind, j.Harness, j.Stdin, j.Check = model.KindCheck, "", "", "offline"
		j.Sandbox.Offline = true
		j.Sandbox.Argv = []string{"/bin/sh", "-c", probe, "check"}
		j.Setup = strings.Replace(probe, "$0", "setup", 1)
	})
	wantOutcome(t, readResult(t, d), model.OutcomeDone, "")
	out := readFile(t, d.Log(api.LogOutput))
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "setup ") || strings.HasPrefix(lines[0], "setup interfaces=1 ") ||
		!strings.HasSuffix(lines[0], " GOPROXY=unset") || lines[1] != "check interfaces=1 GOPROXY=off" {
		t.Errorf("output log %q", out)
	}
}
