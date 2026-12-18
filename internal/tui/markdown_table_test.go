package tui

import (
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
)

func TestMarkdownTable(t *testing.T) {
	const text = "Capacity\n| Host | Peak | Slot seconds |\n| :--- | :---: | ---: |\n| `界` | 2 | 55 |\n| **Fleet** | **4** | **159** |\nDone"
	const want = "Capacity\nHost  │ Peak │ Slot seconds\n界    │  2   │           55\nFleet │  4   │          159\nDone"
	const width = 27
	rows := markdown(text, width, 10)
	out := strings.Join(rows, "\n")
	if plain := sgr.ReplaceAllString(out, ""); plain != want {
		t.Fatalf("aligned answer:\n%s\nwant:\n%s", plain, want)
	}
	for _, span := range []string{ansiCyan + "Host", ansiGreen + "界", ansiBright + "Fleet"} {
		if !strings.Contains(out, span) {
			t.Errorf("missing inline style %q", span)
		}
	}
	for limit := range len(rows) + 1 {
		preview := markdown(text, width, limit)
		if strings.Join(preview, "\n") != strings.Join(rows[:limit], "\n") {
			t.Errorf("table changed at preview limit %d", limit)
		}
	}
	doc := snippet("Latest", "capacity.md", strings.Split(text, "\n"), Scrubber{}, width+2, 10)
	if got := sgr.ReplaceAllString(strings.Join(doc[1:], "\n"), ""); got != " "+strings.ReplaceAll(want, "\n", "\n ") {
		t.Errorf("markdown preview:\n%s", got)
	}
}

func TestMarkdownTableFleetReview(t *testing.T) {
	const review = `| Host | Slots | Occupied / Capacity slot-min [0,30) | Utilization | Peak occupancy (minutes at full capacity, inclusive) |
|------|------:|------------------------------------:|------------:|------------------------------------------------------|
| east | 4 | 95 / 120 | 79.17% | 4/4 — mins 5–13, 16–21 |
| west | 2 | 44 / 60 | 73.33% | 2/2 — mins 7–9, 11–13, 20–27 |
| fleet | 6 | 139 / 180 | 77.22% | 6/6 — mins 7–9, 11–13, 20–21 |
Done`
	const w = 84
	rows := markdown(review, w, 20)
	got := sgr.ReplaceAllString(strings.Join(rows, "\n"), "")
	if len(rows) != 6 || !strings.HasSuffix(got, "\nDone") {
		t.Fatalf("expected two heading lines and three data rows:\n%s", got)
	}
	var heading [5]string
	var widths [5]int
	for i, line := range strings.Split(got, "\n")[:5] {
		cells := strings.Split(line, " │ ")
		if len(cells) != 5 || visibleLen(line) > w {
			t.Fatal(got)
		}
		for j, cell := range cells {
			if i == 0 {
				widths[j] = visibleLen(cell)
			} else if visibleLen(cell) != widths[j] {
				t.Fatalf("misaligned column %d:\n%s", j, got)
			}
			if i < 2 {
				heading[j] = strings.TrimSpace(heading[j] + " " + strings.TrimSpace(cell))
			}
		}
		if i >= 2 && (strings.HasSuffix(cells[1], " ") || strings.HasSuffix(cells[2], " ") || !strings.HasSuffix(cells[3], "%")) {
			t.Fatal(got)
		}
	}
	if !strings.HasPrefix(review, "| "+strings.Join(heading[:], " | ")+" |\n") || !strings.Contains(got, "6/6 — mins 7–9, 11–13, 20–21") {
		t.Fatal(got)
	}
	for limit := range len(rows) + 1 {
		if preview := markdown(review, w, limit); strings.Join(preview, "\n") != strings.Join(rows[:limit], "\n") {
			t.Fatalf("heading changed at preview limit %d", limit)
		}
	}
}

func TestMarkdownTableWrappedStyles(t *testing.T) {
	const text = "| Key | Value |\n| :---: | ---: |\n| 界 | **ok done** |\n| id | `東西\t南北` |\n| a | *film\x00 reel* |"
	const want = "Key │ Value\n界  │    ok\n    │  done\nid  │  東西\n    │  南北\n a  │  film\n    │  reel"
	out := strings.Join(markdown(text, 11, 12), "\n")
	if got := sgr.ReplaceAllString(out, ""); got != want {
		t.Fatalf("wrapped cells:\n%s\nwant:\n%s", got, want)
	}
	for _, span := range []string{ansiBright + "done", ansiGreen + "南北", ansiItalic + ansiText + "reel"} {
		if !strings.Contains(out, span+ansiReset) {
			t.Errorf("missing continued style %q", span)
		}
	}
}

func TestMarkdownTableWholeValues(t *testing.T) {
	const text = "| ID | State |\n| --- | --- |\n| 123456789 | waiting |"
	for w := 12; w <= 24; w++ {
		lines := markdown(text, w, 12)
		for _, line := range lines {
			if visibleLen(line) > w {
				t.Fatalf("overflow at %d: %q", w, line)
			}
		}
		got := sgr.ReplaceAllString(strings.Join(lines, "\n"), "")
		if w < visibleLen("123456789 │ waiting") {
			if strings.Join(strings.Fields(got), "") != strings.Join(strings.Fields(text), "") {
				t.Fatalf("literal fallback at %d:\n%s", w, got)
			}
		} else if !strings.HasSuffix(got, "123456789 │ waiting") {
			t.Fatalf("split value at %d:\n%s", w, got)
		}
	}
}

func TestMarkdownTableFallback(t *testing.T) {
	const start = "| A | B |\n| --- | --- |\n"
	const table = start + "| x | y |"
	for _, text := range []string{
		start, table + "\n| one |", start + "| x | y", start + "| x | y | z |",
		start + "| a \\| b |", "| A | B |\n| --- | n/a |\n| x | y |",
		"| malformed |\n" + table,
	} {
		got := sgr.ReplaceAllString(strings.Join(markdown(text, 40, 20), "\n"), "")
		if got != strings.TrimSuffix(text, "\n") {
			t.Errorf("unsupported table %q became %q", text, got)
		}
	}
	code := markdown(start+"| `a | b` |", 40, 20)
	if got := strings.Join(code, "\n"); !strings.Contains(got, ansiGreen+"a | b") || sgr.ReplaceAllString(got, "") != start+"| a | b |" {
		t.Errorf("pipe inside inline code split into cells %q", got)
	}
	log := logEntry(api.LogEvent{Kind: "tool_start", Summary: table}, Scrubber{}, 20, 10)
	if got := sgr.ReplaceAllString(strings.Join(log, "\n"), ""); got != table {
		t.Errorf("tool log interpreted as a table %q", got)
	}
	for _, text := range []string{"~~~\n" + table + "\n~~~", "    " + strings.ReplaceAll(table, "\n", "\n    ")} {
		got := sgr.ReplaceAllString(strings.Join(markdown(text, 40, 20), "\n"), "")
		if !strings.Contains(got, "| --- | --- |") || !strings.Contains(got, "| x | y |") {
			t.Errorf("literal code table changed to %q", got)
		}
	}
	var narrow strings.Builder
	for _, row := range markdown(table, 4, 40) {
		if visibleLen(row) > 4 {
			t.Fatalf("narrow overflow %q", row)
		}
		narrow.WriteString(sgr.ReplaceAllString(row, ""))
	}
	if got := strings.ReplaceAll(narrow.String(), " ", ""); got != "|A|B||---|---||x|y|" {
		t.Errorf("narrow table lost content %q", got)
	}
	rows := markdown(start+"| \x1b[2J | x\x00 |", 10, 3)
	if got := sgr.ReplaceAllString(strings.Join(rows, "\n"), ""); got != "A │ B\n  │ x" {
		t.Errorf("untrusted table content %q", got)
	}
	// Short GFM table rule (1-2 hyphens), 4-space indented code, and 4-backtick nested fences.
	shortTable := "| A | B |\n| - | -- |\n| 1 | 2 |"
	if got := sgr.ReplaceAllString(strings.Join(markdown(shortTable, 20, 5), "\n"), ""); !strings.Contains(got, "A │ B") || !strings.Contains(got, "1 │ 2") {
		t.Errorf("short GFM table rule not parsed: %q", got)
	}
	indented := "    - not a bullet"
	if got := strings.Join(markdown(indented, 30, 5), "\n"); strings.Contains(got, "•") {
		t.Errorf("4-space indented code matched blockMarker: %q", got)
	}
	nested := "````\n```\ninner\n```\n````\nafter"
	if got := sgr.ReplaceAllString(strings.Join(markdown(nested, 30, 10), "\n"), ""); !strings.Contains(got, "```") || !strings.Contains(got, "after") {
		t.Errorf("4-backtick nested fence closed prematurely: %q", got)
	}
}

func TestMarkdownLargeTableKeepsLiteralRows(t *testing.T) {
	// A short preview should not need to lay out a whole artifact to
	// render its first rows. Scrolling must preserve those same rows.
	doc := "| Host | Peak |\n| --- | --- |\n" + strings.Repeat("| a | 2 |\n", 1000) + "| b | 4 |"
	preview := markdown(doc, 40, 3)
	full := markdown(doc, 40, 1100)
	if len(preview) != 3 || len(full) != 1003 || strings.Join(full[:3], "\n") != strings.Join(preview, "\n") ||
		sgr.ReplaceAllString(strings.Join(full, "\n"), "") != doc {
		t.Fatalf("large table preview or scroll changed, got %d preview and %d full rows", len(preview), len(full))
	}
}
