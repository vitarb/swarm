package supervisor

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

func TestSupervisorWritesAtomicDeadlineAnchoredToUnitStart(t *testing.T) {
	runWithTimeout := func(t *testing.T, kind model.TaskKind, timeoutSec int, setup string) (spool.Dir, spool.Result) {
		t.Helper()
		dir := spool.Dir(t.TempDir())
		if err := dir.Create(); err != nil {
			t.Fatal(err)
		}
		job := spool.Job{
			Attempt:    "a1",
			Kind:       kind,
			Harness:    "claude",
			Unconfined: true,
			Setup:      setup,
			Resources:  model.Resources{TimeoutSeconds: timeoutSec},
			Sandbox: runtime.Sandbox{
				Workspace: dir.Work(),
				Home:      dir.Home(),
				Inbox:     dir.Inbox(),
				Argv:      []string{"/bin/sh", "-c", "exit 0"},
			},
		}
		if err := spool.WriteJSON(dir.Job(), job); err != nil {
			t.Fatal(err)
		}
		// Simulate deterministic clock advancing 40s during setup so we prove
		// deadline.json anchors to r.res.Started, NOT r.jobStarted!
		base := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
		calls := 0
		lim := defaultLimits
		lim.progressEvery = time.Hour
		lim.now = func() time.Time {
			calls++
			if calls == 1 {
				return base // r.res.Started
			}
			return base.Add(40 * time.Second)
		}
		if code := supervise(context.Background(), dir, lim); code != 0 {
			t.Fatalf("supervise exit = %d, want 0", code)
		}
		var res spool.Result
		if err := spool.ReadJSON(dir.Result(), &res); err != nil {
			t.Fatal(err)
		}
		return dir, res
	}

	// 1. Agent with timeout=119s -> no deadline.json written.
	dir119, _ := runWithTimeout(t, model.KindAgent, 119, "")
	if _, err := os.Stat(dir119.Deadline()); !os.IsNotExist(err) {
		t.Fatalf("timeout=119s unexpectedly wrote deadline.json: err=%v", err)
	}

	// 2. Check task with timeout=600s -> no deadline.json written.
	dirChk, _ := runWithTimeout(t, model.KindCheck, 600, "")
	if _, err := os.Stat(dirChk.Deadline()); !os.IsNotExist(err) {
		t.Fatalf("KindCheck unexpectedly wrote deadline.json: err=%v", err)
	}

	// 3. Agent with timeout=900s + setup -> deadline.json anchored to unit start (r.res.Started),
	//    so setup duration is deducted from remaining time.
	dir900, res := runWithTimeout(t, model.KindAgent, 900, "true")
	var dl spool.Deadline
	if err := spool.ReadJSON(dir900.Deadline(), &dl); err != nil {
		t.Fatalf("expected deadline.json for timeout=900s: %v", err)
	}
	if !dl.StartedAt.Equal(res.Started.UTC()) {
		t.Fatalf("StartedAt = %v, want unit start %v", dl.StartedAt, res.Started.UTC())
	}
	wantHard := res.Started.UTC().Add(900 * time.Second)
	wantWarn := wantHard.Add(-135 * time.Second)
	if !dl.HardDeadline.Equal(wantHard) || !dl.WarnAt.Equal(wantWarn) || dl.WarnLeadSeconds != 135 {
		t.Fatalf("unexpected deadline: %+v (want hard=%v warn=%v)", dl, wantHard, wantWarn)
	}
}
