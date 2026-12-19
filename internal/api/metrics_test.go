package api

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/model"
)

func TestRunSummaryPriority(t *testing.T) {
	for _, tc := range []struct {
		name                                            string
		running, placed, pending, checks, waiting, want int
	}{
		{"idle", 0, 0, 0, 0, 0, RunIdle},
		{"queued", 0, 0, 1, 0, 0, RunQueued},
		{"waiting with queued work", 1, 0, 1, 0, 1, RunWaiting},
		{"checking with a waiting agent", 1, 1, 1, 1, 1, RunChecking},
		{"placed agent with checks and a waiter", 2, 1, 1, 1, 1, RunActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := RunSummary{
				Status: model.StatusOpen, ActiveChecks: tc.checks, Waiting: tc.waiting,
				Tasks: map[model.TaskState]int{
					model.StateRunning: tc.running, model.StatePlaced: tc.placed, model.StatePending: tc.pending,
				},
			}
			if s.Priority() != tc.want {
				t.Errorf("priority %d, want %d", s.Priority(), tc.want)
			}
			s.Status = model.StatusClosed
			if s.Priority() != RunClosed {
				t.Errorf("closed run classified as %d", s.Priority())
			}
		})
	}
}

func TestRunUsageAcrossAttemptsAndHarnesses(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	// Pi/Qwen workload matching r-261217-031444-ih0w: 9,042 uncached + 52,778 cache read + 5,919 output = 67,739.
	piFin := model.AttemptFinished{Outcome: model.OutcomeDone, Usage: model.Usage{
		InputTokens: i64(9042), OutputTokens: i64(5919), CacheReadTokens: i64(52778),
	}}
	// Codex workload: input_tokens (29,066) includes cached_input_tokens (14,464) -> 14,602 uncached + 14,464 cache + 143 out = 29,209.
	codexFin := model.AttemptFinished{Outcome: model.OutcomeFailed, Usage: model.Usage{
		InputTokens: i64(29066), OutputTokens: i64(143), CacheReadTokens: i64(14464),
	}}
	// Claude workload: input_tokens (4) excludes cache_read (11,950) and cache_write (1,335) -> 13,505 total.
	claudeLive := model.Usage{
		InputTokens: i64(4), OutputTokens: i64(216), CacheReadTokens: i64(11950), CacheWriteTokens: i64(1335),
	}
	run := &model.Run{Tasks: map[model.TaskID]*model.Task{
		"pi":    {Spec: model.TaskSpec{Kind: model.KindAgent, Harness: "pi"}, Attempts: []*model.Attempt{{ID: "p1", Result: &piFin}}},
		"codex": {Spec: model.TaskSpec{Kind: model.KindAgent, Harness: "codex"}, Attempts: []*model.Attempt{{ID: "x1", Result: &codexFin}}},
		"cl": {Spec: model.TaskSpec{Kind: model.KindAgent, Harness: "claude"}, Attempts: []*model.Attempt{
			{ID: "c1", Started: time.Unix(1, 0)},
		}},
		"queued": {Spec: model.TaskSpec{Kind: model.KindAgent, Harness: "agy"}, Attempts: []*model.Attempt{{ID: "q1"}}},
		"check":  {Spec: model.TaskSpec{Kind: model.KindCheck}, Attempts: []*model.Attempt{{Result: &piFin}}},
	}}
	live := map[model.AttemptID]Live{
		"p1": {Progress: Progress{Usage: piFin.Usage}}, // stale snapshot superseded by final result
		"c1": {Progress: Progress{Usage: claudeLive}},
	}
	got, partial, reported := RunUsage(run, live)
	want := TokenUsage{
		InputTokens:      9042 + 14602 + 4,
		OutputTokens:     5919 + 143 + 216,
		CacheReadTokens:  52778 + 14464 + 11950,
		CacheWriteTokens: 1335,
	}
	if got != want || got.Total() != 67739+29209+13505 || partial || !reported {
		t.Fatalf("all reported: got %+v total=%d (partial=%v reported=%v), want %+v", got, got.Total(), partial, reported, want)
	}
	if pct, ok := got.CachedInputPct(); !ok || pct != 76 {
		t.Errorf("CachedInputPct = (%d, %v), want (76, true)", pct, ok)
	}
	delete(live, "c1")
	got, partial, reported = RunUsage(run, live)
	if got.Total() != 67739+29209 || !partial || !reported {
		t.Fatalf("missing started attempt: got %+v total=%d (partial=%v reported=%v)", got, got.Total(), partial, reported)
	}
}

func TestNormalizeUsageHarnessesAndCoverage(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	t.Run("agy cache read exceeds uncached input", func(t *testing.T) {
		got, partial, reported := NormalizeUsage("agy", model.Usage{
			InputTokens: i64(14484), OutputTokens: i64(910), CacheReadTokens: i64(14781),
		})
		if partial || !reported || got.InputTokens != 14484 || got.CacheReadTokens != 14781 || got.Total() != 30175 {
			t.Fatalf("agy got %+v total=%d partial=%v reported=%v", got, got.Total(), partial, reported)
		}
	})
	t.Run("recovered partial flag propagates", func(t *testing.T) {
		got, partial, reported := NormalizeUsage("pi", model.Usage{
			InputTokens: i64(100), OutputTokens: i64(25), CacheReadTokens: i64(400), Partial: true,
		})
		if !partial || !reported || got.Total() != 525 {
			t.Fatalf("partial recovered got %+v total=%d partial=%v reported=%v", got, got.Total(), partial, reported)
		}
	})
	zero := int64(0)
	a := &model.Attempt{Started: time.Unix(1, 0), Result: &model.AttemptFinished{}}
	run := &model.Run{Tasks: map[model.TaskID]*model.Task{
		"a": {Spec: model.TaskSpec{Kind: model.KindAgent, Harness: "pi"}, Attempts: []*model.Attempt{a}},
	}}
	for _, tc := range []struct {
		name              string
		usage             model.Usage
		partial, reported bool
	}{
		{"no report", model.Usage{}, false, false},
		{"cache only", model.Usage{CacheReadTokens: &zero}, true, true},
		{"one counter", model.Usage{OutputTokens: &zero}, true, true},
		{"reported zero", model.Usage{InputTokens: &zero, OutputTokens: &zero}, false, true},
	} {
		a.Result.Usage = tc.usage
		if got, partial, reported := RunUsage(run, nil); got.Total() != 0 || partial != tc.partial || reported != tc.reported {
			t.Errorf("%s got %+v, partial %v, reported %v", tc.name, got, partial, reported)
		}
	}
	t.Run("codex reasoning_tokens preserved outside Total()", func(t *testing.T) {
		got, partial, reported := NormalizeUsage("codex", model.Usage{
			InputTokens: i64(20000), OutputTokens: i64(5000), CacheReadTokens: i64(15000), ReasoningTokens: i64(3200),
		})
		if partial || !reported || got.ReasoningTokens != 3200 || got.OutputTokens != 5000 || got.Total() != 25000 || got.TotalInput() != 20000 {
			t.Fatalf("reasoning got %+v total=%d in=%d partial=%v reported=%v", got, got.Total(), got.TotalInput(), partial, reported)
		}
	})
}
