package node

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
)

// An assignment the node cannot take must make the poll loop back off: the
// server offers it again at once, and without the error the node would spin.
func TestObeyReportsAnAssignmentNotTaken(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n := &Node{
		root: filepath.Join(blocker, "attempts"), // under a regular file: nothing can be created
		ctx:  context.Background(), log: slog.New(slog.DiscardHandler),
		kicks: make(chan struct{}, 1), attempts: map[model.AttemptID]*attempt{},
	}
	err := n.obey(&api.PollResponse{Assignments: []api.Assignment{{Attempt: "r1-1"}}})
	if !errors.Is(err, errNotTaken) {
		t.Fatalf("obey = %v, want errNotTaken", err)
	}
	if len(n.attempts) != 0 {
		t.Errorf("the attempt is held: %v", n.attempts)
	}
	if err := n.obey(&api.PollResponse{}); err != nil {
		t.Errorf("an empty answer: %v", err)
	}
}

// A delivery the node cannot write must make the poll loop back off too: the
// server repeats an unconfirmed delivery at once.
func TestObeyReportsAnInboxNotWritten(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n := &Node{
		ctx: context.Background(), log: slog.New(slog.DiscardHandler),
		kicks: make(chan struct{}, 1), attempts: map[model.AttemptID]*attempt{},
	}
	// The inbox under a regular file: nothing can be written.
	a := &attempt{n: n, id: "r1-1", dir: spool.Dir(filepath.Join(blocker, "r1-1")), log: n.log}
	n.attempts[a.id] = a
	msgs := []model.Message{{Seq: 1}}
	if err := n.obey(&api.PollResponse{Deliveries: []api.Delivery{{Attempt: a.id, Messages: msgs}}}); err == nil {
		t.Fatal("obey = nil for a delivery that was not written")
	}
	if a.inbox != 0 {
		t.Errorf("inbox seq %d after a failed write", a.inbox)
	}
}

func TestErrThrottleDeduplicatesOfflinePollErrors(t *testing.T) {
	var th errThrottle
	t0 := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	e1 := errors.New("connection refused")
	if ok, sup := th.shouldLog(e1, t0); !ok || sup != 0 {
		t.Fatalf("first error: ok=%v sup=%d", ok, sup)
	}
	if ok, _ := th.shouldLog(e1, t0.Add(2*time.Second)); ok {
		t.Fatal("repeat error within window should be suppressed")
	}
	if ok, _ := th.shouldLog(e1, t0.Add(4*time.Second)); ok {
		t.Fatal("second repeat error within window should be suppressed")
	}
	// After the offlineLogEvery window, emit once with suppressed count.
	if ok, sup := th.shouldLog(e1, t0.Add(offlineLogEvery)); !ok || sup != 2 {
		t.Fatalf("periodic summary: ok=%v sup=%d want true, 2", ok, sup)
	}
	// A distinct error logs immediately.
	if ok, sup := th.shouldLog(errors.New("i/o timeout"), t0.Add(offlineLogEvery+time.Second)); !ok || sup != 0 {
		t.Fatalf("new error: ok=%v sup=%d", ok, sup)
	}
	// Recovery returns suppressed count and clears state.
	th.shouldLog(errors.New("i/o timeout"), t0.Add(offlineLogEvery+2*time.Second))
	if sup := th.reset(); sup != 1 {
		t.Fatalf("reset suppressed=%d want 1", sup)
	}
	if ok, _ := th.shouldLog(e1, t0.Add(offlineLogEvery+3*time.Second)); !ok {
		t.Fatal("first error after reset should log")
	}
}
