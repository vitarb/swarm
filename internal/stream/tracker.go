package stream

import (
	"errors"
	"fmt"
	"strings"
)

// DefaultMaxLineBytes bounds one stdout line, newline included.
const DefaultMaxLineBytes = 4 * 1024 * 1024

var (
	// ErrIncomplete: the stream ended in a state where its last answer may be
	// partial.
	ErrIncomplete = errors.New("incomplete output")
	// ErrNoOutput: the stream ended without any answer text.
	ErrNoOutput = errors.New("no final output")
)

// validationError carries the full, user-facing message while matching one
// of the sentinels above with errors.Is.
type validationError struct {
	kind error
	msg  string
}

func (e *validationError) Error() string { return e.msg }
func (e *validationError) Unwrap() error { return e.kind }

// Tracker decides whether a session produced a publishable final answer.
// Feed it every transformed event in order.
type Tracker struct {
	Harness         string
	MaxLineBytes    int
	LastResultText  string
	LastMessageText string
	ResultIsError   bool
	LastErrorMsg    string
	LastErrorDetail string // bounded terminal error detail (up to 600 runes), cleared on recovery
	// ErrorAfterOutput: an error event arrived after the last message and no
	// clean result followed, so the last message may be a stale partial.
	ErrorAfterOutput bool
	// OversizedAfterOutput: a line too long to parse was dropped after the
	// last message; only Codex treats that as a possibly lost answer.
	OversizedAfterOutput bool
	// TurnCompleted is Codex's completion marker; unused by other harnesses.
	TurnCompleted bool

	codex bool // a Codex session is complete only with turn.completed
}

func newTracker(harness string, maxLineBytes int) *Tracker {
	return &Tracker{Harness: harness, MaxLineBytes: maxLineBytes}
}

// Observe folds one event into the completion state.
func (t *Tracker) Observe(ev Event) {
	if t.codex && ev.Kind == KindThinking && ev.RawType == "turn.started" {
		t.TurnCompleted = false
		t.OversizedAfterOutput = false
		t.ErrorAfterOutput = false
	}
	t.observe(ev)
	if t.codex && ev.RawType == "turn.completed" {
		t.TurnCompleted = true
		t.ErrorAfterOutput = false
		t.LastErrorDetail = ""
	}
}

func (t *Tracker) observe(ev Event) {
	switch ev.Kind {
	case KindMessage:
		if ev.Text != "" {
			t.LastMessageText = ev.Text
			t.OversizedAfterOutput = false
			t.ErrorAfterOutput = false
		}
	case KindResult:
		if ev.IsError {
			t.ResultIsError = true
			if msg := or(ev.Text, ev.Summary); msg != "" {
				t.LastErrorMsg = msg
				t.LastErrorDetail = runePrefix(msg, 600)
			}
			return
		}
		t.ResultIsError = false
		t.ErrorAfterOutput = false
		t.LastErrorDetail = ""
		if ev.Text != "" {
			t.LastResultText = ev.Text
			t.OversizedAfterOutput = false
		}
	case KindError:
		t.ErrorAfterOutput = true
		t.LastErrorMsg = or(ev.Summary, ev.Text, t.LastErrorMsg)
		if detail := or(ev.Text, ev.Summary); detail != "" {
			t.LastErrorDetail = runePrefix(detail, 600)
		}
	}
}

// byteSize renders a byte limit in the largest unit that divides it.
func byteSize(n int) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// OversizedLine records that a line over MaxLineBytes was skipped. Other
// harnesses ignore it: Pi's oversized agent_end only repeats the message
// that message_end already delivered.
func (t *Tracker) OversizedLine() {
	if t.codex {
		t.OversizedAfterOutput = true
	}
}

// FinalText is the answer as it stands: the last result, else the last
// message, trimmed.
func (t *Tracker) FinalText() string {
	return strings.TrimSpace(or(t.LastResultText, t.LastMessageText))
}

// Validate returns the final answer, or an error matching ErrIncomplete or
// ErrNoOutput when it must not be published. eventsHint names the events
// log in the message.
func (t *Tracker) Validate(eventsHint string) (string, error) {
	detail := ""
	if t.LastErrorMsg != "" {
		detail = ": " + t.LastErrorMsg
	}
	if t.codex && !t.TurnCompleted {
		return "", &validationError{ErrIncomplete, fmt.Sprintf(
			"codex exited before turn.completed%s; refusing to publish incomplete progress output (see %s)",
			detail, eventsHint)}
	}
	if t.codex && t.LastResultText == "" && t.OversizedAfterOutput {
		return "", &validationError{ErrIncomplete, fmt.Sprintf(
			"codex emitted an oversized stdout event exceeding %s after the last recorded message; "+
				"refusing to publish incomplete output", byteSize(t.MaxLineBytes))}
	}
	if t.LastResultText == "" && t.ErrorAfterOutput {
		return "", &validationError{ErrIncomplete, fmt.Sprintf(
			"%s emitted an error event after the last recorded message%s; refusing to publish incomplete output (see %s)",
			t.Harness, detail, eventsHint)}
	}
	final := t.FinalText()
	if final == "" {
		return "", &validationError{ErrNoOutput, fmt.Sprintf(
			"%s returned no final output; check %s", t.Harness, eventsHint)}
	}
	return final, nil
}
