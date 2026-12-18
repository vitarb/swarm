package stream

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// previewKeys are the argument fields that best identify what a tool call
// does, in the order they are tried.
var previewKeys = []string{"command", "cmd", "CommandLine", "file_path", "TargetFile", "path", "Path", "pattern", "query", "url"}

// compactArgPreview formats a one-line preview of a tool call for live
// progress: "tool: <first identifying argument>", whitespace squeezed and
// capped at 160 runes. args is a decoded JSON value. Heredoc bodies are
// redacted from shell commands: they may carry secrets into persistent logs.
func compactArgPreview(toolName string, args any) string {
	shell := previewShellTools[strings.ToLower(strings.TrimSpace(toolName))]
	redact := func(key, v string) string {
		if shell && slices.Contains(shellCommandKeys, key) {
			return redactHeredocBody(v)
		}
		return v
	}
	switch a := args.(type) {
	case object:
		for _, key := range previewKeys {
			if v := squeeze(redact(key, str(a, key))); v != "" {
				return toolName + ": " + capPreview(v)
			}
		}
	case string:
		// A bare string command still may open a file heredoc: redact it.
		if shell {
			a = redactHeredocBody(a)
		}
		if v := squeeze(a); v != "" {
			return toolName + ": " + capPreview(v)
		}
	}
	return toolName
}

// A file heredoc can carry secrets even if its syntax is too complex for
// a code preview. Keep only the opening line in the command summary.
func redactHeredocBody(command string) string {
	if !strings.Contains(command, "<<") {
		return command
	}
	end := 0
	for line := range strings.SplitSeq(command, "\n") {
		end += len(line)
		if strings.Contains(line, "<<") && (strings.Contains(line, ">") || strings.Contains(line, "tee")) {
			return command[:end]
		}
		end++
	}
	return command
}

func capPreview(s string) string {
	if len([]rune(s)) > 160 {
		return runePrefix(s, 157) + "..."
	}
	return s
}

const (
	maxCodePreviewLines = 48
	maxCodePreviewRunes = 3600
)

var previewWriteTools = map[string]bool{
	"write":                       true,
	"edit":                        true,
	"write_file":                  true,
	"edit_file":                   true,
	"write_to_file":               true,
	"replace_file_content":        true,
	"multi_replace_file_content":  true,
	"create_file":                 true,
	"str_replace_editor":          true,
	"str_replace_based_edit_tool": true,
}

// previewShellTools run commands whose text may itself be a single-file
// heredoc write; their command arguments are scanned for one.
var previewShellTools = map[string]bool{
	"bash":        true,
	"shell":       true,
	"run_command": true,
}

// shellCommandKeys are the command-bearing argument fields of those tools.
var shellCommandKeys = []string{"command", "cmd", "CommandLine"}

// isSensitivePath suppresses live code previews for credential-bearing files
// so unregistered secrets never enter persistent stream logs.
func isSensitivePath(p string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(p, "\\", "/")))
	if base == ".env" || strings.HasPrefix(base, ".env.") ||
		base == ".netrc" || base == ".npmrc" || base == ".pypirc" ||
		base == "auth.json" || base == "credentials.json" ||
		strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "id_ed25519") {
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".jks", ".kdbx"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	for _, kw := range []string{"secret", "credential", "password", "token"} {
		if strings.Contains(base, kw) && (strings.HasSuffix(base, ".env") || strings.HasSuffix(base, ".json") ||
			strings.HasSuffix(base, ".toml") || strings.HasSuffix(base, ".yaml") ||
			strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".txt") ||
			!strings.Contains(base, ".")) {
			return true
		}
	}
	return false
}

// extractCodePreview pulls a bounded (file, code) preview strictly from
// recognized write/edit tool schemas across Pi, Claude Code and AgY, and from
// single-file heredoc writes inside shell commands, so live TUIs can show
// real-time code changes without touching node filesystems.
func extractCodePreview(toolName string, args any) (string, string) {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if previewShellTools[name] {
		if a, ok := args.(object); ok {
			for _, key := range shellCommandKeys {
				if file, code := extractBashHeredocPreview(str(a, key)); file != "" {
					return file, code
				}
			}
		}
		return "", ""
	}
	if !previewWriteTools[name] {
		return "", ""
	}
	a, ok := args.(object)
	if !ok {
		return "", ""
	}
	file := or(str(a, "path"), str(a, "file_path"), str(a, "Path"), str(a, "TargetFile"))
	if file == "" || isSensitivePath(file) {
		return "", ""
	}
	code := or(
		str(a, "content"), str(a, "Content"), str(a, "CodeContent"),
		str(a, "newText"), str(a, "new_string"), str(a, "Replacement"), str(a, "ReplacementContent"),
	)
	if code == "" {
		for _, key := range []string{"edits", "Edits", "ReplacementChunks"} {
			items := list(a, key)
			for i := len(items) - 1; i >= 0; i-- {
				if item, ok := items[i].(object); ok {
					if rep := or(str(item, "newText"), str(item, "new_string"), str(item, "Replacement"), str(item, "ReplacementContent")); rep != "" {
						code = rep
						break
					}
				}
			}
			if code != "" {
				break
			}
		}
	}
	if strings.TrimSpace(code) == "" {
		return "", ""
	}
	file = cleanPreviewPath(file)
	return file, boundCodePreview(code)
}

func cleanPreviewPath(p string) string {
	p = strings.TrimSpace(p)
	for _, prefix := range []string{"/workspace/", "./"} {
		p = strings.TrimPrefix(p, prefix)
	}
	if strings.HasPrefix(p, "/publish/") {
		return "publish/" + strings.TrimPrefix(p, "/publish/")
	}
	return p
}

// heredocDelimRe bounds the delimiter to a plain shell word: anything with
// metacharacters makes the command unsafe to interpret.
var heredocDelimRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// extractBashHeredocPreview recognizes one safe single-file heredoc write:
// a cat or tee command writing exactly one file from a heredoc, optionally
// prefixed with `cd <dir> && `. It returns the cleaned, non-sensitive file
// path and bounded code, or ("", "") for anything else: extra commands,
// shell metacharacters, interpreters fed heredocs instead of cat/tee,
// sensitive paths, or a missing closing delimiter.
func extractBashHeredocPreview(command string) (file, code string) {
	command = strings.ReplaceAll(command, "\r\n", "\n")
	if !strings.Contains(command, "<<") {
		return "", ""
	}
	lines := strings.Split(strings.TrimLeft(command, " \t\n"), "\n")
	toks, err := shlexSplit(lines[0])
	if err != nil {
		return "", ""
	}
	// Optional leading `cd <dir> && ` only shifts where the file lands.
	cdDir := ""
	if len(toks) >= 3 && toks[0] == "cd" && toks[2] == "&&" {
		cdDir = toks[1]
		if cdDir == "" || hasShellMeta(cdDir) {
			return "", ""
		}
		toks = toks[3:]
	}
	w, ok := parseHeredocWrite(toks)
	if !ok {
		return "", ""
	}
	if cdDir != "" && !strings.HasPrefix(w.file, "/") {
		w.file = path.Join(cdDir, w.file)
	}
	body, ok := heredocBody(lines[1:], w.delim, w.stripTabs)
	if !ok || strings.TrimSpace(body) == "" {
		return "", ""
	}
	clean := cleanPreviewPath(w.file)
	if isSensitivePath(w.file) || isSensitivePath(clean) {
		return "", ""
	}
	return clean, boundCodePreview(body)
}

// heredocWrite is the parsed shape of one accepted heredoc file write.
type heredocWrite struct {
	file      string
	delim     string
	stripTabs bool // <<- strips leading tabs from body and delimiter
}

// parseHeredocWrite matches the tokens of one cat/tee heredoc write. Exactly
// one heredoc and one output target are allowed; every other token, and any
// shell metacharacter inside the file path, rejects the command.
func parseHeredocWrite(toks []string) (heredocWrite, bool) {
	if len(toks) == 0 {
		return heredocWrite{}, false
	}
	tool := toks[0]
	if tool != "cat" && tool != "tee" {
		return heredocWrite{}, false
	}
	var w heredocWrite
	sawHeredoc, sawRedirect := false, false
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		switch {
		case strings.HasPrefix(t, "<<"):
			if sawHeredoc {
				return heredocWrite{}, false
			}
			marker := strings.TrimPrefix(t, "<<")
			if strings.HasPrefix(marker, "-") {
				w.stripTabs = true
				marker = marker[1:]
			}
			if marker == "" { // `<< 'EOF'`: delimiter is the next word
				i++
				if i >= len(toks) {
					return heredocWrite{}, false
				}
				marker = toks[i]
			}
			if !heredocDelimRe.MatchString(marker) {
				return heredocWrite{}, false
			}
			w.delim, sawHeredoc = marker, true
		case strings.HasPrefix(t, ">"):
			if sawRedirect || tool != "cat" {
				return heredocWrite{}, false
			}
			sawRedirect = true
			w.file = strings.TrimPrefix(strings.TrimPrefix(t, ">"), ">")
			if w.file == "" {
				i++
				if i >= len(toks) {
					return heredocWrite{}, false
				}
				w.file = toks[i]
			}
		case tool == "tee" && t == "-a":
			// tee -a appends to the target file; nothing else to record.
		default:
			if tool != "tee" || strings.HasPrefix(t, "-") || w.file != "" {
				return heredocWrite{}, false
			}
			w.file = t
		}
	}
	if !sawHeredoc || w.file == "" || hasShellMeta(w.file) {
		return heredocWrite{}, false
	}
	return w, true
}

// hasShellMeta rejects file paths that could carry shell expansion, and
// input redirects: `cat >.env<foo` would sneak a sensitive target past the
// plain redirect parse.
func hasShellMeta(p string) bool {
	return strings.ContainsAny(p, "$`~|;&*?[]{}<>\n\r")
}

// heredocBody returns the lines between the command and its closing
// delimiter, stripping leading tabs when <<-. The closing delimiter must be
// present, and nothing but blank lines may follow it.
func heredocBody(lines []string, delim string, stripTabs bool) (string, bool) {
	idx := -1
	for i, l := range lines {
		c := l
		if stripTabs {
			c = strings.TrimLeft(l, "\t")
		}
		if c == delim {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", false
	}
	for _, l := range lines[idx+1:] {
		if strings.TrimSpace(l) != "" {
			return "", false // a second command follows the write
		}
	}
	body := lines[:idx]
	if stripTabs {
		for i, l := range body {
			body[i] = strings.TrimLeft(l, "\t")
		}
	}
	return strings.Join(body, "\n"), true
}

func boundCodePreview(code string) string {
	code = strings.ReplaceAll(code, "\r\n", "\n")
	lines := strings.Split(code, "\n")
	// Skip leading blank lines so previews show active code immediately.
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	if len(lines) > maxCodePreviewLines {
		// For large full-file writes, keep the opening declarations/body lines.
		lines = lines[:maxCodePreviewLines]
	}
	out := strings.Join(lines, "\n")
	if len([]rune(out)) > maxCodePreviewRunes {
		out = runePrefix(out, maxCodePreviewRunes)
	}
	return out
}
