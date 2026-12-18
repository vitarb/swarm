package config

import (
	"bytes"
	"strconv"
	"strings"
)

// The machine file belongs to the user: commands that change it edit one
// line and keep every other byte. The edit reads only plain `[table]`
// headers and `key = ...` lines; a caller loads the result with Load to
// catch anything that view misses (a dotted key elsewhere, say).

// SetString returns data with key set to the string value in [table]: the
// key's line in that table is replaced, else a line is added right after the
// table's header, else the table is appended.
func SetString(data []byte, table, key, value string) []byte {
	return setRaw(data, table, key, tomlString(value))
}

// SetInt returns data with key set to the integer value in [table].
func SetInt(data []byte, table, key string, value int) []byte {
	return setRaw(data, table, key, strconv.Itoa(value))
}

func setRaw(data []byte, table, key, formatted string) []byte {
	line := key + " = " + formatted + "\n"
	lines := bytes.SplitAfter(data, []byte("\n"))
	header, at := findKey(lines, table, key)
	var out bytes.Buffer
	switch {
	case at >= 0:
		for i, l := range lines {
			if i == at {
				l = []byte(line)
				if !bytes.HasSuffix(lines[at], []byte("\n")) {
					l = l[:len(l)-1]
				}
			}
			out.Write(l)
		}
	case header >= 0:
		for i, l := range lines {
			out.Write(l)
			if i == header {
				if !bytes.HasSuffix(l, []byte("\n")) {
					out.WriteByte('\n')
				}
				out.WriteString(line)
			}
		}
	default:
		out.Write(data)
		if len(data) > 0 {
			if !bytes.HasSuffix(data, []byte("\n")) {
				out.WriteByte('\n')
			}
			out.WriteByte('\n')
		}
		out.WriteString("[" + table + "]\n" + line)
	}
	return out.Bytes()
}

// Unset returns data without key's line in [table], and whether it had one.
func Unset(data []byte, table, key string) ([]byte, bool) {
	lines := bytes.SplitAfter(data, []byte("\n"))
	_, at := findKey(lines, table, key)
	if at < 0 {
		return data, false
	}
	return bytes.Join(append(lines[:at:at], lines[at+1:]...), nil), true
}

// findKey returns the line of [table]'s header and of key's line in it, -1
// for either that is missing.
func findKey(lines [][]byte, table, key string) (header, at int) {
	header, at = -1, -1
	in := false
	for i, l := range lines {
		s := strings.TrimSpace(string(l))
		if name, ok := tableHeader(s); ok {
			in = name == table
			if in && header < 0 {
				header = i
			}
			continue
		}
		if rest, ok := strings.CutPrefix(s, key); in && at < 0 && ok && strings.HasPrefix(strings.TrimSpace(rest), "=") {
			at = i
		}
	}
	return header, at
}

// tableHeader reads a `[name]` line; an array-of-tables header counts as
// some other table.
func tableHeader(s string) (string, bool) {
	if !strings.HasPrefix(s, "[") {
		return "", false
	}
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if strings.HasPrefix(s, "[[") || !strings.HasSuffix(s, "]") {
		return "[[", true
	}
	return strings.TrimSpace(s[1 : len(s)-1]), true
}
