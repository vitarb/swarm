package scrub

import (
	"regexp"
	"strings"
)

// The structural patterns run in order, each on the previous one's output.
// RE2's \s, \d, \b and (?i) are ASCII-only, which changes nothing for the
// ASCII secrets these match. Any non-ASCII character counts as a non-word,
// non-token character, so it never stops a neighbouring secret from being
// redacted: "éhttps://u:pass@h" is redacted, where a Unicode-aware \b, which
// treats "é" as a word character, would keep it in clear.

const pemKinds = `(?:[A-Z0-9 ]*PRIVATE KEY|PGP PRIVATE KEY BLOCK|OPENSSH PRIVATE KEY)`

var (
	pemBegin = regexp.MustCompile(`-----BEGIN ` + pemKinds + `-----`)
	pemEnd   = regexp.MustCompile(`-----END ` + pemKinds + `-----`)
)

// tokenChars is the [A-Za-z0-9_-] class that must not touch most token
// matches on either side.
const tokenChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"

type pattern struct {
	re   *regexp.Regexp
	repl string // a regexp.Expand template
	fn   func(string) string
	// prev and next stand in for a negative lookbehind (?<![prev]) and
	// lookahead (?![next]), which RE2 lacks: bytes that must not touch a
	// match. Empty when the pattern needs no lookaround.
	prev, next string
}

func plain(re, repl string) pattern {
	return pattern{re: regexp.MustCompile(re), repl: repl}
}

func token(label, re string) pattern {
	return pattern{re: regexp.MustCompile(re), repl: "[REDACTED:" + label + "]", prev: tokenChars, next: tokenChars}
}

var patterns = []pattern{
	// An unterminated key runs to the end of the text but keeps a final
	// "\n" (the reference used $ without multiline mode, which also matches
	// before a trailing newline); (\n)?\z does the same here.
	plain(`(?s)-----BEGIN `+pemKinds+`-----.*?(?:-----END `+pemKinds+`-----|(\n)?\z)`, "[REDACTED:pem-private-key]${1}"),
	token("anthropic-key", `sk-ant-[A-Za-z0-9_-]{16,}`),
	token("openai-key", `sk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,}`),
	token("stripe-key", `(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`),
	token("github-token", `(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`),
	token("github-pat", `github_pat_[A-Za-z0-9_]{20,}`),
	token("gitlab-token", `glpat-[A-Za-z0-9_-]{16,}`),
	token("npm-token", `npm_[A-Za-z0-9]{20,}`),
	token("pypi-token", `pypi-[A-Za-z0-9_-]{24,}`),
	token("hf-token", `hf_[A-Za-z0-9]{20,}`),
	token("swarm-token", `sw[njus]_[A-Za-z0-9_-]{32,}`),
	{
		re:   regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`),
		repl: "[REDACTED:aws-access-key]",
		prev: tokenChars[:62], next: tokenChars[:62], // [A-Za-z0-9]
	},
	token("slack-token", `xox[baprs]-[0-9A-Za-z-]{10,}`),
	token("slack-app-token", `xapp-\d-[A-Za-z0-9-]{16,}`),
	token("google-api-key", `AIza[0-9A-Za-z_-]{30,}`),
	token("google-oauth", `ya29\.[0-9A-Za-z_-]{20,}`),
	{
		re:   regexp.MustCompile(`1//[0-9A-Za-z_-]{24,}`),
		repl: "[REDACTED:google-refresh]",
		prev: tokenChars + "/", next: tokenChars,
	},
	token("jwt", `eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
	plain(`(?i)((?:Authorization\s*:\s*(?:Bearer|Basic)|x-api-key\s*:\s*)\s*)([A-Za-z0-9._~+/=-]{12,})`,
		"${1}[REDACTED:auth]"),
	{
		re: regexp.MustCompile(`(?i)(?:Set-)?Cookie\s*:\s*[^\r\n]+`),
		fn: scrubCookieHeader,
	},
	plain(`\b((?:postgres(?:ql)?|mysql|redis|rediss|mongodb(?:\+srv)?|amqp|https?)://[^/\s:@]+:)([^/\s@]{6,})(@)`,
		"${1}[REDACTED:url-secret]${3}"),
	plain(`(?i)(['"]?\b[A-Z0-9_]*(?:API_KEY|ACCESS_KEY|SECRET_KEY|CLIENT_SECRET|API_TOKEN|AUTH_TOKEN|ACCESS_TOKEN|`+
		`REFRESH_TOKEN|ID_TOKEN|BOT_TOKEN|NPM_TOKEN|HF_TOKEN|PRIVATE_KEY|PASSWORD|PASSWD|_SECRET)\b['"]?\s*[:=]\s*\\?['"]?)`+
		`([A-Za-z0-9._~+/=-]{12,})(\\?['"]?)`, "${1}[REDACTED:env-secret]${3}"),
}

// replace is re.sub for one pattern.
func (p *pattern) replace(s string) string {
	if p.fn != nil {
		return p.re.ReplaceAllStringFunc(s, p.fn)
	}
	if p.prev == "" {
		return p.re.ReplaceAllString(s, p.repl)
	}
	// Each token body ends in a greedy run whose class is within next, so
	// when the longest run fails the lookahead no shorter one passes it and
	// checking the leftmost match is exact. A rejected match does not skip
	// ahead: as with a real lookaround, the search resumes one byte after its
	// start.
	var b strings.Builder
	last := 0
	for pos := 0; pos < len(s); {
		loc := p.re.FindStringIndex(s[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[0], pos+loc[1]
		if start > 0 && strings.IndexByte(p.prev, s[start-1]) >= 0 ||
			end < len(s) && strings.IndexByte(p.next, s[end]) >= 0 {
			pos = start + 1
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(p.repl)
		last, pos = end, end
	}
	if last == 0 { // no match; matches are never empty
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

var cookiePairRe = regexp.MustCompile(`([^\r\n=;]+=)([^\r\n;\s]{12,})`)

// scrubCookieHeader redacts cookie values >= 12 non-space chars in Cookie and
// Set-Cookie headers. For Set-Cookie, only the first name=value pair is
// redacted (leaving attributes like Path/Expires/Domain intact); for Cookie,
// every semicolon-separated pair is redacted so multi-cookie headers cannot
// leak a session cookie after a short leading cookie.
func scrubCookieHeader(m string) string {
	colon := strings.IndexByte(m, ':')
	if colon < 0 {
		return m
	}
	prefix, rest := m[:colon+1], m[colon+1:]
	isSetCookie := strings.HasPrefix(strings.ToLower(strings.TrimSpace(prefix)), "set-cookie")
	parts := strings.Split(rest, ";")
	for i, part := range parts {
		if isSetCookie && i > 0 {
			break
		}
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			val := part[eq+1:]
			if len(val) >= 12 && !strings.ContainsAny(val, " \t\r\n") {
				parts[i] = part[:eq+1] + "[REDACTED:cookie]"
			}
		}
	}
	return prefix + strings.Join(parts, ";")
}
