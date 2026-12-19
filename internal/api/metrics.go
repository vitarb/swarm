package api

import (
	"cmp"

	"github.com/vitarb/swarm/internal/model"
)

// Run priorities in increasing order of activity.
const (
	RunClosed = iota
	RunIdle
	RunQueued
	RunWaiting
	RunChecking
	RunActive
)

// ExecutingAgents excludes checks, waits and lost attempts.
func (s RunSummary) ExecutingAgents() int {
	return s.Tasks[model.StateRunning] + s.Tasks[model.StatePlaced] - s.ActiveChecks - s.Waiting - s.Lost
}

// Priority gives one activity class to a run with any mix of work.
func (s RunSummary) Priority() int {
	switch {
	case s.Status != model.StatusOpen:
		return RunClosed
	case s.ExecutingAgents() > 0:
		return RunActive
	case s.ActiveChecks > 0:
		return RunChecking
	case s.Waiting > 0 || s.Lost > 0:
		return RunWaiting
	case s.Tasks[model.StatePending] > 0:
		return RunQueued
	default:
		return RunIdle
	}
}

// CompareActivity puts executing runs first on both monitors. Recency
// breaks ties without letting progress updates move the cursor.
func CompareActivity(a, b RunSummary) int {
	return cmp.Or(b.Priority()-a.Priority(), b.Created.Compare(a.Created), cmp.Compare(b.ID, a.ID))
}

// Add merges o's normalized counters into u.
func (u *TokenUsage) Add(o TokenUsage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
	u.ReasoningTokens += o.ReasoningTokens
}

// Total returns total processed tokens (uncached input + cache read + cache write + output).
func (u TokenUsage) Total() int64 {
	return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens
}

// NonZero reports whether any normalized bucket is positive.
func (u TokenUsage) NonZero() bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 || u.ReasoningTokens > 0
}

// TotalInput returns aggregate input tokens (uncached + cache read + cache write).
func (u TokenUsage) TotalInput() int64 {
	return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// CachedInputPct returns the percentage of aggregate input served from cache,
// rounded to the nearest whole percent.
func (u TokenUsage) CachedInputPct() (int, bool) {
	in := u.TotalInput()
	if in <= 0 || u.CacheReadTokens <= 0 {
		return 0, false
	}
	return int((u.CacheReadTokens*100 + in/2) / in), true
}

// NormalizeUsage translates raw provider-reported counters into comparable
// normalized buckets without mutating the persisted event data.
//
// OpenAI/Codex reports input_tokens inclusive of cached_input_tokens, whereas
// Anthropic/Claude, Pi and AgY report input_tokens exclusive of cache reads and
// cache writes.
func NormalizeUsage(harness string, u model.Usage) (usage TokenUsage, partial, reported bool) {
	hasIn := u.InputTokens != nil
	hasOut := u.OutputTokens != nil
	hasCR := u.CacheReadTokens != nil
	hasCW := u.CacheWriteTokens != nil
	hasReason := u.ReasoningTokens != nil
	if !hasIn && !hasOut && !hasCR && !hasCW && !hasReason {
		return TokenUsage{}, false, false
	}
	val := func(p *int64) int64 {
		if p == nil || *p < 0 {
			return 0
		}
		return *p
	}
	in, out, cr, cw, rsn := val(u.InputTokens), val(u.OutputTokens), val(u.CacheReadTokens), val(u.CacheWriteTokens), val(u.ReasoningTokens)
	uncached := in
	if harness == "codex" && hasIn {
		uncached = max(0, in-cr)
	}
	usage = TokenUsage{
		InputTokens:      uncached,
		OutputTokens:     out,
		CacheReadTokens:  cr,
		CacheWriteTokens: cw,
		ReasoningTokens:  rsn,
	}
	return usage, u.Partial || !hasIn || !hasOut, true
}

// AttemptUsage returns normalized token usage for an attempt. The final result
// supersedes live progress.
func AttemptUsage(harness string, a *model.Attempt, live Live) (usage TokenUsage, partial, reported bool) {
	u := live.Progress.Usage
	if a.Result != nil {
		u = a.Result.Usage
	}
	return NormalizeUsage(harness, u)
}

// RunUsage sums normalized token usage across every agent attempt once,
// including failures and retries. A missing report counts against coverage only
// once an agent started.
func RunUsage(run *model.Run, live map[model.AttemptID]Live) (usage TokenUsage, partial, reported bool) {
	for _, task := range run.Tasks {
		if task.Spec.Kind != model.KindAgent {
			continue
		}
		for _, a := range task.Attempts {
			u, incomplete, ok := AttemptUsage(task.SpecAt(a.SpecRev).Harness, a, live[a.ID])
			usage.Add(u)
			reported = reported || ok
			partial = partial || incomplete || !ok && !a.Started.IsZero()
		}
	}
	return usage, partial && reported, reported
}
