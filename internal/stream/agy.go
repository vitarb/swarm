package stream

import (
	"strings"
)

// agyDriver parses Antigravity's JSONL output: either step_update records
// (current CLI) or flat tool_call/tool_result/message records.
type agyDriver struct {
	seenActive   map[string]bool             // step ids already announced as ACTIVE
	doneResp     map[string]bool             // agent_response step ids already completed
	respText     map[string]*strings.Builder // streamed text_delta per agent_response step
	lastRespText string                      // last non-empty completed agent_response turn text
	targets      *targetMemo                 // call id -> path the call was about
}

func newAgyDriver() *agyDriver {
	return &agyDriver{
		seenActive: map[string]bool{},
		doneResp:   map[string]bool{},
		respText:   map[string]*strings.Builder{},
		targets:    newTargetMemo(1024),
	}
}

func (d *agyDriver) Name() string { return "agy" }

func (d *agyDriver) NewTracker(maxLineBytes int) *Tracker {
	return newTracker("agy", maxLineBytes)
}

func (d *agyDriver) Parse(line []byte) []Event {
	obj := decodeObject(line)
	name := or(str(obj, "event"), str(obj, "type"))
	switch name {
	case "init", "session_init", "start", "ready":
		return []Event{{Kind: KindInit, Summary: "AgY session ready", RawType: name}}
	case "step_update":
		return d.stepUpdate(name, child(obj, "step_update"))
	case "thought", "thinking", "reasoning":
		return []Event{{Kind: KindThinking, Summary: "Thinking...", RawType: name}}
	case "tool_call", "tool_use", "tool_start", "function_call":
		return []Event{d.toolCall(name, obj)}
	case "tool_result", "tool_end", "function_response":
		return []Event{d.toolResult(name, obj)}
	case "assistant", "message", "text":
		return agyMessage(name, obj)
	case "result":
		return d.result(name, obj)
	case "error":
		msg := or(str(obj, "message"), str(obj, "error"), "AgY error")
		return []Event{{Kind: KindError, IsError: true, Summary: runePrefix(msg, 200), Text: msg, RawType: name}}
	}
	return nil
}

func (d *agyDriver) stepUpdate(name string, su object) []Event {
	stype := str(su, "step_type")
	state := strings.ToUpper(str(su, "state"))
	if stype == "agent_response" {
		stepKey, hasKey := idKey(firstOf(su["step_index"], su["step_id"]))
		if delta := str(su, "text_delta"); delta != "" && hasKey {
			if len(d.respText) > 256 {
				clear(d.respText)
			}
			b := d.respText[stepKey]
			if b == nil {
				b = &strings.Builder{}
				d.respText[stepKey] = b
			}
			b.WriteString(delta)
		}
		if state != "DONE" {
			return nil
		}
		if hasKey {
			if b := d.respText[stepKey]; b != nil {
				if txt := strings.TrimSpace(b.String()); txt != "" {
					d.lastRespText = txt
				}
				delete(d.respText, stepKey)
			}
		}
		ev := Event{Kind: KindThinking, Summary: "Agent turn completed", RawType: name + ":agent_response:done"}
		ev.Usage = agyUsage(child(su, "usage"))
		ev.UsageDelta = ev.Usage != nil
		if hasKey {
			// Replayed completions may correct usage, but never start a new turn.
			ev.UsageID = "step:" + stepKey
			if d.doneResp[stepKey] {
				if ev.Usage == nil {
					return nil
				}
				ev.Kind, ev.Summary = KindUsage, "Turn usage"
			}
			d.doneResp[stepKey] = true
		}
		return []Event{ev}
	}
	if stype != "tool" {
		return nil
	}
	step := su["step_index"]
	if step == nil {
		step = su["step_id"]
	}
	stepKey, hasKey := idKey(step)
	info := child(su, "tool_info")
	tool := or(str(su, "tool_name"), str(info, "name"), str(su, "name"), "tool")
	args := firstOf(su["tool_input"], info["parameters"], su["arguments"], su["input"], su["summary"])
	switch state {
	case "ACTIVE":
		if hasKey {
			if d.seenActive[stepKey] {
				return nil // the CLI repeats ACTIVE while a step streams
			}
			if len(d.seenActive) > 1024 {
				clear(d.seenActive)
			}
			d.seenActive[stepKey] = true
		}
		d.targets.remember("step", step, args)
		file, code := extractCodePreview(tool, args)
		callID := ""
		if hasKey {
			callID = "step:" + stepKey
		}
		return []Event{{
			Kind: KindToolStart, ToolName: tool, ToolCallID: callID,
			Summary: compactArgPreview(tool, args), File: file, Code: code,
			EditPaths: extractEditPaths(tool, args), ReadsBoard: extractBoardRead(tool, args),
			RawType: name + ":tool:active",
		}}
	case "DONE", "ERROR", "FAILED", "CANCELLED":
		delete(d.seenActive, stepKey)
		callTarget := d.targets.take("step", step)
		errVal := firstOf(su["error"], info["error"])
		result := firstOf(su["output"], info["output"], su["result"])
		lower := strings.ToLower(state)
		isErr := state != "DONE" || isTrue(su, "is_error") || errVal != nil || isToolError(result)
		detail := ""
		if isErr {
			target := or(toolTarget(args), toolTarget(su), callTarget)
			detail = toolErrorDetail(firstOf(errVal, result, su["summary"], lower), target)
		}
		ev := toolEndEvent(tool, isErr, detail, name+":tool:"+lower)
		if isShellTool(tool) {
			if rawOut := extractOutputText(firstOf(result, errVal)); rawOut != "" {
				ev.Output = clipShellOutput(rawOut, isErr)
			}
		}
		if hasKey {
			ev.ToolCallID = "step:" + stepKey
		}
		return []Event{ev}
	}
	return nil
}

func (d *agyDriver) toolCall(name string, obj object) Event {
	toolObj := child(obj, "tool")
	if toolObj == nil {
		toolObj = child(obj, "call")
	}
	if toolObj == nil {
		toolObj = obj
	}
	// "tool" or "call" may also be just the tool's name.
	tool := or(str(toolObj, "name"), str(obj, "tool_name"), str(obj, "tool"), str(obj, "call"), str(obj, "name"), "tool")
	args := firstOf(toolObj["arguments"], toolObj["input"], toolObj["args"], obj["args"])
	rawID := firstID(toolObj["id"], toolObj["call_id"], obj["tool_use_id"], obj["call_id"], obj["id"])
	d.targets.remember("call", rawID, args)
	callID := ""
	if k, ok := idKey(rawID); ok {
		callID = "call:" + k
	}
	file, code := extractCodePreview(tool, args)
	return Event{
		Kind: KindToolStart, ToolName: tool, ToolCallID: callID,
		Summary: compactArgPreview(tool, args), File: file, Code: code,
		EditPaths: extractEditPaths(tool, args), ReadsBoard: extractBoardRead(tool, args),
		RawType: name,
	}
}

func (d *agyDriver) toolResult(name string, obj object) Event {
	tool := or(str(obj, "tool_name"), str(obj, "name"), "tool")
	rawID := firstID(obj["tool_use_id"], obj["call_id"], obj["id"])
	callTarget := d.targets.take("call", rawID)
	errVal := firstOf(obj["error"])
	result := firstOf(obj["output"], obj["result"], obj["message"])
	isErr := isTrue(obj, "is_error") || errVal != nil || isToolError(result)
	detail := ""
	if isErr {
		argTarget := toolTarget(firstOf(obj["arguments"], obj["input"], obj["args"]))
		detail = toolErrorDetail(firstOf(errVal, result), or(toolTarget(obj), argTarget, callTarget))
	}
	ev := toolEndEvent(tool, isErr, detail, name)
	if isShellTool(tool) {
		if rawOut := extractOutputText(firstOf(result, errVal)); rawOut != "" {
			ev.Output = clipShellOutput(rawOut, isErr)
		}
	}
	if k, ok := idKey(rawID); ok {
		ev.ToolCallID = "call:" + k
	}
	return ev
}

func toolEndEvent(tool string, isErr bool, detail, rawType string) Event {
	summary := tool + " completed"
	switch {
	case isErr && detail != "":
		summary = tool + " failed: " + runePrefix(firstLine(detail), 140)
	case isErr:
		summary = tool + " failed"
	}
	return Event{Kind: KindToolEnd, ToolName: tool, IsError: isErr, Summary: summary, Text: detail, RawType: rawType}
}

func agyMessage(name string, obj object) []Event {
	content := obj["content"]
	if msg := child(obj, "message"); msg != nil {
		content = msg["content"]
	} else if content == nil {
		content = obj["text"]
	}
	text := agyText(content)
	if text == "" {
		return nil
	}
	return []Event{{Kind: KindMessage, Text: text, Summary: runePrefix(firstLine(text), 120), RawType: name}}
}

func agyUsage(usage object) *Usage {
	if len(usage) == 0 {
		return nil
	}
	pick := func(snake, camel string) Count { return count(usage, snake, camel) }
	return usageOrNil(Usage{
		InputTokens:      pick("input_tokens", "inputTokens"),
		OutputTokens:     pick("output_tokens", "outputTokens"),
		CacheReadTokens:  pick("cache_read_tokens", "cacheReadTokens"),
		CacheWriteTokens: pick("cache_write_tokens", "cacheWriteTokens"),
		ReasoningTokens:  pick("thinking_tokens", "thinkingTokens"),
	})
}

func (d *agyDriver) result(name string, obj object) []Event {
	terminal := child(obj, "result")
	if terminal == nil {
		return nil
	}
	status := str(terminal, "status")
	usage := child(terminal, "usage")
	if len(usage) == 0 {
		usage = child(obj, "usage")
	}
	text := or(str(terminal, "response"), str(terminal, "error"))
	if status == "SUCCESS" && d.lastRespText != "" {
		// AgY's result.response concatenates every agent_response turn in the
		// session. When earlier narration turns were prepended before the last
		// completed agent_response turn, keep only that final turn as Result.
		if trimmed := strings.TrimSpace(text); len(trimmed) > len(d.lastRespText) && strings.HasSuffix(trimmed, d.lastRespText) {
			text = d.lastRespText
		}
	}
	return []Event{{
		Kind: KindResult, IsError: status != "SUCCESS", RawType: name,
		Text:    text,
		Summary: "AgY result: " + or(status, "unknown"),
		Usage:   agyUsage(usage),
	}}
}

// agyText joins the text of a string or a list of strings and {text} parts.
func agyText(content any) string {
	switch c := content.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var parts []string
		for _, item := range c {
			s, ok := item.(string)
			if !ok {
				s = str(asObject(item), "text")
			}
			if s != "" {
				parts = append(parts, s)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

func asObject(v any) object {
	o, _ := v.(object)
	return o
}

// toolTarget is the path a tool call was about, if its payload names one.
func toolTarget(payload any) string {
	o := asObject(payload)
	for _, key := range []string{"file_path", "path", "Path", "target_path", "target"} {
		if v := strings.TrimSpace(str(o, key)); v != "" {
			return v
		}
	}
	return ""
}

func isToolError(v any) bool {
	return str(asObject(v), "type") == "TOOL_ERROR"
}

// toolErrorDetail renders a tool error with the path it concerned and an
// ENOENT tag for missing files, so later error classification sees "not found".
func toolErrorDetail(errVal any, target string) string {
	if o, ok := errVal.(object); ok {
		target = or(toolTarget(o), target)
		errVal = firstOf(o["message"], o["text"], o["type"])
	}
	message := agyText(errVal)
	lower := strings.ToLower(message)
	for _, marker := range []string{"file does not exist", "no such file", "enoent", "not found"} {
		if strings.Contains(lower, marker) {
			if !strings.Contains(lower, "enoent") {
				message = "ENOENT: " + message
			}
			break
		}
	}
	if target != "" && !strings.Contains(message, target) {
		if message != "" {
			message += ": " + target
		} else {
			message = target
		}
	}
	return runePrefix(message, 300)
}
