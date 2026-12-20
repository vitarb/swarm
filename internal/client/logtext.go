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

// renderLog turns the stream log's JSON lines into readable lines: time since
// the first event, kind, tool, elapsed duration, summary, and bounded shell
// output tails (compact 1-line tail on success by default; full captured tail
// on failure or when verbose is true).
func renderLog(data []byte) string {
	return renderLogWithOptions(data, false)
}

func renderLogWithOptions(data []byte, verbose bool) string {
	var b strings.Builder
	renderer := logRenderer{verbose: verbose}
	for line := range bytes.Lines(data) {
		renderer.line(&b, line)
	}
	return b.String()
}

// logRenderer keeps the first event's time across lines and chunks.
type logRenderer struct {
	t0      time.Time
	verbose bool
}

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
		slow := e.DurationMS != nil && *e.DurationMS >= 1000
		if e.Output == "" && !slow && !r.verbose {
			return nil
		}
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
	if e.Kind == "tool_end" && e.DurationMS != nil {
		dur := formatToolDuration(*e.DurationMS)
		if text != "" {
			text += " (" + dur + ")"
		} else {
			text = "(" + dur + ")"
		}
	}
	if _, err := fmt.Fprintf(w, "%7s  %-11s %s\n", "+"+duration(int64(e.T.Sub(r.t0)/time.Second)), kind, firstLine(text)); err != nil {
		return err
	}
	if e.Output != "" {
		lines := outputLines(e.Output)
		if !e.Error && !r.verbose && len(lines) > 1 {
			lines = lines[len(lines)-1:]
		}
		for _, outLine := range lines {
			if _, err := fmt.Fprintf(w, "            | %s\n", outLine); err != nil {
				return err
			}
		}
	}
	return nil
}

func outputLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func formatToolDuration(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
	}
	return duration(ms / 1000)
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
