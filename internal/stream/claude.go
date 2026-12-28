package stream

import (
	"regexp"
	"strings"
)

// claudeDiagnostic picks the line of a failed tool's output that says why.
var claudeDiagnostic = regexp.MustCompile(`(?i)^(?:\w*Error\b|FAIL:|fatal:)|\b(?:permission denied|no such file|` +
	`command not found|panicked at|exit (?:code|status))\b`)

// claudeDriver parses Claude Code's stream-json output.
type claudeDriver struct {
	toolNames map[string]string // tool_use id -> tool name, to label tool_result
}

func (d *claudeDriver) Name() string { return "claude" }

func (d *claudeDriver) NewTracker(maxLineBytes int) *Tracker {
	return newTracker("claude", maxLineBytes)
}

func (d *claudeDriver) Parse(line []byte) []Event {
	obj := decodeObject(line)
	switch str(obj, "type") {
	case "system":
		if str(obj, "subtype") == "init" {
			return []Event{{Kind: KindInit, Summary: "Session initialized", RawType: "system"}}
		}
	case "assistant":
		return d.assistant(child(obj, "message"))
	case "user":
		return d.user(child(obj, "message"))
	case "error":
		msg := str(child(obj, "error"), "message")
		if msg == "" {
			msg = str(obj, "message")
		}
		if msg == "" {
			msg = str(obj, "error")
		}
		if msg == "" {
			msg = "error"
		}
		return []Event{{Kind: KindError, IsError: true, Summary: "Error: " + runePrefix(firstLine(msg), 120), Text: msg, RawType: "error"}}
	case "result":
		return []Event{claudeResult(obj)}
	}
	return nil
}

func claudeUsage(o object) *Usage {
	return usageOrNil(Usage{
		InputTokens:      count(o, "input_tokens"),
		OutputTokens:     count(o, "output_tokens"),
		CacheReadTokens:  count(o, "cache_read_input_tokens"),
		CacheWriteTokens: count(o, "cache_creation_input_tokens"),
	})
}

// assistant turns one assistant line into thinking, tool_start and message
// events. Its usage is the message's spend and rides on the first event
// only. Claude Code writes a message with several content blocks as several
// lines, each repeating the message's usage, so the usage carries the
// message id and counts once per message.
func (d *claudeDriver) assistant(msg object) []Event {
	usage := claudeUsage(child(msg, "usage"))
	var events []Event
	add := func(ev Event) {
		ev.RawType, ev.UsageDelta = "assistant", true
		if len(events) == 0 {
			ev.Usage, ev.UsageID = usage, str(msg, "id")
		}
		events = append(events, ev)
	}
	var texts []string
	for _, item := range list(msg, "content") {
		block, _ := item.(object)
		switch str(block, "type") {
		case "thinking":
			add(Event{Kind: KindThinking, Summary: "Thinking..."})
		case "tool_use":
			add(d.toolUse(block))
		case "text":
			if txt := str(block, "text"); txt != "" {
				texts = append(texts, txt)
			}
		}
	}
	if joined := strings.TrimSpace(strings.Join(texts, "\n")); joined != "" {
		add(Event{Kind: KindMessage, Summary: runePrefix(firstLine(joined), 120), Text: joined})
	}
	if len(events) == 0 && usage != nil {
		add(Event{Kind: KindUsage, Summary: "Turn usage"})
	}
	return events
}

func (d *claudeDriver) toolUse(block object) Event {
	name := or(str(block, "name"), "tool")
	id := str(block, "id")
	if id != "" {
		if len(d.toolNames) > 512 {
			clear(d.toolNames) // bounds memory if results never arrive
		}
		d.toolNames[id] = name
	}
	file, code := extractCodePreview(name, block["input"])
	return Event{
		Kind: KindToolStart, ToolName: name, ToolCallID: id,
		Summary: compactArgPreview(name, block["input"]), File: file, Code: code,
		EditPaths: extractEditPaths(name, block["input"]), ReadsBoard: extractBoardRead(name, block["input"]),
	}
}

// user turns tool_result blocks into tool_end events.
func (d *claudeDriver) user(msg object) []Event {
	var events []Event
	for _, item := range list(msg, "content") {
		if block, _ := item.(object); str(block, "type") == "tool_result" {
			events = append(events, d.toolResult(block))
		}
	}
	return events
}

func (d *claudeDriver) toolResult(block object) Event {
	isErr := isTrue(block, "is_error")
	id := str(block, "tool_use_id")
	name := d.toolNames[id]
	delete(d.toolNames, id)
	rawOut := ""
	if isErr || isShellTool(name) {
		rawOut = claudeErrorDetail(block["content"])
	}
	detail := ""
	if isErr {
		detail = rawOut
	}
	diagnostic := runePrefix(lastDiagnostic(detail), 180)
	label := or(name, "Tool")
	summary := "Tool completed"
	switch {
	case diagnostic != "":
		summary = label + " failed: " + diagnostic
	case isErr:
		summary = label + " failed"
	}
	ev := Event{
		Kind: KindToolEnd, ToolName: name, ToolCallID: id, IsError: isErr,
		Summary: summary, Text: runePrefix(detail, 300), RawType: "user",
	}
	if isShellTool(name) && rawOut != "" {
		ev.Output = clipShellOutput(rawOut, isErr)
	}
	return ev
}

// claudeErrorDetail flattens tool_result content: a string, or a list of
// {text} parts.
func claudeErrorDetail(content any) string {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var parts []string
		for _, item := range c {
			if p, ok := item.(object); ok {
				parts = append(parts, str(p, "text"))
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

// lastDiagnostic is the last non-blank line that looks like a diagnostic,
// else the last non-blank line: tool output usually ends with the cause.
func lastDiagnostic(detail string) string {
	var lines []string
	for _, l := range splitLines(detail) {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if claudeDiagnostic.MatchString(lines[i]) {
			return lines[i]
		}
	}
	if len(lines) > 0 {
		return lines[len(lines)-1]
	}
	return ""
}

func claudeResult(obj object) Event {
	subtype := str(obj, "subtype")
	isErr := isTrue(obj, "is_error") || strings.HasPrefix(subtype, "error")
	summary := "Completed"
	switch {
	case subtype != "":
		summary = "Completed (" + subtype + ")"
	case isErr:
		summary = "Error"
	}
	return Event{
		Kind: KindResult, Summary: summary, Text: str(obj, "result"), IsError: isErr,
		Usage: claudeUsage(child(obj, "usage")), RawType: "result",
	}
}
