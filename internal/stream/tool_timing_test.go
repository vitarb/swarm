package stream

import (
	"strings"
	"testing"
	"time"
)

func consumeTimed(t *testing.T, harness string, lines []struct {
	at   time.Duration
	json string
}) Outcome {
	t.Helper()
	d, err := NewDriver(harness)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	idx := 0
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.json)
		b.WriteByte('\n')
	}
	c := &Consumer{
		Driver: d,
		Now: func() time.Time {
			if idx < len(lines) {
				ts := start.Add(lines[idx].at)
				idx++
				return ts
			}
			return start.Add(lines[len(lines)-1].at)
		},
	}
	_, out, err := c.Consume(strings.NewReader(b.String()), NewProgress(harness, start))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestIdentityAwareToolTimingAcrossDrivers(t *testing.T) {
	// 1. Claude: thinking + two parallel tool_use + text message on ONE assistant line.
	// Prose message MUST NOT close the two active tools; overlapping results produce union = 5s.
	claudeOut := consumeTimed(t, "claude", []struct {
		at   time.Duration
		json string
	}{
		{1 * time.Second, `{"type":"system","subtype":"init"}`},
		{2 * time.Second, `{"type":"assistant","message":{"id":"m1","content":[{"type":"thinking","thinking":"hmm"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"a"}},{"type":"tool_use","id":"tu2","name":"Bash","input":{"command":"b"}},{"type":"text","text":"running both"}]}}`},
		{5 * time.Second, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu1","content":"ok"}]}}`},
		{7 * time.Second, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu2","content":"ok"}]}}`},
		{8 * time.Second, `{"type":"result","result":"done"}`},
	})
	if claudeOut.ToolMS == nil || *claudeOut.ToolMS != 5000 || !claudeOut.ToolTimingComplete {
		t.Fatalf("claude parallel union = (%v, complete=%v), want (5000ms, true)", claudeOut.ToolMS, claudeOut.ToolTimingComplete)
	}

	// 2. Codex: agent_message arrives while shell item is active; must NOT discard 6s of shell time.
	codexOut := consumeTimed(t, "codex", []struct {
		at   time.Duration
		json string
	}{
		{1 * time.Second, `{"type":"thread.started"}`},
		{2 * time.Second, `{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"go test"}}`},
		{4 * time.Second, `{"type":"item.completed","item":{"id":"msg1","type":"agent_message","text":"still running tests"}}`},
		{8 * time.Second, `{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"go test","exit_code":0}}`},
		{9 * time.Second, `{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":50}}`},
	})
	if codexOut.ToolMS == nil || *codexOut.ToolMS != 6000 || !codexOut.ToolTimingComplete {
		t.Fatalf("codex overlap = (%v, complete=%v), want (6000ms, true)", codexOut.ToolMS, codexOut.ToolTimingComplete)
	}

	// 3. Codex: completion-only file_change while cmd1 is open marks timing incomplete WITHOUT closing cmd1.
	codexFC := consumeTimed(t, "codex", []struct {
		at   time.Duration
		json string
	}{
		{1 * time.Second, `{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"make"}}`},
		{2 * time.Second, `{"type":"item.completed","item":{"id":"fc1","type":"file_change","changes":[{"path":"a.go"}]}}`},
		{6 * time.Second, `{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"make","exit_code":0}}`},
	})
	if codexFC.ToolMS == nil || *codexFC.ToolMS != 5000 || codexFC.ToolTimingComplete {
		t.Fatalf("codex orphan completion = (%v, complete=%v), want (5000ms, false)", codexFC.ToolMS, codexFC.ToolTimingComplete)
	}

	// 4. Pi: zero-tool attempt yields verified 0ms complete; orphan start yields incomplete.
	piZero := consumeTimed(t, "pi", []struct {
		at   time.Duration
		json string
	}{
		{1 * time.Second, `{"type":"agent_start"}`},
		{2 * time.Second, `{"type":"turn_start"}`},
		{4 * time.Second, `{"type":"agent_end","messages":[{"role":"assistant","content":"hi"}]}`},
	})
	if piZero.ToolMS == nil || *piZero.ToolMS != 0 || !piZero.ToolTimingComplete {
		t.Fatalf("pi zero-tool = (%v, complete=%v), want (0ms, true)", piZero.ToolMS, piZero.ToolTimingComplete)
	}
	piOrphan := consumeTimed(t, "pi", []struct {
		at   time.Duration
		json string
	}{
		{1 * time.Second, `{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash"}`},
		{5 * time.Second, `{"type":"agent_end","messages":[{"role":"assistant","content":"done"}]}`},
	})
	if piOrphan.ToolTimingComplete {
		t.Fatalf("pi orphan start should mark ToolTimingComplete=false")
	}
}
