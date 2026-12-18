package ui

import (
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestTotalsIncludeLostAttemptUsage(t *testing.T) {
	v := representative(t)
	before := Project(v, tNow).Run.Totals
	lost := v.Run.Tasks["bench"].Attempts[0]
	v.Live[lost.ID] = api.Live{Progress: api.Progress{Usage: usage(40, 10)}}
	after := Project(v, tNow).Run.Totals
	if after.Tokens != before.Tokens+50 || !after.TokenReported || !after.TokenPartial {
		t.Fatalf("late usage with another agent still unreported, before %+v after %+v", before, after)
	}
	ask := v.Run.Tasks["ask"].Current()
	v.Live[ask.ID] = api.Live{Progress: api.Progress{Usage: usage(0, 0)}}
	if got := Project(v, tNow).Run.Totals; got.Tokens != after.Tokens || got.TokenPartial || !got.TokenReported {
		t.Errorf("reported zero failed to complete coverage %+v", got)
	}
}

func TestTotalsNormalizedPerHarnessUsage(t *testing.T) {
	v := representative(t)
	// Replace usage on two tasks with Pi-style (exclusive input) and Codex-style
	// (inclusive input) records to verify totals, breakdown, and cached input %.
	for _, tk := range v.Run.Tasks {
		for _, a := range tk.Attempts {
			if a.Result != nil {
				a.Result.Usage = model.Usage{}
			}
			delete(v.Live, a.ID)
		}
	}
	i64 := func(v int64) *int64 { return &v }
	v.Run.Tasks["bench"].Spec.Harness = "pi"
	v.Run.Tasks["bench"].Current().Result.Usage = model.Usage{
		InputTokens:     i64(9042),
		OutputTokens:    i64(5919),
		CacheReadTokens: i64(52778),
	}
	v.Run.Tasks["fix"].Spec.Harness = "codex"
	v.Run.Tasks["fix"].Current().Result.Usage = model.Usage{
		InputTokens:     i64(29066),
		OutputTokens:    i64(143),
		CacheReadTokens: i64(14464),
	}
	p := Project(v, tNow)
	var benchRow, fixRow Row
	for _, r := range p.Agents {
		if r.ID == "bench" {
			benchRow = r
		}
		if r.ID == "fix" {
			fixRow = r
		}
	}
	if benchRow.Tokens != 67739 || benchRow.Usage == nil || benchRow.Usage.CacheReadTokens != 52778 || benchRow.Usage.InputTokens != 9042 {
		t.Fatalf("pi row usage mismatch: tokens=%d usage=%+v", benchRow.Tokens, benchRow.Usage)
	}
	if fixRow.Tokens != 29209 || fixRow.Usage == nil || fixRow.Usage.InputTokens != 14602 {
		t.Fatalf("codex row usage mismatch (double count?): tokens=%d usage=%+v", fixRow.Tokens, fixRow.Usage)
	}
	wantTotal := int64(67739 + 29209)
	if p.Run.Totals.Tokens != wantTotal || p.Run.Totals.Usage == nil || p.Run.Totals.Usage.Total() != wantTotal {
		t.Fatalf("run totals mismatch: got %+v want %d", p.Run.Totals, wantTotal)
	}
	if got, ok := p.Run.Totals.Usage.CachedInputPct(); !ok || got != 74 {
		t.Fatalf("combined cached input pct = (%d, %v), want (74, true)", got, ok)
	}
}
