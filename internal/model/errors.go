package model

import (
	"errors"
	"fmt"
)

// Sentinel errors returned (wrapped) by Validate and Apply. Callers tell cases
// apart with errors.Is; the server maps them to HTTP status codes.
var (
	ErrSeq       = errors.New("model: event out of sequence")
	ErrUnknown   = errors.New("model: not found")
	ErrDuplicate = errors.New("model: already exists")
	ErrIllegal   = errors.New("model: not allowed in this state")
	ErrBudget    = errors.New("model: budget exceeded")
	ErrClosed    = errors.New("model: run is closed")
	ErrInvalid   = errors.New("model: invalid")
)

// refusal is an error of this package: its kind is a sentinel above, its
// reason says what was wrong in words a caller can be shown as they are.
type refusal struct {
	kind   error
	reason string
}

func (e *refusal) Error() string { return e.kind.Error() + ": " + e.reason }
func (e *refusal) Unwrap() error { return e.kind }

func errf(sentinel error, format string, args ...any) error {
	return &refusal{kind: sentinel, reason: fmt.Sprintf(format, args...)}
}

// Reason is what a refusal of this package says, without the sentinel's or
// the event's prefix, for a message to whoever made the call; err's text
// for any other error.
func Reason(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return r.reason
	}
	return err.Error()
}

func invalid(format string, args ...any) error { return errf(ErrInvalid, format, args...) }
