package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/node/spool"
)

// clearedFile, in the node's directory, holds when the object store was
// last emptied.
const clearedFile = "objects-cleared"

// clearObjects empties the node's own object store (repo.Store.Clear) when
// no attempt is held and clearEvery has passed since the last time, or none
// is recorded. Every attempt adds packs and keep refs to that store, and
// it is only a cache: whatever an attempt needs is fetched from the server
// again. A node inside the server shares the server's store, which the
// server's retention looks after. It runs on the poll loop, so no
// assignment is taken while it works.
func (n *Node) clearObjects(ctx context.Context) {
	if n.o.Objects != nil {
		return
	}
	n.mu.Lock()
	idle := len(n.attempts) == 0
	n.mu.Unlock()
	stamp := filepath.Join(n.o.Dir, clearedFile)
	if !idle || !clearDue(stamp) {
		return
	}
	// Noted first: a store that cannot be cleared is tried again tomorrow,
	// not on every poll.
	if err := spool.WriteFile(stamp, []byte(time.Now().UTC().Format(time.RFC3339)+"\n")); err != nil {
		n.log.Warn("recording the object store cleanup", "err", err)
		return
	}
	if err := n.objects.Clear(ctx); err != nil {
		if ctx.Err() == nil {
			n.log.Warn("clearing the object store", "err", err)
		}
		return
	}
	n.log.Info("cleared the object store")
}

func clearDue(stamp string) bool {
	b, err := os.ReadFile(stamp)
	if err != nil {
		return true
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil {
		return true
	}
	since := time.Since(t)
	return since < 0 || since >= clearEvery
}
