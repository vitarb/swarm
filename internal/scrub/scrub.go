// Package scrub redacts secrets from worker output before it is stored or
// shown. testdata/golden.json, frozen reference output recorded from the
// tool's first implementation, pins the behaviour on realistic (ASCII-secret)
// input.
//
// Two kinds of secret are redacted: structural ones recognised by shape (API
// keys, tokens, private keys, credentialed URLs, auth headers, env dumps),
// and literal values registered by the caller, such as the credential a
// harness adapter projected into the sandbox. Each is replaced by
// "[REDACTED:<label>]".
package scrub

import (
	"cmp"
	"encoding/base64"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// MinSecretLen is the shortest literal secret Register accepts, in
// characters; shorter values would redact too much ordinary text.
const MinSecretLen = 12

// Scrubber redacts structural secrets and the literals registered with it.
// The zero value is ready to use and redacts structural secrets only.
//
// A Scrubber is safe for concurrent use: the runner shares one between the
// event stream, the stderr drain and the outbox monitor.
type Scrubber struct {
	mu  sync.RWMutex
	lit *literals // replaced, never mutated, so Scrub can use it unlocked
}

// literals is an immutable snapshot of the registered secrets.
type literals struct {
	labels map[string]string // literal -> label of its first registration
	re     *regexp.Regexp
}

// Register adds value, and its base64, base64url and percent-encoded forms,
// as literal secrets redacted as "[REDACTED:<label>]". Values shorter than
// MinSecretLen are ignored, as are encodings shorter than that. A literal
// keeps the label it was first registered with.
func (sc *Scrubber) Register(value, label string) {
	if utf8.RuneCountInString(value) < MinSecretLen {
		return
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	labels := map[string]string{}
	if sc.lit != nil {
		labels = maps.Clone(sc.lit.labels)
	}
	for i, v := range []string{
		value,
		strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(value)), "="),
		strings.TrimRight(base64.URLEncoding.EncodeToString([]byte(value)), "="),
		quote(value),
	} {
		if _, seen := labels[v]; !seen && (i == 0 || len(v) >= MinSecretLen) {
			labels[v] = label
		}
	}
	// Longest first, so that where one literal is a prefix of another the
	// longer one is redacted whole.
	alts := slices.SortedFunc(maps.Keys(labels), func(a, b string) int {
		return cmp.Or(len(b)-len(a), strings.Compare(a, b))
	})
	for i, v := range alts {
		alts[i] = regexp.QuoteMeta(v)
	}
	sc.lit = &literals{labels: labels, re: regexp.MustCompile(strings.Join(alts, "|"))}
}

// quote percent-encodes value with no safe characters, the strictest common
// URL form: every byte outside A-Z a-z 0-9 _ . - ~ becomes %XX with
// upper-case hex.
func quote(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || strings.IndexByte("_.-~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

// Scrub returns text with every secret redacted. Invalid UTF-8 is replaced
// with U+FFFD first, so the result is always valid UTF-8.
func (sc *Scrubber) Scrub(text string) string {
	return sc.scrub(strings.ToValidUTF8(text, "\uFFFD"))
}

// scrub applies the literals first and then each structural pattern.
func (sc *Scrubber) scrub(s string) string {
	if s == "" {
		return s
	}
	sc.mu.RLock()
	lit := sc.lit
	sc.mu.RUnlock()
	if lit != nil {
		s = lit.re.ReplaceAllStringFunc(s, func(m string) string {
			return "[REDACTED:" + lit.labels[m] + "]"
		})
	}
	for i := range patterns {
		s = patterns[i].replace(s)
	}
	return s
}

// Value scrubs every string inside a decoded JSON value (as produced by
// encoding/json into an any), leaving object keys and the structure intact,
// so that the result still encodes to valid JSON. Maps and slices are copied,
// not modified.
func (sc *Scrubber) Value(v any) any {
	switch v := v.(type) {
	case string:
		return sc.Scrub(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sc.Value(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = sc.Value(item)
		}
		return out
	}
	return v
}
