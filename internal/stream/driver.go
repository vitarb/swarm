package stream

import "fmt"

// Driver parses one harness's stdout lines. A driver keeps state across lines
// (tool-call ids to names, seen steps), so use a fresh one per session.
type Driver interface {
	Name() string
	// Parse turns one line into events. Lines that are not JSON objects, or
	// carry nothing the driver knows, yield none; fields of an unexpected
	// type are ignored.
	Parse(line []byte) []Event
	// NewTracker returns the session completion state machine for this harness.
	NewTracker(maxLineBytes int) *Tracker
}

// Harnesses lists the supported harness names.
var Harnesses = [...]string{"claude", "codex", "agy", "pi"}

// NewDriver returns a fresh driver for a harness name.
func NewDriver(harness string) (Driver, error) {
	switch harness {
	case "claude":
		return &claudeDriver{toolNames: map[string]string{}}, nil
	case "codex":
		return codexDriver{}, nil
	case "agy":
		return newAgyDriver(), nil
	case "pi":
		return piDriver{}, nil
	}
	return nil, fmt.Errorf("unsupported harness driver: %s", harness)
}
