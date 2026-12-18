package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// These tests launch real transient units named swarm-test-<random>-… and
// stop every unit they start. They never list, stop or touch anything else.

// requireSystemd skips in -short mode, and where the host checks say there
// is no usable systemd user manager or its cgroups cannot enforce limits.
func requireSystemd(t *testing.T) *Systemd {
	t.Helper()
	if testing.Short() {
		t.Skip("real systemd tests are skipped in -short mode")
	}
	lookOrSkip(t, "systemd-run", "systemctl")
	skipUnlessHost(t, "systemd", "cgroup-v2")
	return NewSystemd()
}

// testUnitMaxSeconds bounds a test unit that sets no timeout of its own, so
// nothing lingers in the user manager if the test process dies.
const testUnitMaxSeconds = 120

// launchReal launches u and makes sure it is gone when the test ends.
func launchReal(t *testing.T, rt *Systemd, u Unit) {
	t.Helper()
	if u.Resources.TimeoutSeconds == 0 {
		u.Resources.TimeoutSeconds = testUnitMaxSeconds
	}
	u.Env = append(u.Env, raceEnv)
	if err := rt.Launch(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := rt.Stop(ctx, u.Name); err != nil {
			t.Errorf("cleanup stop %s: %v", u.Name, err)
		}
	})
}

func waitGone(t *testing.T, rt *Systemd, tag, name string, timeout time.Duration) {
	t.Helper()
	waitFor(t, name+" to finish", timeout, func() bool {
		names, err := rt.Active(context.Background(), UnitPrefix(tag))
		if err != nil {
			t.Fatal(err)
		}
		return !slices.Contains(names, name)
	})
}

func TestSystemdLaunchExitAndActive(t *testing.T) {
	rt := requireSystemd(t)
	t.Parallel()
	tag, dir := testTag(t), t.TempDir()
	name := UnitName(tag, "a1")
	out, post := filepath.Join(dir, "main"), filepath.Join(dir, "post")
	// Arguments systemd would mangle if quoted or escaped wrongly.
	odd := []string{"a%b", "c%%d", "$HOME", "${HOME}", "e$$f", ";", `q"uote`, `back\slash`, "tab\there", "ü", "", "two words"}
	launchReal(t, rt, Unit{
		Name:      name,
		Argv:      []string{"/bin/sh", "-c", `printf '%s' "$1" > "$0"; sleep 0.5`, out, "x$HOME%y"},
		StopPost:  append(helperArgv(t, "post", post), odd...),
		Resources: model.Resources{CPU: 1, MemoryMiB: 256, PIDs: 64, TimeoutSeconds: 60},
	})
	names, err := rt.Active(context.Background(), UnitPrefix(tag))
	if err != nil || !slices.Equal(names, []string{name}) {
		t.Fatalf("Active right after launch = %q, %v", names, err)
	}
	waitGone(t, rt, tag, name, 10*time.Second)
	if got, err := os.ReadFile(out); err != nil || string(got) != "x$HOME%y" {
		t.Fatalf("main wrote %q, %v; want the argument verbatim", got, err)
	}
	rec := onePost(t, post)
	if rec.Result != "success" || rec.Code != "exited" || rec.Status != "0" {
		t.Errorf("StopPost saw %+v", rec)
	}
	if !slices.Equal(rec.Args, odd) {
		t.Errorf("StopPost args:\n got %q\nwant %q", rec.Args, odd)
	}
}

func TestSystemdStop(t *testing.T) {
	rt := requireSystemd(t)
	t.Parallel()
	tag, post := testTag(t), filepath.Join(t.TempDir(), "post")
	name := UnitName(tag, "a1")
	marker := randomMarker()
	launchReal(t, rt, Unit{
		Name:     name,
		Argv:     []string{"/bin/sh", "-c", "sleep " + marker + " & sleep " + marker + " & wait"},
		StopPost: helperArgv(t, "post", post),
	})
	// sh's own command line carries the marker too: sh and two sleeps.
	waitFor(t, "the sleeping tree", 5*time.Second, func() bool { return len(procsWith(marker)) >= 3 })
	start := time.Now()
	if err := rt.Stop(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("stop took %v, past the grace period", d)
	}
	if left := procsWith(marker); len(left) != 0 {
		t.Fatalf("stop left processes: %q", left)
	}
	// Stop returns after ExecStopPost has finished.
	if rec := onePost(t, post); rec.Result != "success" || rec.Code != "killed" || rec.Status != "TERM" {
		t.Errorf("StopPost saw %+v", rec)
	}
	if names, err := rt.Active(context.Background(), UnitPrefix(tag)); err != nil || len(names) != 0 {
		t.Fatalf("Active after stop = %q, %v", names, err)
	}
	if err := rt.Stop(context.Background(), name); err != nil {
		t.Fatalf("second stop: %v", err)
	}
}

func TestSystemdOOM(t *testing.T) {
	rt := requireSystemd(t)
	t.Parallel()
	tag, post := testTag(t), filepath.Join(t.TempDir(), "post")
	name := UnitName(tag, "a1")
	launchReal(t, rt, Unit{
		Name:      name,
		Argv:      helperArgv(t, "hog"),
		StopPost:  helperArgv(t, "post", post),
		Resources: model.Resources{MemoryMiB: 96, PIDs: 64, TimeoutSeconds: 30},
	})
	waitGone(t, rt, tag, name, 20*time.Second)
	rec := onePost(t, post)
	if !rec.OOM {
		t.Errorf("memory.events showed no OOM kill: %+v", rec)
	}
	if rec.Result != "oom-kill" {
		t.Errorf("SERVICE_RESULT %q, want oom-kill", rec.Result)
	}
	if got, _ := Classify(Exit{ServiceResult: rec.Result, OOMKilled: rec.OOM}); got != model.OutcomeOOM {
		t.Errorf("classified as %s", got)
	}
}

func TestSystemdRuntimeMax(t *testing.T) {
	rt := requireSystemd(t)
	t.Parallel()
	tag, post := testTag(t), filepath.Join(t.TempDir(), "post")
	name := UnitName(tag, "a1")
	launchReal(t, rt, Unit{
		Name:      name,
		Argv:      []string{sleepBinary(t), "30"},
		StopPost:  helperArgv(t, "post", post),
		Resources: model.Resources{TimeoutSeconds: 1},
	})
	waitGone(t, rt, tag, name, 10*time.Second)
	if rec := onePost(t, post); rec.Result != "timeout" {
		t.Errorf("StopPost saw %+v, want SERVICE_RESULT=timeout", rec)
	}
}

func TestSystemdPidsCap(t *testing.T) {
	rt := requireSystemd(t)
	t.Parallel()
	tag, out := testTag(t), filepath.Join(t.TempDir(), "pids.json")
	name := UnitName(tag, "a1")
	launchReal(t, rt, Unit{
		Name:      name,
		Argv:      helperArgv(t, "pids", out, "60"),
		Env:       []string{"GOMAXPROCS=1"},
		Resources: model.Resources{MemoryMiB: 256, PIDs: 24, TimeoutSeconds: 30},
	})
	waitGone(t, rt, tag, name, 15*time.Second)
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Confirm string
		Spawned int
		ForkErr string `json:"fork_err"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatal(err)
	}
	t.Logf("pids helper: %s", data)
	if res.Confirm != "ok" {
		t.Errorf("ConfirmLimits inside the unit: %s", res.Confirm)
	}
	if res.ForkErr == "" || res.Spawned >= 24 {
		t.Errorf("TasksMax=24 not enforced: spawned %d, error %q", res.Spawned, res.ForkErr)
	}
}

// TestSystemdInUnit runs the real topology: a sandbox inside a unit, with
// the cgroup helpers the supervisor uses.
func TestSystemdInUnit(t *testing.T) {
	rt := requireSystemd(t)
	requireSandbox(t)
	t.Parallel()
	tag, dir := testTag(t), t.TempDir()
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "inunit.json")
	name := UnitName(tag, "a1")
	launchReal(t, rt, Unit{
		Name:      name,
		Argv:      helperArgv(t, "inunit", out, work),
		Resources: model.Resources{CPU: 1, MemoryMiB: 512, PIDs: 64, TimeoutSeconds: 30},
	})
	waitGone(t, rt, tag, name, 15*time.Second)
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("in-unit helper: %s", data)
	var res struct {
		Cgroup, Confirm string
		SandboxOut      string `json:"sandbox_out"`
		SandboxErr      string `json:"sandbox_err"`
		Samples         []Sample
		OwnOOMAdj       string `json:"own_oom_adj"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(res.Cgroup, "/"+name) {
		t.Errorf("cgroup %q is not the unit's", res.Cgroup)
	}
	if res.Confirm != "ok" {
		t.Errorf("ConfirmLimits: %s", res.Confirm)
	}
	if res.SandboxErr != "" || strings.TrimSpace(res.SandboxOut) != "1000" {
		t.Errorf("sandbox in unit: out %q err %q (want the worker at oom_score_adj 1000)", res.SandboxOut, res.SandboxErr)
	}
	if res.OwnOOMAdj == "1000" {
		t.Error("the supervisor kept oom_score_adj 1000")
	}
	if got, err := os.ReadFile(filepath.Join(work, "from-unit")); err != nil || string(got) != "inside\n" {
		t.Errorf("workspace write from the unit's sandbox: %q, %v", got, err)
	}
	n := len(res.Samples)
	if n < 3 || res.Samples[0].Point != "start" || res.Samples[n-1].Point != "exit" {
		t.Fatalf("samples %+v", res.Samples)
	}
	if first, last := res.Samples[0], res.Samples[n-1]; first.MemoryBytes == 0 || first.PIDs == 0 ||
		last.MemoryBytes != 0 || last.PeakBytes == 0 || last.CPUUsec < first.CPUUsec {
		t.Errorf("start %+v exit %+v", first, last)
	}
}

func TestSystemdActiveFailsWithoutBus(t *testing.T) {
	rt := requireSystemd(t)
	// Point systemctl at a user bus that does not exist.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "nobus"))
	if names, err := rt.Active(context.Background(), "swarm-test-nothing-"); err == nil {
		t.Fatalf("Active without a bus = %q, nil; want an error, not \"nothing alive\"", names)
	}
}
