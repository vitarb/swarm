package api

import "testing"

func TestSupportsObservationNumericRangesAndSigns(t *testing.T) {
	job := &SummaryJob{
		Inputs: []SummaryInput{
			{Event: "Published audit", Excerpt: "Parser changed 3–5 files, updated 3-5 tests, fixed UTF-8 decoding, and diffed +12 −4 lines."},
		},
	}
	for _, reject := range []string{
		"Parser touched −5 files during cleanup.",
		"Parser touched -5 files during cleanup.",
		"Parser fixed -8 decoding errors.",
		"Parser diffed -12 lines during cleanup.",
	} {
		if job.SupportsObservation(reject, []int{1}) {
			t.Errorf("falsely accepted %q against range/identifier evidence", reject)
		}
	}
	// Reversed sign after '=' must be rejected in both directions.
	signJob := &SummaryJob{
		Inputs: []SummaryInput{{Event: "Finished bench", Excerpt: "Bench recorded delta=5 across runs."}},
	}
	if signJob.SupportsObservation("Bench recorded delta=-5 across runs.", []int{1}) {
		t.Errorf("falsely accepted reversed sign delta=-5 against delta=5")
	}
	negJob := &SummaryJob{
		Inputs: []SummaryInput{{Event: "Finished bench", Excerpt: "Bench recorded delta=-5 across runs."}},
	}
	if negJob.SupportsObservation("Bench recorded delta=5 across runs.", []int{1}) {
		t.Errorf("falsely accepted reversed sign delta=5 against delta=-5")
	}
	if !negJob.SupportsObservation("Bench recorded delta=-5 across runs.", []int{1}) {
		t.Errorf("rejected matching signed value delta=-5")
	}
	for _, accept := range []string{
		"Parser changed 3–5 files and diffed +12 −4 lines.",
		"Parser changed 3-5 tests and diffed +12 -4 lines.",
		"Parser fixed UTF-8 decoding across 5 files.",
	} {
		if !job.SupportsObservation(accept, []int{1}) {
			t.Errorf("rejected valid observation %q", accept)
		}
	}
}
