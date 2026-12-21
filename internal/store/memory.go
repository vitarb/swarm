package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/vitarb/swarm/internal/model"
)

// Memory is the in-memory twin of the bbolt store, for tests. It keeps events
// as JSON, like the file does, so a test sees the same round trip and no
// caller can alias stored state.
type Memory struct {
	mu         sync.Mutex
	runs       map[model.RunID]*memRun
	nodes      map[model.NodeID][]byte
	leases     map[string][]byte
	placements map[string][]byte
	alertAcks  map[string][]byte
	closed     bool
}

type memRun struct {
	events [][]byte          // events[i] has seq i+1
	keys   map[string]uint64 // idempotency key → seq
}

func NewMemory() *Memory {
	return &Memory{
		runs:       map[model.RunID]*memRun{},
		nodes:      map[model.NodeID][]byte{},
		leases:     map[string][]byte{},
		placements: map[string][]byte{},
		alertAcks:  map[string][]byte{},
	}
}

func (m *Memory) Runs() ([]model.RunID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	ids := make([]model.RunID, 0, len(m.runs))
	for id := range m.runs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// Append writes e as the next event of the run. It is AppendBatch of one
// event: the batch is the one write implementation.
func (m *Memory) Append(run model.RunID, e model.Event) (uint64, bool, error) {
	seqs, dups, err := m.AppendBatch(run, []model.Event{e})
	if err != nil {
		return 0, false, err
	}
	return seqs[0], dups[0], nil
}

func (m *Memory) AppendBatch(run model.RunID, events []model.Event) ([]uint64, []bool, error) {
	if len(events) == 0 {
		return nil, nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, ErrClosed
	}
	r := m.runs[run]
	var last uint64
	if r != nil {
		last = uint64(len(r.events))
	}
	// Plan the whole batch first, so a rejected event leaves nothing behind.
	var (
		seqs    = make([]uint64, len(events))
		dups    = make([]bool, len(events))
		data    [][]byte              // the events to write, duplicates left out
		newKeys = map[string]uint64{} // keys the written events carry
	)
	for i, e := range events {
		if e.Key != "" {
			if seq, ok := newKeys[e.Key]; ok {
				seqs[i], dups[i] = seq, true
				continue
			}
			if r != nil {
				if seq, ok := r.keys[e.Key]; ok {
					seqs[i], dups[i] = seq, true
					continue
				}
			}
		}
		if err := checkAppend(run, e, last); err != nil {
			return nil, nil, err
		}
		b, err := json.Marshal(e)
		if err != nil {
			return nil, nil, fmt.Errorf("store: encode event: %w", err)
		}
		data = append(data, b)
		seqs[i], last = e.Seq, e.Seq
		if e.Key != "" {
			newKeys[e.Key] = e.Seq
		}
	}
	if r == nil {
		r = &memRun{keys: map[string]uint64{}}
		m.runs[run] = r
	}
	r.events = append(r.events, data...)
	maps.Copy(r.keys, newKeys)
	return seqs, dups, nil
}

func (m *Memory) Events(run model.RunID, after uint64) ([]model.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	r := m.runs[run]
	if r == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, run)
	}
	var out []model.Event
	for i := after; i < uint64(len(r.events)); i++ {
		var e model.Event
		if err := json.Unmarshal(r.events[i], &e); err != nil {
			return nil, fmt.Errorf("store: run %s seq %d: %w", run, i+1, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *Memory) Delete(run model.RunID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.runs[run] == nil {
		return fmt.Errorf("%w: %s", ErrNotFound, run)
	}
	delete(m.runs, run)
	return nil
}

// Compact has nothing to reclaim in memory.
func (m *Memory) Compact() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	return nil
}

func (m *Memory) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *Memory) Nodes() (map[model.NodeID][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	out := make(map[model.NodeID][]byte, len(m.nodes))
	for id, data := range m.nodes {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (m *Memory) SaveNode(id model.NodeID, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	m.nodes[id] = bytes.Clone(data)
	return nil
}

func (m *Memory) DeleteNode(id model.NodeID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	delete(m.nodes, id)
	return nil
}

func (m *Memory) Leases() (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	out := make(map[string][]byte, len(m.leases))
	for id, data := range m.leases {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (m *Memory) SaveLease(id string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	m.leases[id] = bytes.Clone(data)
	return nil
}

func (m *Memory) DeleteLease(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	delete(m.leases, id)
	return nil
}

func (m *Memory) Placements() (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	out := make(map[string][]byte, len(m.placements))
	for id, data := range m.placements {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (m *Memory) SavePlacement(id string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	m.placements[id] = bytes.Clone(data)
	return nil
}

func (m *Memory) DeletePlacement(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	delete(m.placements, id)
	return nil
}

func (m *Memory) AlertAcks() (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	out := make(map[string][]byte, len(m.alertAcks))
	for id, data := range m.alertAcks {
		out[id] = bytes.Clone(data)
	}
	return out, nil
}

func (m *Memory) SaveAlertAck(id string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	m.alertAcks[id] = bytes.Clone(data)
	return nil
}

func (m *Memory) DeleteAlertAck(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	delete(m.alertAcks, id)
	return nil
}
