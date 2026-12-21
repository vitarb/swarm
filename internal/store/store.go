// Package store is the durable home of every run's event log. It knows
// nothing of what events mean: the server folds them and decides what to
// append; the store keeps them in order, dedupes idempotency keys and survives
// a crash.
package store

import (
	"errors"
	"fmt"

	"github.com/vitarb/swarm/internal/model"
)

// Store holds one append-only event log per run.
type Store interface {
	// Runs lists every run, sorted.
	Runs() ([]model.RunID, error)
	// Append writes e as the next event of the run. e.Seq must be last+1
	// (1 creates the run). If e.Key is non-empty and was already used in this
	// run, nothing is written and the earlier event's seq is returned with
	// dup=true.
	Append(run model.RunID, e model.Event) (seq uint64, dup bool, err error)
	// AppendBatch writes the events as the next events of the run, all in
	// one atomic step: if any event fails its check, nothing is written.
	// It returns the seq and dup flag of every event, in order; an empty
	// batch returns nil, nil, nil. A key reused within the batch or in an
	// earlier transaction is reported dup with the earlier seq, and its seq
	// is not consumed: the non-duplicate events must carry gapless seqs as
	// if the duplicates were not there.
	AppendBatch(run model.RunID, events []model.Event) (seqs []uint64, dups []bool, err error)
	// Events returns the run's events with seq > after, in order.
	Events(run model.RunID, after uint64) ([]model.Event, error)
	// Delete removes the whole run. The store's reserved name is not a run:
	// deleting it reports ErrNotFound.
	Delete(run model.RunID) error
	// Nodes returns the durable node records by node id, with copies of the
	// stored bytes. The server writes them at registration and drain and
	// folds them back at startup.
	Nodes() (map[model.NodeID][]byte, error)
	// SaveNode stores data as the record of the node, replacing any earlier
	// one.
	SaveNode(id model.NodeID, data []byte) error
	// DeleteNode removes the node's record. It is not an error to delete a
	// node that was never stored.
	DeleteNode(id model.NodeID) error
	// Leases returns durable fleet reservation records by lease id, with copies
	// of the stored bytes.
	Leases() (map[string][]byte, error)
	// SaveLease persists one lease record, replacing any earlier one.
	SaveLease(id string, data []byte) error
	// DeleteLease removes one lease record. Deleting a missing id is a no-op.
	DeleteLease(id string) error
	// Placements returns durable committed placement records by attempt id,
	// with copies of the stored bytes.
	Placements() (map[string][]byte, error)
	// SavePlacement persists one committed placement record.
	SavePlacement(id string, data []byte) error
	// DeletePlacement removes one placement record. Deleting a missing id is a no-op.
	DeletePlacement(id string) error
	// AlertAcks returns durable alert acknowledgement records by alert id.
	AlertAcks() (map[string][]byte, error)
	// SaveAlertAck persists one alert acknowledgement record.
	SaveAlertAck(id string, data []byte) error
	// DeleteAlertAck removes one alert acknowledgement record.
	DeleteAlertAck(id string) error
	// Compact reclaims file space freed by deletes.
	Compact() error
	Close() error
}

var (
	// ErrNotFound: the run does not exist.
	ErrNotFound = errors.New("store: run not found")
	// ErrClosed: the store was closed.
	ErrClosed = errors.New("store: closed")
)

// checkAppend holds the rules both implementations share for an append that
// is not a duplicate. last is the run's last seq, 0 if the run does not exist.
func checkAppend(run model.RunID, e model.Event, last uint64) error {
	if run == "" {
		return fmt.Errorf("%w: empty run id", model.ErrInvalid)
	}
	if isMetaBucket([]byte(run)) {
		return fmt.Errorf("%w: %q is reserved by the store", model.ErrInvalid, run)
	}
	if last == 0 && e.Seq > 1 {
		return fmt.Errorf("%w: run %s", ErrNotFound, run)
	}
	if e.Seq != last+1 {
		return fmt.Errorf("%w: run %s: seq %d, want %d", model.ErrSeq, run, e.Seq, last+1)
	}
	return nil
}
