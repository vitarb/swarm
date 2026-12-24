package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func TestSelectionInputsAndDeliverables(t *testing.T) {
	s := gridSnapshot(1)
	r := &s.Page.Agents[0]
	r.State, r.Settled, r.Attention = "done", true, ui.AttnCheck
	r.Checks = []ui.CheckRow{{Check: client.Check{Name: "build", State: "failed"}}}
	r.Attempt, r.Attempts = "late", []ui.Bar{{ID: "late"}, {ID: "retry"}}
	r.Parent, r.From, r.Ref = "lead-a", []string{"base"}, []string{"research"}
	r.Includes = []string{"base", "earlier"}
	r.Files = []model.File{{Path: "notes.md"}, {Path: "check.log"}}
	if got := strings.Join(selectionLines(s, Scrubber{}, 0, 35, 3), "\n"); !strings.Contains(got, "build") {
		t.Fatal("published outputs displaced failed check")
	}
	s.PinnedID = r.ID
	for _, lines := range [][]string{selectionLines(s, Scrubber{}, 0, 90, 12), renderInspector(s, *r, Scrubber{}, 90, 16)} {
		got := sgr.ReplaceAllString(strings.Join(lines, "\n"), "")
		for _, want := range []string{"1/2", "Includes base, earlier", "From base", "Ref research (read-only)", "Parent lead-a", "Published 2 files", "notes.md", "check.log"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in %s", want, got)
			}
		}
	}
}

func parallelRun(n int) Snapshot {
	s := gridSnapshot(n)
	s.Page.Run.Created = s.Now.Add(-90 * time.Second)
	s.Page.Run.Session = "queue-migration"
	s.Nodes = []api.NodeView{
		{ID: "alpha", State: api.NodeReady, Info: api.NodeInfo{MaxTasks: 4}, Attempts: (n + 1) / 2,
			Host: &api.HostUsage{CPUCores: 32, CPUUsedCores: 4, MemTotalMiB: 128 * 1024, MemUsedMiB: 64 * 1024}},
		{ID: "beta", State: api.NodeReady, Info: api.NodeInfo{MaxTasks: 2}, Attempts: n / 2,
			Host: &api.HostUsage{CPUCores: 8, CPUUsedCores: 2, MemTotalMiB: 16 * 1024, MemUsedMiB: 4 * 1024}},
	}
	for i := range s.Page.Agents {
		r := &s.Page.Agents[i]
		r.Created = s.Page.Run.Created.Add(time.Duration(i) * 5 * time.Second)
		r.Attempts = []ui.Bar{{ID: r.ID + "-1", Created: r.Created, Started: r.Created.Add(time.Second), Node: r.Node}}
	}
	return s
}

func TestOverviewSharesRunTimelineAndLiveTiles(t *testing.T) {
	s := parallelRun(4)
	s.Page.Agents[0].State, s.Page.Agents[0].Settled = "done", true
	s.Page.Agents[0].Attempts[0].Finished = s.Page.Run.Created.Add(5 * time.Second)
	for i := 1; i < len(s.Page.Agents); i++ {
		s.Page.Agents[i].From = []string{"worker01"}
	}
	out := Render(s, Options{}, 160, 44)
	for _, want := range []string{"TIMELINE", "LIVE AGENTS", "HARDWARE", "RAM", "CPU", "worker01", "worker02.go", "worker03.go", "worker04.go", "queue-migration"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in run overview", want)
		}
	}
	if strings.Contains(out, "worker01.go") || strings.Count(out, "doWork") != 3 {
		t.Error("live area should have exactly the three executing agents")
	}
}

func TestOverviewNarrowTileNavigation(t *testing.T) {
	s := parallelRun(6)
	r := newRunner(Config{})
	r.page, r.streams, r.nodes = s.Page, s.Streams, s.Nodes
	step := func(k key) string {
		r.handleKey(k, r.snapshot(s.Now), 80, 24)
		return Render(r.snapshot(s.Now), r.cfg.Options, 80, 24)
	}
	if out := step(keyRight); r.sel.id != "worker03" || !strings.Contains(out, "worker03.go") || !strings.Contains(out, "worker04.go") || !strings.Contains(out, "TIMELINE") {
		t.Fatal("narrow overview must page together with its selection")
	}
	if out := step('\r'); !strings.Contains(out, "SWARM AGENT") || strings.Contains(out, "worker04.go") {
		t.Fatal("focus should expand the selected worker")
	}
	if out := step(27); !strings.Contains(out, "worker03.go") || !strings.Contains(out, "TIMELINE") {
		t.Fatal("Esc should restore the selected overview page")
	}
}

func TestSideBySideOnLaptopAndDesktop(t *testing.T) {
	s := parallelRun(2)
	s.Page.Run.ID = "r-261216-194917-5rmj"
	for _, size := range [][2]int{{110, 24}, {120, 32}, {160, 46}, {190, 52}} {
		l := s.layout(Options{}, size[0], size[1])
		if len(l.page.rects) != 2 || l.page.rects[1].X == 0 {
			t.Errorf("two live sessions should share a row at %v, got %v", size, l.page.rects)
		}
	}
	if l := s.layout(Options{}, 80, 24); len(l.page.rects) != 2 || l.page.rects[1].Y == 0 {
		t.Fatalf("stack the two sessions at 80 columns, got %v", l.page.rects)
	}
	s.HideSidebar = true
	if l := s.layout(Options{}, 80, 24); len(l.page.rects) != 2 || l.page.rects[1].X == 0 {
		t.Fatalf("the full grid should fit two columns at 80, got %v", l.page.rects)
	}
	header, _, _ := strings.Cut(Render(s, Options{}, 80, 24), "\n")
	if !strings.Contains(header, s.Page.Run.ID) || !strings.Contains(header, s.Page.Run.Session) {
		t.Errorf("missing run or session in compact grid header: %s", header)
	}
}

func TestHardwareWithCompactAndIncompleteReports(t *testing.T) {
	n := 77
	host := &api.HostUsage{CPUCores: 32, CPUUsedCores: 4, MemTotalMiB: 65536, MemUsedMiB: 4096,
		GPUs: []api.GPUUsage{{Index: 1, Name: "NVIDIA GeForce Sample", MemUsedMiB: 4 * 1024, MemTotalMiB: 16384, Utilization: &n}, {Index: 0, Name: "Test card", MemUsedMiB: 512, MemTotalMiB: 4096}}}
	for _, h := range []int{1, 2, 3, 4, 5, 6, 7, 8, 10} {
		for _, w := range []int{35, 45, 64} {
			ls := hostLines(host, Scrubber{}, w, h)
			if len(ls) > h {
				t.Errorf("%dx%d: got %d lines", w, h, len(ls))
			}
			for _, line := range ls {
				if visibleLen(line) > w {
					t.Errorf("%dx%d overflows: %q", w, h, line)
				}
			}
			screen := strings.Join(ls, "\n")
			for _, label := range []string{"CPU", "RAM", "GPU", "77%"} {
				if !strings.Contains(screen, label) {
					t.Errorf("%dx%d: missing %s", w, h, label)
				}
			}
			if h >= 8 && (!strings.Contains(screen, "Sample") || !strings.Contains(screen, "Test card") || !strings.Contains(screen, "4.0/16.0 GiB")) {
				t.Errorf("missing GPU details: %s", screen)
			}
		}
	}
	for _, ls := range [][]string{hostLines(&api.HostUsage{CPUCores: 4}, Scrubber{}, 40, 1), hostLines(&api.HostUsage{}, Scrubber{}, 40, 2)} {
		if strings.Contains(strings.Join(ls, "\n"), "RAM") {
			t.Error("invented RAM reading")
		}
	}
	s := parallelRun(2)
	s.Nodes[0].Host = host
	s.NodesStale = true
	for _, width := range []int{158, 70} {
		out := Render(s, Options{}, width, 40)
		if strings.Contains(out, "77%") || strings.Contains(out, "4.0/32") || !strings.Contains(out, "Stale") {
			t.Errorf("stale reading still presented as live at width %d", width)
		}
	}
}

func TestTimelineShowsFamilyBetweenRowsAndAcrossPages(t *testing.T) {
	s := parallelRun(6)
	rows := s.Page.Agents
	rows[1].Parent, rows[4].Parent = rows[0].ID, rows[0].ID
	rows[2].Parent, rows[3].Parent = rows[1].ID, rows[1].ID
	rows[1].Activity.Phase = "writing"
	chart := timeline(s, Scrubber{}, 2, 65, 6, 2)
	for i, want := range map[int]string{3: "┃", 4: "┣╸", 5: "┃ ┃", 6: "┃ ┣╸", 8: "┃ ┗╸", 10: "┗╸"} {
		if !strings.Contains(chart[i], want) {
			t.Errorf("missing family guide %q on line %d: %s", want, i, chart[i])
		}
	}
	if strings.ContainsAny(chart[12], "┣┗┃") {
		t.Errorf("unrelated agent joined the family: %s", chart[12])
	}
	for _, w := range []int{35, 49, 50, 72} {
		page := timeline(s, Scrubber{}, 2, w, 3, 1)
		if !strings.Contains(page[2], "┣╸") || !strings.Contains(page[4], "┃ ┗╸") {
			t.Errorf("lost offscreen parent or sibling at %d columns", w)
		}
		if strings.Contains(page[2], "Writing") != (w >= 50) {
			t.Errorf("wrong activity at %d columns: %s", w, page[2])
		}
		for _, line := range page {
			if visibleLen(line) != w {
				t.Errorf("wanted %d cells, got %d: %s", w, visibleLen(line), line)
			}
		}
	}
}

func TestTimelineDependencyJunctionsAndRetries(t *testing.T) {
	s := parallelRun(4)
	rows := s.Page.Agents
	end := s.Page.Run.Created.Add(4 * time.Second)
	rows[0].Attempts[0].Finished = end
	rows[0].State, rows[0].Settled = "done", true
	for i := 1; i < 3; i++ {
		rows[i].From = []string{rows[0].ID}
	}
	rows[3].Parent = rows[2].ID
	chart := runScale(s, 46).draw(rows, 0, 4, 2)
	for i, want := range map[int]string{0: "╮", 1: "│", 2: "├", 4: "╰", 6: "●"} {
		if !strings.Contains(chart[i], want) {
			t.Errorf("missing %s on line %d, dependency disconnected", want, i)
		}
	}
	if !strings.Contains(chart[2], "▶") || !strings.Contains(chart[4], "▶") || strings.ContainsAny(chart[6], "▶╰┗") {
		t.Errorf("only --from inputs should show a handoff: %s / %s", chart[4], chart[6])
	}
	r := &rows[0]
	r.Attempts[0].Finished = time.Time{}
	r.Attempts[0].LostAt = end
	r.Attempts[0].Lost = true
	r.Attempts = append(r.Attempts, ui.Bar{Created: end, Started: end.Add(3 * time.Second), Finished: end.Add(7 * time.Second)})
	chart = runScale(s, 46).draw(rows, 0, 1, 1)
	if !strings.Contains(chart[0], "×") || !strings.Contains(chart[0], ansiGreen) {
		t.Errorf("retry displaced the lost attempt: %s", chart[0])
	}
}

func TestTimelineLinksFromLaterSiblingInTreeOrder(t *testing.T) {
	s := parallelRun(3)
	rows := s.Page.Agents
	// A child follows its parent on screen, above an earlier top-level input.
	rows[1], rows[2] = rows[2], rows[1]
	rows[1].Parent = rows[0].ID
	rows[1].From = []string{rows[2].ID}
	rows[2].State, rows[2].Settled = "done", true
	rows[2].Attempts[0].Finished = s.Page.Run.Created.Add(8 * time.Second)
	chart := runScale(s, 91).draw(rows, 0, 3, 2)
	for i, want := range map[int]string{2: "╭", 3: "│", 4: "╯"} {
		if !strings.Contains(chart[i], want) {
			t.Errorf("missing %s on line %d of %v", want, i, chart)
		}
	}
}

func TestTimelineHandoffCrossesRunningAgent(t *testing.T) {
	s := parallelRun(3)
	rows := s.Page.Agents
	rows[0].State, rows[0].Settled = "done", true
	rows[0].Attempts[0].Finished = s.Page.Run.Created.Add(8 * time.Second)
	rows[2].From = []string{rows[0].ID}
	chart := runScale(s, 91).draw(rows, 0, 3, 1)
	if !strings.Contains(chart[1], "━┿━") || !strings.Contains(chart[2], "▶") {
		t.Errorf("the input must cross the middle bar without splitting it: %v", chart)
	}
}

func TestRunHeaderAndChartFreezeTogether(t *testing.T) {
	s := parallelRun(2)
	s.Page.Run.Title = s.Page.Agents[0].Title
	for i := range s.Page.Agents {
		r := &s.Page.Agents[i]
		r.Settled = true
		r.State = "cancelled"
		r.Cancelled = s.Page.Run.Created.Add(28 * time.Second)
	}
	out := Render(s, Options{}, 168, 40)
	header := strings.SplitN(out, "\n", 2)[0]
	if strings.Contains(header, s.Page.Run.Title) || !strings.Contains(header, "00:28") || strings.Count(out, "00:28") < 2 {
		t.Fatalf("misleading title or different clocks: %s", header)
	}
	s.Now = s.Now.Add(4 * time.Hour)
	if out != Render(s, Options{}, 168, 40) {
		t.Error("a settled run grew with wall time")
	}
}

func TestOverviewPageMovementDoesNotSkipRows(t *testing.T) {
	s := parallelRun(42)
	r := newRunner(Config{})
	r.page, r.streams, r.nodes = s.Page, s.Streams, s.Nodes
	for _, width := range []int{80, 70} {
		r.sel = selection{}
		seen := map[string]bool{}
		for range 16 {
			snap := r.snapshot(s.Now)
			body := Render(snap, Options{}, width, 24)
			for _, line := range strings.Split(body, "\n") {
				for _, a := range s.Page.Agents {
					if strings.Contains(line, a.ID) {
						seen[a.ID] = true
					}
				}
			}
			r.handleKey(keyPgDown, snap, width, 24)
		}
		if len(seen) != len(s.Page.Agents) {
			t.Errorf("width %d: saw %d of %d agents paging down", width, len(seen), len(s.Page.Agents))
		}
	}
}

func TestCompactOverviewReservesRowsForEveryAgent(t *testing.T) {
	s := parallelRun(7)
	s.Nodes = s.Nodes[:1]
	s.Nodes[0].Host.GPUs = []api.GPUUsage{{Name: "Primary", MemTotalMiB: 2048, Utilization: new(int)}, {Name: "Secondary", MemTotalMiB: 4096}}
	s.Page.Agents[0].Activity.Waiting = true
	s.Page.Attention = []ui.Attention{{Agent: "worker01", Kind: ui.AttnQuestion, Text: "Which file?"}}
	s.Page.Agents[0].Attention = ui.AttnQuestion
	frame := Render(s, Options{}, 80, 24)
	if strings.Contains(frame, "of 7 agents") || !strings.Contains(frame, "worker07") {
		t.Fatal("attention row removed an agent that would fit")
	}
	wide := Render(s, Options{}, 160, 46)
	if !strings.Contains(wide, "1 waiting") || strings.Contains(wide, "1 pending") {
		t.Fatal("a waiting parent is not a pending task")
	}
}

func TestNavigateVisibleLiveTiles(t *testing.T) {
	s := parallelRun(4)
	s.Page.Agents[2].Activity.Waiting = true
	r := newRunner(Config{})
	r.page = s.Page
	for i, want := range []string{"worker02", "worker04", "worker01", "worker04"} {
		k := keyRight
		if i == 3 {
			k = keyLeft
		}
		r.handleKey(k, r.snapshot(s.Now), 160, 46)
		if r.sel.id != want {
			t.Fatalf("live tile %d selected %q instead of %q", i, r.sel.id, want)
		}
	}
}

func TestTimelineRejectsMissingAndReversedHandoffs(t *testing.T) {
	s := parallelRun(2)
	rows := s.Page.Agents
	rows[0].State, rows[0].Settled = "done", true
	rows[0].Attempts[0].Finished = rows[1].Attempts[0].Started.Add(time.Second)
	rows[1].From = []string{rows[0].ID}
	for _, state := range []string{"early", "no timing", "not scheduled"} {
		switch state {
		case "no timing":
			rows[1].Attempts = []ui.Bar{{}}
		case "not scheduled":
			rows[1].Attempts = nil
		}
		plot := runScale(s, 46).draw(rows, 0, 2, 2)
		if strings.ContainsAny(strings.Join(plot, ""), "╭╮╰╯├┤│▶┿") {
			t.Errorf("%s: misleading handoff: %v", state, plot)
		}
	}
}

func TestTimelineLateWinnerAndSameCellRetry(t *testing.T) {
	s := parallelRun(2)
	r := &s.Page.Agents[0]
	r.State, r.Settled = "done", true
	start := s.Page.Run.Created
	r.Attempt = r.Attempts[0].ID
	r.Attempts[0].Lost = true
	r.Attempts[0].LostAt = start.Add(8 * time.Second)
	r.Attempts[0].Finished = start.Add(16 * time.Second)
	r.Attempts = append(r.Attempts, ui.Bar{ID: "retry", Created: start.Add(8 * time.Second), Started: start.Add(9 * time.Second), Finished: start.Add(18 * time.Second)})
	s.Page.Agents[1].From = []string{r.ID}
	s.Page.Agents[1].Attempts[0].Started = start.Add(20 * time.Second)
	s.Page.Agents[1].Attempts[0].Created = start.Add(19 * time.Second)
	plot := runScale(s, 91).draw(s.Page.Agents, 0, 2, 2)
	row := []rune(sgr.ReplaceAllString(plot[0], ""))
	if row[8] != '×' || row[16] != '╮' || !strings.Contains(plot[0], ansiGreen) || r.Elapsed(s.Now) != 15*time.Second {
		t.Errorf("lost the first attempt's actual loss or winning finish: %s", plot[0])
	}

	r.Attempt = "retry"
	r.Attempts[0].Finished = time.Time{}
	r.Attempts[1].Finished = start.Add(10 * time.Second)
	plot = runScale(s, 10).draw(s.Page.Agents, 0, 1, 1)
	if !strings.Contains(plot[0], "×") {
		t.Errorf("loss disappeared in a bucket shared with a short retry: %s", plot[0])
	}
}

func TestTimelineShortAttemptPreservesRowHighlight(t *testing.T) {
	s := parallelRun(2)
	row := &s.Page.Agents[0]
	row.State, row.Settled = "done", true
	a := &row.Attempts[0]
	a.Created = s.Page.Run.Created.Add(15 * time.Second)
	a.Started = a.Created
	a.Finished = a.Started.Add(100 * time.Millisecond)
	plot := runScale(s, 10).draw(s.Page.Agents, 0, 1, 1)[0]
	plain := sgr.ReplaceAllString(plot, "")
	if strings.Count(plain, "◆") != 1 || strings.ContainsAny(plain, "━╺╸") {
		t.Errorf("short attempt must occupy one cell: %q", plain)
	}
	selected := background(ansiBgBadge, plot, 10)
	if !strings.Contains(selected, spanBackground(ansiGreen)+ansiGreen+"◆"+ansiReset+ansiBgBadge) {
		t.Errorf("duration band did not return to the row highlight: %q", selected)
	}
}

func TestTimelineLongRunFitsDurationColumn(t *testing.T) {
	s := parallelRun(2)
	s.Now = s.Page.Run.Created.Add(6*time.Hour + 5*time.Minute)
	for _, w := range []int{35, 50, 70} {
		lines := timeline(s, Scrubber{}, 0, w, 2, 1)
		for _, ln := range lines {
			if visibleLen(ln) != w {
				t.Errorf("long run overflows %d columns: %s", w, ln)
			}
		}
		if !strings.Contains(lines[2], "6h04m") {
			t.Errorf("missing duration at %d columns: %s", w, lines[2])
		}
	}
}

func TestTimelineDistinguishesCrossingAtUnrelatedEndpoint(t *testing.T) {
	s := parallelRun(3)
	rows := s.Page.Agents
	end := s.Page.Run.Created.Add(8 * time.Second)
	for i := 0; i < 2; i++ {
		rows[i].State, rows[i].Settled = "done", true
		rows[i].Attempts[0].Finished = end
	}
	rows[2].From = []string{rows[0].ID}
	rows[2].Attempts[0].Started = end.Add(7 * time.Second)
	plot := runScale(s, 91).draw(rows, 0, 3, 1)
	if !strings.Contains(plot[0], "╮") || !strings.Contains(plot[1], "┿") || strings.Contains(plot[1], "┤") {
		t.Errorf("wire joined unrelated agent: %v", plot)
	}
	if !strings.Contains(plot[2], "┄") || !strings.Contains(plot[2], "▶") {
		t.Errorf("handoff hid startup time: %s", plot[2])
	}
}

func TestOverviewSelectionIndependentGeometryAndBoardSwitching(t *testing.T) {
	s := parallelRun(3)
	// Make worker01 settled (done) and worker02/worker03 running (mixed state).
	s.Page.Agents[0].State, s.Page.Agents[0].DisplayState, s.Page.Agents[0].Settled, s.Page.Agents[0].Executing = "done", "done", true, false
	s.Page.Agents[1].Activity.EditCount = 3
	s.Page.Agents[1].Activity.EditedFiles = []string{"pkg/server/run.go", "pkg/server/board.go"}
	s.Page.Board = []api.BoardEntry{
		{ID: "m1", Seq: 5, Time: s.Now, From: "lead", Kind: model.MsgDecision, Track: "t1", Body: "SECRET_BOARD_DECISION", Validity: model.BoardCurrent},
		{ID: "m2", Seq: 6, Time: s.Now, From: "worker02", Kind: model.MsgWarning, Track: "t1", Body: "old warning", Validity: model.BoardRetracted},
	}
	s.Page.BoardActive = 1
	s.Page.BoardHeadlines = []string{"m1"}

	// 1. Selection-independent geometry: switching between running worker02 and
	//    settled worker01 must keep the BOARD header and selection bar at identical rows!
	lastRowOf := func(frame, needle string) int {
		lines := strings.Split(sgr.ReplaceAllString(frame, ""), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.Contains(lines[i], needle) {
				return i
			}
		}
		return -1
	}
	s.SelectedID = "worker02"
	fRun := Render(s, Options{}, 120, 32)
	s.SelectedID = "worker01"
	fDone := Render(s, Options{}, 120, 32)
	boardRowRun := lastRowOf(fRun, " BOARD ")
	boardRowDone := lastRowOf(fDone, " BOARD ")
	if boardRowRun != boardRowDone || boardRowRun < 0 {
		t.Fatalf("BOARD row shifted across selection: run=%d done=%d", boardRowRun, boardRowDone)
	}
	selRowRun := lastRowOf(fRun, "● Running")
	selRowDone := lastRowOf(fDone, "✓ Done")
	if selRowRun != selRowDone || selRowRun <= boardRowRun {
		t.Fatalf("selection header shifted across running/settled: run=%d done=%d (board=%d)", selRowRun, selRowDone, boardRowRun)
	}
	if !strings.Contains(sgr.ReplaceAllString(fRun, ""), "pkg/server/run.go") {
		t.Fatalf("expected observed edited file in executing selection:\n%s", sgr.ReplaceAllString(fRun, ""))
	}

	// 2. Presentation mode scrubs Board prose while keeping repo-relative edited paths visible.
	s.SelectedID = "worker02"
	fScrub := sgr.ReplaceAllString(Render(s, Options{Scrub: true}, 120, 32), "")
	if strings.Contains(fScrub, "SECRET_BOARD_DECISION") {
		t.Fatalf("Board prose leaked under Scrub=true:\n%s", fScrub)
	}
	if !strings.Contains(fScrub, "pkg/server/run.go") {
		t.Fatalf("repo-relative edited path should remain visible under Scrub=true:\n%s", fScrub)
	}

	// 3. Interactive switching: t toggles Overview BOARD/RUN PROGRESS; b opens SWARM BOARD;
	//    a toggles Active/All; h switches to SWARM HISTORY; Esc restores prior agent.
	r := newRunner(Config{RunID: s.Page.Run.ID})
	r.page, r.nodes, r.streams = s.Page, s.Nodes, s.Streams
	r.sel = selection{id: "worker02"}
	r.handleKey('t', r.snapshot(s.Now), 120, 32)
	if !r.progressLog {
		t.Fatal("t should toggle Overview compact progress to Log")
	}
	r.handleKey('b', r.snapshot(s.Now), 120, 32)
	if !r.history.open || !r.history.boardMode || len(r.history.items) != 1 {
		t.Fatalf("b should open active Board (1 entry), got %+v", r.history)
	}
	if frame := sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 120, 32), ""); !strings.Contains(frame, "SWARM BOARD") {
		t.Fatalf("expected SWARM BOARD title:\n%s", frame)
	}
	r.handleKey('a', r.snapshot(s.Now), 120, 32)
	if !r.history.boardAll || len(r.history.items) != 2 {
		t.Fatalf("a should toggle All board entries (2), got %+v", r.history)
	}
	r.handleKey('h', r.snapshot(s.Now), 120, 32)
	if !r.history.open || r.history.boardMode {
		t.Fatalf("h inside Board should switch to Log tab, got %+v", r.history)
	}
	r.handleKey(27, r.snapshot(s.Now), 120, 32)
	if r.history.open || r.sel.id != "worker02" {
		t.Fatalf("Esc should close overlay and restore worker02, got open=%v sel=%q", r.history.open, r.sel.id)
	}

	// 4. Multi-viewport width/height safety sweep.
	for _, dim := range [][2]int{{42, 9}, {80, 24}, {120, 32}, {160, 45}} {
		frame := Render(s, Options{}, dim[0], dim[1])
		for i, ln := range strings.Split(strings.TrimPrefix(frame, "\x1b[H"), "\n") {
			if visibleLen(ln) != dim[0] {
				t.Fatalf("viewport %dx%d line %d width=%d != %d", dim[0], dim[1], i, visibleLen(ln), dim[0])
			}
		}
	}
}
