package stream

import (
	"math"
	"slices"
	"time"
)

type activeToolSpan struct {
	name       string
	start      time.Time
	editPaths  []string
	readsBoard bool
}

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
	activeTools    map[string]activeToolSpan
	anonTools      []activeToolSpan
	toolUnionStart time.Time
	toolDuration   time.Duration
	toolIncomplete bool

	// Cumulative live edit telemetry & observed /inputs/_board.md read signal.
	editedFiles       []string
	editCount         int
	doneEditCalls     map[string]bool
	boardReadObserved bool
	sawAnyEvent       bool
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

// ActiveTool returns the oldest currently in-flight tool's name, start time,
// and the total count of active tool calls.
func (p *Progress) ActiveTool() (name string, since time.Time, count int) {
	count = len(p.activeTools) + len(p.anonTools)
	if count == 0 {
		return "", time.Time{}, 0
	}
	consider := func(s activeToolSpan) {
		if name == "" && since.IsZero() {
			name, since = s.name, s.start
			return
		}
		if !s.start.IsZero() && (since.IsZero() || s.start.Before(since) || (s.start.Equal(since) && s.name < name)) {
			name, since = s.name, s.start
		}
	}
	for _, s := range p.activeTools {
		consider(s)
	}
	for _, s := range p.anonTools {
		consider(s)
	}
	return name, since, count
}

// EditedFiles returns a fresh copy of the up to 8 most recently edited
// repo-relative paths and the total count of successful recognized edit calls.
func (p *Progress) EditedFiles() ([]string, int) {
	if len(p.editedFiles) == 0 && p.editCount == 0 {
		return nil, 0
	}
	return slices.Clone(p.editedFiles), p.editCount
}

func (p *Progress) recordCompletedEdits(callID string, paths []string) {
	if len(paths) == 0 {
		return
	}
	if callID != "" {
		if p.doneEditCalls[callID] {
			return
		}
		if p.doneEditCalls == nil {
			p.doneEditCalls = map[string]bool{}
		}
		if len(p.doneEditCalls) > 1024 {
			clear(p.doneEditCalls)
		}
		p.doneEditCalls[callID] = true
	}
	p.editCount++
	for _, path := range paths {
		if idx := slices.Index(p.editedFiles, path); idx >= 0 {
			p.editedFiles = slices.Delete(p.editedFiles, idx, idx+1)
		}
		p.editedFiles = append([]string{path}, p.editedFiles...)
	}
	if len(p.editedFiles) > maxEditedFiles {
		p.editedFiles = p.editedFiles[:maxEditedFiles]
	}
}

func (p *Progress) startToolSpan(id, name string, ts time.Time, editPaths []string, readsBoard bool) {
	wasActive := p.hasActiveTools()
	span := activeToolSpan{
		name:       or(name, "tool"),
		start:      ts,
		editPaths:  slices.Clone(editPaths),
		readsBoard: readsBoard,
	}
	if id != "" {
		if p.activeTools == nil {
			p.activeTools = map[string]activeToolSpan{}
		}
		if _, dup := p.activeTools[id]; dup {
			p.toolIncomplete = true
		} else {
			p.activeTools[id] = span
		}
	} else {
		p.anonTools = append(p.anonTools, span)
	}
	if !wasActive && !ts.IsZero() {
		p.toolUnionStart = ts
	}
}

func (p *Progress) endToolSpan(id string, ts time.Time) (*int64, activeToolSpan, bool) {
	var matched activeToolSpan
	switch {
	case id != "":
		if span, ok := p.activeTools[id]; ok {
			matched = span
			delete(p.activeTools, id)
		} else {
			// Unmatched completion (e.g., completion-only file_change or repeated
			// terminal): mark degraded without decrementing another active call.
			p.toolIncomplete = true
			return nil, activeToolSpan{}, false
		}
	case len(p.anonTools) > 0:
		if len(p.activeTools) > 0 {
			// Mixed anonymous and keyed overlap is ambiguous.
			p.toolIncomplete = true
		}
		matched = p.anonTools[0]
		p.anonTools = p.anonTools[1:]
	default:
		p.toolIncomplete = true
		return nil, activeToolSpan{}, false
	}
	if !p.hasActiveTools() && !p.toolUnionStart.IsZero() {
		if ts.After(p.toolUnionStart) {
			p.toolDuration += ts.Sub(p.toolUnionStart)
		}
		p.toolUnionStart = time.Time{}
	}
	if !matched.start.IsZero() && !ts.IsZero() {
		ms := max(int64(0), ts.Sub(matched.start).Milliseconds())
		return &ms, matched, true
	}
	return nil, matched, true
}

// applyAt folds one event observed at ts into progress and returns the
// per-call tool duration in milliseconds when ev closes a tracked span.
func (p *Progress) applyAt(ev Event, ts time.Time) *int64 {
	p.sawAnyEvent = true
	var durMS *int64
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
		p.startToolSpan(ev.ToolCallID, ev.ToolName, ts, ev.EditPaths, ev.ReadsBoard)
	case KindToolEnd:
		p.Phase = "running"
		p.LastAction = or(ev.Summary, p.LastAction)
		var matched activeToolSpan
		var ok bool
		durMS, matched, ok = p.endToolSpan(ev.ToolCallID, ts)
		if !ev.IsError {
			var paths []string
			if ok && len(matched.editPaths) > 0 {
				paths = append(paths, matched.editPaths...)
			}
			for _, ep := range ev.EditPaths {
				if !slices.Contains(paths, ep) {
					paths = append(paths, ep)
				}
			}
			if len(paths) > 0 {
				p.recordCompletedEdits(ev.ToolCallID, paths)
			}
			if (ok && matched.readsBoard) || ev.ReadsBoard {
				p.boardReadObserved = true
			}
		}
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
	return durMS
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
	var boardRead *bool
	if p.boardReadObserved {
		v := true
		boardRead = &v
	} else if p.sawAnyEvent && !streamErr {
		v := false
		boardRead = &v
	}
	return Outcome{
		FinalText:          t.FinalText(),
		ResultIsError:      t.ResultIsError,
		LastErrorMsg:       t.LastErrorMsg,
		LastErrorDetail:    t.LastErrorDetail,
		Usage:              p.Usage,
		TurnCount:          p.TurnCount,
		ToolCalls:          p.ToolCalls,
		FirstEventMS:       p.FirstEventMS,
		ToolMS:             &toolMS,
		ToolTimingComplete: complete,
		BoardRead:          boardRead,
		LastToolName:       p.LastToolName,
		Phase:              p.Phase,
		LastAction:         p.LastAction,
	}
}
