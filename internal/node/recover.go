package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/node/spool"
	"github.com/vitarb/swarm/internal/runtime"
)

// recover picks up every attempt a previous agent left (invariant 8): an
// attempt not launched yet is materialized again from scratch, one whose
// unit still runs is re-attached, one whose unit is gone is captured, and
// one already finished is reported. Units of this node with no directory
// are stopped; directories with no readable assignment are removed.
func (n *Node) recover(ctx context.Context) error {
	active, err := n.rt.Active(ctx, runtime.UnitPrefix(n.tag))
	if err != nil {
		return fmt.Errorf("node: listing this node's units: %w", err)
	}
	entries, err := os.ReadDir(n.root)
	if err != nil {
		return err
	}
	owned := map[string]bool{}
	var resumed []*attempt
	for _, e := range entries {
		dir := spool.Dir(filepath.Join(n.root, e.Name()))
		var as api.Assignment
		if err := spool.ReadJSON(dir.Assignment(), &as); err != nil || string(as.Attempt) != e.Name() || !model.ValidName(e.Name()) {
			n.log.Warn("removing an attempt directory without a readable assignment", "dir", dir, "err", err)
			removeAll(string(dir))
			continue
		}
		a := n.newAttempt(as)
		if err := spool.ReadJSON(dir.State(), &a.st); err != nil && !errors.Is(err, fs.ErrNotExist) {
			a.log.Warn("unreadable state; starting the attempt over", "err", err)
			a.st = attemptState{Stage: api.StageAccepted}
		}
		a.inbox = recoverInbox(dir.Inbox())
		a.ship.resume = true
		running := slices.Contains(active, a.unit)
		if a.st.Launched.IsZero() && a.st.finished() == nil {
			switch {
			case (running || exists(dir.Final())) && a.st.Start != "" && exists(dir.Job()):
				// Launched just before the last agent stopped, without a note.
				a.markLaunched()
			case running:
				// A unit for a workspace that is about to be rebuilt.
				n.stopUnit(a.unit)
			}
		}
		owned[a.unit] = true
		resumed = append(resumed, a)
	}
	for _, u := range active {
		if !owned[u] {
			n.log.Info("stopping an orphan unit", "unit", u)
			n.goDo(func() { n.stopUnit(u) })
		}
	}
	n.mu.Lock()
	for _, a := range resumed {
		n.attempts[a.id] = a
	}
	n.mu.Unlock()
	for _, a := range resumed {
		a.log.Info("resuming", "stage", a.st.Stage, "launched", !a.st.Launched.IsZero())
		n.goDo(a.run)
	}
	n.pruneRunBuildCaches()
	return nil
}
