package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func gridSnapshot(n int) Snapshot {
	snap := Snapshot{
		Page:    &ui.Page{Run: ui.Head{ID: "grid", Repo: "dispatch"}},
		Now:     time.Unix(1700000000, 0),
		Streams: map[string]*AgentStream{},
	}
	for i := range n {
		id := fmt.Sprintf("worker%02d", i+1)
		row := makeRow(id, string(model.StateRunning), false)
		row.Activity = &client.Activity{Doing: "test " + id}
		row.Title = "Check retry handling"
		row.Effort = "high"
		row.Node = []string{"alpha", "beta"}[i%2]
		row.ToolCalls = i + 1
		snap.Page.Agents = append(snap.Page.Agents, row)
		snap.Streams[id] = &AgentStream{
			LatestFile: id + ".go",
			LatestCode: []string{"func run() {", "    doWork()", "}"},
			Events:     []api.LogEvent{{Kind: "tool_start", Summary: row.Activity.Doing}},
		}
	}
	return snap
}

func TestGridResizingKeepsCode(t *testing.T) {
	snap := gridSnapshot(6)
	for _, size := range []struct{ w, h, tiles int }{
		{73, 24, 2}, {74, 24, 4}, {80, 24, 4}, {104, 14, 2}, {111, 30, 6}, {112, 30, 6}, {120, 40, 6}, {160, 46, 6},
	} {
		frame := Render(snap, Options{PanesOnly: true}, size.w, size.h)
		if n := strings.Count(frame, "doWork"); n != size.tiles {
			t.Errorf("%dx%d rendered %d previews, want %d", size.w, size.h, n, size.tiles)
		}
		if n := strings.Count(frame, "test worker"); n != size.tiles {
			t.Errorf("%dx%d rendered %d current actions, want %d", size.w, size.h, n, size.tiles)
		}
	}
}

func TestGridSkipsWaiting(t *testing.T) {
	rows := gridSnapshot(3).Page.Agents
	rows[1].Activity.Waiting = true
	rows[2].Questions = []client.Message{{ID: "m1", Body: "retry?"}}
	for i, row := range rows {
		if row.IsExecuting() != (i == 0) {
			t.Errorf("execution status incorrect for %s", row.ID)
		}
	}
}

func TestGridPagesFollowSelectedAgent(t *testing.T) {
	snap := gridSnapshot(14)
	rows := snap.Page.Agents
	rows[0].Activity.Waiting = true
	rows[2].State, rows[2].Settled = "done", true
	// Last page on a narrow screen. The two collapsed agents stay labeled,
	// while other running agents are reachable by paging.
	snap.SelectedID = rows[13].ID
	lines := gridBody(snap, Scrubber{}, 73, 22)
	if !strings.Contains(lines[0], "11–12 of 12") || !strings.Contains(lines[0], "worker01") || !strings.Contains(lines[0], "worker03") {
		t.Errorf("missing page or collapsed agent: %q", lines[0])
	}
	body := strings.Join(lines[1:], "")
	for i, r := range rows {
		if strings.Contains(body, r.ID) != (i >= 12) {
			t.Errorf("wrong membership on last page for %s", r.ID)
		}
	}
	// A worker settles, leaving a final page of one. That agent should
	// receive the whole available canvas, keeping the selection at worker14.
	rows[1].State, rows[1].Settled = "done", true
	lines = gridBody(snap, Scrubber{}, 73, 22)
	if !strings.Contains(lines[0], "11 of 11") || !strings.Contains(lines[1], "worker14") || strings.Count(strings.Join(lines, ""), "╭") != 1 {
		t.Errorf("short last page is wrong: %q", lines[:2])
	}
	// Digit shortcuts are the positions in the monitor, even after a
	// finished, pending, or waiting sibling has left the grid.
	snap.SelectedID = "worker04"
	if got := gridBody(snap, Scrubber{}, 120, 30)[1]; !strings.Contains(got, "›[4]") || !strings.Contains(got, "worker04") {
		t.Errorf("wrong selection shortcut %q", got)
	}
}

func TestGridPinAndRetry(t *testing.T) {
	s := gridSnapshot(3)
	s.HideSidebar = true
	s.Page.Agents[1].Settled = true
	s.Page.Agents[1].State = "done"
	s.PinnedID = "worker02"
	frame := Render(s, Options{}, 100, 24)
	if !strings.Contains(frame, "worker02") || strings.Contains(frame, "worker01") || strings.Contains(frame, "worker03") {
		t.Error("pin did not replace live grid with the settled agent")
	}
	s.PinnedID = ""
	s.Page.Agents[0].Attempt = "new-attempt"
	s.Streams["worker01"].AttemptID = "old-attempt"
	frame = Render(s, Options{}, 100, 24)
	if strings.Contains(frame, "worker01.go") || !strings.Contains(frame, "worker03.go") {
		t.Error("unexpected preview after retry")
	}
}

func TestGridTilesAlwaysCoverTheBody(t *testing.T) {
	snap := gridSnapshot(7)
	snap.Page.Agents[0].Title = "Préparer 先行 👋🏽"
	snap.Streams["worker01"].LatestCode = []string{"// 好きな色", "func main() {}"}
	for _, size := range [][2]int{{1, 1}, {8, 7}, {13, 3}, {37, 9}, {80, 22}, {103, 25}, {104, 13}, {104, 16}, {104, 17}, {104, 24}, {104, 25}, {121, 37}} {
		w, h := size[0], size[1]
		for n := 1; n <= 7; n++ {
			view := *snap.Page
			view.Agents = view.Agents[:n]
			s := snap
			s.Page = &view
			lines := gridBody(s, Scrubber{}, w, h)
			if len(lines) != h {
				t.Errorf("grid of %d size %v: rendered %d lines", n, size, len(lines))
			}
			for i, line := range lines {
				if got := visibleLen(line); got != w {
					t.Fatalf("grid of %d size %v row %d: width %d: %q", n, size, i, got, line)
				}
			}
			if h >= 9 && w >= 37 {
				visible := len(selectTiles(view.Agents, "", w, h, false).visible())
				if got := strings.Count(strings.Join(lines, ""), "╭"); got != visible {
					t.Errorf("grid of %d size %v: got %d headers, expected %d", n, size, got, visible)
				}
			}
		}
	}
}

func TestGridAdjacentWrapsByPage(t *testing.T) {
	rows := gridSnapshot(9).Page.Agents
	rows[1].Activity.Waiting = true
	rows[2].State = "pending"
	// Three full pages of two and one final page with a single agent.
	for _, tc := range []struct {
		selected   string
		prev, next int
	}{
		{"worker04", 8, 4},
		{"worker08", 4, 8},
		{"worker09", 6, 0},
	} {
		p := selectTiles(rows, tc.selected, 73, 22, false)
		if p.adjacent(-1) != tc.prev || p.adjacent(1) != tc.next {
			t.Errorf("from %s: prev %d next %d, want %d %d", tc.selected, p.adjacent(-1), p.adjacent(1), tc.prev, tc.next)
		}
	}
	if p := selectTiles(rows[:6], "worker04", 120, 30, false); p.adjacent(1) != 3 {
		t.Errorf("single page moved to %d", p.adjacent(1))
	}
	if p := selectTiles(nil, "", 120, 30, false); p.adjacent(1) != -1 {
		t.Errorf("empty page moved to %d", p.adjacent(1))
	}
}

// gridBody supplies the space available after header and footer.
func gridBody(s Snapshot, sc Scrubber, w, h int) []string {
	s.HideSidebar = true
	return renderGrid(s, sc, layout{right: w, body: h, index: s.selectedIndex(Options{}), page: selectTiles(s.Page.Agents, s.SelectedID, w, h, false)})
}

func TestShortEditKeepsLabeledContextAndCurrentAction(t *testing.T) {
	s := gridSnapshot(1)
	row := s.Page.Agents[0]
	row.Activity.Doing = "bash: go test ./..."
	st := s.Streams[row.ID]
	st.LatestCode = []string{"            readyNow()"}
	st.Events = []api.LogEvent{
		{Kind: "tool_start", Tool: "write", File: "worker.go", Code: "package demo\nfunc earlier() {\n    initWork()\n    runJob()\n}"},
		{Kind: "tool_start", Tool: "edit", File: st.LatestFile, Code: st.LatestCode[0]},
		{Kind: "tool_start", Tool: "bash", Summary: row.Activity.Doing},
	}
	lines := renderAgentTile(row, st, Scrubber{}, 0, true, false, 46, 18, s.Now)
	out := strings.Join(lines, "\n")
	for _, part := range []string{"Earlier", "worker.go", "runJob", "worker01.go", "readyNow"} {
		if !strings.Contains(out, part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Count(out, "go test ./...") != 1 || !strings.Contains(lines[len(lines)-2], "go test ./...") {
		t.Errorf("expected one action at the bottom of the tile")
	}
	if strings.Contains(out, "            readyNow") {
		t.Error("spent a third of the pane on leading indent")
	}
}

func TestFocusPreservesPreviousEdit(t *testing.T) {
	s := gridSnapshot(1)
	r := s.Page.Agents[0]
	s.PinnedID = r.ID
	st := s.Streams[r.ID]
	st.LatestCode = []string{"nextStep()"}
	st.Events = []api.LogEvent{
		{File: "first.go", Code: "package foo\nfunc run() {\n stepOne()\n}"},
		{File: st.LatestFile, Code: st.LatestCode[0]},
	}
	frame := Render(s, Options{}, 120, 32)
	if strings.Count(frame, "nextStep") != 1 || !strings.Contains(frame, "Earlier") || !strings.Contains(frame, "stepOne") {
		t.Error("expanded edit lost its context")
	}
}

func TestActivityWrapsInSpareRows(t *testing.T) {
	r := gridSnapshot(1).Page.Agents[0]
	st := &AgentStream{Events: []api.LogEvent{
		{Kind: "tool_start", Tool: "bash", Summary: "bash: go test -race ./internal/tui -run TestActivity"},
		{Kind: "message", Summary: "The queue now drains before closing a worker"},
	}}
	tall := renderActivityLines(r, st, Scrubber{}, 32, 10)
	compact := renderActivityLines(r, st, Scrubber{}, 32, 2)
	all := strings.Join(tall, "\n")
	if len(tall) < 5 || len(tall) > 10 || !strings.Contains(all, "TestActivity") || !strings.Contains(all, "worker") || !strings.Contains(tall[len(tall)-1], r.Activity.Doing) {
		t.Fatalf("unused space, truncated action or wrong ordering: %s", all)
	}
	if len(compact) != 2 || !strings.Contains(compact[1], r.Activity.Doing) || !strings.Contains(compact[0], "queue") {
		t.Error("compact activity must preserve the most recent events")
	}
}

func TestActivityFitsWholeMessageOrTruncates(t *testing.T) {
	row := gridSnapshot(1).Page.Agents[0]
	for _, tc := range []struct {
		text  string
		lines int
	}{
		{"one\ntwo\nthree\nfour\nfive", 6},
		{"one\ntwo\nthree\nfour\nfive\nsix", 2},
		{"one " + strings.Repeat("界", 4096), 2},
	} {
		st := &AgentStream{Events: []api.LogEvent{{Kind: "message", Summary: tc.text}}}
		lines := renderActivityLines(row, st, Scrubber{}, 18, 10)
		if len(lines) != tc.lines || !strings.Contains(lines[0], "one") || !strings.Contains(lines[len(lines)-1], row.Activity.Doing) {
			t.Fatalf("wanted %d rows with current activity last, got %q", tc.lines, lines)
		}
	}
}
