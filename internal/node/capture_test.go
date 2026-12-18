package node

import (
	"log/slog"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

func TestCaptureRecoversPartialUsageFromProgressWhenResultMissing(t *testing.T) {
	dir := spool.Dir(t.TempDir())
	if err := dir.Create(); err != nil {
		t.Fatal(err)
	}
	in, out, cache := int64(420), int64(80), int64(1500)
	prog := spool.Progress{
		Progress: api.Progress{
			Turns: 4, ToolCalls: 11, ToolErrors: 2,
			CPUSeconds: 12.5, PeakMemoryMiB: 320,
			Usage: model.Usage{InputTokens: &in, OutputTokens: &out, CacheReadTokens: &cache},
		},
		Output: time.Now(),
	}
	if err := spool.WriteJSON(dir.Progress(), prog); err != nil {
		t.Fatal(err)
	}
	// Simulate an OOM kill where systemd wrote final.json but the supervisor died before result.json.
	if err := spool.WriteJSON(dir.Final(), spool.Final{ServiceResult: "oom-kill", OOM: true, PeakMemoryMiB: 512}); err != nil {
		t.Fatal(err)
	}
	a := &attempt{
		n:   &Node{kicks: make(chan struct{}, 1)},
		dir: dir,
		log: slog.New(slog.DiscardHandler),
		asg: api.Assignment{Task: model.TaskSpec{Kind: model.KindAgent, ReadOnly: true, Resources: model.Resources{MemoryMiB: 512}}},
		st:  attemptState{Launched: time.Now().Add(-5 * time.Second)},
	}
	a.ship = &shipper{a: a, off: map[string]int64{}, known: map[string]bool{}}
	got, ok := a.capture(t.Context())
	if !ok {
		t.Fatal("capture returned ok=false")
	}
	if got.Outcome != model.OutcomeOOM {
		t.Fatalf("outcome = %s, want oom", got.Outcome)
	}
	if !got.Usage.Partial || got.Usage.InputTokens == nil || *got.Usage.InputTokens != 420 ||
		got.Usage.OutputTokens == nil || *got.Usage.OutputTokens != 80 ||
		got.Usage.CacheReadTokens == nil || *got.Usage.CacheReadTokens != 1500 {
		t.Fatalf("recovered usage = %+v", got.Usage)
	}
	if !got.Metrics.Partial || got.Metrics.Turns != 4 || got.Metrics.ToolCalls != 11 || got.Metrics.ToolErrors != 2 ||
		got.Metrics.PeakMemoryMiB != 512 || got.Metrics.CPUSeconds != 12.5 {
		t.Fatalf("recovered metrics = %+v", got.Metrics)
	}
}

func TestCaptureMarksMetricsPartialWhenCPUAndMemoryRecoveredFromProgressAlone(t *testing.T) {
	dir := spool.Dir(t.TempDir())
	if err := dir.Create(); err != nil {
		t.Fatal(err)
	}
	// Killed attempt: supervisor died before result.json, systemd wrote
	// final.json but its cgroup figures are missing, so CPU and memory can
	// only come from progress telemetry.
	prog := spool.Progress{
		Progress: api.Progress{CPUSeconds: 3.25, PeakMemoryMiB: 128},
		Output:   time.Now(),
	}
	if err := spool.WriteJSON(dir.Progress(), prog); err != nil {
		t.Fatal(err)
	}
	if err := spool.WriteJSON(dir.Final(), spool.Final{ServiceResult: "oom-kill", OOM: true}); err != nil {
		t.Fatal(err)
	}
	a := &attempt{
		n:   &Node{kicks: make(chan struct{}, 1)},
		dir: dir,
		log: slog.New(slog.DiscardHandler),
		asg: api.Assignment{Task: model.TaskSpec{Kind: model.KindAgent, ReadOnly: true, Resources: model.Resources{MemoryMiB: 512}}},
		st:  attemptState{Launched: time.Now().Add(-5 * time.Second)},
	}
	a.ship = &shipper{a: a, off: map[string]int64{}, known: map[string]bool{}}
	got, ok := a.capture(t.Context())
	if !ok {
		t.Fatal("capture returned ok=false")
	}
	if got.Metrics.CPUSeconds != 3.25 || got.Metrics.PeakMemoryMiB != 128 {
		t.Fatalf("recovered metrics = %+v", got.Metrics)
	}
	if !got.Metrics.Partial {
		t.Fatalf("metrics recovered from progress alone must be partial, got %+v", got.Metrics)
	}
}
