package stream

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	shellSuccessMaxLines = 3
	shellSuccessMaxBytes = 300
	shellErrorMaxLines   = 6
	shellErrorMaxBytes   = 600
)

// ansiEscape matches common terminal CSI, OSC, and 2-byte ESC sequences so
// captured shell tails are plain readable text.
var ansiEscape = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)

// isShellTool reports whether toolName is a shell/command execution tool whose
// bounded output tail is worth surfacing in logs.
func isShellTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "bash", "shell", "run_command":
		return true
	default:
		return false
	}
}

// extractOutputText flattens a harness tool output payload (string or structured
// map/slice) into plain text without altering error classification.
func extractOutputText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case object:
		for _, k := range []string{"aggregated_output", "output", "stdout", "text", "message", "stderr"} {
			if s := str(x, k); s != "" {
				return s
			}
		}
		if content, ok := x["content"]; ok {
			return extractOutputText(content)
		}
	case []any:
		var parts []string
		for _, item := range x {
			if s := extractOutputText(item); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// clipShellOutput strips ANSI/control characters and retains a tight UTF-8-safe
// tail of non-empty lines: up to 3 lines / 300 bytes on success, and up to
// 6 lines / 600 bytes on failure.
func clipShellOutput(raw string, isErr bool) string {
	if raw == "" {
		return ""
	}
	maxLines, maxBytes := shellSuccessMaxLines, shellSuccessMaxBytes
	if isErr {
		maxLines, maxBytes = shellErrorMaxLines, shellErrorMaxBytes
	}
	cleaned := sanitizeShellText(raw)
	var lines []string
	for _, line := range strings.Split(cleaned, "\n") {
		trimmed := strings.TrimRightFunc(line, unicode.IsSpace)
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		lines = append(lines, trimmed)
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	joined := strings.Join(lines, "\n")
	return tailUTF8Bytes(joined, maxBytes)
}

func sanitizeShellText(raw string) string {
	s := ansiEscape.ReplaceAllString(raw, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteByte('\n')
		case r == '\r':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteByte(' ')
		case r == '\u2028' || r == '\u2029':
			b.WriteByte('\n')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.Is(unicode.Cf, r):
			// Strip control and bidi/format characters.
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// tailUTF8Bytes keeps at most maxBytes of s from the end on a valid UTF-8
// boundary, prefixing "…" when clipped.
func tailUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ell = "…"
	if maxBytes <= len(ell) {
		return ""
	}
	start := len(s) - (maxBytes - len(ell))
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return ell + s[start:]
}
