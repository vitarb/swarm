package store

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/vitarb/swarm/internal/model"
)

// Layout: one top-level bucket per run, named by the run id, holding two
// nested buckets. Bucket names sort bytewise, so Runs comes out sorted. The
// bucketNodes bucket holds the durable node records, one entry per node.
var (
	bucketEvents = []byte("events") // 8-byte big-endian seq → JSON event
	bucketKeys   = []byte("keys")   // idempotency key → 8-byte big-endian seq

	bucketFormat     = []byte("_format")
	keyVersion       = []byte("version")
	bucketNodes      = []byte("_nodes")
	bucketLeases     = []byte("_leases")
	bucketPlacements = []byte("_placements")
	bucketAlertAcks  = []byte("_alert_acks")
)

func isMetaBucket(name []byte) bool {
	return bytes.Equal(name, bucketFormat) || bytes.Equal(name, bucketNodes) ||
		bytes.Equal(name, bucketLeases) || bytes.Equal(name, bucketPlacements) || bytes.Equal(name, bucketAlertAcks)
}

const (
	// Bump for incompatible layout or event semantics, independently of the node protocol.
	formatVersion = "1"
	fileMode      = 0o600
	// lockTimeout turns a second process opening the same file into an error
	// instead of a hang on bbolt's file lock.
	lockTimeout = 2 * time.Second
	// compactTxSize bounds how much one transaction of a compaction copies.
	compactTxSize = 64 << 20
)

// Bolt is the bbolt-backed Store. Every Append is its own fsynced transaction.
type Bolt struct {
	path string
	// mu guards db: Compact swaps the file underneath, so it takes the write
	// side; every other call takes the read side and leaves concurrency
	// control to bbolt.
	mu sync.RWMutex
	db *bolt.DB // nil once closed
}

// Open opens or creates the store at path.
func Open(path string) (*Bolt, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	return &Bolt{path: path, db: db}, nil
}

func openDB(path string) (*bolt.DB, error) {
	db, err := bolt.Open(path, fileMode, &bolt.Options{Timeout: lockTimeout})
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err := ensureFormat(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	return db, nil
}

// Only an empty database can be initialized. An interruption before the
// marker commits leaves it empty, so a restart can safely retry.
func ensureFormat(db *bolt.DB) error {
	var empty bool
	err := db.View(func(tx *bolt.Tx) error {
		if first, _ := tx.Cursor().First(); first == nil {
			empty = true
			return nil
		}
		var found string
		if b := tx.Bucket(bucketFormat); b != nil {
			found = string(b.Get(keyVersion))
		}
		if found == formatVersion {
			return nil
		}
		if found == "" {
			found = "unversioned"
		} else {
			found = fmt.Sprintf("%q", found)
		}
		return fmt.Errorf("unsupported event store format %s (expected %s). Use the matching binary or set SWARM_STATE_DIR to a fresh directory", found, formatVersion)
	})
	if err != nil || !empty {
		return err
	}
	return db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucket(bucketFormat)
		if err != nil {
			return err
		}
		return b.Put(keyVersion, []byte(formatVersion))
	})
}

func seqKey(seq uint64) []byte { return binary.BigEndian.AppendUint64(nil, seq) }

// view and update run fn against the current file, or fail if closed.
func (s *Bolt) view(fn func(*bolt.Tx) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrClosed
	}
	return s.db.View(fn)
}

func (s *Bolt) update(fn func(*bolt.Tx) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return ErrClosed
	}
	return s.db.Update(fn)
}

func (s *Bolt) Runs() ([]model.RunID, error) {
	var ids []model.RunID
	err := s.view(func(tx *bolt.Tx) error {
		return tx.ForEach(func(name []byte, _ *bolt.Bucket) error {
			if !isMetaBucket(name) {
				ids = append(ids, model.RunID(name))
			}
			return nil
		})
	})
	return ids, err
}

// Append writes e as the next event of the run. It is AppendBatch of one
// event: the batch is the one write implementation.
func (s *Bolt) Append(run model.RunID, e model.Event) (uint64, bool, error) {
	seqs, dups, err := s.AppendBatch(run, []model.Event{e})
	if err != nil {
		return 0, false, err
	}
	return seqs[0], dups[0], nil
}

func (s *Bolt) AppendBatch(run model.RunID, events []model.Event) ([]uint64, []bool, error) {
	if len(events) == 0 {
		return nil, nil, nil
	}
	if isMetaBucket([]byte(run)) {
		return nil, nil, checkAppend(run, model.Event{}, 0) // never touch reserved metadata buckets
	}
	// Encode outside the transaction: bbolt allows one writer at a time.
	data := make([][]byte, len(events))
	for i, e := range events {
		b, err := json.Marshal(e)
		if err != nil {
			return nil, nil, fmt.Errorf("store: encode event: %w", err)
		}
		data[i] = b
	}
	seqs := make([]uint64, len(events))
	dups := make([]bool, len(events))
	err := s.update(func(tx *bolt.Tx) error {
		var (
			last    uint64
			rb      = tx.Bucket([]byte(run))
			keys    *bolt.Bucket
			eventsB *bolt.Bucket
		)
		if rb != nil {
			keys, eventsB = rb.Bucket(bucketKeys), rb.Bucket(bucketEvents)
			if keys == nil || eventsB == nil {
				return fmt.Errorf("store: run %s missing events or keys bucket", run)
			}
			if k, _ := eventsB.Cursor().Last(); k != nil {
				if len(k) != 8 {
					return fmt.Errorf("store: run %s invalid sequence key length %d", run, len(k))
				}
				last = binary.BigEndian.Uint64(k)
			}
		}
		for i, e := range events {
			// A key already in this run, however it got there: an earlier
			// transaction or an earlier event of this batch. Keys put below
			// are visible to the Gets above within the transaction.
			if e.Key != "" && keys != nil {
				if v := keys.Get([]byte(e.Key)); v != nil {
					if len(v) != 8 {
						return fmt.Errorf("store: run %s invalid key index length %d", run, len(v))
					}
					seqs[i], dups[i] = binary.BigEndian.Uint64(v), true
					continue
				}
			}
			if err := checkAppend(run, e, last); err != nil {
				return err // rolls the whole batch back
			}
			if rb == nil {
				var err error
				if rb, err = tx.CreateBucket([]byte(run)); err != nil {
					return err
				}
				if keys, err = rb.CreateBucket(bucketKeys); err != nil {
					return err
				}
				if eventsB, err = rb.CreateBucket(bucketEvents); err != nil {
					return err
				}
			}
			k := seqKey(e.Seq)
			if err := eventsB.Put(k, data[i]); err != nil {
				return err
			}
			if e.Key != "" {
				if err := keys.Put([]byte(e.Key), k); err != nil {
					return err
				}
			}
			seqs[i], last = e.Seq, e.Seq
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return seqs, dups, nil
}

func (s *Bolt) Events(run model.RunID, after uint64) ([]model.Event, error) {
	var out []model.Event
	err := s.view(func(tx *bolt.Tx) error {
		rb := tx.Bucket([]byte(run))
		if isMetaBucket([]byte(run)) || rb == nil {
			return fmt.Errorf("%w: %s", ErrNotFound, run)
		}
		eventsB := rb.Bucket(bucketEvents)
		if eventsB == nil {
			return fmt.Errorf("store: run %s missing events bucket", run)
		}
		c := eventsB.Cursor()
		for k, v := c.Seek(seqKey(after + 1)); k != nil; k, v = c.Next() {
			if len(k) != 8 {
				return fmt.Errorf("store: run %s invalid sequence key length %d", run, len(k))
			}
			var e model.Event
			if err := json.Unmarshal(v, &e); err != nil {
				return fmt.Errorf("store: run %s seq %d: %w", run, binary.BigEndian.Uint64(k), err)
			}
			out = append(out, e)
		}
		if after == 0 && len(out) == 0 {
			return fmt.Errorf("store: run %s has empty event log", run)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Bolt) Delete(run model.RunID) error {
	if isMetaBucket([]byte(run)) {
		return fmt.Errorf("%w: %s", ErrNotFound, run)
	}
	return s.update(func(tx *bolt.Tx) error {
		err := tx.DeleteBucket([]byte(run))
		if errors.Is(err, bolt.ErrBucketNotFound) {
			return fmt.Errorf("%w: %s", ErrNotFound, run)
		}
		return err
	})
}

// Compact copies the live data into a fresh file and renames it over the old
// one. bbolt never shrinks a file by itself: pages freed by Delete are only
// reused. Calls made meanwhile wait for it to finish.
func (s *Bolt) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return ErrClosed
	}
	tmp := s.path + ".compact"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: compact: %w", err)
	}
	if err := copyCompacted(tmp, s.db); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("store: compact: %w", err)
	}
	if err := s.db.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("store: compact: %w", err)
	}
	s.db = nil
	renameErr := os.Rename(tmp, s.path)
	if renameErr == nil {
		renameErr = syncDir(filepath.Dir(s.path))
	} else {
		os.Remove(tmp)
	}
	// Reopen whichever file is now in place, so a failed rename leaves the
	// store working on the old one.
	db, err := openDB(s.path)
	if err != nil {
		return fmt.Errorf("store: compact: reopen: %w", err)
	}
	s.db = db
	if renameErr != nil {
		return fmt.Errorf("store: compact: %w", renameErr)
	}
	return nil
}

// copyCompacted writes a compacted copy of src to a new file at path and
// syncs it before returning.
func copyCompacted(path string, src *bolt.DB) error {
	// The copy is fsynced once at the end rather than per transaction; until
	// the rename it is only a scratch file.
	dst, err := bolt.Open(path, fileMode, &bolt.Options{Timeout: lockTimeout, NoSync: true})
	if err != nil {
		return err
	}
	if err := bolt.Compact(dst, src, compactTxSize); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Sync(); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

// syncDir makes a rename in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *Bolt) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

func (s *Bolt) Nodes() (map[model.NodeID][]byte, error) {
	out := map[model.NodeID][]byte{}
	err := s.view(func(tx *bolt.Tx) error {
		nb := tx.Bucket(bucketNodes)
		if nb == nil {
			return nil
		}
		return nb.ForEach(func(k, v []byte) error {
			out[model.NodeID(k)] = bytes.Clone(v)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Bolt) SaveNode(id model.NodeID, data []byte) error {
	return s.update(func(tx *bolt.Tx) error {
		nb, err := tx.CreateBucketIfNotExists(bucketNodes)
		if err != nil {
			return err
		}
		return nb.Put([]byte(id), data)
	})
}

func (s *Bolt) DeleteNode(id model.NodeID) error {
	return s.update(func(tx *bolt.Tx) error {
		nb := tx.Bucket(bucketNodes)
		if nb == nil {
			return nil
		}
		return nb.Delete([]byte(id))
	})
}

func (s *Bolt) Leases() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := s.view(func(tx *bolt.Tx) error {
		lb := tx.Bucket(bucketLeases)
		if lb == nil {
			return nil
		}
		return lb.ForEach(func(k, v []byte) error {
			out[string(k)] = bytes.Clone(v)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Bolt) SaveLease(id string, data []byte) error {
	return s.update(func(tx *bolt.Tx) error {
		lb, err := tx.CreateBucketIfNotExists(bucketLeases)
		if err != nil {
			return err
		}
		return lb.Put([]byte(id), data)
	})
}

func (s *Bolt) DeleteLease(id string) error {
	return s.update(func(tx *bolt.Tx) error {
		lb := tx.Bucket(bucketLeases)
		if lb == nil {
			return nil
		}
		return lb.Delete([]byte(id))
	})
}

func (s *Bolt) Placements() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := s.view(func(tx *bolt.Tx) error {
		pb := tx.Bucket(bucketPlacements)
		if pb == nil {
			return nil
		}
		return pb.ForEach(func(k, v []byte) error {
			out[string(k)] = bytes.Clone(v)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Bolt) SavePlacement(id string, data []byte) error {
	return s.update(func(tx *bolt.Tx) error {
		pb, err := tx.CreateBucketIfNotExists(bucketPlacements)
		if err != nil {
			return err
		}
		return pb.Put([]byte(id), data)
	})
}

func (s *Bolt) DeletePlacement(id string) error {
	return s.update(func(tx *bolt.Tx) error {
		pb := tx.Bucket(bucketPlacements)
		if pb == nil {
			return nil
		}
		return pb.Delete([]byte(id))
	})
}

func (s *Bolt) AlertAcks() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := s.view(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAlertAcks)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			out[string(k)] = bytes.Clone(v)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Bolt) SaveAlertAck(id string, data []byte) error {
	return s.update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketAlertAcks)
		if err != nil {
			return err
		}
		return b.Put([]byte(id), data)
	})
}

func (s *Bolt) DeleteAlertAck(id string) error {
	return s.update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAlertAcks)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(id))
	})
}
