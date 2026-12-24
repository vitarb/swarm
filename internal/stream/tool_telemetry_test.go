package stream

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestClipShellOutputBoundsAndANSI(t *testing.T) {
	raw := "\x1b[31merr1\x1b[0m\r\n\nline2\x1b]0;title\x07\nline3\nline4\nline5\nline6\nline7\n"
	okOut := clipShellOutput(raw, false)
	if strings.Contains(okOut, "\x1b") {
		t.Fatalf("ANSI leaked into output: %q", okOut)
	}
	if got := strings.Split(okOut, "\n"); len(got) != 3 || got[0] != "line5" || got[2] != "line7" {
		t.Fatalf("success tail = %q, want last 3 lines [line5 line6 line7]", got)
	}

	errOut := clipShellOutput(raw, true)
	if got := strings.Split(errOut, "\n"); len(got) != 6 || got[0] != "line2" || got[5] != "line7" {
		t.Fatalf("error tail = %q, want last 6 lines [line2..line7]", got)
	}

	// Multibyte UTF-8 clipping stays strictly <= cap and valid UTF-8.
	longEmoji := strings.Repeat("🔥", 200)
	clippedOK := clipShellOutput(longEmoji, false)
	if len(clippedOK) > shellSuccessMaxBytes || !utf8.ValidString(clippedOK) {
		t.Fatalf("clipped success invalid or too big: len=%d valid=%v", len(clippedOK), utf8.ValidString(clippedOK))
	}
	clippedErr := clipShellOutput(longEmoji, true)
	if len(clippedErr) > shellErrorMaxBytes || !utf8.ValidString(clippedErr) {
		t.Fatalf("clipped error invalid or too big: len=%d valid=%v", len(clippedErr), utf8.ValidString(clippedErr))
	}
}

func TestShellOutputAcrossAllFourDrivers(t *testing.T) {
	// 1. Pi: bash captures Output; read_file does not.
	pi := piDriver{}
	evs := pi.Parse([]byte(`{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","isError":false,"result":{"content":[{"type":"text","text":"ok line 1\nok line 2"}]}}`))
	if len(evs) != 1 || evs[0].Output != "ok line 1\nok line 2" {
		t.Fatalf("pi bash output = %+v", evs)
	}
	evs = pi.Parse([]byte(`{"type":"tool_execution_end","toolCallId":"c2","toolName":"read","isError":false,"result":{"content":[{"type":"text","text":"secret file"}]}}`))
	if len(evs) != 1 || evs[0].Output != "" {
		t.Fatalf("pi non-shell unexpectedly captured Output: %+v", evs)
	}

	// 2. Codex: command_execution captures aggregated_output on both success and failure.
	cx := codexDriver{}
	evs = cx.Parse([]byte(`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"go test ./...","exit_code":0,"aggregated_output":"ok pkg/a\nok pkg/b\n"}}`))
	if len(evs) != 1 || evs[0].Output != "ok pkg/a\nok pkg/b" {
		t.Fatalf("codex shell output = %+v", evs)
	}

	// 3. Claude: Bash captures Output; Read does not.
	cl := &claudeDriver{toolNames: map[string]string{}}
	cl.Parse([]byte(`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"ls"}},{"type":"tool_use","id":"u2","name":"Read","input":{"file_path":"a.go"}}]}}`))
	evs = cl.Parse([]byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u1","content":"file1.go\nfile2.go"},{"type":"tool_result","tool_use_id":"u2","content":"package main"}]}}`))
	if len(evs) != 2 || evs[0].Output != "file1.go\nfile2.go" || evs[1].Output != "" {
		t.Fatalf("claude outputs = %+v", evs)
	}

	// 4. AgY: run_command DONE with exit code 2 keeps IsError=false AND captures Output!
	ag := newAgyDriver()
	evs = ag.Parse([]byte(`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","output":"Command exited with code 2.\n\nCommand output:\nmissing file\r\n"}}}`))
	if len(evs) != 1 || evs[0].IsError || !strings.Contains(evs[0].Output, "missing file") {
		t.Fatalf("agy run_command output = %+v", evs)
	}
}

func TestPerToolDurationAndActiveToolVisibility(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	times := []time.Time{
		t0.Add(1 * time.Second), // start c1 (bash)
		t0.Add(3 * time.Second), // start c2 (read)
		t0.Add(6 * time.Second), // end c2 (3000ms)
		t0.Add(9 * time.Second), // end c1 (8000ms)
	}
	idx := 0
	var observed []Event
	var activeNames []string
	var activeCounts []int

	lines := strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"sleep 8"}}`,
		`{"type":"tool_execution_start","toolCallId":"c2","toolName":"read","args":{"path":"a.go"}}`,
		`{"type":"tool_execution_end","toolCallId":"c2","toolName":"read","isError":false}`,
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","isError":false,"result":{"content":[{"type":"text","text":"done"}]}}`,
	}, "\n") + "\n"

	c := &Consumer{
		Driver: piDriver{},
		Now: func() time.Time {
			if idx < len(times) {
				ts := times[idx]
				idx++
				return ts
			}
			return t0.Add(10 * time.Second)
		},
		Hooks: Hooks{
			Observe: func(ev Event, p *Progress) {
				observed = append(observed, ev)
				name, _, cnt := p.ActiveTool()
				activeNames = append(activeNames, name)
				activeCounts = append(activeCounts, cnt)
			},
		},
	}
	_, out, err := c.Consume(strings.NewReader(lines), NewProgress("pi", t0))
	if err != nil {
		t.Fatal(err)
	}
	// After c2 starts, oldest active tool is still c1 ("bash") with count 2.
	if activeNames[1] != "bash" || activeCounts[1] != 2 {
		t.Fatalf("active during overlap = (%q, %d), want (bash, 2)", activeNames[1], activeCounts[1])
	}
	// After c2 ends, c1 is still active (count 1) and c2 DurationMS == 3000.
	if activeNames[2] != "bash" || activeCounts[2] != 1 {
		t.Fatalf("active after c2 end = (%q, %d), want (bash, 1)", activeNames[2], activeCounts[2])
	}
	if observed[2].DurationMS == nil || *observed[2].DurationMS != 3000 {
		t.Fatalf("c2 DurationMS = %v, want 3000", observed[2].DurationMS)
	}
	// After c1 ends, active count == 0, c1 DurationMS == 8000, and union ToolMS == 8000 (not 11000!).
	if activeCounts[3] != 0 || observed[3].DurationMS == nil || *observed[3].DurationMS != 8000 {
		t.Fatalf("c1 end = (count=%d, dur=%v), want (0, 8000)", activeCounts[3], observed[3].DurationMS)
	}
	if out.ToolMS == nil || *out.ToolMS != 8000 || !out.ToolTimingComplete {
		t.Fatalf("union ToolMS = %v complete=%v, want 8000 true", out.ToolMS, out.ToolTimingComplete)
	}
}

func TestTrackerLastErrorDetailClearsOnRecovery(t *testing.T) {
	tr := (codexDriver{}).NewTracker(DefaultMaxLineBytes)
	longErr := strings.Repeat("prefix ", 40) + "flagged as potentially violating our usage policy"
	tr.Observe(Event{Kind: KindError, IsError: true, Summary: runePrefix(longErr, 200), Text: longErr, RawType: "error"})
	if !strings.Contains(tr.LastErrorDetail, "violating our usage policy") {
		t.Fatalf("LastErrorDetail dropped tail past 200 runes: %q", tr.LastErrorDetail)
	}
	// Recovery clears LastErrorDetail.
	tr.Observe(Event{Kind: KindUsage, RawType: "turn.completed"})
	if tr.LastErrorDetail != "" {
		t.Fatalf("LastErrorDetail not cleared on recovery: %q", tr.LastErrorDetail)
	}
}
