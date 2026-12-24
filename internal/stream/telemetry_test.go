package stream

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDriverEditPathsAndBoardReadTelemetry(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("agy_edit_without_code_preview_and_board_read", func(t *testing.T) {
		lines := strings.Join([]string{
			// AgY edit_file with path only (no code snippet): ev.File is empty, EditPaths must populate!
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":1,"state":"ACTIVE","tool_name":"edit_file","tool_input":{"Path":"/workspace/pkg/server/run.go"}}}`,
			// Repeated ACTIVE must not double-count.
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":1,"state":"ACTIVE","tool_name":"edit_file","tool_input":{"Path":"/workspace/pkg/server/run.go"}}}`,
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":1,"state":"DONE","tool_name":"edit_file"}}`,
			// Write to /publish/ must be excluded from repo-relative EditedFiles.
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":2,"state":"ACTIVE","tool_name":"write_file","tool_input":{"Path":"/publish/report.md","Content":"ok"}}}`,
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":2,"state":"DONE","tool_name":"write_file"}}`,
			// Failed edit must NOT count.
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":3,"state":"ACTIVE","tool_name":"edit_file","tool_input":{"Path":"/workspace/pkg/failed.go"}}}`,
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":3,"state":"ERROR","tool_name":"edit_file","error":"boom"}}`,
			// Sensitive .env path must NOT be recorded.
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":4,"state":"ACTIVE","tool_name":"write_file","tool_input":{"Path":"/workspace/.env","Content":"SECRET=1"}}}`,
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":4,"state":"DONE","tool_name":"write_file"}}`,
			// Direct read of /inputs/_board.md succeeds.
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":5,"state":"ACTIVE","tool_name":"read_file","tool_input":{"Path":"/inputs/_board.md"}}}`,
			`{"type":"step_update","step_update":{"step_type":"tool","step_index":5,"state":"DONE","tool_name":"read_file"}}`,
		}, "\n") + "\n"

		d, _ := NewDriver("agy")
		p := NewProgress("agy", t0)
		_, out, err := (&Consumer{Driver: d, Now: func() time.Time { return t0 }}).Consume(strings.NewReader(lines), p)
		if err != nil {
			t.Fatal(err)
		}
		files, count := p.EditedFiles()
		if count != 1 || !slices.Equal(files, []string{"pkg/server/run.go"}) {
			t.Fatalf("agy EditedFiles = (%v, %d), want ([pkg/server/run.go], 1)", files, count)
		}
		if out.BoardRead == nil || !*out.BoardRead {
			t.Fatalf("agy BoardRead = %v, want true", out.BoardRead)
		}
	})

	t.Run("codex_completion_only_file_change_and_shell_board_read", func(t *testing.T) {
		lines := strings.Join([]string{
			`{"type":"thread.started"}`,
			// Completion-only multi-file file_change (4 files): counts as 1 edit op, records all 4, does NOT inflate ToolCalls!
			`{"type":"item.completed","item":{"id":"fc1","type":"file_change","changes":[{"path":"a.go","kind":"update"},{"path":"b.go","kind":"update"},{"path":"c.go","kind":"add"},{"path":"d.go","kind":"update"}]}}`,
			// Duplicate completion for fc1 must not double-count.
			`{"type":"item.completed","item":{"id":"fc1","type":"file_change","changes":[{"path":"a.go","kind":"update"}]}}`,
			// False-positive mention (ls /inputs/_board.md) must NOT set BoardRead.
			`{"type":"item.started","item":{"id":"cmd1","type":"command_execution","command":"bash -lc 'ls -l /inputs/_board.md'"}}`,
			`{"type":"item.completed","item":{"id":"cmd1","type":"command_execution","command":"bash -lc 'ls -l /inputs/_board.md'","exit_code":0}}`,
			// Failed cat must NOT set BoardRead.
			`{"type":"item.started","item":{"id":"cmd2","type":"command_execution","command":"cat /inputs/_board.md"}}`,
			`{"type":"item.completed","item":{"id":"cmd2","type":"command_execution","command":"cat /inputs/_board.md","exit_code":1}}`,
		}, "\n") + "\n"

		d, _ := NewDriver("codex")
		p := NewProgress("codex", t0)
		_, out, err := (&Consumer{Driver: d, Now: func() time.Time { return t0 }}).Consume(strings.NewReader(lines), p)
		if err != nil {
			t.Fatal(err)
		}
		files, count := p.EditedFiles()
		if count != 1 || len(files) != 4 {
			t.Fatalf("codex EditedFiles = (%v, %d), want 4 files and count=1", files, count)
		}
		if out.ToolCalls != 2 { // only cmd1 and cmd2, NOT completion-only file_change
			t.Fatalf("codex ToolCalls = %d, want 2", out.ToolCalls)
		}
		if out.BoardRead == nil || *out.BoardRead {
			t.Fatalf("codex BoardRead = %v, want false (ls and failed cat must not count)", out.BoardRead)
		}

		// Now verify genuine `head -n 20 /inputs/_board.md` sets BoardRead=true.
		okLines := strings.Join([]string{
			`{"type":"item.started","item":{"id":"c1","type":"command_execution","command":"bash -lc 'head -n 20 /inputs/_board.md'"}}`,
			`{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"bash -lc 'head -n 20 /inputs/_board.md'","exit_code":0}}`,
		}, "\n") + "\n"
		p2 := NewProgress("codex", t0)
		_, out2, err := (&Consumer{Driver: d, Now: func() time.Time { return t0 }}).Consume(strings.NewReader(okLines), p2)
		if err != nil {
			t.Fatal(err)
		}
		if out2.BoardRead == nil || !*out2.BoardRead {
			t.Fatalf("codex head /inputs/_board.md BoardRead = %v, want true", out2.BoardRead)
		}
	})

	t.Run("cap_at_8_most_recent_unique_and_pi_claude_schemas", func(t *testing.T) {
		var sb strings.Builder
		for i := 1; i <= 10; i++ {
			id := "c" + string(rune('a'+i))
			path := "pkg/f" + string(rune('0'+(i%10))) + ".go"
			sb.WriteString(`{"type":"tool_execution_start","toolCallId":"` + id + `","toolName":"edit","args":{"path":"` + path + `"}}` + "\n")
			sb.WriteString(`{"type":"tool_execution_end","toolCallId":"` + id + `","toolName":"edit","isError":false}` + "\n")
		}
		d, _ := NewDriver("pi")
		p := NewProgress("pi", t0)
		_, out, err := (&Consumer{Driver: d, Now: func() time.Time { return t0 }}).Consume(strings.NewReader(sb.String()), p)
		if err != nil {
			t.Fatal(err)
		}
		files, count := p.EditedFiles()
		if count != 10 || len(files) != 8 {
			t.Fatalf("pi EditedFiles = (%v, %d), want 8 capped files and count=10", files, count)
		}
		if files[0] != "pkg/f0.go" {
			t.Fatalf("most recent edit should be first, got %v", files)
		}
		if out.BoardRead == nil || *out.BoardRead {
			t.Fatalf("pi BoardRead = %v, want false", out.BoardRead)
		}
	})

	t.Run("empty_stream_returns_nil_board_read", func(t *testing.T) {
		d, _ := NewDriver("claude")
		p := NewProgress("claude", t0)
		_, out, _ := (&Consumer{Driver: d, Now: func() time.Time { return t0 }}).Consume(strings.NewReader(""), p)
		if out.BoardRead != nil {
			t.Fatalf("empty stream BoardRead = %v, want nil (unknown)", *out.BoardRead)
		}
	})

	t.Run("batched_codex_shell_board_reads_and_false_positive_guards", func(t *testing.T) {
		cases := []struct {
			cmd  string
			want bool
		}{
			{`ls -la /inputs /publish; cat /inputs/_index.json /inputs/_board.md /inputs/_diff/changed_files.txt; wc -l /inputs/_diff/diff.patch`, true},
			{`for f in /inputs/_index.json /inputs/_board.md /workspace/AGENTS.md; do if test -f "$f"; then cat "$f"; fi; done`, true},
			{`if test -f /inputs/_board.md; then head -n 80 /inputs/_board.md; fi`, true},
			{`bash -lc 'cat /inputs/_board.md | head -n 40'`, true},
			// Strict false-positive rejections:
			{`ls -la /inputs/_board.md`, false},
			{`if test -f /inputs/_board.md; then echo exists; fi`, false},
			{`for f in /inputs/_board.md; do ls -l "$f"; done`, false},
			{`echo "cat /inputs/_board.md"`, false},
			{`cat /inputs/_board.md > /tmp/out.txt`, false},
		}
		for _, tc := range cases {
			if got := shellReadsBoard(tc.cmd); got != tc.want {
				t.Errorf("shellReadsBoard(%q) = %v, want %v", tc.cmd, got, tc.want)
			}
		}
	})
}
