package stream

import "strings"

// piDriver parses `pi --mode json` output.
type piDriver struct{}

func (piDriver) Name() string { return "pi" }

// NewTracker returns the base tracker: an oversized agent_end only repeats
// the answer message_end already delivered, while an unrecovered model error
// after the last message still blocks a stale answer.
func (piDriver) NewTracker(maxLineBytes int) *Tracker {
	return newTracker("pi", maxLineBytes)
}

func (piDriver) Parse(line []byte) []Event {
	obj := decodeObject(line)
	switch typ := str(obj, "type"); typ {
	case "agent_start":
		return []Event{{Kind: KindInit, Summary: "Pi agent started", RawType: typ}}
	case "turn_start":
		return []Event{{Kind: KindThinking, Summary: "Reasoning...", RawType: typ}}
	case "tool_execution_start":
		tool := or(str(obj, "toolName"), str(obj, "name"), "tool")
		file, code := extractCodePreview(tool, obj["args"])
		callID := or(str(obj, "toolCallId"), str(obj, "tool_call_id"), str(obj, "id"))
		return []Event{{
			Kind: KindToolStart, ToolName: tool, ToolCallID: callID,
			Summary: compactArgPreview(tool, obj["args"]), File: file, Code: code,
			EditPaths: extractEditPaths(tool, obj["args"]), ReadsBoard: extractBoardRead(tool, obj["args"]),
			RawType: typ,
		}}
	case "tool_execution_end":
		return []Event{piToolEnd(obj)}
	case "message_end":
		return piMessageEnd(child(obj, "message"))
	case "agent_end":
		return []Event{piAgentEnd(obj)}
	}
	return nil
}

func piToolEnd(obj object) Event {
	tool := or(str(obj, "toolName"), str(obj, "name"), "tool")
	isErr := isTrue(obj, "isError")
	rawOut := ""
	if isErr || isShellTool(tool) {
		switch res := firstOf(obj["result"], obj["error"]).(type) {
		case object:
			rawOut = or(piText(res["content"]), str(res, "output"), str(res, "stdout"), str(res, "message"))
		case string:
			rawOut = res
		}
	}
	detail := ""
	if isErr {
		detail = runePrefix(strings.TrimSpace(rawOut), 300)
	}
	ev := toolEndEvent(tool, isErr, detail, "tool_execution_end")
	if isShellTool(tool) && rawOut != "" {
		ev.Output = clipShellOutput(rawOut, isErr)
	}
	ev.ToolCallID = or(str(obj, "toolCallId"), str(obj, "tool_call_id"), str(obj, "id"))
	return ev
}

func piMessageEnd(msg object) []Event {
	if str(msg, "role") != "assistant" {
		return nil
	}
	text := piText(msg["content"])
	ev := Event{Usage: piUsage(child(msg, "usage")), UsageDelta: true, RawType: "message_end"}
	switch {
	case str(msg, "stopReason") == "error":
		errMsg := or(str(msg, "errorMessage"), "Pi model error")
		ev.Kind, ev.IsError, ev.Summary, ev.Text = KindError, true, runePrefix(errMsg, 200), errMsg
	case text != "":
		ev.Kind, ev.Summary, ev.Text = KindMessage, runePrefix(firstLine(text), 120), text
	case ev.Usage != nil:
		ev.Kind, ev.Summary = KindUsage, "Turn usage"
	default:
		return nil
	}
	return []Event{ev}
}

// piAgentEnd reports the run's last assistant message as the result.
func piAgentEnd(obj object) Event {
	text, isErr := "", false
	messages := list(obj, "messages")
	for i := len(messages) - 1; i >= 0; i-- {
		msg, _ := messages[i].(object)
		if str(msg, "role") != "assistant" {
			continue
		}
		text = piText(msg["content"])
		if str(msg, "stopReason") == "error" {
			isErr = true
			text = or(str(msg, "errorMessage"), text, "Pi model error")
		}
		break
	}
	summary := "Pi completed"
	if isErr {
		summary = "Pi failed"
	}
	return Event{Kind: KindResult, Text: text, IsError: isErr, Summary: summary, RawType: "agent_end"}
}

// piText joins the text blocks of a message's content.
func piText(content any) string {
	if s, ok := content.(string); ok {
		return strings.TrimSpace(s)
	}
	var parts []string
	for _, item := range asList(content) {
		if block, _ := item.(object); str(block, "type") == "text" && str(block, "text") != "" {
			parts = append(parts, str(block, "text"))
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func piUsage(u object) *Usage {
	return usageOrNil(Usage{
		InputTokens:      count(u, "input", "inputTokens"),
		OutputTokens:     count(u, "output", "outputTokens"),
		CacheReadTokens:  count(u, "cacheRead", "cacheReadTokens"),
		CacheWriteTokens: count(u, "cacheWrite", "cacheWriteTokens"),
	})
}
