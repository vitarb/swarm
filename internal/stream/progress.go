package stream

import (
	"math"
	"time"
)

// Progress is the live state of a session as events flow. The consumer updates it before each Observe hook; it is
// not safe for concurrent use, so a reader on another goroutine must take
// its copy inside a hook.
type Progress struct {
	Harness      string
	Started      time.Time
	Phase        string // starting, running, thinking, tool, writing, finishing
	LastAction   string
	LastToolName string
	TurnCount    int
	ToolCalls    int
	FirstEventMS *int64
	Usage        Usage

	spent map[string]Usage // the latest spend of each message, by UsageID

	// Identity-aware union tracking of active tool spans. Parallel calls never
	// double-count wall time, and KindThinking/KindMessage never close open spans.
	activeTools    map[string]time.Time
	anonTools      []time.Time
	toolUnionStart time.Time
	toolDuration   time.Duration
	toolIncomplete bool
}

// NewProgress starts the progress of a harness launched at started.
func NewProgress(harness string, started time.Time) *Progress {
	return &Progress{
		Harness:    harness,
		Started:    started,
		Phase:      "starting",
		LastAction: "Launching " + harness,
	}
}

func (p *Progress) markTimingIncomplete() {
	p.toolIncomplete = true
}

func (p *Progress) hasActiveTools() bool {
	return len(p.activeTools) > 0 || len(p.anonTools) > 0
}

func (p *Progress) startToolSpan(id string, ts time.Time) {
	wasActive := p.hasActiveTools()
	if id != "" {
		if p.activeTools == nil {
			p.activeTools = map[string]time.Time{}
		}
		if _, dup := p.activeTools[id]; dup {
			p.toolIncomplete = true
		} else {
			p.activeTools[id] = ts
		}
	} else {
		p.anonTools = append(p.anonTools, ts)
	}
	if !wasActive && !ts.IsZero() {
		p.toolUnionStart = ts
	}
}

func (p *Progress) endToolSpan(id string, ts time.Time) {
	switch {
	case id != "":
		if _, ok := p.activeTools[id]; ok {
			delete(p.activeTools, id)
		} else {
			// Unmatched completion (e.g., completion-only file_change or repeated
			// terminal): mark degraded without decrementing another active call.
			p.toolIncomplete = true
			return
		}
	case len(p.anonTools) > 0:
		if len(p.activeTools) > 0 {
			// Mixed anonymous and keyed overlap is ambiguous.
			p.toolIncomplete = true
		}
		p.anonTools = p.anonTools[1:]
	default:
		p.toolIncomplete = true
		return
	}
	if !p.hasActiveTools() && !p.toolUnionStart.IsZero() {
		if ts.After(p.toolUnionStart) {
			p.toolDuration += ts.Sub(p.toolUnionStart)
		}
		p.toolUnionStart = time.Time{}
	}
}

// applyAt folds one event observed at ts into progress.
func (p *Progress) applyAt(ev Event, ts time.Time) {
	switch ev.Kind {
	case KindInit:
		p.Phase = "running"
		p.LastAction = or(ev.Summary, p.Harness+" initialized")
	case KindThinking:
		p.Phase = "thinking"
		p.TurnCount++
		p.LastAction = or(ev.Summary, "Thinking...")
	case KindToolStart:
		p.Phase = "tool"
		p.ToolCalls++
		p.LastToolName = or(ev.ToolName, p.LastToolName)
		p.LastAction = or(ev.Summary, ev.ToolName, "Running tool")
		p.startToolSpan(ev.ToolCallID, ts)
	case KindToolEnd:
		p.Phase = "running"
		p.LastAction = or(ev.Summary, p.LastAction)
		p.endToolSpan(ev.ToolCallID, ts)
	case KindMessage:
		p.Phase = "writing"
		p.LastAction = or(ev.Summary, p.LastAction)
	case KindResult:
		p.Phase = "finishing"
	}
	switch {
	case ev.Usage == nil:
	case !ev.UsageDelta:
		p.Usage.Merge(ev.Usage)
	case ev.UsageID != "":
		// Counted once per message: merge sparse corrections into the prior
		// step usage before replacing so a late single-field update (e.g.,
		// thinking_tokens) does not erase previously reported billable fields.
		if p.spent == nil {
			p.spent = map[string]Usage{}
		}
		prev := p.spent[ev.UsageID]
		next := prev
		next.Merge(ev.Usage)
		p.Usage.sub(prev)
		p.Usage.Add(&next)
		p.spent[ev.UsageID] = next
	default:
		p.Usage.Add(ev.Usage)
	}
}

// markFirstEvent records the latency of the first stdout line, rounded to
// the millisecond half-to-even (banker's rounding, as the reference goldens
// were recorded with).
func (p *Progress) markFirstEvent(now time.Time) {
	if p.FirstEventMS != nil {
		return
	}
	ms := int64(math.RoundToEven(float64(now.Sub(p.Started)) / float64(time.Millisecond)))
	ms = max(ms, 0)
	p.FirstEventMS = &ms
}

func (p *Progress) outcomeAt(t *Tracker, endTS time.Time, streamErr bool) Outcome {
	dur := p.toolDuration
	complete := !p.toolIncomplete && !streamErr
	if p.hasActiveTools() {
		complete = false
		if !p.toolUnionStart.IsZero() && endTS.After(p.toolUnionStart) {
			dur += endTS.Sub(p.toolUnionStart)
		}
	}
	toolMS := max(int64(0), dur.Milliseconds())
	return Outcome{
		FinalText:          t.FinalText(),
		ResultIsError:      t.ResultIsError,
		LastErrorMsg:       t.LastErrorMsg,
		Usage:              p.Usage,
		TurnCount:          p.TurnCount,
		ToolCalls:          p.ToolCalls,
		FirstEventMS:       p.FirstEventMS,
		ToolMS:             &toolMS,
		ToolTimingComplete: complete,
		LastToolName:       p.LastToolName,
		Phase:              p.Phase,
		LastAction:         p.LastAction,
	}
}
