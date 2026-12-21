package server

import "github.com/vitarb/swarm/internal/model"

// Store is the part of internal/store the engine uses. The engine is its only
// writer and calls it with the engine lock held.
type Store interface {
	Runs() ([]model.RunID, error)
	// Append persists e, whose Seq must be the run's last seq + 1. A reused
	// e.Key returns the earlier seq with dup set and stores nothing.
	Append(run model.RunID, e model.Event) (seq uint64, dup bool, err error)
	// AppendBatch persists the events in one atomic step: if any fails its
	// check, none is stored. It returns the seq and dup flag of every event,
	// in order; an empty batch stores nothing. A reused key, from within the
	// batch or an earlier one, is reported dup with the earlier seq and
	// consumes no seq.
	AppendBatch(run model.RunID, events []model.Event) (seqs []uint64, dups []bool, err error)
	Events(run model.RunID, after uint64) ([]model.Event, error)
	// Delete removes a run and its events; retention prunes with it.
	Delete(run model.RunID) error
	// Nodes returns the durable records of registered nodes, as the engine
	// saved them at registration and drain. It folds them back at startup.
	Nodes() (map[model.NodeID][]byte, error)
	// SaveNode and DeleteNode persist and remove one node's record.
	SaveNode(id model.NodeID, data []byte) error
	DeleteNode(id model.NodeID) error
	// Leases, SaveLease, and DeleteLease persist fleet-wide reservations.
	Leases() (map[string][]byte, error)
	SaveLease(id string, data []byte) error
	DeleteLease(id string) error
	// Placements, SavePlacement, and DeletePlacement persist committed placement
	// evidence records keyed by attempt id (pruned along with their runs).
	Placements() (map[string][]byte, error)
	SavePlacement(id string, data []byte) error
	DeletePlacement(id string) error
	// AlertAcks, SaveAlertAck, and DeleteAlertAck persist acknowledged insight alerts.
	AlertAcks() (map[string][]byte, error)
	SaveAlertAck(id string, data []byte) error
	DeleteAlertAck(id string) error
}
