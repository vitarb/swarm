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
// /inputs/_board.md (such as `cat /inputs/_board.md`, `head -n 20
// /inputs/_board.md`, `sed -n '1,80p' /inputs/_board.md`). It rejects mere
// mentions, existence tests (test/[ /ls/stat), echoed paths, redirections,
// and ambiguous compound scripts.
func shellReadsBoard(command string) bool {
	command = strings.TrimSpace(unwrapShellCommand(command))
	if command == "" || !strings.Contains(command, "_board.md") {
		return false
	}
	// Reject multiline scripts, command substitution, chaining, or redirections.
	if strings.ContainsAny(command, "\n\r;>`$") || strings.Contains(command, "||") {
		return false
	}
	toks, err := shlexSplit(command)
	if err != nil || len(toks) < 2 {
		return false
	}
	// Allow optional single leading `cd <dir> && `.
	if len(toks) >= 4 && toks[0] == "cd" && toks[2] == "&&" {
		toks = toks[3:]
	}
	// Reject remaining compound chains.
	if slices.Contains(toks, "&&") {
		return false
	}
	// Only inspect the first pipeline stage (e.g. `cat /inputs/_board.md | head -n 40`).
	if pipeIdx := slices.Index(toks, "|"); pipeIdx >= 0 {
		toks = toks[:pipeIdx]
	}
	if len(toks) < 2 {
		return false
	}
	cmd := path.Base(toks[0])
	if !boardReadCommands[cmd] {
		return false
	}
	for _, arg := range toks[1:] {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if isBoardPath(arg) {
			return true
		}
	}
	return false
}
