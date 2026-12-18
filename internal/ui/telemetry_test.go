package ui

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestClipPhaseSpans(t *testing.T) {
	start := t0.Add(10 * time.Second)
	finish := t0.Add(40 * time.Second)
	a := &model.Attempt{
		ID:       "a1",
		Started:  start,
		Finished: finish,
	}
	raw := []api.PhaseSpan{
		{Phase: "preparing", Start: t0.Add(5 * time.Second), End: t0.Add(15 * time.Second)}, // starts before Started
		{Phase: "thinking", Start: t0.Add(15 * time.Second), End: t0.Add(25 * time.Second)},
		{Phase: "thinking", Start: t0.Add(25 * time.Second), End: t0.Add(30 * time.Second)}, // adjacent duplicate merges
		{Phase: "tool", Start: t0.Add(30 * time.Second)},                                    // open -> clipped to Finished
		{Phase: "writing", Start: t0.Add(45 * time.Second)},                                 // past Finished -> dropped
	}
	got := clipPhaseSpans(raw, a)
	if len(got) != 3 {
		t.Fatalf("got %d clipped spans (%+v), want 3", len(got), got)
	}
	if got[0].Phase != "preparing" || !got[0].Start.Equal(start) || !got[0].End.Equal(t0.Add(15*time.Second)) {
		t.Errorf("span[0] = %+v", got[0])
	}
	if got[1].Phase != "thinking" || !got[1].Start.Equal(t0.Add(15*time.Second)) || !got[1].End.Equal(t0.Add(30*time.Second)) {
		t.Errorf("span[1] = %+v", got[1])
	}
	if got[2].Phase != "tool" || !got[2].Start.Equal(t0.Add(30*time.Second)) || !got[2].End.Equal(finish) {
		t.Errorf("span[2] = %+v", got[2])
	}
}
