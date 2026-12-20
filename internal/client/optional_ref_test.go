package client

import (
	"slices"
	"testing"
)

func TestTopoSortBatchIncludesOptionalRef(t *testing.T) {
	tasks := []BatchTaskSpec{
		{ID: "worker", Task: "build", OptionalRef: []string{"planner"}},
		{ID: "planner", Task: "plan"},
	}
	inBatch := map[string]int{"worker": 0, "planner": 1}
	order, err := topoSortBatch(tasks, inBatch)
	if err != nil {
		t.Fatalf("topoSortBatch: %v", err)
	}
	if !slices.Equal(order, []int{1, 0}) {
		t.Fatalf("order = %v, want [1 0] (planner before worker)", order)
	}

	// Cycle through optional_ref must be rejected.
	cyc := []BatchTaskSpec{
		{ID: "a", Task: "a", OptionalRef: []string{"b"}},
		{ID: "b", Task: "b", Ref: []string{"a"}},
	}
	if _, err := topoSortBatch(cyc, map[string]int{"a": 0, "b": 1}); err == nil {
		t.Fatal("expected cycle error across optional_ref and ref")
	}
}
