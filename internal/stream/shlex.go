package stream

import (
	"errors"
	"strings"
)

var (
	errNoClosingQuote = errors.New("no closing quotation")
	errNoEscapedChar  = errors.New("no escaped character")
)

// shlexSplit splits s into words the way a POSIX shell quotes them (the
// rules of Python's shlex.split, a de facto reference): no comments, splitting
// only on space, tab, CR and LF. Outside quotes a backslash escapes any rune;
// inside double quotes it escapes only `"` and `\`; single quotes are literal.
// A quoted empty string is kept as an empty word.
func shlexSplit(s string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord, quoted := false, false
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			if inWord || quoted {
				words = append(words, word.String())
				word.Reset()
			}
			inWord, quoted = false, false
		case r == '\\':
			if i+1 >= len(rs) {
				return nil, errNoEscapedChar
			}
			i++
			word.WriteRune(rs[i])
			inWord = true
		case r == '\'' || r == '"':
			end, err := shlexQuoted(rs, i, &word)
			if err != nil {
				return nil, err
			}
			i, inWord, quoted = end, true, true
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if inWord || quoted {
		words = append(words, word.String())
	}
	return words, nil
}

// shlexQuoted appends the quoted section opening at rs[start] and returns the
// index of its closing quote.
func shlexQuoted(rs []rune, start int, word *strings.Builder) (int, error) {
	q := rs[start]
	for i := start + 1; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == q:
			return i, nil
		case r == '\\' && q == '"':
			if i+1 >= len(rs) {
				return 0, errNoEscapedChar
			}
			i++
			if rs[i] != '"' && rs[i] != '\\' {
				word.WriteRune('\\')
			}
			word.WriteRune(rs[i])
		default:
			word.WriteRune(r)
		}
	}
	return 0, errNoClosingQuote
}
