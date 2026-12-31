package tui

import (
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/clipperhouse/displaywidth"
)

// Tokyo Night ANSI 24-bit color palette matching Swarm's dark UI.
const (
	ansiReset    = "\x1b[0m"
	ansiBold     = "\x1b[1m"
	ansiItalic   = "\x1b[3m"
	ansiText     = "\x1b[38;2;192;202;245m"
	ansiBright   = "\x1b[38;2;230;239;255m"
	ansiBrand    = "\x1b[38;2;19;31;49m\x1b[48;2;125;207;255m"
	ansiMuted    = "\x1b[38;2;150;164;198m"
	ansiBorder   = "\x1b[38;2;65;72;104m"
	ansiBlue     = "\x1b[38;2;122;162;247m"
	ansiCyan     = "\x1b[38;2;125;207;255m"
	ansiGreen    = "\x1b[38;2;158;206;106m"
	ansiYellow   = "\x1b[38;2;224;175;104m"
	ansiOrange   = "\x1b[38;2;255;158;100m"
	ansiPurple   = "\x1b[38;2;187;154;247m"
	ansiRed      = "\x1b[38;2;247;118;142m"
	ansiBgAdd    = "\x1b[48;2;30;47;45m"
	ansiBgDelete = "\x1b[48;2;57;35;49m"
	ansiBgBar    = "\x1b[48;2;36;40;59m"
	ansiGauge    = "\x1b[38;2;55;62;88m"
	ansiBgBadge  = "\x1b[48;2;36;53;80m"
)

var cells = displaywidth.Options{ControlSequences: true}

var scrubPathRe = regexp.MustCompile(`/(?:home|work|Users|tmp|var|opt)/[^\s'"` + "`" + `]+`)

var codeKeywords = map[string]bool{
	"export": true, "import": true, "from": true, "const": true, "let": true, "var": true,
	"function": true, "fn": true, "pub": true, "struct": true, "enum": true, "impl": true,
	"trait": true, "def": true, "class": true, "async": true, "await": true, "return": true,
	"if": true, "else": true, "elif": true, "for": true, "while": true, "loop": true,
	"match": true, "switch": true, "case": true, "break": true, "continue": true, "new": true,
	"true": true, "false": true, "True": true, "False": true, "None": true, "null": true,
	"undefined": true, "try": true, "catch": true, "except": true, "finally": true, "throw": true,
	"raise": true, "package": true, "func": true, "type": true, "interface": true, "defer": true,
	"go": true, "chan": true, "select": true, "range": true, "use": true, "mod": true, "mut": true,
	"ref": true, "self": true, "Self": true, "in": true, "of": true, "with": true, "as": true,
	"nil": true, "map": true, "make": true, "len": true, "append": true, "default": true,
}

// Scrubber redacts private absolute paths and hostnames for clean demos.
type Scrubber struct {
	Enabled     bool
	hostRe      *regexp.Regexp
	nodeAliases map[string]string
	nodeRes     []nodeRedaction
}

type nodeRedaction struct {
	re    *regexp.Regexp
	alias string
}

// NewScrubber returns a Scrubber configured for the current host and any known
// cluster node names (in display order).
func NewScrubber(enabled bool, nodeNames ...string) Scrubber {
	if !enabled {
		return Scrubber{}
	}
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	return newScrubberForHost(enabled, host, nodeNames...)
}

func newScrubberForHost(enabled bool, host string, nodeNames ...string) Scrubber {
	if !enabled {
		return Scrubber{}
	}
	var unique []string
	seen := map[string]bool{}
	for _, n := range nodeNames {
		n = strings.TrimSpace(n)
		if n == "" || seen[strings.ToLower(n)] {
			continue
		}
		seen[strings.ToLower(n)] = true
		unique = append(unique, n)
	}
	aliases := map[string]string{}
	var nodeRes []nodeRedaction
	for i, n := range unique {
		alias := "local"
		if len(unique) > 1 {
			alias = fmt.Sprintf("node-%d", i+1)
		}
		aliases[strings.ToLower(n)] = alias
		if len(n) >= 3 {
			nodeRes = append(nodeRes, nodeRedaction{
				re:    regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(n) + `\b`),
				alias: alias,
			})
		}
	}
	var re *regexp.Regexp
	if len(host) >= 3 && aliases[strings.ToLower(host)] == "" {
		re = regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(host) + `\b`)
	}
	return Scrubber{Enabled: true, hostRe: re, nodeAliases: aliases, nodeRes: nodeRes}
}

// NodeLabel returns the display name for a node ID, redacting it when Enabled.
func (s Scrubber) NodeLabel(nodeID string) string {
	nodeID = strings.TrimSpace(nodeID)
	if !s.Enabled || nodeID == "" {
		return nodeID
	}
	if alias, ok := s.nodeAliases[strings.ToLower(nodeID)]; ok {
		return alias
	}
	return "local"
}

// Text strips ANSI escape sequences first so terminal styling cannot split or
// shield a hostname or path, then redacts private path prefixes and hostnames.
func (s Scrubber) Text(in string) string {
	if !s.Enabled || in == "" {
		return in
	}
	if strings.ContainsRune(in, '\x1b') {
		in = oscRe.ReplaceAllString(in, "")
		in = csiRe.ReplaceAllString(in, "")
	}
	out := scrubPathRe.ReplaceAllStringFunc(in, func(m string) string {
		base := filepath.Base(m)
		if base == "" || base == "." || base == "/" {
			return "local"
		}
		return base
	})
	for _, nr := range s.nodeRes {
		out = nr.re.ReplaceAllString(out, nr.alias)
	}
	if s.hostRe != nil {
		out = s.hostRe.ReplaceAllString(out, "local")
	}
	return out
}

// csiRe and oscRe strip terminal escape sequences from untrusted worker or
// check output before control-character filtering so raw "[31m" never leaks.
var (
	csiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	oscRe = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
)

// sanitizeLine strips ANSI escape sequences and removes control characters so
// untrusted model, tool, or check output can never corrupt terminal framing.
// Newlines and carriage returns become spaces instead of gluing words together.
func sanitizeLine(s string) string {
	if strings.ContainsRune(s, '\x1b') {
		s = oscRe.ReplaceAllString(s, "")
		s = csiRe.ReplaceAllString(s, "")
	}
	s = strings.ReplaceAll(s, "\t", "  ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\r' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func paint(color, plain string) string {
	return color + sanitizeLine(plain) + ansiReset
}

// Preserve the row background across embedded foreground color resets.
func background(color, line string, w int) string {
	return color + strings.ReplaceAll(padANSI(line, w), ansiReset, ansiReset+color) + ansiReset
}

func bar(line string, w int) string { return background(ansiBgBar, line, w) }

// All layout units are terminal cells, including combining and wide glyphs.
func visibleLen(s string) int { return cells.String(s) }

func fitPlain(s string, w int) string {
	return padANSI(truncPlain(s, w), w)
}

func truncPlain(s string, w int) string {
	if w <= 0 {
		return ""
	}
	return displaywidth.TruncateString(sanitizeLine(s), w, "…")
}

func padANSI(s string, w int) string {
	if w <= 0 {
		return ""
	}
	n := visibleLen(s)
	if n > w {
		s = cells.TruncateString(s, w, "")
		n = visibleLen(s)
	}
	return s + strings.Repeat(" ", max(0, w-n))
}

// wrapLine yields offsets in one sanitized line. Source code keeps every
// space. Prose breaks at words when possible. Both preserve whole graphemes.
func wrapLine(line string, w int, words bool) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		if w <= 0 {
			return
		}
		for pos := 0; ; {
			g := displaywidth.StringGraphemes(line[pos:])
			end, used, space := pos, 0, pos
			for g.Next() {
				if words && g.Value() == " " {
					space = end
				}
				if used > 0 && used+g.Width() > w {
					break
				}
				end += len(g.Value())
				used += g.Width()
			}
			if end == len(line) {
				yield(pos, line[pos:])
				return
			}
			if space > pos && strings.TrimSpace(line[pos:space]) != "" {
				end = space
			}
			part := line[pos:end]
			if words {
				part = strings.TrimRight(part, " ")
				for end < len(line) && line[end] == ' ' {
					end++
				}
			}
			if !yield(pos, part) || end == len(line) {
				return
			}
			pos = end
		}
	}
}

func wrapProse(s string, w int) []string {
	return wrapProseFit(s, w, 0)
}

// wrapProseFit stops as soon as the text would exceed a positive row budget.
// A tile that cannot fit the whole message shows a single truncated line.
func wrapProseFit(s string, w, rows int) []string {
	var lines []string
	for raw := range strings.SplitSeq(s, "\n") {
		for _, line := range wrapLine(sanitizeLine(raw), w, true) {
			if rows > 0 && len(lines) == rows {
				return nil
			}
			lines = append(lines, line)
		}
	}
	return lines
}

// highlightCode applies lightweight Tokyo Night syntax coloring to a single
// sanitized line truncated to width w, padded cleanly to exact width w.
func highlightCode(raw string, w int) string {
	if w <= 0 {
		return ""
	}
	plain := truncPlain(raw, w)
	runes := []rune(plain)
	pad := w - visibleLen(plain)
	trimmed := strings.TrimLeft(plain, " ")
	if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") ||
		strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "# ") || trimmed == "#" {
		return ansiMuted + plain + strings.Repeat(" ", pad) + ansiReset
	}

	var b strings.Builder
	b.Grow(len(plain) + 64)
	last := ""
	color := func(c string) {
		if last != c {
			b.WriteString(c)
			last = c
		}
	}
	n := len(runes)
	for i := 0; i < n; {
		r := runes[i]
		// Line comment: // or # (not Rust attribute #[ or #!)
		if (r == '/' && i+1 < n && runes[i+1] == '/') ||
			(r == '#' && (i+1 >= n || (runes[i+1] != '[' && runes[i+1] != '!'))) {
			color(ansiMuted)
			b.WriteString(string(runes[i:]))
			break
		}
		// Quoted string literal
		if r == '"' || r == '\'' || r == '`' {
			quote := r
			j := i + 1
			for j < n {
				if runes[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if runes[j] == quote {
					j++
					break
				}
				j++
			}
			color(ansiGreen)
			b.WriteString(string(runes[i:j]))
			i = j
			continue
		}
		// Identifier / keyword
		if r == '_' || unicode.IsLetter(r) {
			j := i + 1
			for j < n && (runes[j] == '_' || unicode.IsLetter(runes[j]) || unicode.IsDigit(runes[j])) {
				j++
			}
			word := string(runes[i:j])
			if codeKeywords[word] {
				color(ansiPurple)
			} else if j < n && runes[j] == '(' {
				color(ansiBlue)
			} else {
				color(ansiText)
			}
			b.WriteString(word)
			i = j
			continue
		}
		// Number literal
		if unicode.IsDigit(r) {
			j := i + 1
			for j < n && (unicode.IsDigit(runes[j]) || runes[j] == '.' || runes[j] == '_' || runes[j] == 'x' || (runes[j] >= 'a' && runes[j] <= 'f') || (runes[j] >= 'A' && runes[j] <= 'F')) {
				j++
			}
			color(ansiOrange)
			b.WriteString(string(runes[i:j]))
			i = j
			continue
		}
		// Punctuation / whitespace
		if r != ' ' {
			color(ansiText)
		}
		b.WriteRune(r)
		i++
	}
	if pad > 0 {
		b.WriteString(strings.Repeat(" ", pad))
	}
	b.WriteString(ansiReset)
	return b.String()
}
