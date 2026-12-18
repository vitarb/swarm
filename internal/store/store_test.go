package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// ev is a small valid event. The store never looks inside the body.
func ev(seq uint64, key string) model.Event {
	return model.Event{Seq: seq, Time: t0.Add(time.Duration(seq) * time.Second), Actor: model.ActorLead, Key: key,
		Body: &model.MessagePosted{ID: fmt.Sprintf("m%d", seq), From: model.AddrLead, To: "t1",
			Recipients: []string{"t1"}, Kind: model.MsgNote, Body: "hello"}}
}

// implementations is every Store under the shared suite.
var implementations = map[string]func(t *testing.T) Store{
	"memory": func(t *testing.T) Store { return NewMemory() },
	"bolt": func(t *testing.T) Store {
		s, err := Open(filepath.Join(t.TempDir(), "swarm.db"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	},
}

func forEach(t *testing.T, test func(t *testing.T, s Store)) {
	for name, open := range implementations {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			t.Cleanup(func() { s.Close() })
			test(t, s)
		})
	}
}

func mustAppend(t *testing.T, s Store, run model.RunID, e model.Event) {
	t.Helper()
	seq, dup, err := s.Append(run, e)
	if err != nil || dup || seq != e.Seq {
		t.Fatalf("Append(%s, %d) = %d, %v, %v", run, e.Seq, seq, dup, err)
	}
}

func seqs(events []model.Event) []uint64 {
	var out []uint64
	for _, e := range events {
		out = append(out, e.Seq)
	}
	return out
}

func TestSequence(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if _, _, err := s.Append("r1", ev(2, "")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("seq 2 on a new run: %v, want ErrNotFound", err)
		}
		if _, _, err := s.Append("r1", ev(0, "")); !errors.Is(err, model.ErrSeq) {
			t.Fatalf("seq 0: %v, want ErrSeq", err)
		}
		mustAppend(t, s, "r1", ev(1, ""))
		mustAppend(t, s, "r1", ev(2, ""))
		for _, bad := range []uint64{1, 2, 4} {
			if _, _, err := s.Append("r1", ev(bad, "")); !errors.Is(err, model.ErrSeq) {
				t.Errorf("seq %d after 2: %v, want ErrSeq", bad, err)
			}
		}
		mustAppend(t, s, "r1", ev(3, ""))
		got, err := s.Events("r1", 0)
		if err != nil || !slices.Equal(seqs(got), []uint64{1, 2, 3}) {
			t.Fatalf("Events = %v, %v", seqs(got), err)
		}
		if _, _, err := s.Append("", ev(1, "")); err == nil {
			t.Error("empty run id accepted")
		}
	})
}

func TestKeyDedupe(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAppend(t, s, "r1", ev(1, ""))
		mustAppend(t, s, "r1", ev(2, "k"))
		mustAppend(t, s, "r1", ev(3, ""))
		// A retried write carries whatever seq the caller would assign now.
		seq, dup, err := s.Append("r1", ev(4, "k"))
		if err != nil || !dup || seq != 2 {
			t.Fatalf("duplicate key: %d, %v, %v; want 2, true, nil", seq, dup, err)
		}
		// Even a seq that would be rejected: the key is checked first.
		if seq, dup, err := s.Append("r1", ev(9, "k")); err != nil || !dup || seq != 2 {
			t.Fatalf("duplicate key, bad seq: %d, %v, %v", seq, dup, err)
		}
		mustAppend(t, s, "r1", ev(4, "k2"))
		// Keys are per run.
		mustAppend(t, s, "r2", ev(1, "k"))
		got, _ := s.Events("r1", 0)
		if !slices.Equal(seqs(got), []uint64{1, 2, 3, 4}) {
			t.Fatalf("Events = %v", seqs(got))
		}
		if got[1].Key != "k" {
			t.Errorf("key not kept: %q", got[1].Key)
		}
	})
}

func TestEventsAfter(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		for i := uint64(1); i <= 5; i++ {
			mustAppend(t, s, "r1", ev(i, ""))
		}
		for after, want := range map[uint64][]uint64{0: {1, 2, 3, 4, 5}, 3: {4, 5}, 5: nil, 9: nil} {
			got, err := s.Events("r1", after)
			if err != nil || !slices.Equal(seqs(got), want) {
				t.Errorf("Events(after %d) = %v, %v; want %v", after, seqs(got), err, want)
			}
		}
		// The round trip keeps every field.
		got, _ := s.Events("r1", 1)
		want := ev(2, "")
		body, ok := got[0].Body.(*model.MessagePosted)
		if !ok || !got[0].Time.Equal(want.Time) || got[0].Actor != want.Actor || body.ID != "m2" || body.Body != "hello" {
			t.Errorf("round trip: %+v", got[0])
		}
	})
}

func TestRunsAndDelete(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if ids, err := s.Runs(); err != nil || len(ids) != 0 {
			t.Fatalf("empty store Runs = %v, %v", ids, err)
		}
		for _, r := range []model.RunID{"r-b", "r-c", "r-a"} {
			mustAppend(t, s, r, ev(1, "k"))
		}
		ids, err := s.Runs()
		if err != nil || !slices.Equal(ids, []model.RunID{"r-a", "r-b", "r-c"}) {
			t.Fatalf("Runs = %v, %v", ids, err)
		}
		if err := s.Delete("r-b"); err != nil {
			t.Fatal(err)
		}
		if ids, _ := s.Runs(); !slices.Equal(ids, []model.RunID{"r-a", "r-c"}) {
			t.Fatalf("Runs after delete = %v", ids)
		}
		if _, err := s.Events("r-b", 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("Events of a deleted run: %v", err)
		}
		// A deleted run's id and keys are free again.
		mustAppend(t, s, "r-b", ev(1, "k"))
	})
}

func TestNotFound(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if _, err := s.Events("nope", 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("Events: %v", err)
		}
		if err := s.Delete("nope"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Delete: %v", err)
		}
	})
}

func TestCompactKeepsData(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		for i := uint64(1); i <= 3; i++ {
			mustAppend(t, s, "keep", ev(i, fmt.Sprintf("k%d", i)))
			mustAppend(t, s, "drop", ev(i, ""))
		}
		if err := s.Delete("drop"); err != nil {
			t.Fatal(err)
		}
		if err := s.Compact(); err != nil {
			t.Fatal(err)
		}
		got, err := s.Events("keep", 0)
		if err != nil || !slices.Equal(seqs(got), []uint64{1, 2, 3}) {
			t.Fatalf("after compact: %v, %v", seqs(got), err)
		}
		if seq, dup, err := s.Append("keep", ev(4, "k2")); err != nil || !dup || seq != 2 {
			t.Errorf("keys lost by compaction: %d, %v, %v", seq, dup, err)
		}
		mustAppend(t, s, "keep", ev(4, ""))
	})
}

func TestConcurrentAppends(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		const runs, perRun = 8, 25
		var wg sync.WaitGroup
		for r := range runs {
			run := model.RunID(fmt.Sprintf("r%d", r))
			wg.Go(func() {
				for i := uint64(1); i <= perRun; i++ {
					if _, _, err := s.Append(run, ev(i, fmt.Sprintf("k%d", i))); err != nil {
						t.Error(err)
						return
					}
					if _, err := s.Events(run, i-1); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		// Compaction may run alongside: callers wait for it.
		wg.Go(func() {
			if err := s.Compact(); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		for r := range runs {
			got, err := s.Events(model.RunID(fmt.Sprintf("r%d", r)), 0)
			if err != nil || len(got) != perRun {
				t.Fatalf("run %d: %d events, %v", r, len(got), err)
			}
		}
	})
}

func TestAppendBatch(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		// An empty batch is a no-op.
		if seqs, dups, err := s.AppendBatch("r1", nil); seqs != nil || dups != nil || err != nil {
			t.Fatalf("empty batch: %v, %v, %v", seqs, dups, err)
		}
		gotSeqs, gotDups, err := s.AppendBatch("r1", []model.Event{ev(1, "a"), ev(2, "b")})
		if err != nil || !slices.Equal(gotSeqs, []uint64{1, 2}) || slices.Contains(gotDups, true) {
			t.Fatalf("AppendBatch = %v, %v, %v", gotSeqs, gotDups, err)
		}
		got, _ := s.Events("r1", 0)
		if !slices.Equal(seqs(got), []uint64{1, 2}) || got[0].Key != "a" {
			t.Fatalf("Events = %+v", got)
		}
		// The log continues after the batch, keys included.
		mustAppend(t, s, "r1", ev(3, "c"))
		if seq, dup, err := s.Append("r1", ev(4, "a")); err != nil || !dup || seq != 1 {
			t.Errorf("key across batch: %d, %v, %v", seq, dup, err)
		}
	})
}

func TestAppendBatchRollback(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		// A bad seq anywhere fails the whole batch: nothing is written, not
		// even the events before it.
		for _, batch := range [][]model.Event{
			{ev(2, ""), ev(1, "")},
			{ev(1, ""), ev(3, "")},
			{ev(1, "x"), ev(2, ""), ev(9, "")},
		} {
			if gotSeqs, gotDups, err := s.AppendBatch("r1", batch); err == nil || gotSeqs != nil || gotDups != nil {
				t.Fatalf("AppendBatch(%v) = %v, %v, %v; want error", batch, gotSeqs, gotDups, err)
			}
			if _, err := s.Events("r1", 0); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a failed batch wrote something: %v", err)
			}
		}
		// The same after some events are already stored: the stored log and
		// its keys are untouched.
		mustAppend(t, s, "r1", ev(1, "k"))
		if _, _, err := s.AppendBatch("r1", []model.Event{ev(2, ""), ev(4, "")}); err == nil {
			t.Fatal("bad seq accepted")
		}
		got, _ := s.Events("r1", 0)
		if len(got) != 1 {
			t.Fatalf("events after a failed batch: %+v", got)
		}
		if seq, dup, err := s.Append("r1", ev(2, "k")); err != nil || !dup || seq != 1 {
			t.Errorf("key lost by the rollback: %d, %v, %v", seq, dup, err)
		}
		mustAppend(t, s, "r1", ev(2, ""))
	})
}

func TestAppendBatchDuplicates(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		// A key reused within the batch reports the first event's seq; the
		// duplicate does not consume a seq slot.
		gotSeqs, gotDups, err := s.AppendBatch("r1", []model.Event{ev(1, "k"), ev(2, "k"), ev(2, "")})
		if err != nil || !slices.Equal(gotSeqs, []uint64{1, 1, 2}) || !slices.Equal(gotDups, []bool{false, true, false}) {
			t.Fatalf("in-batch duplicate: %v, %v, %v", gotSeqs, gotDups, err)
		}
		got, _ := s.Events("r1", 0)
		if !slices.Equal(seqs(got), []uint64{1, 2}) {
			t.Fatalf("the duplicate was written: %+v", got)
		}
		// And across transactions.
		mustAppend(t, s, "r1", ev(3, ""))
		gotSeqs, gotDups, err = s.AppendBatch("r1", []model.Event{ev(4, "k"), ev(4, "")})
		if err != nil || !slices.Equal(gotSeqs, []uint64{1, 4}) || !slices.Equal(gotDups, []bool{true, false}) {
			t.Fatalf("cross-batch duplicate: %v, %v, %v", gotSeqs, gotDups, err)
		}
		if got, _ := s.Events("r1", 0); len(got) != 4 {
			t.Fatalf("events = %+v", got)
		}
	})
}

func TestRunsAreNamedRuns(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAppend(t, s, "r1", ev(1, ""))
		if err := s.SaveNode("n1", []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		if ids, err := s.Runs(); err != nil || !slices.Equal(ids, []model.RunID{"r1"}) {
			t.Fatalf("Runs = %v, %v; the reserved bucket must not look like a run", ids, err)
		}
		if err := s.Delete("_nodes"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Delete(%q) = %v, want ErrNotFound", "_nodes", err)
		}
		for name, call := range map[string]func() error{
			"Append":      func() error { _, _, err := s.Append("_nodes", ev(1, "")); return err },
			"AppendBatch": func() error { _, _, err := s.AppendBatch("_nodes", []model.Event{ev(1, "")}); return err },
		} {
			if err := call(); err == nil {
				t.Errorf("%s accepted the reserved name", name)
			}
		}
		if _, err := s.Events("_nodes", 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("Events(%q) = %v", "_nodes", err)
		}
	})
}

func TestNodeRecords(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		nodes, err := s.Nodes()
		if err != nil || len(nodes) != 0 {
			t.Fatalf("empty Nodes = %v, %v", nodes, err)
		}
		if err := s.DeleteNode("ghost"); err != nil {
			t.Fatalf("deleting an unknown node: %v", err)
		}
		data := []byte(`{"epoch":7}`)
		for id, d := range map[model.NodeID][]byte{"n1": data, "n2": []byte(`{"epoch":1}`)} {
			if err := s.SaveNode(id, d); err != nil {
				t.Fatal(err)
			}
		}
		nodes, err = s.Nodes()
		if err != nil || len(nodes) != 2 || string(nodes["n1"]) != string(data) || string(nodes["n2"]) != `{"epoch":1}` {
			t.Fatalf("Nodes = %v, %v", nodes, err)
		}
		// The caller cannot alias stored state.
		copy(data, "clobbered")
		if got, _ := s.Nodes(); string(got["n1"]) != `{"epoch":7}` {
			t.Error("SaveNode aliased the caller's bytes")
		}
		nodes["n1"][0] = 'X'
		if got, _ := s.Nodes(); string(got["n1"]) != `{"epoch":7}` {
			t.Error("Nodes aliased stored bytes")
		}
		if err := s.DeleteNode("n1"); err != nil {
			t.Fatal(err)
		}
		if nodes, _ := s.Nodes(); len(nodes) != 1 || nodes["n2"] == nil {
			t.Fatalf("Nodes after delete = %v", nodes)
		}
		if err := s.DeleteNode("n1"); err != nil {
			t.Errorf("second delete: %v", err)
		}
	})
}

func TestClosed(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mustAppend(t, s, "r1", ev(1, ""))
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Append("r1", ev(2, "")); !errors.Is(err, ErrClosed) {
			t.Errorf("Append after Close: %v", err)
		}
		if _, _, err := s.AppendBatch("r1", []model.Event{ev(2, "")}); !errors.Is(err, ErrClosed) {
			t.Errorf("AppendBatch after Close: %v", err)
		}
		if _, err := s.Events("r1", 0); !errors.Is(err, ErrClosed) {
			t.Errorf("Events after Close: %v", err)
		}
		if _, err := s.Nodes(); !errors.Is(err, ErrClosed) {
			t.Errorf("Nodes after Close: %v", err)
		}
		if err := s.SaveNode("n1", []byte("x")); !errors.Is(err, ErrClosed) {
			t.Errorf("SaveNode after Close: %v", err)
		}
		if err := s.DeleteNode("n1"); !errors.Is(err, ErrClosed) {
			t.Errorf("DeleteNode after Close: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Errorf("second Close: %v", err)
		}
	})
}
