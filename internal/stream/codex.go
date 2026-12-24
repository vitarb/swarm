package stream

import (
	"strconv"
	"strings"
)

// codexDriver parses `codex exec --json` output.
type codexDriver struct{}

func (codexDriver) Name() string { return "codex" }

// NewTracker returns a tracker with Codex's stricter completion rules: the
// answer counts only after turn.completed, and an oversized line after the
// last message may have been the real answer.
func (codexDriver) NewTracker(maxLineBytes int) *Tracker {
	t := newTracker("codex", maxLineBytes)
	t.codex = true
	return t
}

func (codexDriver) Parse(line []byte) []Event {
	obj := decodeObject(line)
	switch typ := str(obj, "type"); typ {
	case "thread.started":
		return []Event{{Kind: KindInit, Summary: "Codex thread started", RawType: typ}}
	case "turn.started":
		return []Event{{Kind: KindThinking, Summary: "Reasoning...", RawType: typ}}
	case "item.started", "item.completed":
		return codexItem(typ, child(obj, "item"))
	case "turn.completed":
		return []Event{codexTurnCompleted(obj)}
	case "turn.failed", "error":
		return []Event{codexError(typ, obj)}
	}
	return nil
}

func codexItem(typ string, item object) []Event {
	started := typ == "item.started"
	switch str(item, "type") {
	case "command_execution":
		return []Event{codexCommand(started, item)}
	case "file_change":
		ev := Event{
			Kind: KindToolEnd, ToolName: "file_change", ToolCallID: str(item, "id"),
			Summary: "file_change: " + changedPaths(item), EditPaths: extractCodexFileChangePaths(item),
			RawType: typ,
		}
		if started {
			ev.Kind = KindToolStart
		}
		return []Event{ev}
	case "agent_message":
		if started {
			return nil
		}
		text := str(item, "text")
		summary := "Response"
		if text != "" {
			summary = runePrefix(firstLine(text), 120)
		}
		return []Event{{Kind: KindMessage, Text: text, Summary: summary, RawType: typ}}
	}
	// reasoning items are dropped: turn.started already counts the turn.
	return nil
}

// changedPaths previews up to three paths of a file_change item.
func changedPaths(item object) string {
	var paths []string
	seen := 0
	for _, c := range list(item, "changes") {
		change, ok := c.(object)
		if !ok {
			continue
		}
		if seen++; seen > 3 {
			break
		}
		if p := str(change, "path"); p != "" {
			paths = append(paths, p)
		}
	}
	return or(strings.Join(paths, ", "), "files")
}

func codexCommand(started bool, item object) Event {
	command := str(item, "command")
	if command != "" {
		command = unwrapShellCommand(command)
	}
	summary := shellPreview(command)
	ev := Event{Kind: KindToolStart, ToolName: "shell", ToolCallID: str(item, "id"), Summary: summary, RawType: "item.started"}
	if started {
		// A heredoc file write inside the command previews its code live.
		ev.File, ev.Code = extractBashHeredocPreview(command)
		if p := extractBashHeredocTarget(command); p != "" {
			ev.EditPaths = []string{p}
		}
		ev.ReadsBoard = shellReadsBoard(command)
		return ev
	}
	ev.Kind, ev.RawType = KindToolEnd, "item.completed"
	if p := extractBashHeredocTarget(command); p != "" {
		ev.EditPaths = []string{p}
	}
	ev.ReadsBoard = shellReadsBoard(command)
	code, ok := integer(item, "exit_code")
	switch {
	case ok && code == 1 && isEmptySearchExit(command, item):
		ev.Summary = summary + " (no matches)"
	case ok && code != 0:
		ev.IsError = true
		exit := "exit " + strconv.FormatInt(code, 10)
		ev.Text = exit
		ev.Summary = summary + " (" + exit + ")"
		if reason := shellFailureReason(item); reason != "" {
			ev.Text += ": " + reason
			ev.Summary += " — " + reason
		}
	}
	if rawOut := or(str(item, "aggregated_output"), str(item, "output"), str(item, "stdout"), str(item, "stderr")); rawOut != "" {
		ev.Output = clipShellOutput(rawOut, ev.IsError)
	}
	return ev
}

// shellPreview joins a multi-line command into one line for the preview.
// Heredoc bodies are redacted first: the joined preview ends up in the
// persistent event log.
func shellPreview(command string) string {
	command = redactHeredocBody(command)
	var parts []string
	for _, l := range splitLines(command) {
		if l = strings.TrimSpace(l); l != "" {
			parts = append(parts, l)
		}
	}
	return compactArgPreview("shell", strings.Join(parts, "; "))
}

func codexTurnCompleted(obj object) Event {
	u := child(obj, "usage")
	return Event{
		Kind: KindUsage, Summary: "Turn completed", UsageDelta: true, RawType: "turn.completed",
		Usage: usageOrNil(Usage{
			InputTokens:     count(u, "input_tokens"),
			OutputTokens:    count(u, "output_tokens"),
			CacheReadTokens: count(u, "cached_input_tokens"),
			ReasoningTokens: count(u, "reasoning_output_tokens"),
		}),
	}
}

// codexError reads the message of turn.failed and error events, which put it
// in error.message, in a string error, or in a top-level message.
func codexError(typ string, obj object) Event {
	msg := str(obj, "message")
	if e := child(obj, "error"); e != nil {
		msg = or(str(e, "message"), msg)
	} else if e := str(obj, "error"); strings.TrimSpace(e) != "" {
		msg = e
	}
	return Event{
		Kind: KindError, IsError: true, RawType: typ,
		Summary: runePrefix(or(msg, "Codex error"), 200), Text: msg,
	}
}
