package stream

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtractCodePreviewAcrossHarnesses(t *testing.T) {
	// Pi write
	piLine, _ := json.Marshal(map[string]any{
		"type":     "tool_execution_start",
		"toolName": "write",
		"args": map[string]any{
			"path":    "/workspace/src/sim/engine.js",
			"content": "export function createGame() {\n  return 42;\n}\n",
		},
	})
	evs := (piDriver{}).Parse(piLine)
	if len(evs) != 1 || evs[0].File != "src/sim/engine.js" || !strings.Contains(evs[0].Code, "createGame") {
		t.Fatalf("pi write preview mismatch: %+v", evs)
	}

	// Pi edit with edits array
	piEdit, _ := json.Marshal(map[string]any{
		"type":     "tool_execution_start",
		"toolName": "edit",
		"args": map[string]any{
			"path": "/publish/qa_report.md",
			"edits": []map[string]any{
				{"oldText": "a", "newText": "## Findings\n- Fixed beam origin"},
			},
		},
	})
	evs = (piDriver{}).Parse(piEdit)
	if len(evs) != 1 || evs[0].File != "publish/qa_report.md" || !strings.Contains(evs[0].Code, "Fixed beam origin") {
		t.Fatalf("pi edit preview mismatch: %+v", evs)
	}

	// Claude Edit
	cd := &claudeDriver{toolNames: map[string]string{}}
	claudeLine, _ := json.Marshal(map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"id": "m1",
			"content": []map[string]any{{
				"type": "tool_use",
				"id":   "t1",
				"name": "Edit",
				"input": map[string]any{
					"file_path":  "/workspace/main.go",
					"old_string": "x",
					"new_string": "func main() {}",
				},
			}},
		},
	})
	evs = cd.Parse(claudeLine)
	if len(evs) != 1 || evs[0].File != "main.go" || evs[0].Code != "func main() {}" {
		t.Fatalf("claude edit preview mismatch: %+v", evs)
	}

	// AgY write_to_file and multi_replace_file_content schemas
	ad := newAgyDriver()
	agyLine, _ := json.Marshal(map[string]any{
		"event": "step_update",
		"step_update": map[string]any{
			"step_index": 3,
			"state":      "ACTIVE",
			"step_type":  "tool",
			"tool_name":  "write_to_file",
			"tool_input": map[string]any{
				"TargetFile":  "/workspace/pkg/server.go",
				"CodeContent": "package pkg\nfunc Serve() {}\n",
			},
		},
	})
	evs = ad.Parse(agyLine)
	if len(evs) != 1 || evs[0].File != "pkg/server.go" || !strings.Contains(evs[0].Code, "func Serve") {
		t.Fatalf("agy write_to_file preview mismatch: %+v", evs)
	}
	agyEdit, _ := json.Marshal(map[string]any{
		"type": "tool_call",
		"tool": map[string]any{
			"name": "multi_replace_file_content",
			"arguments": map[string]any{
				"TargetFile": "/workspace/pkg/server.go",
				"ReplacementChunks": []map[string]any{
					{"TargetContent": "Serve", "ReplacementContent": "func Listen() {}"},
				},
			},
		},
	})
	evs = ad.Parse(agyEdit)
	if len(evs) != 1 || evs[0].File != "pkg/server.go" || !strings.Contains(evs[0].Code, "func Listen") {
		t.Fatalf("agy multi_replace preview mismatch: %+v", evs)
	}

	// Non-write tools and credential-bearing files must never emit code previews.
	if f, c := extractCodePreview("bash", object{"path": "/workspace/a.js", "content": "ignored"}); f != "" || c != "" {
		t.Fatalf("non-write tool emitted preview: %q %q", f, c)
	}
	for _, secretPath := range []string{"/workspace/.env", "/workspace/.env.local", "/workspace/keys/prod.pem", "/workspace/credentials.json"} {
		if f, c := extractCodePreview("write", object{"path": secretPath, "content": "TOKEN=supersecret"}); f != "" || c != "" {
			t.Fatalf("sensitive path %s emitted preview: %q %q", secretPath, f, c)
		}
	}

	// Bounded line and rune limits
	big := strings.Repeat("const line = 1234567890;\n", 100)
	_, code := extractCodePreview("write", object{"path": "/workspace/big.js", "content": big})
	if len(strings.Split(code, "\n")) > maxCodePreviewLines {
		t.Fatalf("exceeded max preview lines")
	}
	if len([]rune(code)) > maxCodePreviewRunes {
		t.Fatalf("exceeded max preview runes")
	}
}

func TestExtractBashHeredocPreviewVariants(t *testing.T) {
	tests := []struct {
		name, command, wantFile string
		wantCode                string
	}{
		{
			name:     "cat redirect after heredoc",
			command:  "cat <<'EOF' > src/main.go\npackage main\nfunc main() {}\nEOF",
			wantFile: "src/main.go", wantCode: "package main\nfunc main() {}",
		},
		{
			name:     "cat heredoc before redirect",
			command:  "cat > src/main.go <<'EOF'\npackage main\nEOF",
			wantFile: "src/main.go", wantCode: "package main",
		},
		{
			name:     "cat append",
			command:  "cat >> notes.md <<'EOF'\n## Notes\n- done\nEOF",
			wantFile: "notes.md", wantCode: "## Notes\n- done",
		},
		{
			name:     "cat dash dash strips tabs",
			command:  "cat <<-EOF > Makefile\n\tall:\n\t\tgo build ./...\n\tEOF",
			wantFile: "Makefile", wantCode: "all:\ngo build ./...",
		},
		{
			name:     "tee heredoc",
			command:  "tee src/util.py <<'EOF'\nprint('hi')\nEOF",
			wantFile: "src/util.py", wantCode: "print('hi')",
		},
		{
			name:     "tee append heredoc",
			command:  "tee -a run.log <<'EOF'\nline one\nEOF",
			wantFile: "run.log", wantCode: "line one",
		},
		{
			name:     "double quoted delimiter and path",
			command:  "cat > \"src/a b.go\" <<\"EOF\"\npackage ab\nEOF",
			wantFile: "src/a b.go", wantCode: "package ab",
		},
		{
			name:     "leading cd",
			command:  "cd /workspace/sub && cat <<'EOF' > deep/file.txt\nhello\nEOF",
			wantFile: "sub/deep/file.txt", wantCode: "hello",
		},
		{
			name:     "no space redirect target",
			command:  "cat >out.txt <<'EOF'\ndata\nEOF",
			wantFile: "out.txt", wantCode: "data",
		},
		{
			name:     "publish path cleaned",
			command:  "cat <<'EOF' > /publish/report.md\n# Report\nEOF",
			wantFile: "publish/report.md", wantCode: "# Report",
		},
		{
			name:     "cd workspace root",
			command:  "cd /workspace && cat <<'EOF' > f.txt\nhello\nEOF",
			wantFile: "f.txt", wantCode: "hello",
		},
		{
			name:     "cd publish root",
			command:  "cd /publish && cat <<'EOF' > out.md\n# R\nEOF",
			wantFile: "publish/out.md", wantCode: "# R",
		},
		{
			name:     "cd relative dir",
			command:  "cd sub/dir && cat <<'EOF' > f.txt\nhi\nEOF",
			wantFile: "sub/dir/f.txt", wantCode: "hi",
		},
		{
			name:     "cd quoted path",
			command:  "cd \"/workspace/sub\" && cat <<'EOF' > f.txt\nhi\nEOF",
			wantFile: "sub/f.txt", wantCode: "hi",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, code := extractBashHeredocPreview(tt.command)
			if file != tt.wantFile || code != tt.wantCode {
				t.Fatalf("extractBashHeredocPreview(%q) = (%q, %q), want (%q, %q)", tt.command, file, code, tt.wantFile, tt.wantCode)
			}
		})
	}
}

func TestExtractBashHeredocPreviewRejects(t *testing.T) {
	rejects := []struct{ name, command string }{
		{"missing closing delimiter", "cat <<'EOF' > f.go\npackage main\n"},
		{"second command after heredoc", "cat <<'EOF' > f.go\nbody\nEOF\nrm -rf /"},
		{"two redirects", "cat <<'EOF' > a.go > b.go\nbody\nEOF"},
		{"two heredocs", "cat <<'EOF' > a.go <<'EOF'\nbody\nEOF"},
		{"chained command", "cat <<'EOF' > a.go\ncat <<'EOF' > b.go\nbody\nEOF\ncat <<'EOF' > c.go\nbody\nEOF"},
		{"pipe", "cat <<'EOF' | tee a.go\nbody\nEOF"},
		{"background", "cat <<'EOF' > a.go &\nbody\nEOF"},
		{"expansion in path", "cat <<'EOF' > $HOME/a.go\nbody\nEOF"},
		{"tilde path", "cat <<'EOF' > ~/a.go\nbody\nEOF"},
		{"plain write without heredoc", "echo hi > f.txt"},
		{"cat reading files", "cat src/*.go"},
		{"python heredoc is not a file write", "python3 <<'PY'\nprint('hi')\nPY"},
		{"bash heredoc is not a file write", "bash <<'EOF'\necho hi\nEOF"},
		{"sh heredoc is not a file write", "sh <<'EOF'\necho hi\nEOF"},
		{"sensitive env file", "cat <<'EOF' > /workspace/.env\nTOKEN=abc\nEOF"},
		{"sensitive pem", "cat <<'EOF' > keys/prod.pem\n-----BEGIN\nEOF"},
		{"sensitive token json", "cat <<'EOF' > token.json\n{}\nEOF"},
		{"sensitive auth json", "cat <<'EOF' > auth.json\n{}\nEOF"},
		{"sensitive path via tee", "tee .env.local <<'EOF'\nA=b\nEOF"},
		{"empty body", "cat <<'EOF' > f.go\nEOF"},
		{"unclosed quote", "cat <<'EOF' > \"f.go\nbody\nEOF"},
		{"input redirect in path", "cat >.env<foo <<EOF\nSECRET=x\nEOF"},
		{"output redirect then input in path", "cat > notes.txt<secrets <<EOF\nhi\nEOF"},
	}
	for _, tt := range rejects {
		t.Run(tt.name, func(t *testing.T) {
			if file, code := extractBashHeredocPreview(tt.command); file != "" || code != "" {
				t.Fatalf("extractBashHeredocPreview(%q) = (%q, %q), want no preview", tt.command, file, code)
			}
		})
	}
}

func TestExtractCodePreviewShellHeredoc(t *testing.T) {
	cmd := "cat <<'EOF' > src/main.go\npackage main\nEOF"
	for _, tool := range []string{"bash", "shell", "run_command"} {
		for _, key := range []string{"command", "cmd", "CommandLine"} {
			if f, c := extractCodePreview(tool, object{key: cmd}); f != "src/main.go" || !strings.Contains(c, "package main") {
				t.Fatalf("%s/%s: got (%q, %q)", tool, key, f, c)
			}
		}
	}
	// Non-heredoc shell commands and unrelated tools yield nothing.
	if f, c := extractCodePreview("bash", object{"command": "ls -la"}); f != "" || c != "" {
		t.Fatalf("plain shell command emitted preview: %q %q", f, c)
	}
	if f, c := extractCodePreview("read_file", object{"command": cmd}); f != "" || c != "" {
		t.Fatalf("non-shell tool scanned command: %q %q", f, c)
	}
}

func TestCodexCommandHeredocPreview(t *testing.T) {
	line, _ := json.Marshal(map[string]any{
		"type": "item.started",
		"item": map[string]any{
			"type":    "command_execution",
			"command": "bash -lc '" + strings.ReplaceAll("cat <<'EOF' > src/main.go\npackage main\nEOF", "'", "'\\''") + "'",
		},
	})
	evs := (codexDriver{}).Parse(line)
	if len(evs) != 1 || evs[0].File != "src/main.go" || !strings.Contains(evs[0].Code, "package main") {
		t.Fatalf("codex started command missing heredoc preview: %+v", evs)
	}

	done, _ := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"type":      "command_execution",
			"command":   "cat <<'EOF' > src/main.go\npackage main\nEOF",
			"exit_code": 0,
		},
	})
	evs = (codexDriver{}).Parse(done)
	if len(evs) != 1 || evs[0].File != "" || evs[0].Code != "" {
		t.Fatalf("codex completed command should not carry a preview: %+v", evs)
	}

	plain, _ := json.Marshal(map[string]any{
		"type": "item.started",
		"item": map[string]any{
			"type":    "command_execution",
			"command": "go test ./...",
		},
	})
	evs = (codexDriver{}).Parse(plain)
	if len(evs) != 1 || evs[0].File != "" || evs[0].Code != "" {
		t.Fatalf("plain codex command emitted preview: %+v", evs)
	}
}

func TestExtractBashHeredocPreviewBounded(t *testing.T) {
	body := strings.Repeat("const x = 1;\n", 200)
	_, code := extractBashHeredocPreview("cat <<'EOF' > big.go\n" + body + "EOF")
	if len(strings.Split(code, "\n")) > maxCodePreviewLines || len([]rune(code)) > maxCodePreviewRunes {
		t.Fatalf("heredoc preview exceeded bounds: %d lines, %d runes", len(strings.Split(code, "\n")), len([]rune(code)))
	}
}

func TestShellSummariesRedactHeredocBody(t *testing.T) {
	cmd := "cat <<'EOF' > .env\nAPI_TOKEN=hunter2\nEOF"
	s := compactArgPreview("bash", object{"command": cmd})
	if strings.Contains(s, "hunter2") {
		t.Fatalf("summary leaked heredoc body: %q", s)
	}
	if !strings.Contains(s, "cat") {
		t.Fatalf("summary lost the command head: %q", s)
	}
	// Plain multi-line commands keep every line.
	s = compactArgPreview("bash", object{"cmd": "go test ./...\ngolangci-lint run"})
	if !strings.Contains(s, "go test") || !strings.Contains(s, "golangci-lint") {
		t.Fatalf("plain command preview truncated: %q", s)
	}
	// Codex command events redact the body from the summary as well.
	line, _ := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"type":      "command_execution",
			"command":   cmd,
			"exit_code": 0,
		},
	})
	evs := (codexDriver{}).Parse(line)
	if len(evs) != 1 || strings.Contains(evs[0].Summary, "hunter2") || strings.Contains(evs[0].Text, "hunter2") {
		t.Fatalf("codex summary leaked heredoc body: %+v", evs)
	}
}

func TestShellSummariesRedactMoreHeredocShapes(t *testing.T) {
	// A bare string argument to a shell tool is redacted like an object one.
	s := compactArgPreview("bash", "cat <<'EOF' > f.txt\nSECRET=zz\nEOF")
	if strings.Contains(s, "SECRET") || !strings.Contains(s, "cat") {
		t.Fatalf("string arg summary leaked or lost head: %q", s)
	}
	// Compact redirect glued to the target still counts as a file heredoc.
	s = compactArgPreview("bash", object{"command": "cat >.env<<EOF\nAPI_TOKEN=hunter2\nEOF"})
	if strings.Contains(s, "hunter2") {
		t.Fatalf("compact redirect summary leaked body: %q", s)
	}
	s = compactArgPreview("bash", object{"command": "cat <<EOF>.env\nAPI_TOKEN=hunter2\nEOF"})
	if strings.Contains(s, "hunter2") {
		t.Fatalf("compact delimiter summary leaked body: %q", s)
	}
	// A file heredoc opened on a later line is redacted from that line on.
	s = compactArgPreview("bash", object{"cmd": "echo start\ncat > f <<'EOF'\nSECRET=qq\nEOF"})
	if strings.Contains(s, "SECRET") || !strings.Contains(s, "echo start") {
		t.Fatalf("later-line heredoc summary leaked or lost preamble: %q", s)
	}
	// Non-shell tools are untouched, and stdin heredocs keep their lines.
	if got := compactArgPreview("read_file", "cat <<'EOF'\nplain\nEOF"); !strings.Contains(got, "plain") {
		t.Fatalf("non-shell summary was redacted: %q", got)
	}
	// The non-file golden shape stays byte-identical.
	plain := "cat <<EOF\nrg -n foo\nEOF\nrg -n foo"
	if got := redactHeredocBody(plain); got != plain {
		t.Fatalf("stdin heredoc should not be redacted: %q", got)
	}
}

func TestRedactHeredocBodyFileWritesOnly(t *testing.T) {
	// File-writing heredocs are redacted even behind another command.
	if got := redactHeredocBody("echo hi; cat <<'EOF' > f.txt\nSECRET=x\nEOF"); strings.Contains(got, "SECRET") {
		t.Fatalf("file heredoc body leaked: %q", got)
	}
	// A bare stdin heredoc keeps its lines (goldens depend on it).
	plain := "cat <<EOF\nrg -n foo\nEOF\nrg -n foo"
	if got := redactHeredocBody(plain); got != plain {
		t.Fatalf("stdin heredoc should not be redacted: %q", got)
	}
	// tee always writes a file.
	if got := redactHeredocBody("tee f <<'EOF'\nSECRET=y\nEOF"); strings.Contains(got, "SECRET") {
		t.Fatalf("tee heredoc body leaked: %q", got)
	}
}
