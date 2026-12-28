package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

func TestLeaseRestartCompactionAndFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swarm.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}

	// Reserved bucket name "_leases" cannot be used as a run id.
	if _, _, err := s.Append("_leases", model.Event{Seq: 1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("Append to _leases = %v, want ErrInvalid", err)
	}
	if _, err := s.Events("_leases", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Events(_leases) = %v, want ErrNotFound", err)
	}
	if err := s.Delete("_leases"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete(_leases) = %v, want ErrNotFound", err)
	}

	payload := []byte(`{"id":"l-1","node":"node-a","model":"m","slots":4}`)
	if err := s.SaveLease("l-1", payload); err != nil {
		t.Fatal(err)
	}
	// Runs() must never expose _leases.
	runs, err := s.Runs()
	if err != nil || len(runs) != 0 {
		t.Fatalf("Runs() = %v (%v), want empty", runs, err)
	}
	// Compact and reopen must preserve leases cleanly.
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveLease("l-2", payload); !errors.Is(err, ErrClosed) {
		t.Fatalf("SaveLease after Close = %v, want ErrClosed", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Leases()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got["l-1"], payload) {
		t.Fatalf("restored lease mismatch: got %q want %q", got["l-1"], payload)
	}
	if err := s2.DeleteLease("l-1"); err != nil {
		t.Fatal(err)
	}
	if err := s2.DeleteLease("l-missing"); err != nil {
		t.Fatalf("DeleteLease on missing id failed: %v", err)
	}
	got, err = s2.Leases()
	if err != nil || len(got) != 0 {
		t.Fatalf("expected empty leases after delete, got %v (%v)", got, err)
	}
}
