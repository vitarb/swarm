package config

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ShowOptions control Show.
type ShowOptions struct {
	Origin bool // end each key line with a comment naming the layer that set it
}

// Show writes the effective configuration as TOML in schema order. Without
// origins the output is itself a valid machine file that resolves to the same
// values.
func (c *Config) Show(w io.Writer, opts ShowOptions) error {
	var b strings.Builder
	c.render(&b, schema, nil, opts.Origin)
	_, err := io.WriteString(w, b.String())
	return err
}

// render writes table t, found at path: its own keys under one header, then
// its sub-tables.
func (c *Config) render(b *strings.Builder, t *entry, path []string, origins bool) {
	var lines, comments []string
	for _, f := range t.fields {
		if l, ok := c.leaves[joinKey(append(slices.Clip(path), f.name))]; ok && f.kind != kTable {
			lines = append(lines, tomlKey(f.name)+" = "+tomlValue(l.value))
			comments = append(comments, l.origin.String())
		}
	}
	if len(lines) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		if len(path) > 0 {
			fmt.Fprintf(b, "[%s]\n", joinKey(path))
		}
		width := 0
		for _, l := range lines {
			width = max(width, len(l))
		}
		for i, l := range lines {
			if origins {
				fmt.Fprintf(b, "%-*s  # %s\n", width, l, comments[i])
			} else {
				b.WriteString(l + "\n")
			}
		}
	}
	for _, f := range t.fields {
		if f.kind != kTable {
			continue
		}
		p := append(slices.Clip(path), f.name)
		if !f.named {
			c.render(b, f, p, origins)
			continue
		}
		for _, name := range c.namesUnder(p) {
			c.render(b, f.child(name), append(slices.Clip(p), name), origins)
		}
	}
}

// namesUnder lists, sorted, the names set below a named table such as checks.
func (c *Config) namesUnder(path []string) []string {
	names := map[string]bool{}
	for _, l := range c.leaves {
		if len(l.path) > len(path) && slices.Equal(l.path[:len(path)], path) {
			names[l.path[len(path)]] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func tomlValue(v any) string {
	switch v := v.(type) {
	case string:
		return tomlString(v)
	case bool:
		return strconv.FormatBool(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		s := strconv.FormatFloat(v, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0" // keep it a TOML float
		}
		return s
	case []string:
		parts := make([]string, len(v))
		for i, s := range v {
			parts[i] = tomlString(s)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []int:
		parts := make([]string, len(v))
		for i, n := range v {
			parts[i] = strconv.Itoa(n)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]string:
		if len(v) == 0 {
			return "{}"
		}
		var parts []string
		for _, k := range slices.Sorted(maps.Keys(v)) {
			parts = append(parts, tomlKey(k)+" = "+tomlString(v[k]))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	}
	panic(fmt.Sprintf("config: no TOML form for %T", v))
}

// tomlString quotes s as a TOML basic string. strconv.Quote is not a fit:
// TOML has no \x or \a escapes.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
