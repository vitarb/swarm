package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

func TestPlacementsPersistenceCompactionAndMetaProtection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swarm.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Append("_placements", model.Event{Seq: 1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("Append to _placements = %v, want ErrInvalid", err)
	}
	if _, err := s.Events("_placements", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Events(_placements) = %v, want ErrNotFound", err)
	}
	if err := s.Delete("_placements"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete(_placements) = %v, want ErrNotFound", err)
	}

	payload := []byte(`{"attempt":"r1-1","run":"r1","node":"node-a","reason":"ready_primary"}`)
	if err := s.SavePlacement("r1-1", payload); err != nil {
		t.Fatal(err)
	}
	if runs, err := s.Runs(); err != nil || len(runs) != 0 {
		t.Fatalf("Runs() = %v (%v), want empty", runs, err)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePlacement("r1-2", payload); !errors.Is(err, ErrClosed) {
		t.Fatalf("SavePlacement after Close = %v, want ErrClosed", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Placements()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got["r1-1"], payload) {
		t.Fatalf("restored placement mismatch: got %q want %q", got["r1-1"], payload)
	}
	if err := s2.DeletePlacement("r1-1"); err != nil {
		t.Fatal(err)
	}
	if err := s2.DeletePlacement("missing"); err != nil {
		t.Fatalf("DeletePlacement(missing) = %v", err)
	}
	got, err = s2.Placements()
	if err != nil || len(got) != 0 {
		t.Fatalf("expected empty placements after delete, got %v (%v)", got, err)
	}
}
