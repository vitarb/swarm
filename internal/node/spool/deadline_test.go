package spool

import (
	"testing"
	"time"
)

func TestComputeDeadline(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	for _, sec := range []int{0, -10, 60, 119} {
		if _, ok := ComputeDeadline(t0, sec); ok {
			t.Fatalf("ComputeDeadline(%d) = ok, want false", sec)
		}
	}
	if _, ok := ComputeDeadline(time.Time{}, 600); ok {
		t.Fatal("ComputeDeadline(zero time) = ok, want false")
	}

	for _, tc := range []struct {
		sec      int
		wantLead int
	}{
		{120, 30},   // 15% is 18s -> clamped to 30s
		{200, 30},   // 15% is 30s
		{900, 135},  // 15% is 135s
		{1200, 180}, // 15% is 180s
		{3600, 180}, // 15% is 540s -> clamped to 180s
	} {
		dl, ok := ComputeDeadline(t0, tc.sec)
		if !ok {
			t.Fatalf("ComputeDeadline(%d) = false, want true", tc.sec)
		}
		if dl.TimeoutSeconds != tc.sec || dl.WarnLeadSeconds != tc.wantLead {
			t.Fatalf("ComputeDeadline(%d) = %+v, want lead=%d", tc.sec, dl, tc.wantLead)
		}
		wantHard := t0.Add(time.Duration(tc.sec) * time.Second)
		wantWarn := wantHard.Add(-time.Duration(tc.wantLead) * time.Second)
		if !dl.HardDeadline.Equal(wantHard) || !dl.WarnAt.Equal(wantWarn) || !dl.StartedAt.Equal(t0) {
			t.Fatalf("ComputeDeadline(%d) times = %+v, want hard=%v warn=%v", tc.sec, dl, wantHard, wantWarn)
		}
	}
}
