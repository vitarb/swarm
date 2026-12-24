package stream

import (
	"path"
	"slices"
	"strings"
)

const (
	maxEditedFiles   = 8
	maxEditPathBytes = 160
)

// editTools extends previewWriteTools with edit/patch tools that may carry
// target paths without inline replacement snippets (e.g. AgY multi-replace or
// Claude MultiEdit).
var editTools = map[string]bool{
	"write":                       true,
	"edit":                        true,
	"multi_edit":                  true,
	"multiedit":                   true,
	"write_file":                  true,
	"edit_file":                   true,
	"write_to_file":               true,
	"replace_file_content":        true,
	"multi_replace_file_content":  true,
	"create_file":                 true,
	"patch_file":                  true,
	"apply_patch":                 true,
	"notebook_edit":               true,
	"str_replace_editor":          true,
	"str_replace_based_edit_tool": true,
}

var readTools = map[string]bool{
	"read":              true,
	"read_file":         true,
	"view_file":         true,
	"view_file_outline": true,
	"open_file":         true,
	"get_file":          true,
	"cat":               true,
}

var editPathKeys = []string{"path", "file_path", "Path", "TargetFile", "file", "File", "filename", "notebook_path"}
var readPathKeys = []string{"path", "file_path", "Path", "AbsolutePath", "TargetFile", "file", "File"}

// extractEditPaths extracts sanitized, repo-relative edited file paths from
// structured tool arguments across Pi, Claude Code, AgY, and safe shell
// heredoc writes—independently of whether a code preview snippet was extracted.
func extractEditPaths(toolName string, args any) []string {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if previewShellTools[name] {
		if a, ok := args.(object); ok {
			for _, key := range shellCommandKeys {
				if p := extractBashHeredocTarget(str(a, key)); p != "" {
					return []string{p}
				}
			}
		} else if cmd, ok := args.(string); ok {
			if p := extractBashHeredocTarget(cmd); p != "" {
				return []string{p}
			}
		}
		return nil
	}
	if !editTools[name] {
		return nil
	}
	a, ok := args.(object)
	if !ok {
		return nil
	}
	var out []string
	add := func(raw string) {
		if clean, ok := cleanRepoEditPath(raw); ok && !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	for _, k := range editPathKeys {
		if v := str(a, k); v != "" {
			add(v)
		}
	}
	for _, listKey := range []string{"files", "Files", "edits", "Edits", "changes", "Changes"} {
		for _, item := range list(a, listKey) {
			switch it := item.(type) {
			case string:
				add(it)
			case object:
				for _, k := range editPathKeys {
					if v := str(it, k); v != "" {
						add(v)
					}
				}
			}
		}
	}
	return out
}

// extractCodexFileChangePaths parses all structured changes[] paths from a
// Codex file_change item (unlike changedPaths, which truncates at 3 for UI
// summary text).
func extractCodexFileChangePaths(item object) []string {
	var out []string
	for _, c := range list(item, "changes") {
		change, ok := c.(object)
		if !ok {
			continue
		}
		if clean, ok := cleanRepoEditPath(str(change, "path")); ok && !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	return out
}

// cleanRepoEditPath validates and normalizes a tool path into a safe
// repository-relative path. It excludes /publish, /inputs, /inbox, worker-home
// and other external absolute paths, traversal, control characters, oversized
// paths, and credential-bearing sensitive paths.
func cleanRepoEditPath(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" || len(p) > maxEditPathBytes*2 {
		return "", false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", false
		}
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(p, "/") {
		// Only paths inside the mounted workspace are repo-relative edits.
		// Explicitly exclude /publish, /inputs, /inbox, /worker, /tmp, etc.
		if !strings.HasPrefix(p, "/workspace/") {
			return "", false
		}
		p = strings.TrimPrefix(p, "/workspace/")
	}
	p = path.Clean(p)
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") || strings.HasPrefix(p, "/") {
		return "", false
	}
	if len(p) > maxEditPathBytes || isSensitivePath(p) {
		return "", false
	}
	return p, true
}

// extractBashHeredocTarget recognizes a safe single-file heredoc write target
// (even if body was redacted) and returns its sanitized repo-relative path.
func extractBashHeredocTarget(command string) string {
	command = strings.ReplaceAll(command, "\r\n", "\n")
	if !strings.Contains(command, "<<") {
		return ""
	}
	lines := strings.Split(strings.TrimLeft(command, " \t\n"), "\n")
	toks, err := shlexSplit(lines[0])
	if err != nil {
		return ""
	}
	cdDir := ""
	if len(toks) >= 3 && toks[0] == "cd" && toks[2] == "&&" {
		cdDir = toks[1]
		if cdDir == "" || hasShellMeta(cdDir) {
			return ""
		}
		toks = toks[3:]
	}
	w, ok := parseHeredocWrite(toks)
	if !ok {
		return ""
	}
	target := w.file
	if cdDir != "" && !strings.HasPrefix(target, "/") {
		target = path.Join(cdDir, target)
	}
	clean, ok := cleanRepoEditPath(target)
	if !ok {
		return ""
	}
	return clean
}

// extractBoardRead reports whether a recognized read tool or conservative
// direct shell read command targets /inputs/_board.md.
func extractBoardRead(toolName string, args any) bool {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if readTools[name] {
		a, ok := args.(object)
		if !ok {
			return false
		}
		for _, k := range readPathKeys {
			if isBoardPath(str(a, k)) {
				return true
			}
		}
		return false
	}
	if previewShellTools[name] {
		switch a := args.(type) {
		case object:
			for _, key := range shellCommandKeys {
				if shellReadsBoard(str(a, key)) {
					return true
				}
			}
		case string:
			return shellReadsBoard(a)
		}
	}
	return false
}

func isBoardPath(p string) bool {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return false
	}
	cleaned := path.Clean(p)
	return cleaned == "/inputs/_board.md" || cleaned == "inputs/_board.md"
}

var boardReadCommands = map[string]bool{
	"cat":  true,
	"head": true,
	"tail": true,
	"sed":  true,
	"nl":   true,
	"awk":  true,
	"bat":  true,
	"less": true,
	"more": true,
}

// shellReadsBoard conservatively detects direct shell reads of
// /inputs/_board.md across both standalone commands (`cat /inputs/_board.md`,
// `head -n 20 /inputs/_board.md`, `sed -n '1,80p' /inputs/_board.md`) and
// common batched orientation statements used by Codex/shell harnesses
// (`ls /inputs; cat /inputs/_index.json /inputs/_board.md`,
// `if test -f /inputs/_board.md; then cat /inputs/_board.md; fi`,
// `for f in /inputs/_index.json /inputs/_board.md; do if test -f "$f"; then cat "$f"; fi; done`).
// It still rejects mere mentions, existence tests without a read command
// (`test`/`[`/`ls`/`stat`), echoed commands, redirections, and failed calls.
func shellReadsBoard(command string) bool {
	command = strings.TrimSpace(unwrapShellCommand(command))
	if command == "" || !strings.Contains(command, "_board.md") {
		return false
	}
	// Reject command substitution (`$(...)` / backticks) or output redirections.
	if strings.ContainsAny(command, "`>") || strings.Contains(command, "$(") {
		return false
	}
	stmts := splitShellStatements(command)
	loopVars := map[string]bool{}
	for _, stmt := range stmts {
		// Strip trailing pipeline stages so only the producer command is checked.
		if pipeIdx := indexUnquoted(stmt, '|'); pipeIdx >= 0 {
			stmt = stmt[:pipeIdx]
		}
		toks, err := shlexSplit(stmt)
		if err != nil || len(toks) == 0 {
			continue
		}
		// Peel leading shell control-flow keywords (e.g. `if`, `then`, `do`, `elif`, `else`).
		for len(toks) > 0 {
			switch toks[0] {
			case "if", "then", "elif", "else", "do":
				toks = toks[1:]
			case "fi", "done":
				if toks[0] == "done" {
					clear(loopVars)
				}
				toks = toks[1:]
			default:
				goto parsed
			}
		}
	parsed:
		if len(toks) == 0 {
			continue
		}
		// Track `for <var> in ... /inputs/_board.md ...` loop headers.
		if toks[0] == "for" && len(toks) >= 4 && toks[2] == "in" {
			varName := toks[1]
			for _, w := range toks[3:] {
				if isBoardPath(w) {
					loopVars[varName] = true
					break
				}
			}
			continue
		}
		if len(toks) < 2 {
			continue
		}
		cmd := path.Base(toks[0])
		if !boardReadCommands[cmd] {
			continue
		}
		for _, arg := range toks[1:] {
			if strings.HasPrefix(arg, "-") {
				continue
			}
			if isBoardPath(arg) || isLoopBoardVar(arg, loopVars) {
				return true
			}
		}
	}
	return false
}

func isLoopBoardVar(arg string, loopVars map[string]bool) bool {
	if len(loopVars) == 0 || !strings.HasPrefix(arg, "$") {
		return false
	}
	name := strings.TrimPrefix(arg, "$")
	if strings.HasPrefix(name, "{") && strings.HasSuffix(name, "}") {
		name = name[1 : len(name)-1]
	}
	return loopVars[name]
}

// splitShellStatements splits a shell command on unquoted `;`, `&&`, `||`, and
// newlines so individual commands in a batched orientation line can be parsed.
func splitShellStatements(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	flush := func() {
		if part := strings.TrimSpace(cur.String()); part != "" {
			out = append(out, part)
		}
		cur.Reset()
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			cur.WriteByte(ch)
			if ch == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			cur.WriteByte(ch)
		case '\\':
			cur.WriteByte(ch)
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			}
		case ';', '\n', '\r':
			flush()
		case '&':
			if i+1 < len(s) && s[i+1] == '&' {
				flush()
				i++
			} else {
				cur.WriteByte(ch)
			}
		case '|':
			if i+1 < len(s) && s[i+1] == '|' {
				flush()
				i++
			} else {
				cur.WriteByte(ch)
			}
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return out
}

func indexUnquoted(s string, target byte) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(s) {
				i++
			} else if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
		} else if ch == '\\' && i+1 < len(s) {
			i++
		} else if ch == target {
			return i
		}
	}
	return -1
}
