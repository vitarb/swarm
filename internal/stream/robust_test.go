package stream

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Malformed and odd-typed input has no recorded golden: the contract is only
// that nothing panics, the odd field or line is ignored, and later lines are
// still processed.

func TestOddInputIsSkippedAndStreamContinues(t *testing.T) {
	finals := map[string]string{
		"claude": `{"type":"result","subtype":"success","result":"FINAL"}`,
		"codex":  `{"type":"item.completed","item":{"type":"agent_message","text":"FINAL"}}`,
		"agy":    `{"event":"result","result":{"status":"SUCCESS","response":"FINAL"}}`,
		"pi":     `{"type":"message_end","message":{"role":"assistant","content":"FINAL"}}`,
	}
	common := []string{
		"\xe2\x82 \xff invalid utf-8",
		`{"type":"x","n":NaN}`,
		`{"type":"x","n":` + strings.Repeat("9", 5000) + `}`,
		`{"type":"x","s":"\ud800 lone surrogate"}`,
		strings.Repeat("[", 20000) + strings.Repeat("]", 20000),
		`{"type":"a","type":"b"}`,
		`[1,2]`, `"s"`, `null`, `{`, ``,
	}
	odd := map[string][]string{
		"claude": {
			`{"type":"assistant","message":"oops"}`,
			`{"type":"assistant","message":{"content":"str","usage":{"input_tokens":true}}}`,
			`{"type":"assistant","message":{"content":[5,{"type":"tool_use","id":7,"name":{"a":1},"input":[1]},{"type":"text","text":5}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":[1],"is_error":"yes","content":{"a":1}}]}}`,
			`{"type":"result","subtype":{"x":1},"result":5,"usage":"bad"}`,
		},
		"codex": {
			`{"type":"item.completed","item":"x"}`,
			`{"type":"item.completed","item":{"type":"file_change","changes":5}}`,
			`{"type":"item.completed","item":{"type":"file_change","changes":[{"path":5},"x",null]}}`,
			`{"type":"item.completed","item":{"type":"command_execution","command":["ls"],"exit_code":true}}`,
			`{"type":"item.completed","item":{"type":"command_execution","command":"rg x","exit_code":1e400,"stderr":5}}`,
			`{"type":"turn.failed","error":5,"message":{"m":1}}`,
			`{"type":"turn.completed","usage":{"input_tokens":1.5,"output_tokens":99999999999999999999}}`,
		},
		"agy": {
			`{"event":5}`,
			`{"event":"step_update","step_update":"x"}`,
			`{"event":"step_update","step_update":{"step_index":true,"step_type":"tool","state":5,"tool_name":{"n":1}}}`,
			`{"event":"step_update","step_update":{"step_index":[1],"step_type":"tool","state":"DONE","error":true,"tool_info":"x"}}`,
			`{"event":"tool_call","tool":5,"call":[1],"args":{"path":7}}`,
			`{"event":"tool_result","call_id":{"a":1},"error":{"message":5,"path":[]}}`,
			`{"event":"message","message":{"content":[5,null,{"text":5}]}}`,
			`{"event":"result","result":{"status":5,"usage":[1]}}`,
		},
		"pi": {
			`{"type":5}`,
			`{"type":"message_end","message":"str"}`,
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":5}],"usage":{"input":true}}}`,
			`{"type":"tool_execution_end","isError":1,"result":5}`,
			`{"type":"tool_execution_end","isError":true,"result":{"content":[{"type":"text","text":[1]}],"message":5}}`,
			`{"type":"agent_end","messages":"x"}`,
			`{"type":"agent_end","messages":[5,{"role":"assistant","errorMessage":{"m":1},"stopReason":"error"}]}`,
		},
	}
	for _, h := range Harnesses {
		for _, bad := range append(common, odd[h]...) {
			input := bad + "\n" + finals[h] + "\n"
			if h == "codex" {
				input += `{"type":"turn.completed"}` + "\n"
			}
			tr, out := consume(t, h, 0, input, Hooks{})
			if out.FinalText != "FINAL" {
				t.Errorf("%s after %.60q: final %q", h, bad, out.FinalText)
			}
			if _, err := tr.Validate("events.jsonl"); err != nil {
				t.Errorf("%s after %.60q: %v", h, bad, err)
			}
		}
	}
}

// One odd field does not cost the whole line: the rest of it is still used
// (the first implementation dropped such lines).
func TestOddFieldDoesNotLoseTheLine(t *testing.T) {
	for _, tc := range []struct{ harness, line, want string }{
		{"pi", `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":5},{"type":"text","text":"kept"}]}}`, "kept"},
		{"pi", `{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":[1]},{"type":"text","text":"kept"}]}]}`, "kept"},
		{"codex", `{"type":"item.completed","item":{"type":"file_change","changes":[{"path":5},{"path":"a.py"}]}}`, "file_change: a.py"},
		{"claude", `{"type":"assistant","message":{"content":[{"type":"text","text":5},{"type":"text","text":"kept"}]}}`, "kept"},
	} {
		evs := newDriver(t, tc.harness).Parse([]byte(tc.line))
		if len(evs) != 1 || (evs[0].Text != tc.want && evs[0].Summary != tc.want) {
			t.Errorf("%s %s: %+v", tc.harness, tc.line, evs)
		}
	}
}

func TestExitCodeFailsOnlyAsNonZeroInteger(t *testing.T) {
	d := newDriver(t, "codex")
	for code, isErr := range map[string]bool{"0": false, "2": true, "-1": true, "true": false, `"1"`: false, "1.5": false, "null": false} {
		line := `{"type":"item.completed","item":{"type":"command_execution","command":"make","exit_code":` + code + `}}`
		if evs := d.Parse([]byte(line)); len(evs) != 1 || evs[0].IsError != isErr {
			t.Errorf("exit_code %s: %+v", code, evs)
		}
	}
}

func TestOversizedMessageUnits(t *testing.T) {
	for limit, want := range map[int]string{4 << 20: "4 MiB", 3 << 10: "3 KiB", 256: "256 bytes", 1<<20 + 1: "1048577 bytes"} {
		if got := byteSize(limit); got != want {
			t.Errorf("byteSize(%d) = %q, want %q", limit, got, want)
		}
	}
}

// FuzzParse checks that no driver panics on arbitrary lines. Seeds are the
// fixture lines; run longer with `go test -fuzz FuzzParse ./internal/stream/`.
func FuzzParse(f *testing.F) {
	paths, _ := filepath.Glob(filepath.Join("testdata", "streams", "*.jsonl"))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			f.Add(append([]byte(nil), sc.Bytes()...))
		}
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		for _, h := range Harnesses {
			d, _ := NewDriver(h)
			d.Parse(line)
			d.Parse(line) // second pass exercises per-session state
		}
	})
}
