package install

import (
	"bytes"
	"encoding/json"
	"slices"
)

// A minimal JSON scanner that knows where object members start and end, so
// one member can be replaced, added or removed without re-encoding (and
// reordering or reformatting) the rest of a user's file. Callers check
// json.Valid first; the scanner assumes valid input.

type member struct {
	key              string
	start            int // the key's opening quote
	valStart, valEnd int
}

type object struct {
	open, close int // offsets of '{' and '}'
	members     []member
}

func (o *object) find(key string) *member {
	for i := range o.members {
		if o.members[i].key == key {
			return &o.members[i]
		}
	}
	return nil
}

// set returns doc with key's value replaced, or with key appended after the
// last member at its indentation.
func (o *object) set(doc []byte, key string, v any) []byte {
	if m := o.find(key); m != nil {
		return splice(doc, m.valStart, m.valEnd, render(v, indentOf(doc, m.start)))
	}
	k, _ := json.Marshal(key)
	if n := len(o.members); n > 0 {
		last := o.members[n-1]
		ind := indentOf(doc, last.start)
		text := ",\n" + ind + string(k) + ": " + render(v, ind)
		return splice(doc, last.valEnd, last.valEnd, text)
	}
	outer := indentOf(doc, o.open)
	inner := outer + "  "
	text := "\n" + inner + string(k) + ": " + render(v, inner) + "\n" + outer
	return splice(doc, o.open+1, o.close, text)
}

// delete returns doc without key, the exact inverse of set appending it.
func (o *object) delete(doc []byte, key string) []byte {
	i := slices.IndexFunc(o.members, func(m member) bool { return m.key == key })
	switch {
	case i < 0:
		return doc
	case len(o.members) == 1:
		return splice(doc, o.open+1, o.close, "")
	case i > 0:
		return splice(doc, o.members[i-1].valEnd, o.members[i].valEnd, "")
	default:
		return splice(doc, o.members[0].start, o.members[1].start, "")
	}
}

func splice(doc []byte, from, to int, text string) []byte {
	return slices.Concat(doc[:from], []byte(text), doc[to:])
}

// render encodes v with two-space indentation continuing from indent.
func render(v any, indent string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent(indent, "  ")
	if err := enc.Encode(v); err != nil {
		panic(err) // only our own entry types are encoded
	}
	return string(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
}

// indentOf is the leading whitespace of the line holding pos.
func indentOf(doc []byte, pos int) string {
	start := bytes.LastIndexByte(doc[:pos], '\n') + 1
	end := start
	for end < pos && (doc[end] == ' ' || doc[end] == '\t') {
		end++
	}
	return string(doc[start:end])
}

func parseObject(doc []byte, open int) object {
	o := object{open: open}
	i := skipWS(doc, open+1)
	for doc[i] != '}' {
		m := member{start: i}
		end := skipString(doc, i)
		json.Unmarshal(doc[i:end], &m.key)
		i = skipWS(doc, end) + 1 // past ':'
		m.valStart = skipWS(doc, i)
		m.valEnd = skipValue(doc, m.valStart)
		o.members = append(o.members, m)
		i = skipWS(doc, m.valEnd)
		if doc[i] == ',' {
			i = skipWS(doc, i+1)
		}
	}
	o.close = i
	return o
}

func skipWS(doc []byte, i int) int {
	for i < len(doc) && (doc[i] == ' ' || doc[i] == '\t' || doc[i] == '\n' || doc[i] == '\r') {
		i++
	}
	return i
}

// skipString returns the offset just past the string starting at i.
func skipString(doc []byte, i int) int {
	for i++; i < len(doc); i++ {
		switch doc[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return i
}

// skipValue returns the offset just past the value starting at i.
func skipValue(doc []byte, i int) int {
	switch doc[i] {
	case '"':
		return skipString(doc, i)
	case '{', '[':
		depth := 0
		for i < len(doc) {
			switch doc[i] {
			case '"':
				i = skipString(doc, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
		return i
	}
	for i < len(doc) && !bytes.ContainsRune([]byte(",}] \t\r\n"), rune(doc[i])) {
		i++
	}
	return i
}
