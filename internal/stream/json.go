package stream

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// object is a decoded JSON object. A nil object reads as empty, so a missing
// or mistyped nested object simply yields no fields.
type object = map[string]any

// decodeObject parses a line holding exactly one JSON object; anything else
// (noise, arrays, scalars, trailing junk) yields nil. Numbers stay
// json.Number so integers and floats remain distinguishable.
func decodeObject(line []byte) object {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var o object
	if dec.Decode(&o) != nil {
		return nil
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil
	}
	return o
}

// str returns o[key] if it is a string, else "".
func str(o object, key string) string {
	s, _ := o[key].(string)
	return s
}

// child returns o[key] if it is an object, else nil.
func child(o object, key string) object {
	c, _ := o[key].(object)
	return c
}

// list returns o[key] if it is an array, else nil.
func list(o object, key string) []any {
	l, _ := o[key].([]any)
	return l
}

// integer returns o[key] if it is an integral JSON number that fits int64.
func integer(o object, key string) (int64, bool) {
	n, ok := o[key].(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

// isTrue reports whether o[key] is the JSON literal true.
func isTrue(o object, key string) bool {
	b, _ := o[key].(bool)
	return b
}

// count reads a token counter from the first key present as an integer.
func count(o object, keys ...string) Count {
	for _, k := range keys {
		if o[k] != nil {
			n, ok := integer(o, k)
			return Count{N: n, Set: ok}
		}
	}
	return Count{}
}

// firstOf returns the first value that carries something: not null, false,
// "", {} or []. It mirrors the vendor formats' habit of filling one of
// several alternative fields.
func firstOf(vals ...any) any {
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			continue
		case bool:
			if !x {
				continue
			}
		case string:
			if x == "" {
				continue
			}
		case object:
			if len(x) == 0 {
				continue
			}
		case []any:
			if len(x) == 0 {
				continue
			}
		}
		return v
	}
	return nil
}

// or returns the first non-empty string.
func or(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// runePrefix returns the first n runes of s.
func runePrefix(s string, n int) string {
	i := 0
	for count := 0; i < len(s) && count < n; count++ {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}

// firstLine returns s up to its first line break.
func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// splitLines splits on \n, \r\n and \r, without a trailing empty line.
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// squeeze collapses runs of whitespace to single spaces and trims the ends.
func squeeze(s string) string { return strings.Join(strings.Fields(s), " ") }
