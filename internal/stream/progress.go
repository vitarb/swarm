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

// apply folds one event into the progress.
func (p *Progress) apply(ev Event) {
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
	case KindToolEnd:
		p.Phase = "running"
		p.LastAction = or(ev.Summary, p.LastAction)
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

func (p *Progress) outcome(t *Tracker) Outcome {
	return Outcome{
		FinalText:     t.FinalText(),
		ResultIsError: t.ResultIsError,
		LastErrorMsg:  t.LastErrorMsg,
		Usage:         p.Usage,
		TurnCount:     p.TurnCount,
		ToolCalls:     p.ToolCalls,
		FirstEventMS:  p.FirstEventMS,
		LastToolName:  p.LastToolName,
		Phase:         p.Phase,
		LastAction:    p.LastAction,
	}
}
