package node

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

func TestCaptureUsesClampedJobTimeoutForTimeoutVerdict(t *testing.T) {
	dir := spool.Dir(t.TempDir())
	if err := dir.Create(); err != nil {
		t.Fatal(err)
	}
	// Task requested 1800s, but login expiry clamped job.json to 420s.
	if err := spool.WriteJSON(dir.Job(), spool.Job{
		Attempt:   "a1",
		Kind:      model.KindAgent,
		Resources: model.Resources{TimeoutSeconds: 420},
	}); err != nil {
		t.Fatal(err)
	}
	if err := spool.WriteJSON(dir.Final(), spool.Final{
		ServiceResult: "timeout",
	}); err != nil {
		t.Fatal(err)
	}
	a := &attempt{
		n:   &Node{kicks: make(chan struct{}, 1)},
		log: slog.Default(),
		id:  "a1",
		dir: dir,
		asg: api.Assignment{
			Task: model.TaskSpec{
				ID:        "t1",
				Kind:      model.KindAgent,
				ReadOnly:  true,
				Resources: model.Resources{TimeoutSeconds: 1800},
			},
		},
	}
	a.ship = &shipper{a: a}
	fin, ok := a.capture(context.Background())
	if !ok {
		t.Fatal("capture returned ok=false")
	}
	if fin.Outcome != model.OutcomeTimedOut || fin.Error == nil {
		t.Fatalf("outcome=%s err=%+v, want timed_out", fin.Outcome, fin.Error)
	}
	if !strings.Contains(fin.Error.Message, "7 min") || strings.Contains(fin.Error.Message, "30 min") {
		t.Fatalf("timeout message = %q, want clamped 7 min (420s), not 30 min (1800s)", fin.Error.Message)
	}
}
