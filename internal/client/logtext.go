package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
)

// kindLabel shortens the stream log's event kinds for reading.
var kindLabel = map[string]string{
	"init":       "start",
	"thinking":   "think",
	"tool_start": "tool",
	"tool_end":   "tool done",
	"message":    "say",
	"result":     "result",
	"error":      "error",
}

// renderLog turns the stream log's JSON lines into one short line per event:
// time since the first event, kind, tool and summary. A tool that completed
// normally adds nothing to the line that started it, so only failures are
// shown. A line that is not an event is shown as it is.
func renderLog(data []byte) string {
	var b strings.Builder
	var renderer logRenderer
	for line := range bytes.Lines(data) {
		renderer.line(&b, line)
	}
	return b.String()
}

// logRenderer keeps the first event's time across lines and chunks.
type logRenderer struct{ t0 time.Time }

func (r *logRenderer) line(w io.Writer, line []byte) error {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	var e api.LogEvent
	if json.Unmarshal(line, &e) != nil || e.Kind == "" {
		_, err := fmt.Fprintf(w, "%s\n", line)
		return err
	}
	if r.t0.IsZero() {
		r.t0 = e.T
	}
	if e.Kind == "tool_end" && !e.Error {
		return nil
	}
	kind := kindLabel[e.Kind]
	if kind == "" {
		kind = e.Kind
	}
	if e.Error {
		kind = strings.TrimSuffix(kind, " done") + " failed"
	}
	text := e.Summary
	if e.Tool != "" {
		text = strings.TrimSpace(e.Tool + "  " + text)
	}
	_, err := fmt.Fprintf(w, "%7s  %-11s %s\n", "+"+duration(int64(e.T.Sub(r.t0)/time.Second)), kind, firstLine(text))
	return err
}

// duration renders whole seconds compactly: 9s, 3m05s, 1h02m.
func duration(sec int64) string {
	switch {
	case sec < 60:
		return fmt.Sprintf("%ds", max(sec, 0))
	case sec < 3600:
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	}
	return fmt.Sprintf("%dh%02dm", sec/3600, sec%3600/60)
}
