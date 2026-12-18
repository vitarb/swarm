package tui

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Match the common Markdown in agent answers. Keep literal output (patches,
// tool commands and test logs) out of this path.
var (
	blockMarker  = regexp.MustCompile(`^( {0,3})(#{1,6}|[-*+]|[0-9]+[.)]|>) +(.+)$`)
	inlineMarker = regexp.MustCompile("`[^`]+`|" + `\*\*?|\[[^\]]+\]\([^ )]+\)`)
	tableRule    = regexp.MustCompile(`^:?-{1,}:?$`)
)

func mdFence(s string) (byte, int) {
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}
	ch, n := s[0], 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return ch, n
}

// A document may already be wrapped at the author's preferred column.
// Reflow soft breaks for the pane, preserving hard breaks and source lines.
// Messages and answers keep their explicit line breaks.
func markdownFile(path string, lines []string) (string, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".mdx", ".markdown":
	default:
		return "", false
	}
	var doc strings.Builder
	var fenceChar byte
	var fenceLen int
	join := false
	for i, line := range lines {
		t := strings.TrimSpace(line)
		code := fenceLen > 0 || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t")
		if ch, n := mdFence(t); n >= 3 {
			if fenceLen > 0 && ch == fenceChar && n >= fenceLen && strings.TrimSpace(t[n:]) == "" {
				fenceChar, fenceLen = 0, 0
			} else if fenceLen == 0 {
				fenceChar, fenceLen, code = ch, n, true
			}
		}
		prose := !code && t != "" && !strings.ContainsAny(t[:1], "#>|") && t != "---" && t != "***"
		if join && prose && !blockMarker.MatchString(line) {
			doc.WriteByte(' ')
			line = strings.TrimLeft(line, " ")
		} else if i > 0 {
			doc.WriteByte('\n')
		}
		doc.WriteString(line)
		join = prose && !strings.HasSuffix(line, "  ") && !strings.HasSuffix(line, "\\")
	}
	return doc.String(), true
}

// Keep byte offsets in the visible text so measuring and wrapping a table
// use the same words, without counting markup or terminal escapes.
type inlineSpan struct {
	end   int
	color string
}

type inlineText struct {
	plain string
	spans []inlineSpan
}

func inlineMarkdown(line, base string) inlineText {
	var text strings.Builder
	var spans []inlineSpan
	add := func(s, color string) {
		if s != "" {
			text.WriteString(s)
			spans = append(spans, inlineSpan{text.Len(), color})
		}
	}
	offset, style, marker := 0, base, ""
	matches := inlineMarker.FindAllStringIndex(line, -1)
	// Unmatched delimiters and multiplication operators stay literal.
	last := map[string]int{}
	for i, loc := range matches {
		if line[loc[0]] == '*' && loc[0] > 0 && line[loc[0]-1] != ' ' {
			last[line[loc[0]:loc[1]]] = i
		}
	}
	for i, loc := range matches {
		add(line[offset:loc[0]], style)
		token := line[loc[0]:loc[1]]
		switch token[0] {
		case '`':
			add(token[1:len(token)-1], ansiGreen)
		case '*':
			switch {
			case token == marker && line[loc[0]-1] != ' ':
				style, marker = base, ""
			case marker == "" && i < last[token] && line[loc[1]] != ' ':
				marker, style = token, ansiItalic+ansiText
				if token == "**" {
					style = ansiBold + ansiBright
				}
			default:
				add(token, style)
			}
		case '[':
			// Keep the destination visible. Never emit a terminal hyperlink.
			name, url, _ := strings.Cut(token[1:len(token)-1], "](")
			add(name, ansiBlue)
			add(" ("+url+")", ansiMuted)
		}
		offset = loc[1]
	}
	add(line[offset:], style)
	return inlineText{text.String(), spans}
}

func (t inlineText) wrap(w, limit int) []string {
	plain, spans := t.plain, t.spans
	var rows []string
	for offset, row := range wrapLine(plain, w, true) {
		end := offset + len(row)
		var b strings.Builder
		for offset < end {
			for spans[0].end <= offset {
				spans = spans[1:]
			}
			next := min(end, spans[0].end)
			b.WriteString(paint(spans[0].color, plain[offset:next]))
			offset = next
		}
		rows = append(rows, b.String())
		if len(rows) == limit {
			break
		}
	}
	return rows
}

func tableCells(raw string) []string {
	if strings.HasPrefix(raw, "    ") || strings.HasPrefix(raw, "\t") {
		return nil
	}
	s := strings.TrimSpace(raw)
	if len(s) < 3 || s[0] != '|' || s[len(s)-1] != '|' || strings.Contains(s, `\|`) {
		return nil
	}
	cells := strings.Split(s[1:len(s)-1], "|")
	for i, cell := range cells {
		if strings.Count(cell, "`")%2 != 0 { // a pipe inside inline code
			return nil
		}
		cells[i] = strings.TrimSpace(sanitizeLine(cell))
	}
	return cells
}

// Keep whole words (notably numbers) intact. Split spare space in proportion
// to how much each column can use, keeping short columns at their natural size.
func tableWidths(table [][]inlineText, budget int) []int {
	widths := make([]int, len(table[0]))
	minimum := make([]int, len(widths))
	used, needed := 0, 0
	for _, row := range table {
		for i, cell := range row {
			if w := max(1, visibleLen(cell.plain)); w > widths[i] {
				used += w - widths[i]
				widths[i] = w
			}
			for word := range strings.SplitSeq(cell.plain, " ") {
				if w := max(1, visibleLen(word)); w > minimum[i] {
					needed += w - minimum[i]
					minimum[i] = w
				}
			}
		}
	}
	if needed > budget {
		return nil
	}
	if used > budget {
		spare, total := budget-needed, used-needed
		for i, w := range widths {
			if extra := w - minimum[i]; extra > 0 {
				share := (spare*extra + total/2) / total
				widths[i] = minimum[i] + share
				spare -= share
				total -= extra
			}
		}
	}
	return widths
}

// Size a complete rectangular table before rendering even its first line.
// Otherwise let normal paragraph wrapping preserve the original lines.
func markdownTable(header, rest string, w, limit int) ([]string, string) {
	const maxCells = 512
	rule, rest, _ := strings.Cut(rest, "\n")
	spec := tableCells(rule)
	if len(spec) < 2 || 2*len(spec) > maxCells {
		return nil, ""
	}
	for _, cell := range spec {
		if !tableRule.MatchString(cell) {
			return nil, ""
		}
	}
	var table [][]inlineText
	raw := header
	for n := 0; ; n++ {
		// Column widths must stay fixed when scrolling. Bound the work
		// for a short preview independently of the viewport height.
		if (n+1)*len(spec) > maxCells {
			return nil, ""
		}
		cells := tableCells(raw)
		if len(cells) != len(spec) {
			return nil, ""
		}
		style := ansiText
		if n == 0 {
			style = ansiBold + ansiCyan
		}
		row := make([]inlineText, len(cells))
		for i, cell := range cells {
			row[i] = inlineMarkdown(cell, style)
		}
		table = append(table, row)
		line, tail, _ := strings.Cut(rest, "\n")
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			if n == 0 { // no data rows
				return nil, ""
			}
			break
		}
		raw, rest = line, tail
	}
	sep := paint(ansiBorder, " │ ")
	widths := tableWidths(table, w-visibleLen(sep)*(len(spec)-1))
	if widths == nil {
		return nil, ""
	}
	var rows []string
	parts := make([][]string, len(spec))
	line := make([]string, len(spec))
	for _, row := range table {
		height := 0
		for i, cell := range row {
			parts[i] = cell.wrap(widths[i], limit-len(rows))
			height = max(height, len(parts[i]))
		}
		for j := range height {
			for i, column := range parts {
				cell := ""
				if j < len(column) {
					cell = column[j]
				}
				left, space := 0, widths[i]-visibleLen(cell)
				if space < 0 {
					return nil, ""
				}
				if strings.HasSuffix(spec[i], ":") {
					left = space
					if strings.HasPrefix(spec[i], ":") {
						left /= 2
					}
				}
				line[i] = strings.Repeat(" ", left) + cell + strings.Repeat(" ", space-left)
			}
			rows = append(rows, strings.Join(line, sep))
		}
		if len(rows) == limit {
			break
		}
	}
	return rows, rest
}

func markdown(text string, w, limit int) []string {
	var rows []string
	var fenceChar byte
	var fenceLen int
	pipe := false
	for text != "" && len(rows) < limit && w > 0 {
		raw, tail, _ := strings.Cut(text, "\n")
		text = tail
		line := sanitizeLine(raw)
		t := strings.TrimSpace(line)
		// Try each pipe block once, even if a malformed table contains
		// many apparent header rules.
		wasPipe := pipe
		pipe = strings.HasPrefix(t, "|")
		if ch, n := mdFence(t); n >= 3 {
			if fenceLen > 0 && ch == fenceChar && n >= fenceLen && strings.TrimSpace(t[n:]) == "" {
				fenceChar, fenceLen = 0, 0
				continue
			}
			if fenceLen == 0 {
				fenceChar, fenceLen = ch, n
				if lang := strings.TrimSpace(t[n:]); lang != "" {
					rows = append(rows, bar(paint(ansiBlue, truncPlain(lang, w)), w))
				}
				continue
			}
		}
		prefix, col := "", ansiText
		switch m := blockMarker.FindStringSubmatch(line); {
		case fenceLen > 0 || m == nil && (strings.HasPrefix(line, "    ") || strings.HasPrefix(raw, "\t")):
			for _, part := range wrapLine(line, w, false) {
				rows = append(rows, bar(highlightCode(part, w), w))
				if len(rows) == limit {
					break
				}
			}
			continue
		case pipe && !wasPipe:
			if table, rest := markdownTable(raw, text, w, limit-len(rows)); table != nil {
				rows = append(rows, table...)
				text = rest
				continue
			}
		case m != nil:
			line = m[3]
			switch marker := m[2]; marker[0] {
			case '#':
				col = ansiBold + ansiCyan
				if len(marker) > 2 {
					col = ansiBold + ansiBlue
				}
			case '>':
				prefix, col = paint(ansiBlue, "│ "), ansiMuted
			default:
				if len(marker) == 1 {
					marker = "•"
				}
				prefix = paint(ansiCyan, m[1]+marker+" ")
			}
		}
		indent := visibleLen(prefix)
		if indent >= w {
			prefix, indent = "", 0
		}
		for _, part := range inlineMarkdown(line, col).wrap(w-indent, limit-len(rows)) {
			rows = append(rows, prefix+part)
			if len(rows) == limit {
				break
			}
			prefix = strings.Repeat(" ", indent)
		}
	}
	return rows
}
