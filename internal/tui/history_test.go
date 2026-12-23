package tui

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func TestHistoryHoldsViewport(t *testing.T) {
	r := newRunner(Config{})
	s := gridSnapshot(3)
	r.activeID, r.page, r.streams = s.Page.Run.ID, s.Page, s.Streams
	for i := api.HistoryLimit; i > 0; i-- {
		r.page.History = append(r.page.History, api.Milestone{Seq: uint64(i), Kind: "start", Text: fmt.Sprintf("Started stage %d", i), Time: s.Now.Add(time.Duration(i) * time.Second)})
	}
	step := func(k key) string {
		r.handleKey(k, r.snapshot(s.Now), 80, 24)
		return sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 80, 24), "")
	}
	step('h')
	step(keyPgDown)
	before := step(keyDown)
	if !strings.Contains(before, "Started stage 111") || r.history.index != 17 {
		t.Fatal(before)
	}
	// The new insight references an existing event. The server's rolling
	// window loses two old rows and keeps the same length.
	r.page.History = append([]api.Milestone{
		{Seq: api.HistoryLimit + 1, Kind: "closed", Text: "Run closed"},
		{Seq: api.HistoryLimit, Kind: "insight", Text: "All stages started", Model: "local/qwen", Node: "box"},
	}, r.page.History[:api.HistoryLimit-2]...)
	r.applyRuns([]api.RunSummary{{ID: "new", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 1}}})
	after := sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 80, 24), "")
	if r.activeID != "grid" || !strings.Contains(after, "2 new") ||
		strings.SplitN(before, "\n", 3)[2] != strings.SplitN(after, "\n", 3)[2] {
		t.Fatalf("new activity moved the reader\n%s", after)
	}
	if got := step(keyEnd); !strings.Contains(got, "Started stage 1 ") {
		t.Fatal("the old end of the list should remain readable")
	}
	if got := step(keyHome); !strings.Contains(got, "Run closed") || strings.Contains(got, "2 new") {
		t.Fatal(got)
	}
	step('\r')
	if r.history.evidence {
		t.Fatal("opened a source for a run-only event")
	}
	step(27)
	if r.history.open || r.pinned() || r.choice != followRun {
		t.Fatal("leaving history did not restore follow mode")
	}
}

func TestHistoryEvidenceAndBack(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	s := gridSnapshot(3)
	r.page, r.streams = s.Page, s.Streams
	r.page.Agents[0].Checks = []ui.CheckRow{{Check: client.Check{Name: "test", State: "done"}, Log: "new-log", Attempt: "later"}}
	r.page.Agents[1].Result = "latest"
	r.page.Messages = []ui.Message{{ID: "q1", Body: "unrelated"}, {ID: "m2", From: "lead", To: "worker02", Kind: "answer", Body: "Original message\n\n" + strings.Repeat("more\n\n", 60)}}
	r.page.History = []api.Milestone{{
		Kind: "insight", Text: "Build flags disagree", Model: "local/qwen", Node: "box", Time: s.Now,
		Sources: []api.Evidence{
			{Agent: "worker01", Check: "test", Attempt: "first", Log: "first-log"},
			{Agent: "worker02", Result: "original"},
			{Agent: "worker02", MessageID: "m2"},
		},
	}}
	press(r, 'g')
	press(r, keyEnd)
	prior := r.sel
	press(r, 'h')
	frame := func() string { return sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 120, 30), "") }
	if got := frame(); !strings.Contains(got, "✦ local/qwen @box") || !strings.Contains(got, "Source 1/3") {
		t.Fatal(got)
	}
	press(r, keyRight)
	press(r, '\r')
	if got := wantedArtifact(r.snapshot(s.Now), r.page.Agents[1]); got != "original" {
		t.Fatalf("followed the wrong report: %q", got)
	}
	press(r, keyBackTab)
	snap := r.snapshot(s.Now)
	if got := wantedArtifact(snap, r.page.Agents[0]); got != "first-log" {
		t.Fatalf("followed the wrong check: %q", got)
	}
	snap.Artifact = &artifact{digest: "first-log", text: "Original failure"}
	if got := Render(snap, Options{}, 120, 30); !strings.Contains(got, "Original failure") || strings.Contains(got, "passed") {
		t.Fatal(got)
	}
	press(r, keyLeft)
	if got := frame(); !strings.Contains(got, "Original message") || strings.Contains(got, "unrelated") {
		t.Fatal(got)
	}
	press(r, keyPgDown)
	if r.sel.scroll == 0 {
		t.Fatal("message evidence did not scroll")
	}
	press(r, 27)
	if got := frame(); !strings.Contains(got, "Source 3/3") || r.sel != prior {
		t.Fatal(got)
	}
	press(r, 27)
	if got := frame(); r.history.open || !r.hideSidebar || r.sel != prior || !strings.Contains(got, "doWork") {
		t.Fatal(got)
	}
	press(r, 27)
	if r.choice != browseRuns {
		t.Fatal("expected Runs after leaving the live view")
	}
}

func TestHistoryPriorAttemptLog(t *testing.T) {
	row := makeRow("agent", "running", false)
	row.Attempt = "retry"
	r := streamRunner(t, func(w http.ResponseWriter, req *http.Request) {
		if req.PathValue("attempt") != "previous" || req.PathValue("name") != api.LogStream {
			t.Errorf("unexpected historical log request %s", req.URL)
		}
		data := `{"kind":"message","summary":"Old failure"}`
		w.Header().Set(api.HeaderLogSize, strconv.Itoa(len(data)))
		io.WriteString(w, data)
	}, row)
	r.streams[row.ID] = &AgentStream{AttemptID: "retry", Events: []api.LogEvent{{Kind: "message", Summary: "Retry output"}}}
	r.page.History = []api.Milestone{{Kind: "lost", Sources: []api.Evidence{{Agent: row.ID, Attempt: "previous"}}}}
	press(r, 'h')
	press(r, '\r')
	s := r.snapshot(time.Now())
	var preview previewLoader
	var wg sync.WaitGroup
	preview.update(t.Context(), &wg, r.cfg.API, &s, s.layout(Options{}, 80, 24))
	if preview.done == nil {
		t.Fatal("did not request the old attempt")
	}
	s.Artifact = <-preview.done
	wg.Wait()
	if got := Render(s, Options{}, 80, 24); !strings.Contains(got, "Old failure") || strings.Contains(got, "Retry output") || s.stream(row).AttemptID != "retry" {
		t.Fatal(got)
	}
}

func TestHistoryKeepsCitedAttempt(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	s := gridSnapshot(1)
	r.page = s.Page
	row := &r.page.Agents[0]
	row.State, row.Settled, row.Attempt, row.Result = "done", true, "winner", "latest"
	row.Attempts = []ui.Bar{{ID: "lost", Lost: true}, {ID: "winner", Outcome: "done"}}
	row.Patch = &client.Patch{SHA: "new-patch"}
	row.Files = []model.File{{Path: "new-file.md", Digest: "new-content"}}
	cited := []api.Evidence{{Agent: row.ID, Attempt: "lost", Result: "earlier"}}
	r.page.History = []api.Milestone{
		{Kind: "done", Time: s.Now, Text: "Earlier answer", Sources: cited},
		{Kind: "applied", Time: s.Now, Text: "Earlier patch", Sources: cited},
	}
	press(r, 'h')
	checkEvidence := func() {
		t.Helper()
		snap := r.snapshot(s.Now)
		snap.Artifact = &artifact{digest: "earlier", text: "Original response"}
		got := sgr.ReplaceAllString(Render(snap, Options{}, 80, 24), "")
		if !strings.Contains(got, "Attempt 1/2  ·  lost") || !strings.Contains(got, "Original response") || strings.Contains(got, "new-file") {
			t.Fatal(got)
		}
	}
	checkEvidence()
	press(r, '\r')
	checkEvidence()
	press(r, 27)
	press(r, keyDown)
	press(r, '\r')
	snap := r.snapshot(s.Now)
	if got := wantedArtifact(snap, *row); got != "" {
		t.Fatalf("substituted the latest patch for prior evidence: %q", got)
	}
}

func TestHistoryWaitSnapshot(t *testing.T) {
	r := newRunner(Config{RunID: "grid"})
	s := gridSnapshot(2)
	r.page = s.Page
	r.page.Agents[0].State = string(model.StateBlocked)
	r.page.Agents[0].Why = "Needs the input tree"
	press(r, 'h')
	frame := func() string { return sgr.ReplaceAllString(Render(r.snapshot(s.Now), Options{}, 80, 24), "") }
	if got := frame(); !strings.Contains(got, "No milestones yet") {
		t.Fatal(got)
	}
	r.page.Waits = []api.Milestone{{
		Kind: "wait", Text: "worker01 waiting on worker02",
		Sources: []api.Evidence{{Agent: "worker01"}, {Agent: "worker02", Attempt: "tree"}},
	}}
	if got := frame(); !strings.Contains(got, "Wait snapshot") || !strings.Contains(got, "worker01 waiting on worker02") {
		t.Fatal(got)
	}
	// The first visible entry stays put, including when the blocker clears.
	r.page.Waits = nil
	r.page.History = []api.Milestone{{Seq: 8, Kind: "start", Time: s.Now, Text: "worker01 started"}}
	if got := frame(); !strings.Contains(got, "1 new · Waits changed") || strings.Contains(got, "worker01 started") {
		t.Fatal(got)
	}
	press(r, '\r')
	if got := frame(); !strings.Contains(got, "Current status") || !strings.Contains(got, "Needs the input tree") || !strings.Contains(got, "Wait snapshot") {
		t.Fatal(got)
	}
	press(r, '\t')
	if r.sel.id != "worker02" || r.sel.view != client.ViewLog {
		t.Fatalf("dependency evidence: %+v", r.sel)
	}
	press(r, 27)
	press(r, keyHome)
	if got := frame(); !strings.Contains(got, "worker01 started") || strings.Contains(got, "waiting on") {
		t.Fatal(got)
	}
}

func TestHistoryScrubAndBounds(t *testing.T) {
	r := newRunner(Config{RunID: "grid", Options: Options{Scrub: true}})
	r.page = gridSnapshot(1).Page
	r.page.History = []api.Milestone{
		{Seq: 1, Kind: "insight", Text: "private insight", Model: "test-model", Node: "secret-box"},
		{Seq: 2, Kind: "finding", Text: "a1: SECRET_BOARD_FACT", Sources: []api.Evidence{{Agent: "a1", MessageID: "m2"}}},
		{Seq: 1, Kind: "start", Node: "buildbox", Text: "Started on buildbox /home/private/先行👋🏽.go\x1b[2J"},
	}
	r.page.Board = []api.BoardEntry{
		{Seq: 2, ID: "m2", From: "a1", Kind: model.MsgFinding, Body: "SECRET_BOARD_FACT", Validity: model.BoardCurrent},
	}
	press(r, 'h')
	r.page.History = nil // The retained list must still scrub the host.
	for _, size := range [][2]int{{1, 1}, {2, 3}, {18, 6}, {42, 9}, {80, 24}, {145, 39}} {
		w, h := size[0], size[1]
		got := Render(r.snapshot(time.Now()), r.cfg.Options, w, h)
		for _, private := range []string{"private", "buildbox", "secret-box", "test-model", "✦", "\x1b[2J", "SECRET_BOARD_FACT"} {
			if strings.Contains(got, private) {
				t.Fatalf("history leaked %q: %q", private, got)
			}
		}
		lines := strings.Split(strings.TrimPrefix(got, "\x1b[H"), "\n")
		if len(lines) != h {
			t.Fatalf("height %d, want %d", len(lines), h)
		}
		for _, l := range lines {
			if visibleLen(l) != w {
				t.Fatalf("wrong width for %dx%d: %q", w, h, l)
			}
		}
	}
}

func TestHistoryCheckTailAndFocusReturn(t *testing.T) {
	id := strings.Repeat("a", 64)
	body := strings.Repeat("x", previewBytes) + "\nFAIL latest assertion\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.ServeContent(w, req, "", time.Time{}, strings.NewReader(body))
	}))
	defer srv.Close()
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(Config{RunID: "grid"})
	r.page = gridSnapshot(1).Page
	// A newer attempt may be running a check with the same name.
	r.page.Agents[0].Checks = []ui.CheckRow{{Check: client.Check{Name: "lint", State: "running"}, Attempt: "new"}}
	r.page.History = []api.Milestone{{Kind: "failed", Sources: []api.Evidence{{Agent: "worker01", Check: "lint", Log: id}}}}
	press(r, 'l')
	press(r, 'h')
	var p previewLoader
	var wg sync.WaitGroup
	defer wg.Wait()
	s := r.snapshot(time.Now())
	p.update(t.Context(), &wg, c, &s, s.layout(Options{}, 110, 24))
	if p.done == nil {
		t.Fatal("no preview for check")
	}
	p.finish(<-p.done, s.Now)
	s.Artifact = p.cached
	frame := func() string { return sgr.ReplaceAllString(Render(s, Options{}, 110, 24), "") }
	if got := frame(); !strings.Contains(got, "FAIL latest assertion") || !strings.Contains(got, "Esc Agent") {
		t.Errorf("wrong check preview or back hint:\n%s", got)
	}
	press(r, '\r')
	s = r.snapshot(time.Now())
	p.update(t.Context(), &wg, c, &s, s.layout(Options{}, 110, 24))
	if p.done != nil || !strings.Contains(frame(), "FAIL latest assertion") || strings.Contains(frame(), "required  ·  running") {
		t.Fatal("Enter should reuse the same check tail")
	}
	press(r, 27)
	press(r, 27)
	if !r.sel.focus || r.sel.view != client.ViewLog {
		t.Fatal("expected to return to the agent log")
	}
}
