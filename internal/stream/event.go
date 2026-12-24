// Package stream turns a coding-agent CLI's JSONL stdout (Claude Code, Codex,
// AgY, Pi) into normalized events, live progress and a session outcome.
//
// The goldens in testdata/golden are frozen reference data recorded from the
// tool's first implementation replaying the fixtures in testdata/streams; the
// replay test holds this package to them.
package stream

import "strconv"

// Kind is a normalized lifecycle point shared by every harness.
type Kind string

const (
	KindInit      Kind = "init"
	KindThinking  Kind = "thinking"
	KindToolStart Kind = "tool_start"
	KindToolEnd   Kind = "tool_end"
	KindMessage   Kind = "message"
	KindResult    Kind = "result"
	KindError     Kind = "error"
	KindUsage     Kind = "usage"
)

// Event is one normalized occurrence in a harness stream. A vendor line can
// produce several (a Claude assistant turn with thinking, tools and text).
type Event struct {
	Kind       Kind
	Summary    string // one line for live progress
	ToolName   string
	ToolCallID string   // optional per-call identity pairing KindToolStart with KindToolEnd
	File       string   // target file path when a tool writes or edits a file
	Code       string   // bounded code snippet for live TUI preview
	EditPaths  []string // ephemeral sanitized repo-relative paths edited by this tool call
	ReadsBoard bool     // ephemeral: true when this tool call directly reads /inputs/_board.md
	Output     string   // bounded ANSI/control-stripped tail for shell/command tools only
	DurationMS *int64   // per-call elapsed duration on KindToolEnd when known
	Text       string   // full message text, result text or error detail
	IsError    bool
	Usage      *Usage // nil when the line reported no token counts
	// UsageDelta marks Usage as one turn's spend, added to the running total.
	// Otherwise it is a cumulative report whose counters replace the total's.
	// (Cumulative is the common case, so it is the zero value.)
	UsageDelta bool
	// UsageID, with UsageDelta, names the message the spend belongs to: a
	// later report for the same id replaces the earlier one instead of
	// adding to it (Claude repeats a message's usage on each of its lines).
	UsageID string
	RawType string // the vendor event type it came from
}

// Count is a token counter a harness may not report: Set distinguishes an
// honest 0 from "not reported". It encodes as a number or null.
type Count struct {
	N   int64
	Set bool
}

func (c Count) MarshalJSON() ([]byte, error) {
	if !c.Set {
		return []byte("null"), nil
	}
	return strconv.AppendInt(nil, c.N, 10), nil
}

func (c *Count) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*c = Count{}
		return nil
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return err
	}
	*c = Count{N: n, Set: true}
	return nil
}

// Usage is token usage as far as the harness reported it.
type Usage struct {
	InputTokens      Count `json:"input_tokens"`
	OutputTokens     Count `json:"output_tokens"`
	CacheReadTokens  Count `json:"cache_read_tokens"`
	CacheWriteTokens Count `json:"cache_write_tokens"`
	ReasoningTokens  Count `json:"reasoning_tokens,omitzero"`
}

func (u *Usage) counts() [5]*Count {
	return [5]*Count{&u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens, &u.ReasoningTokens}
}

// Merge applies a cumulative report: every counter o reports replaces ours.
func (u *Usage) Merge(o *Usage) {
	if o == nil {
		return
	}
	dst, src := u.counts(), o.counts()
	for i := range dst {
		if src[i].Set {
			*dst[i] = *src[i]
		}
	}
}

// Add applies one turn's spend: every counter o reports is added to ours,
// an unreported counter of ours counting as 0.
func (u *Usage) Add(o *Usage) {
	if o == nil {
		return
	}
	dst, src := u.counts(), o.counts()
	for i := range dst {
		if src[i].Set {
			*dst[i] = Count{N: dst[i].N + src[i].N, Set: true}
		}
	}
}

// sub takes back a spend added earlier: every counter o reports is
// subtracted from ours.
func (u *Usage) sub(o Usage) {
	dst, src := u.counts(), o.counts()
	for i := range dst {
		if src[i].Set {
			dst[i].N -= src[i].N
		}
	}
}

// HasAny reports whether any counter was reported.
func (u Usage) HasAny() bool {
	for _, c := range u.counts() {
		if c.Set {
			return true
		}
	}
	return false
}

// usageOrNil drops a usage report with no counters, as every driver does.
func usageOrNil(u Usage) *Usage {
	if !u.HasAny() {
		return nil
	}
	return &u
}

// Outcome summarizes a consumed stream.
type Outcome struct {
	FinalText          string // last result text, else last message text, trimmed
	ResultIsError      bool
	LastErrorMsg       string
	LastErrorDetail    string // fuller scrubbed error detail (up to 600 runes) for terminal classification
	Usage              Usage
	TurnCount          int
	ToolCalls          int
	FirstEventMS       *int64 // ms from start to the first stdout line; nil if none
	ToolMS             *int64 // exact union of active tool execution spans; nil if unmeasured
	ToolTimingComplete bool   // true when all tool spans paired cleanly without truncation/orphans
	BoardRead          *bool  // tri-state observed read of /inputs/_board.md (nil when uninstrumented/partial)
	LastToolName       string
	Phase              string
	LastAction         string
}
