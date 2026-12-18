package stream

import (
	"regexp"
	"strings"
)

// Heuristics over Codex shell commands and their output: unwrap the
// `bash -lc '...'` launcher for previews, pick the line that explains a
// failure, and recognise a search that merely found nothing.

var (
	shellLauncher = regexp.MustCompile(`^(?:(?:/usr)?/bin/)?(?:bash|sh)\s+-l?c\s+`)

	failureLine      = regexp.MustCompile(`(?i)\b(?:fail(?:ed|ures?)?|\w*errors?|traceback|exit(?:ed)?)\b`)
	strongDiagnostic = regexp.MustCompile(`(?i)^(?:(?:AssertionError|RuntimeError|ValueError|TypeError|SyntaxError|ImportError|` +
		`ModuleNotFoundError|FAIL|ERROR|fatal|rg|grep|egrep|fgrep):|` +
		`Traceback \(most recent call last\):|error\[E\d+\])` +
		`|\b(?:permission denied|no such file or directory|command not found|panicked at)\b`)
	// sourceLine matches quoted source code (numbered listings, raise/except,
	// "error" keys), whose error words describe code rather than a failure.
	sourceLine   = regexp.MustCompile(`^\s*(?:\d+\s+|except\b|raise\b|["'])|["']error["']\s*:|\.get\(["']error["']\)`)
	zeroFailures = regexp.MustCompile(`(?i)\b0\s+(?:fail(?:ure|ed)?s?|errors?)\b`)
	searchError  = regexp.MustCompile(`(?i)^\s*(?:rg|grep|egrep|fgrep):|\b(?:regex parse error|traceback|assertionerror|swarm-check: failed)\b`)

	shellQuoted     = regexp.MustCompile(`(?s)'[^']*'|"(?:\\.|[^"\\])*"|\\[^\n]`)
	shellAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	shellUnsafe     = regexp.MustCompile(`['"\\#(){}$&]|\|\|`)
	shellStage      = regexp.MustCompile(`[^;\n|]+`)
	devNullAtEnd    = regexp.MustCompile(`\s+2>\s*/dev/null$`)
	devNull         = regexp.MustCompile(`\s+2>\s*/dev/null\b`)
)

var searchPrecedingSafe = map[string]bool{
	"awk": true, "basename": true, "bat": true, "cat": true, "cut": true, "dirname": true,
	"echo": true, "egrep": true, "fd": true, "fgrep": true, "file": true, "find": true,
	"grep": true, "head": true, "ls": true, "nl": true, "printf": true, "pwd": true,
	"readlink": true, "realpath": true, "rg": true, "sed": true, "sort": true, "stat": true,
	"tail": true, "tr": true, "tree": true, "uniq": true, "wc": true,
}

var outputFields = []string{"stderr", "aggregated_output", "output"}

// unwrapShellCommand returns the script of `bash -lc '<script>'`, or the
// trimmed command when it is not exactly one quoted argument.
func unwrapShellCommand(command string) string {
	command = strings.TrimSpace(command)
	loc := shellLauncher.FindStringIndex(command)
	if loc == nil {
		return command
	}
	payload := command[loc[1]:]
	if !strings.HasPrefix(payload, "'") && !strings.HasPrefix(payload, `"`) {
		return command
	}
	if args, err := shlexSplit(payload); err == nil && len(args) == 1 {
		return args[0]
	}
	return command
}

// shellFailureReason picks the most telling line of a failed command's
// output, scanning from the end: a strong diagnostic wins, then a line
// mentioning failure, then any line, then the swarm-check banner.
func shellFailureReason(item object) string {
	fallback, banner, generic := "", "", ""
	for _, key := range outputFields {
		lines := splitLines(str(item, key))
		for i := len(lines) - 1; i >= 0; i-- {
			raw := lines[i]
			line := squeeze(raw)
			if line == "" || sourceLine.MatchString(raw) || zeroFailures.MatchString(line) {
				continue
			}
			if strings.HasPrefix(strings.ToLower(line), "swarm-check: failed") {
				banner = or(banner, line)
				continue
			}
			if strongDiagnostic.MatchString(line) {
				return runePrefix(line, 110)
			}
			if generic == "" && failureLine.MatchString(line) {
				generic = runePrefix(line, 110)
			}
			fallback = or(fallback, runePrefix(line, 110))
		}
	}
	return or(generic, fallback, runePrefix(banner, 110))
}

// isEmptySearchExit reports whether exit status 1 only means a final
// rg/grep found no matches: every earlier stage must be a read-only command,
// with no redirection, substitution or control flow that could hide a real
// failure, and the output must not carry an error.
func isEmptySearchExit(cmd string, item object) bool {
	if cmd == "" {
		return false
	}
	for _, marker := range []string{"<<", "\\\n", "$(", "`"} {
		if strings.Contains(cmd, marker) {
			return false
		}
	}
	// Blank out quoted text (keeping byte offsets) so operators inside
	// quotes do not split stages.
	syntax := shellQuoted.ReplaceAllStringFunc(cmd, func(m string) string { return strings.Repeat("x", len(m)) })
	if shellUnsafe.MatchString(syntax) {
		return false
	}
	var stages [][]int
	for _, loc := range shellStage.FindAllStringIndex(syntax, -1) {
		if strings.TrimSpace(syntax[loc[0]:loc[1]]) != "" {
			stages = append(stages, loc)
		}
	}
	if len(stages) == 0 {
		return false
	}
	final := stages[len(stages)-1]
	if strings.HasSuffix(strings.TrimSpace(syntax[:final[0]]), "|") || strings.Contains(syntax[final[1]:], "|") {
		return false
	}
	for i, loc := range stages {
		if !safeStage(cmd, syntax, loc, i == len(stages)-1) {
			return false
		}
	}
	return !outputShowsError(item)
}

func safeStage(cmd, syntax string, loc []int, final bool) bool {
	invocation := strings.TrimRight(syntax[loc[0]:loc[1]], " \t\r\n\v\f")
	if final {
		invocation = devNullAtEnd.ReplaceAllString(invocation, "")
		if strings.ContainsAny(invocation, "<>") {
			return false
		}
	}
	// The stage's own words, taken from the original command so quotes are honoured.
	args, err := shlexSplit(cmd[loc[0] : loc[0]+len(invocation)])
	if err != nil {
		return false
	}
	if len(args) > 0 && args[0] == "env" {
		args = args[1:]
	}
	for len(args) > 0 && shellAssignment.MatchString(args[0]) {
		args = args[1:]
	}
	if len(args) == 0 {
		return false
	}
	if final {
		switch args[0] {
		case "rg", "grep", "egrep", "fgrep":
			return true
		}
		return false
	}
	if strings.Contains(devNull.ReplaceAllString(invocation, ""), ">") {
		return false
	}
	name := args[0][strings.LastIndex(args[0], "/")+1:]
	if !searchPrecedingSafe[name] {
		return false
	}
	for _, a := range args[1:] {
		if name == "sed" && (a == "--in-place" || strings.HasPrefix(a, "-i")) {
			return false
		}
		if name == "find" && (a == "-exec" || a == "-execdir" || a == "-ok" || a == "-okdir" || a == "-delete") {
			return false
		}
	}
	return true
}

func outputShowsError(item object) bool {
	for _, key := range outputFields {
		for _, line := range splitLines(str(item, key)) {
			if !sourceLine.MatchString(line) &&
				(searchError.MatchString(line) || strongDiagnostic.MatchString(strings.TrimLeft(line, " \t\v\f"))) {
				return true
			}
		}
	}
	return false
}
