package stream

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// Ports of tests/test_aspects.py and the stream cases of
// tests/test_runner_lifecycle.py (CodexStreamFinalizationTests).

func line(v any) string {
	b, _ := json.Marshal(v)
	return string(b) + "\n"
}

func agentMsg(text string) string {
	return line(m{"type": "item.completed", "item": m{"type": "agent_message", "text": text}})
}

func consume(t *testing.T, harness string, limit int, input string, hooks Hooks) (*Tracker, Outcome) {
	t.Helper()
	c := &Consumer{Driver: newDriver(t, harness), MaxLineBytes: limit, Hooks: hooks}
	tr, out, err := c.Consume(strings.NewReader(input), nil)
	if err != nil {
		t.Fatal(err)
	}
	return tr, out
}

func TestTransformRunsBeforeTrackerAndObservers(t *testing.T) {
	type seen struct{ kind, summary, phase string }
	var observed []seen
	idle := 0
	hooks := Hooks{
		Transform: func(ev Event) Event {
			ev.Summary = strings.ReplaceAll(ev.Summary, "SECRET", "[REDACTED]")
			ev.Text = strings.ReplaceAll(ev.Text, "SECRET", "[REDACTED]")
			return ev
		},
		Observe: func(ev Event, p *Progress) { observed = append(observed, seen{string(ev.Kind), ev.Summary, p.Phase}) },
		Idle:    func(*Progress) { idle++ },
	}
	input := "\n" + line(m{"type": "thread.started"}) + line(m{"type": "turn.started"}) +
		agentMsg("Hello SECRET world") +
		line(m{"type": "turn.completed", "usage": m{"input_tokens": 12, "output_tokens": 5}})
	tr, out := consume(t, "codex", 0, input, hooks)

	if idle != 1 {
		t.Errorf("idle = %d, want 1", idle)
	}
	if final, err := tr.Validate("events.jsonl"); err != nil || final != "Hello [REDACTED] world" || out.FinalText != final {
		t.Errorf("final %q %q %v", final, out.FinalText, err)
	}
	if out.TurnCount != 1 || out.Usage.InputTokens != (Count{12, true}) || out.Usage.OutputTokens != (Count{5, true}) {
		t.Errorf("outcome %+v", out)
	}
	want := seen{"message", "Hello [REDACTED] world", "writing"}
	found := false
	for _, s := range observed {
		found = found || s == want
	}
	if !found {
		t.Errorf("observed %+v, missing %+v", observed, want)
	}
}

func TestOversizedLineDrainsForCodexAndPi(t *testing.T) {
	huge := `{"type":"pad","data":"` + strings.Repeat("X", 512) + "\"}\n"
	codex := line(m{"type": "turn.started"}) + agentMsg("partial") + huge + line(m{"type": "turn.completed"})
	tr, _ := consume(t, "codex", 256, codex, Hooks{})
	if _, err := tr.Validate("events.jsonl"); !errors.Is(err, ErrIncomplete) || !strings.Contains(err.Error(), "oversized stdout event") {
		t.Errorf("codex: %v", err)
	}

	pi := line(m{"type": "message_end", "message": m{"role": "assistant", "content": []any{m{"type": "text", "text": "pi answer"}}}}) + huge
	tr, out := consume(t, "pi", 256, pi, Hooks{})
	if final, err := tr.Validate("events.jsonl"); err != nil || final != "pi answer" || out.FinalText != "pi answer" {
		t.Errorf("pi: %q %v", final, err)
	}
}

func TestLineLimitCountsTheNewline(t *testing.T) {
	// "abc\n" fits a 4-byte limit and "abcd\n" does not; a final "abcd" with
	// no newline fits. Codex's tracker records the skipped line.
	for input, want := range map[string]struct {
		idle      int
		oversized bool
	}{
		"abc\nabcd\n":          {1, true},
		"abc\nabcd":            {2, false},
		"abc\nabcdefgh\nabc\n": {2, true},
	} {
		idle := 0
		c := &Consumer{Driver: newDriver(t, "codex"), MaxLineBytes: 4, Hooks: Hooks{Idle: func(*Progress) { idle++ }}}
		tr, _, err := c.Consume(strings.NewReader(input), nil)
		if err != nil || idle != want.idle || tr.OversizedAfterOutput != want.oversized {
			t.Errorf("%q: idle %d oversized %v err %v", input, idle, tr.OversizedAfterOutput, err)
		}
	}
}

func TestScrubRunsBeforeParse(t *testing.T) {
	c := &Consumer{Driver: newDriver(t, "pi"), Scrub: func(b []byte) []byte {
		return bytes.ReplaceAll(b, []byte("hunter2"), []byte("[REDACTED]"))
	}}
	input := line(m{"type": "message_end", "message": m{"role": "assistant", "content": "pw hunter2"}})
	_, out, err := c.Consume(strings.NewReader(input), nil)
	if err != nil || out.FinalText != "pw [REDACTED]" {
		t.Errorf("final %q %v", out.FinalText, err)
	}
}

func TestFirstEventLatencyAndDefaults(t *testing.T) {
	start := time.Unix(1000, 0)
	clock := start.Add(1500 * time.Microsecond) // 1.5ms rounds half to even: 2
	c := &Consumer{Driver: newDriver(t, "claude"), Now: func() time.Time { return clock }}
	_, out, err := c.Consume(strings.NewReader("noise\n"), NewProgress("claude", start))
	if err != nil || out.FirstEventMS == nil || *out.FirstEventMS != 2 {
		t.Fatalf("first event %v %v", out.FirstEventMS, err)
	}
	if out.Phase != "starting" || out.LastAction != "Launching claude" {
		t.Errorf("defaults %+v", out)
	}
	// Clock behind the start clamps to 0; nil progress starts now.
	_, out, _ = (&Consumer{Driver: newDriver(t, "claude")}).Consume(strings.NewReader(""), nil)
	if out.FirstEventMS != nil || out.LastAction != "Launching claude" {
		t.Errorf("empty stream %+v", out)
	}
	c.Now = func() time.Time { return start.Add(-time.Second) }
	_, out, _ = c.Consume(strings.NewReader("x\n"), NewProgress("claude", start))
	if *out.FirstEventMS != 0 {
		t.Errorf("negative latency %d", *out.FirstEventMS)
	}
}

func TestReadErrorIsReturned(t *testing.T) {
	boom := errors.New("pipe broke")
	r := io.MultiReader(strings.NewReader(agentMsg("before")), iotest.ErrReader(boom))
	tr, out, err := (&Consumer{Driver: newDriver(t, "codex")}).Consume(r, nil)
	if !errors.Is(err, boom) || tr.LastMessageText != "before" || out.FinalText != "before" {
		t.Errorf("err %v tracker %+v", err, tr)
	}
}

func TestUsageMergeAndAdd(t *testing.T) {
	var u Usage
	if u.HasAny() {
		t.Fatal("zero usage reports counters")
	}
	u.Add(&Usage{InputTokens: Count{10, true}})
	u.Add(&Usage{InputTokens: Count{5, true}, OutputTokens: Count{3, true}})
	if u.InputTokens != (Count{15, true}) || u.OutputTokens != (Count{3, true}) {
		t.Errorf("add %+v", u)
	}
	u.Merge(&Usage{InputTokens: Count{99, true}, CacheReadTokens: Count{4, true}})
	if u.InputTokens != (Count{99, true}) || u.OutputTokens != (Count{3, true}) || u.CacheReadTokens != (Count{4, true}) {
		t.Errorf("merge %+v", u)
	}
	b, _ := json.Marshal(u)
	if string(b) != `{"input_tokens":99,"output_tokens":3,"cache_read_tokens":4,"cache_write_tokens":null}` {
		t.Errorf("json %s", b)
	}
}

// Without a result line (a timeout, stop or crash) Claude's usage is the sum
// over messages, each counted once although Claude Code repeats a message's
// usage on every content-block line. The recorded session's two lines of
// msg_fixture_02 and one of msg_fixture_06 give these; the result line it
// ends with would have said output 216, a count the stream lines never carry.
func TestClaudeUsageWithoutResultCountsEachMessageOnce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "streams", "claude.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var kept strings.Builder
	for l := range strings.Lines(string(raw)) {
		if !strings.Contains(l, `"type":"result"`) {
			kept.WriteString(l)
		}
	}
	if kept.Len() == len(raw) {
		t.Fatal("the fixture has no result line to remove")
	}
	_, out := consume(t, "claude", 0, kept.String(), Hooks{})
	want := Usage{InputTokens: Count{4, true}, OutputTokens: Count{94, true},
		CacheReadTokens: Count{11950, true}, CacheWriteTokens: Count{1335, true}}
	if out.Usage != want {
		t.Errorf("usage %+v, want %+v", out.Usage, want)
	}
}

func TestAgyUsageWithoutResultCountsEachStepOnce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "streams", "agy.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var kept strings.Builder
	var dupStep string
	for l := range strings.Lines(string(raw)) {
		if strings.Contains(l, `"event":"result"`) {
			continue
		}
		kept.WriteString(l)
		if strings.Contains(l, `"step_index":3`) && strings.Contains(l, `"agent_response"`) {
			dupStep = l
		}
	}
	if dupStep == "" {
		t.Fatal("fixture missing step_index 3 agent_response")
	}
	// Repeat step 3 to prove UsageID deduplication prevents double-counting.
	kept.WriteString(dupStep)
	_, out := consume(t, "agy", 0, kept.String(), Hooks{})
	want := Usage{
		InputTokens:     Count{14484, true},
		OutputTokens:    Count{910, true},
		CacheReadTokens: Count{14781, true},
		ReasoningTokens: Count{748, true},
	}
	if out.TurnCount != 3 || out.ToolCalls != 2 {
		t.Errorf("replayed AgY step: got %d turns and %d calls", out.TurnCount, out.ToolCalls)
	}
	if out.Usage != want {
		t.Errorf("interrupted agy usage = %+v, want %+v (30,175 total processed)", out.Usage, want)
	}
}

func TestAgyThinkingTokensSparseCorrectionAndZeroVsAbsent(t *testing.T) {
	step := func(id int, u m) string {
		s := m{"step_index": id, "step_type": "agent_response", "state": "DONE"}
		if u != nil {
			s["usage"] = u
		}
		return line(m{"event": "step_update", "step_update": s})
	}
	// 1. Sparse thinking_tokens correction on step 1 must preserve earlier input/output/cache_read.
	// 2. Step 2 with explicit thinking_tokens=0 keeps ReasoningTokens.Set=true.
	input := step(1, m{"input_tokens": 100, "output_tokens": 40, "cache_read_tokens": 500}) +
		step(1, m{"thinking_tokens": 15}) +
		step(2, m{"input_tokens": 20, "output_tokens": 10, "thinking_tokens": 0})
	_, out := consume(t, "agy", 0, input, Hooks{})
	want := Usage{
		InputTokens:     Count{120, true},
		OutputTokens:    Count{50, true},
		CacheReadTokens: Count{500, true},
		ReasoningTokens: Count{15, true},
	}
	if out.TurnCount != 2 {
		t.Fatalf("got %d turns, want 2", out.TurnCount)
	}
	if out.Usage != want {
		t.Fatalf("usage = %+v, want %+v", out.Usage, want)
	}

	// 3. Explicit 0 on all steps preserves Set=true, N=0; absent keeps Set=false.
	_, zeroOut := consume(t, "agy", 0, step(1, m{"input_tokens": 10, "thinking_tokens": 0}), Hooks{})
	if !zeroOut.Usage.ReasoningTokens.Set || zeroOut.Usage.ReasoningTokens.N != 0 {
		t.Fatalf("explicit zero thinking_tokens lost: %+v", zeroOut.Usage.ReasoningTokens)
	}
	_, absentOut := consume(t, "agy", 0, step(1, m{"input_tokens": 10}), Hooks{})
	if absentOut.Usage.ReasoningTokens.Set {
		t.Fatalf("absent thinking_tokens should remain unset: %+v", absentOut.Usage.ReasoningTokens)
	}
}

func TestAgyUsageCorrectionsDoNotAddTurns(t *testing.T) {
	step := func(id any, output int) string {
		s := m{"step_index": id, "step_type": "agent_response", "state": "DONE"}
		if output != 0 {
			s["usage"] = m{"output_tokens": output}
		}
		return line(m{"event": "step_update", "step_update": s})
	}
	// A step may initially report no spend. Corrections replace only that
	// step's spend. Two responses without IDs are independent turns.
	input := step(0, 0) + step(0, 4) + step(1, 7) + step(0, 5) + step(1, 0) + step(nil, 2) + step(nil, 2)
	_, out := consume(t, "agy", 0, input, Hooks{})
	if out.TurnCount != 4 || out.Usage.OutputTokens != (Count{16, true}) {
		t.Fatalf("got %d turns and %+v", out.TurnCount, out.Usage)
	}
}

func TestStandaloneReplayOfRealFixtures(t *testing.T) {
	for _, tc := range []struct {
		harness, file, needle string
		tools                 int
		done                  bool
	}{
		{"claude", "claude.jsonl", "SWARM_CAPTURE_OK", 2, true},
		{"codex", "codex.jsonl", "SWARM_CAPTURE_OK", 3, true},
		{"agy", "agy.jsonl", "SWARM_CAPTURE_OK", 2, true},
		{"pi", "pi_error.jsonl", "ECONNREFUSED", 0, false},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "streams", tc.file))
		if err != nil {
			t.Fatal(err)
		}
		events := 0
		tr, out := consume(t, tc.harness, 0, string(raw), Hooks{Observe: func(Event, *Progress) { events++ }})
		final, verr := tr.Validate("events.jsonl")
		switch {
		case events == 0 || out.ToolCalls != tc.tools:
			t.Errorf("%s: %d events, %d tools", tc.file, events, out.ToolCalls)
		case tc.done && (verr != nil || !strings.Contains(final, tc.needle) || out.ResultIsError):
			t.Errorf("%s: final %q %v", tc.file, final, verr)
		case !tc.done && (!out.ResultIsError || !strings.Contains(out.LastErrorMsg, tc.needle) || !errors.Is(verr, ErrIncomplete)):
			t.Errorf("%s: outcome %+v %v", tc.file, out, verr)
		}
	}
}

func TestStreamFinalization(t *testing.T) {
	big := 4096
	huge := `{"type":"x","pad":"` + strings.Repeat("A", big+1024) + "\"}\n"
	piMsg := func(text string) string {
		return line(m{"type": "message_end", "message": m{"role": "assistant", "content": []any{m{"type": "text", "text": text}}}})
	}
	piErr := line(m{"type": "message_end", "message": m{"role": "assistant", "stopReason": "error", "errorMessage": "provider overloaded"}})
	hugeAgentEnd := `{"type":"agent_end","messages":[{"role":"user","content":"` + strings.Repeat("A", big+1024) + "\"}]}\n"
	turnStarted, turnCompleted := line(m{"type": "turn.started"}), line(m{"type": "turn.completed"})

	for _, tc := range []struct {
		name, harness, input string
		want                 string // final text, or the error substring
		wantErr              error
	}{
		{"pi oversized agent_end keeps message_end answer", "pi",
			piMsg("Pi final answer") + hugeAgentEnd, "Pi final answer", nil},
		{"pi error after message refuses stale answer", "pi",
			piMsg("Early partial step") + piErr + hugeAgentEnd, "provider overloaded", ErrIncomplete},
		{"pi later message recovers", "pi",
			piMsg("Early partial step") + piErr + piMsg("Recovered final answer") + hugeAgentEnd, "Recovered final answer", nil},
		{"codex later message resets oversized", "codex",
			turnStarted + agentMsg("Early progress") + huge + agentMsg("Final answer after oversized event") + turnCompleted,
			"Final answer after oversized event", nil},
		{"claude empty ok result clears error", "claude",
			line(m{"type": "assistant", "message": m{"content": []any{m{"type": "text", "text": "Recovered text"}}}}) +
				line(m{"type": "error", "error": m{"message": "Reconnecting... 1/5"}}) +
				line(m{"type": "result", "is_error": false, "result": ""}), "Recovered text", nil},
		{"claude top-level nested error before EOF fails incomplete", "claude",
			line(m{"type": "assistant", "message": m{"content": []any{m{"type": "text", "text": "Partial answer"}}}}) +
				line(m{"type": "error", "error": m{"message": "overloaded_error: capacity exceeded"}}),
			"overloaded_error: capacity exceeded", ErrIncomplete},
		{"claude top-level string error before EOF fails incomplete", "claude",
			line(m{"type": "assistant", "message": m{"content": []any{m{"type": "text", "text": "Partial answer"}}}}) +
				line(m{"type": "error", "message": "upstream stream reset"}),
			"upstream stream reset", ErrIncomplete},
		{"claude top-level error followed by error result stays failed", "claude",
			line(m{"type": "assistant", "message": m{"content": []any{m{"type": "text", "text": "Partial answer"}}}}) +
				line(m{"type": "error", "error": m{"message": "rate limit"}}) +
				line(m{"type": "result", "is_error": true, "result": "rate limit exceeded"}),
			"rate limit exceeded", ErrIncomplete},
		{"codex transient error before turn.completed", "codex",
			turnStarted + agentMsg("Codex completed answer") + line(m{"type": "error", "message": "Reconnecting... 1/5"}) + turnCompleted,
			"Codex completed answer", nil},
		{"codex oversized final event fails", "codex",
			turnStarted + agentMsg("Early progress") + huge + turnCompleted, "oversized stdout event exceeding 4 KiB", ErrIncomplete},
		{"codex turn.failed carries its message", "codex",
			turnStarted + line(m{"type": "turn.failed", "error": m{"message": "quota exhausted"}}),
			"turn.completed: quota exhausted", ErrIncomplete},
		{"codex promotes final multiline answer", "codex",
			line(m{"type": "thread.started"}) + turnStarted + agentMsg("Checking files...") +
				agentMsg("Summary line 1\nSummary line 2") + line(m{"type": "turn.completed", "usage": m{"input_tokens": 100}}),
			"Summary line 1\nSummary line 2", nil},
		{"codex EOF before turn.completed", "codex", turnStarted + agentMsg("Working on it..."), "turn.completed", ErrIncomplete},
		{"codex no output", "codex", turnStarted + turnCompleted, "no final output", ErrNoOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, _ := consume(t, tc.harness, big, tc.input, Hooks{})
			final, err := tr.Validate("events.jsonl")
			if tc.wantErr == nil {
				if err != nil || final != tc.want {
					t.Errorf("final %q, %v; want %q", final, err, tc.want)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want %v containing %q", err, tc.wantErr, tc.want)
			}
		})
	}
}
