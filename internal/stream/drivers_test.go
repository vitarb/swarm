package stream

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Parser cases per harness driver.

type m = map[string]any

func newDriver(t *testing.T, harness string) Driver {
	t.Helper()
	d, err := NewDriver(harness)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func parse(t *testing.T, d Driver, v any) []Event {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return d.Parse(b)
}

func parseOne(t *testing.T, d Driver, v any) Event {
	t.Helper()
	evs := parse(t, d, v)
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1: %+v", len(evs), evs)
	}
	return evs[0]
}

func kinds(evs []Event) string {
	var ks []string
	for _, e := range evs {
		ks = append(ks, string(e.Kind))
	}
	return strings.Join(ks, ",")
}

func TestNewDriverIsAFixedSwitch(t *testing.T) {
	for _, h := range Harnesses {
		if d := newDriver(t, h); d.Name() != h {
			t.Errorf("NewDriver(%q).Name() = %q", h, d.Name())
		}
	}
	if _, err := NewDriver("nonexistent-harness"); err == nil {
		t.Error("unknown harness accepted")
	}
}

func TestClaudeMultiBlockAndErrorResult(t *testing.T) {
	d := newDriver(t, "claude")
	evs := parse(t, d, m{"type": "assistant", "message": m{
		"content": []any{
			m{"type": "thinking", "thinking": "Inspecting module"},
			m{"type": "tool_use", "id": "tu_1", "name": "Edit", "input": m{"file_path": "/workspace/a.py"}},
			m{"type": "tool_use", "id": "tu_2", "name": "Bash", "input": m{"command": "pytest"}},
			m{"type": "text", "text": "Running checks."},
		},
		"usage": m{"input_tokens": 120, "cache_read_input_tokens": 40, "output_tokens": 30},
	}})
	if got := kinds(evs); got != "thinking,tool_start,tool_start,message" {
		t.Fatalf("kinds = %s", got)
	}
	if evs[1].Summary != "Edit: /workspace/a.py" || evs[2].Summary != "Bash: pytest" {
		t.Errorf("summaries %q %q", evs[1].Summary, evs[2].Summary)
	}
	withUsage := 0
	for _, e := range evs {
		if e.Usage != nil {
			withUsage++
			if !e.UsageDelta || e.Usage.InputTokens != (Count{120, true}) {
				t.Errorf("usage event %+v", e)
			}
		}
	}
	if withUsage != 1 {
		t.Errorf("usage attached %d times, want once", withUsage)
	}

	res := parse(t, d, m{"type": "user", "message": m{"content": []any{
		m{"type": "tool_result", "tool_use_id": "tu_1", "content": "ok"},
		m{"type": "tool_result", "tool_use_id": "tu_2", "is_error": true, "content": "exit status 1"},
	}}})
	if len(res) != 2 || res[0].ToolName != "Edit" || res[0].IsError || res[1].ToolName != "Bash" || !res[1].IsError ||
		!strings.Contains(res[1].Summary, "exit status 1") {
		t.Errorf("tool results %+v", res)
	}

	ev := parseOne(t, d, m{"type": "result", "subtype": "error_max_turns", "result": "Reached turn limit",
		"usage": m{"input_tokens": 500, "output_tokens": 200}})
	if ev.Kind != KindResult || !ev.IsError || ev.UsageDelta {
		t.Errorf("error result %+v", ev)
	}
}

func TestClaudeFailurePreviewKeepsTrailingDiagnostic(t *testing.T) {
	d := newDriver(t, "claude")
	parse(t, d, m{"type": "assistant", "message": m{"content": []any{m{"type": "tool_use", "id": "tu_tail", "name": "Bash"}}}})
	ev := parseOne(t, d, m{"type": "user", "message": m{"content": []any{m{
		"type": "tool_result", "tool_use_id": "tu_tail", "is_error": true,
		"content": []any{
			m{"text": "Preparing tests\n" + strings.Repeat("progress\n", 50)},
			m{"text": "AssertionError: unexpected result\ncleanup complete"},
		},
	}}}})
	if ev.ToolName != "Bash" || !ev.IsError || ev.Summary != "Bash failed: AssertionError: unexpected result" {
		t.Errorf("got %+v", ev)
	}
}

func TestCodexReasoningOutputTokensPreserved(t *testing.T) {
	d := newDriver(t, "codex")
	ev := parseOne(t, d, m{
		"type": "turn.completed",
		"usage": m{
			"input_tokens":            1200,
			"cached_input_tokens":     800,
			"output_tokens":           300,
			"reasoning_output_tokens": 180,
		},
	})
	if ev.Usage == nil || ev.Usage.ReasoningTokens != (Count{180, true}) || ev.Usage.OutputTokens != (Count{300, true}) {
		t.Fatalf("codex reasoning usage = %+v, want reasoning=180 output=300", ev.Usage)
	}
	evZero := parseOne(t, d, m{
		"type":  "turn.completed",
		"usage": m{"input_tokens": 100, "output_tokens": 20, "reasoning_output_tokens": 0},
	})
	if evZero.Usage == nil || !evZero.Usage.ReasoningTokens.Set || evZero.Usage.ReasoningTokens.N != 0 {
		t.Fatalf("codex honest zero reasoning usage = %+v, want Set=true N=0", evZero.Usage)
	}
	evAbsent := parseOne(t, d, m{
		"type":  "turn.completed",
		"usage": m{"input_tokens": 100, "output_tokens": 20},
	})
	if evAbsent.Usage == nil || evAbsent.Usage.ReasoningTokens.Set {
		t.Fatalf("codex absent reasoning usage = %+v, want Set=false", evAbsent.Usage)
	}
}

func TestClaudeToolNameMapIsBounded(t *testing.T) {
	d := newDriver(t, "claude")
	var blocks []any
	for i := range 515 {
		blocks = append(blocks, m{"type": "tool_use", "id": fmt.Sprint("t", i), "name": fmt.Sprint("N", i)})
	}
	parse(t, d, m{"type": "assistant", "message": m{"content": blocks}})
	// Inserting t513 found 513 entries (> 512) and cleared the map first.
	res := parse(t, d, m{"type": "user", "message": m{"content": []any{
		m{"type": "tool_result", "tool_use_id": "t0"},
		m{"type": "tool_result", "tool_use_id": "t513"},
		m{"type": "tool_result", "tool_use_id": "t514"},
	}}})
	if res[0].ToolName != "" || res[1].ToolName != "N513" || res[2].ToolName != "N514" {
		t.Errorf("names %q %q %q", res[0].ToolName, res[1].ToolName, res[2].ToolName)
	}
}

func TestCodexReasoningFileChangeErrorAndUsage(t *testing.T) {
	d := newDriver(t, "codex")
	if evs := parse(t, d, m{"type": "item.completed", "item": m{"type": "reasoning", "text": "hm"}}); len(evs) != 0 {
		t.Errorf("reasoning emitted %+v", evs)
	}
	if ev := parseOne(t, d, m{"type": "turn.started"}); ev.Kind != KindThinking {
		t.Errorf("turn.started -> %s", ev.Kind)
	}
	start := parseOne(t, d, m{"type": "item.started", "item": m{"type": "file_change", "changes": []any{m{"path": "a.py", "kind": "update"}}}})
	end := parseOne(t, d, m{"type": "item.completed", "item": m{"type": "file_change", "status": "completed", "changes": []any{m{"path": "a.py"}}}})
	if start.Kind != KindToolStart || end.Kind != KindToolEnd || end.Summary != "file_change: a.py" {
		t.Errorf("file_change %+v %+v", start, end)
	}
	if ev := parseOne(t, d, m{"type": "error", "error": "rate limited"}); ev.Kind != KindError || !strings.Contains(ev.Summary, "rate limited") {
		t.Errorf("error %+v", ev)
	}
	ev := parseOne(t, d, m{"type": "turn.completed", "usage": m{"input_tokens": 0, "cached_input_tokens": 200, "output_tokens": 80}})
	if ev.Usage == nil || ev.Usage.InputTokens != (Count{0, true}) || ev.Usage.CacheReadTokens != (Count{200, true}) || !ev.UsageDelta {
		t.Errorf("usage %+v", ev.Usage)
	}
}

func TestCodexShellPreviewUnwrapsLaunchers(t *testing.T) {
	d := newDriver(t, "codex")
	for _, tc := range []struct{ launcher, quote string }{
		{"/usr/bin/bash -lc", "'"}, {"/bin/bash -lc", `"`}, {"bash -lc", "'"}, {"sh -c", `"`},
	} {
		item := m{"type": "command_execution", "command": tc.launcher + " " + tc.quote + "set -o pipefail\n\npython3 -m unittest" + tc.quote}
		for _, typ := range []string{"item.started", "item.completed"} {
			ev := parseOne(t, d, m{"type": typ, "item": item})
			if ev.Summary != "shell: set -o pipefail; python3 -m unittest" || ev.IsError {
				t.Errorf("%s %s: %+v", tc.launcher, typ, ev)
			}
		}
	}
}

func TestCodexFailedShellPreviewKeepsDiagnosticTail(t *testing.T) {
	d := newDriver(t, "codex")
	for _, tc := range []struct {
		fields m
		reason string
	}{
		{m{"aggregated_output": "Traceback:\nAssertionError: wrong value\n\nswarm-check: failed\n"}, "AssertionError: wrong value"},
		{m{"stderr": "could not open input.txt\nswarm-check: failed"}, "could not open input.txt"},
		{m{"output": "ERROR: missing dependency\ncleanup completed"}, "ERROR: missing dependency"},
	} {
		item := m{"type": "command_execution", "exit_code": 1,
			"command": "/usr/bin/bash -lc 'python3 -m unittest " + strings.Repeat("long_test_module", 20) + "'"}
		for k, v := range tc.fields {
			item[k] = v
		}
		ev := parseOne(t, d, m{"type": "item.completed", "item": item})
		if !ev.IsError || !strings.HasPrefix(ev.Summary, "shell: python3 -m unittest ") || len([]rune(ev.Summary)) > 220 ||
			!strings.HasSuffix(ev.Summary, "(exit 1) — "+tc.reason) || ev.Text != "exit 1: "+tc.reason {
			t.Errorf("%v: %+v", tc.fields, ev)
		}
	}
}

func TestCodexEmptySearchExit(t *testing.T) {
	d := newDriver(t, "codex")
	for _, tc := range []struct {
		command string
		status  int
		output  m
		empty   bool
	}{
		{"nl -ba src/swarm/trace.py | sed -n '594,625p'; rg -n 'def missing' src/", 1, m{"aggregated_output": "531 except BrokenPipeError:"}, true},
		{"sh -c 'echo setup\nenv LC_ALL=C grep missing input 2>/dev/null; '", 1, nil, true},
		{"LC_ALL=C fgrep 'a; b\n&& c' input", 1, nil, true},
		{"python3 -m unittest && rg -n foo", 1, nil, false},
		{"pytest; rg -n foo", 1, nil, false},
		{"cargo test | rg -n foo", 1, nil, false},
		{"swarm-check pytest; rg -n foo", 1, nil, false},
		{"rg -n foo || grep foo", 1, nil, false},
		{"rg -n '[' src/", 2, m{"stderr": "rg: regex parse error"}, false},
		{"rg foo", -1, nil, false},
		{"set -e; python3 fail.py; rg -n foo", 1, nil, false},
		{"set -o errexit\nrg -n foo", 1, nil, false},
		{"set -uxe; rg -n foo", 1, nil, false},
		{"cat <<EOF\nrg -n foo\nEOF\nrg -n foo", 1, nil, false},
		{"rg -n foo", 1, m{"stderr": "rg: missing: No such file"}, false},
		{"grep foo input", 1, m{"output": "grep: input: Permission denied"}, false},
		{"rg -n foo", 1, m{"aggregated_output": "AssertionError: stop"}, false},
		{"rg -n foo", 1, m{"output": "swarm-check: failed"}, false},
		{"rg -n foo", 1, m{"stderr": "bash: rg: command not found"}, false},
		{"command python3 -c 'raise SystemExit(1)'; grep never /dev/null", 1, nil, false},
		{"false; grep never /dev/null", 1, nil, false},
		{"sed -i 's/a/b/' file.py; rg -n foo", 1, nil, false},
		{"echo hi > out.txt; rg -n foo", 1, nil, false},
	} {
		item := m{"type": "command_execution", "command": tc.command, "exit_code": tc.status}
		for k, v := range tc.output {
			item[k] = v
		}
		ev := parseOne(t, d, m{"type": "item.completed", "item": item})
		if ev.IsError == tc.empty {
			t.Errorf("%q status %d: is_error=%v", tc.command, tc.status, ev.IsError)
		}
		if tc.empty && (!strings.HasSuffix(ev.Summary, "(no matches)") || ev.Text != "") {
			t.Errorf("%q: %+v", tc.command, ev)
		}
	}
}

func TestCodexFailurePreviewIgnoresSourceAndZeroCounts(t *testing.T) {
	d := newDriver(t, "codex")
	for _, tc := range []struct {
		fields m
		reason string
	}{
		{m{"aggregated_output": "148 except OSError:\nPermission denied"}, "Permission denied"},
		{m{"aggregated_output": "0 failures in setup\nRuntimeError: boom\n0 errors"}, "RuntimeError: boom"},
		{m{"stderr": "fatal: bad revision", "aggregated_output": "AssertionError: other"}, "fatal: bad revision"},
		{m{"aggregated_output": "148 except OSError:\n  raise RuntimeError(\"fail\")\n\"error\": \"failure\",\nitem.get(\"error\")\nswarm-check: failed"}, "swarm-check: failed"},
		{m{"aggregated_output": "148 except OSError:"}, ""},
	} {
		item := m{"type": "command_execution", "command": "nl -ba a.py", "exit_code": 1}
		for k, v := range tc.fields {
			item[k] = v
		}
		ev := parseOne(t, d, m{"type": "item.completed", "item": item})
		want := "exit 1"
		if tc.reason != "" {
			want += ": " + tc.reason
		}
		if !ev.IsError || ev.Text != want {
			t.Errorf("%v: text %q, want %q", tc.fields, ev.Text, want)
		}
	}
}

func TestCodexSuccessfulShellPreviewOmitsOutput(t *testing.T) {
	ev := parseOne(t, newDriver(t, "codex"), m{"type": "item.completed", "item": m{
		"type": "command_execution", "command": "bash -lc 'python3 -m unittest'", "exit_code": 0,
		"aggregated_output": "ERROR: expected fixture output",
	}})
	if ev.IsError || ev.Summary != "shell: python3 -m unittest" || ev.Text != "" {
		t.Errorf("got %+v", ev)
	}
}

func TestAgyStreamParsingEdgeCases(t *testing.T) {
	d := newDriver(t, "agy")
	ev := parseOne(t, d, m{"event": "step_update", "step_update": m{
		"step_id": "s1", "step_type": "tool", "state": "ACTIVE", "tool_name": "run_command",
		"arguments": m{"command": "python3 -m unittest"},
	}})
	if ev.Kind != KindToolStart || !strings.Contains(ev.Summary, "run_command") {
		t.Errorf("active %+v", ev)
	}
	if evs := parse(t, d, m{"event": "step_update", "step_update": m{
		"step_id": "s1", "step_type": "tool", "state": "ACTIVE", "tool_name": "run_command",
	}}); len(evs) != 0 {
		t.Errorf("repeated ACTIVE not deduplicated: %+v", evs)
	}
	ev = parseOne(t, d, m{"event": "step_update", "step_update": m{
		"step_id": "s2", "step_type": "tool", "state": "ERROR", "tool": "read_file", "error": "access denied",
	}})
	if ev.Kind != KindToolEnd || !ev.IsError {
		t.Errorf("string tool field %+v", ev)
	}
	ev = parseOne(t, d, m{"event": "result", "result": m{
		"status": "SUCCESS", "response": "AgY done.", "usage": m{"input_tokens": 0, "output_tokens": 0},
	}})
	if ev.Kind != KindResult || ev.Text != "AgY done." || ev.Usage == nil ||
		ev.Usage.InputTokens != (Count{0, true}) || ev.Usage.OutputTokens != (Count{0, true}) {
		t.Errorf("result %+v", ev)
	}
}

func TestAgyResultUsesFinalAgentResponseTurn(t *testing.T) {
	d := newDriver(t, "agy")
	// Earlier narration turn.
	parse(t, d, m{"event": "step_update", "step_update": m{
		"step_index": 3, "step_type": "agent_response", "state": "ACTIVE", "text_delta": "Running build now...",
	}})
	parse(t, d, m{"event": "step_update", "step_update": m{
		"step_index": 3, "step_type": "agent_response", "state": "DONE",
	}})
	// Final summary turn split across deltas.
	parse(t, d, m{"event": "step_update", "step_update": m{
		"step_index": 9, "step_type": "agent_response", "state": "ACTIVE", "text_delta": "Completed review.\n",
	}})
	parse(t, d, m{"event": "step_update", "step_update": m{
		"step_index": 9, "step_type": "agent_response", "state": "DONE", "text_delta": "VERDICT: ACCEPTED\n",
	}})
	// AgY CLI concatenates all turns in result.response.
	ev := parseOne(t, d, m{"event": "result", "result": m{
		"status":   "SUCCESS",
		"response": "Running build now...\nCompleted review.\nVERDICT: ACCEPTED\n",
	}})
	want := "Completed review.\nVERDICT: ACCEPTED"
	if ev.Kind != KindResult || ev.Text != want {
		t.Fatalf("multi-turn result text = %q, want %q", ev.Text, want)
	}

	// Non-suffix result.response falls back verbatim so alternative formats never lose text.
	ev2 := parseOne(t, d, m{"event": "result", "result": m{
		"status":   "SUCCESS",
		"response": "Independent final response.",
	}})
	if ev2.Text != "Independent final response." {
		t.Fatalf("non-suffix fallback text = %q, want verbatim response", ev2.Text)
	}
}

func TestAgyToolErrorUsesMatchingCallTarget(t *testing.T) {
	d := newDriver(t, "agy")
	for _, step := range []int{1, 2} {
		parse(t, d, m{"event": "step_update", "step_update": m{
			"step_index": step, "step_type": "tool", "state": "ACTIVE", "tool_name": "read_file",
			"tool_input": m{"Path": fmt.Sprint("/share/missing", step)},
		}})
	}
	for _, tc := range []struct {
		step int
		msg  string
	}{{2, "file does not exist"}, {1, "no such file"}} {
		ev := parseOne(t, d, m{"event": "step_update", "step_update": m{
			"step_index": tc.step, "step_type": "tool", "state": "DONE", "tool_name": "read_file",
			"output": m{"type": "TOOL_ERROR", "message": tc.msg},
		}})
		if want := fmt.Sprintf("ENOENT: %s: /share/missing%d", tc.msg, tc.step); !ev.IsError || ev.Text != want {
			t.Errorf("step %d: text %q, want %q", tc.step, ev.Text, want)
		}
	}
}

func TestAgyToolResultFormatsPayloadAndCallPaths(t *testing.T) {
	d := newDriver(t, "agy")
	parse(t, d, m{"event": "tool_call", "call": m{"id": "call-1", "name": "read_file", "arguments": m{"path": "/share/call-path"}}})
	for _, tc := range []struct {
		id, msg string
		payload m
		path    string
	}{
		{"call-1", "not found", nil, "/share/call-path"},
		{"call-2", "ENOENT", m{"path": "/share/payload-path"}, "/share/payload-path"},
	} {
		errObj := m{"type": "TOOL_ERROR", "message": tc.msg}
		for k, v := range tc.payload {
			errObj[k] = v
		}
		ev := parseOne(t, d, m{"event": "tool_result", "tool_use_id": tc.id, "tool_name": "read_file", "error": errObj})
		if !ev.IsError || !strings.Contains(ev.Summary, tc.msg) || !strings.Contains(ev.Summary, tc.path) ||
			strings.Contains(ev.Text, "TOOL_ERROR") {
			t.Errorf("%s: %+v", tc.id, ev)
		}
	}
}

func TestAgyStateIsBounded(t *testing.T) {
	d := newAgyDriver()
	call := func(i int) {
		b, _ := json.Marshal(m{"event": "tool_call", "call": m{"id": i, "name": "r", "arguments": m{"path": fmt.Sprint("/p", i)}}})
		d.Parse(b)
	}
	result := func(i int) Event {
		b, _ := json.Marshal(m{"event": "tool_result", "call_id": i, "tool_name": "r", "error": "boom"})
		return d.Parse(b)[0]
	}
	for i := range 1025 {
		call(i)
	}
	// The 1025th call evicted the oldest target (first in, first out).
	if got := result(0).Text; got != "boom" {
		t.Errorf("evicted call kept its target: %q", got)
	}
	if got := result(1).Text; got != "boom: /p1" {
		t.Errorf("call 1 text %q", got)
	}
	if got := result(1024).Text; got != "boom: /p1024" {
		t.Errorf("newest call text %q", got)
	}

	for i := range 1026 {
		b, _ := json.Marshal(m{"event": "step_update", "step_update": m{"step_index": i, "step_type": "tool", "state": "ACTIVE"}})
		d.Parse(b)
	}
	// Adding step 1025 found 1025 seen steps (> 1024) and cleared the set, so
	// step 0 counts as new again while step 1025 is still deduplicated.
	again := func(i int) int {
		b, _ := json.Marshal(m{"event": "step_update", "step_update": m{"step_index": i, "step_type": "tool", "state": "ACTIVE"}})
		return len(d.Parse(b))
	}
	if again(0) != 1 || again(1025) != 0 {
		t.Error("seen-steps set not cleared at its bound")
	}
}

func TestPiStreamParsingUsageAndErrors(t *testing.T) {
	d := newDriver(t, "pi")
	ev := parseOne(t, d, m{"type": "message_end", "message": m{
		"role": "assistant", "content": []any{m{"type": "text", "text": "Pi finished."}}, "usage": m{"input": 0, "output": 45},
	}})
	if ev.Text != "Pi finished." || ev.Usage == nil || ev.Usage.InputTokens != (Count{0, true}) ||
		ev.Usage.OutputTokens != (Count{45, true}) || !ev.UsageDelta {
		t.Errorf("message %+v", ev)
	}
	ev = parseOne(t, d, m{"type": "message_end", "message": m{
		"role": "assistant", "stopReason": "error", "errorMessage": "quota exceeded", "usage": m{"input": 10, "output": 0},
	}})
	if !ev.IsError || !ev.UsageDelta {
		t.Errorf("error message %+v", ev)
	}
	ev = parseOne(t, d, m{"type": "agent_end", "messages": []any{m{"role": "assistant", "stopReason": "error", "errorMessage": "upstream failed"}}})
	if ev.Kind != KindResult || !ev.IsError {
		t.Errorf("agent_end %+v", ev)
	}
}
