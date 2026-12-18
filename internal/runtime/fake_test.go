package runtime

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

// newFakeTestUnit is a unit whose StopPost appends what it saw to the returned file.
func newFakeTestUnit(t *testing.T, argv []string, res model.Resources) (Unit, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "post")
	return Unit{
		Name:      UnitName(testTag(t), "a1"),
		Argv:      argv,
		StopPost:  helperArgv(t, "post", out, "x"),
		Env:       []string{"SWARM_FAKE_TEST=1"},
		Resources: res,
	}, out
}

func TestFakeExit(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, script         string
		result, code, status string
	}{
		{"success", "exit 0", "success", "exited", "0"},
		{"exit code", "exit 3", "exit-code", "exited", "3"},
		{"signal", "kill -KILL $$", "signal", "killed", "KILL"},
		{"sigterm is clean", "kill -TERM $$", "success", "killed", "TERM"},
		{"env reaches the unit", `[ "$SWARM_FAKE_TEST" = 1 ] || exit 9`, "success", "exited", "0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := NewFake()
			u, out := newFakeTestUnit(t, []string{"/bin/sh", "-c", c.script}, model.Resources{})
			if err := f.Launch(ctx, u); err != nil {
				t.Fatal(err)
			}
			if err := f.Wait(ctx, u.Name); err != nil {
				t.Fatal(err)
			}
			got := onePost(t, out)
			if got.Result != c.result || got.Code != c.code || got.Status != c.status {
				t.Fatalf("StopPost saw %s/%s/%s, want %s/%s/%s", got.Result, got.Code, got.Status, c.result, c.code, c.status)
			}
			if !slices.Equal(got.Args, []string{"x"}) {
				t.Fatalf("StopPost args %q", got.Args)
			}
			if names, _ := f.Active(ctx, "swarm-"); len(names) != 0 {
				t.Fatalf("still active after StopPost: %q", names)
			}
		})
	}
}

func TestFakeActiveUntilStopPostDone(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	u, out := newFakeTestUnit(t, []string{"/bin/sh", "-c", "sleep 0.2"}, model.Resources{})
	// A slow StopPost: the unit must stay listed while it runs, as a
	// deactivating systemd unit does.
	u.StopPost = []string{"/bin/sh", "-c", `sleep 0.5; exec "$0" rt-helper post "$1"`, testBinary(t), out}
	if err := f.Launch(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := f.Launch(ctx, u); err == nil {
		t.Fatal("a second launch under the same name succeeded")
	}
	if names, err := f.Active(ctx, "swarm-test-"); err != nil || !slices.Equal(names, []string{u.Name}) {
		t.Fatalf("Active = %q, %v", names, err)
	}
	if other, _ := f.Active(ctx, "swarm-elsewhere-"); len(other) != 0 {
		t.Fatalf("prefix not honoured: %q", other)
	}
	time.Sleep(450 * time.Millisecond) // main gone, StopPost sleeping
	if names, _ := f.Active(ctx, "swarm-test-"); !slices.Equal(names, []string{u.Name}) {
		t.Fatalf("not listed while StopPost runs: %q", names)
	}
	if recs := readPosts(t, out); len(recs) != 0 {
		t.Fatal("StopPost finished too early for this test to mean anything")
	}
	_ = f.Wait(ctx, u.Name)
	onePost(t, out)
	if names, _ := f.Active(ctx, "swarm-test-"); len(names) != 0 {
		t.Fatalf("active after StopPost: %q", names)
	}
}

func TestFakeTimeout(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	u, out := newFakeTestUnit(t, []string{sleepBinary(t), "30"}, model.Resources{TimeoutSeconds: 1})
	start := time.Now()
	if err := f.Launch(ctx, u); err != nil {
		t.Fatal(err)
	}
	_ = f.Wait(ctx, u.Name)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("timeout took %v", d)
	}
	if got := onePost(t, out); got.Result != "timeout" || got.Code != "killed" || got.Status != "TERM" {
		t.Fatalf("StopPost saw %+v, want timeout/killed/TERM", got)
	}
}

func TestFakeStop(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	marker := randomMarker()
	u, out := newFakeTestUnit(t, []string{"/bin/sh", "-c", "sleep " + marker + " & sleep " + marker + "; wait"}, model.Resources{})
	if err := f.Launch(ctx, u); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "children", 3*time.Second, func() bool { return len(procsWith(marker)) >= 3 }) // sh and two sleeps
	start := time.Now()
	if err := f.Stop(ctx, u.Name); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("stop took %v", d)
	}
	if left := procsWith(marker); len(left) != 0 {
		t.Fatalf("stop left processes: %q", left)
	}
	if got := onePost(t, out); got.Result != "success" || got.Code != "killed" || got.Status != "TERM" {
		t.Fatalf("StopPost saw %+v, want success/killed/TERM as systemd reports a stop", got)
	}
	// Idempotent, and StopPost does not run again.
	if err := f.Stop(ctx, u.Name); err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(ctx, "swarm-never-launched.service"); err != nil {
		t.Fatal(err)
	}
	onePost(t, out)
}

func TestFakeStopEscalatesToKill(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	f.StopTimeout = 300 * time.Millisecond
	// An ignored SIGTERM is inherited across exec, so the whole loop ignores it.
	u, out := newFakeTestUnit(t, []string{"/bin/sh", "-c", `trap "" TERM; while :; do sleep 0.05; done`}, model.Resources{})
	if err := f.Launch(ctx, u); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := f.Stop(ctx, u.Name); err != nil {
		t.Fatal(err)
	}
	if got := onePost(t, out); got.Result != "timeout" || got.Status != "KILL" {
		t.Fatalf("StopPost saw %+v, want timeout after SIGKILL as systemd reports it", got)
	}
}

func TestFakeKillsLeftoversBeforeStopPost(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	marker := randomMarker()
	u, out := newFakeTestUnit(t, []string{"/bin/sh", "-c", "sleep " + marker + " & exit 0"}, model.Resources{})
	if err := f.Launch(ctx, u); err != nil {
		t.Fatal(err)
	}
	_ = f.Wait(ctx, u.Name)
	if left := procsWith(marker); len(left) != 0 {
		t.Fatalf("leftover child survived the unit: %q", left)
	}
	if got := onePost(t, out); got.Result != "success" {
		t.Fatalf("StopPost saw %+v", got)
	}
}

func TestFakeLaunchFailure(t *testing.T) {
	ctx := context.Background()
	f := NewFake()
	u, out := newFakeTestUnit(t, []string{"/nonexistent/binary"}, model.Resources{})
	if err := f.Launch(ctx, u); err == nil {
		t.Fatal("launching a missing binary succeeded")
	}
	if names, _ := f.Active(ctx, "swarm-"); len(names) != 0 {
		t.Fatalf("failed launch left a unit: %q", names)
	}
	// Like systemd-run, which refuses before creating the unit: no StopPost.
	if recs := readPosts(t, out); len(recs) != 0 {
		t.Fatalf("StopPost ran for a unit that never started: %+v", recs)
	}
}
