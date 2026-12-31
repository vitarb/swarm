package tui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func briefRun() Snapshot {
	s := parallelRun(3)
	p := s.Page
	p.Run.Title = "Build a host utilisation report"
	p.Agents[0].Title = p.Run.Title
	p.Agents[0].State, p.Agents[0].Settled = "done", true
	p.Agents[1].Title = "Count overlapping tasks"
	p.Agents[2].Title = "Merge intervals by host"
	return s
}

func TestPurposeAndProgress(t *testing.T) {
	s := briefRun()
	p := s.Page
	frame := func(w int) string {
		return strings.Split(sgr.ReplaceAllString(Render(s, Options{}, w, 24), ""), "\n")[1]
	}
	if got := frame(80); !strings.Contains(got, "Build a host utilisation report  ›  Count overlapping tasks +1") {
		t.Fatal(got)
	}
	first := frame(135)
	s.SelectedID = p.Agents[2].ID
	if got := frame(135); got != first || !strings.Contains(got, "Count overlapping tasks · Merge intervals by host") {
		t.Fatalf("purpose follows selection or loses work: %q", got)
	}
	p.Agents[1].Activity.Waiting = true
	if got := frame(80); strings.Contains(got, "Count") || !strings.Contains(got, "Merge intervals by host") || strings.Contains(got, "+1") {
		t.Fatal(got)
	}
	p.Agents[1].Settled = true
	p.Agents[1].State = "done"
	p.Agents[2].State = "done"
	p.Agents[2].Checks = []ui.CheckRow{{Check: client.Check{Name: "unit", State: "running"}, Node: "worker"}}
	if got := frame(80); !strings.Contains(got, "Running unit checks") {
		t.Fatal(got)
	}
	body := s.layout(Options{}, 80, 24).body
	p.Agents[2].Settled = true
	p.Agents[2].Checks[0].State, p.Agents[2].Checks[0].Node = "done", ""
	p.Attention = []ui.Attention{{Agent: "merge", Kind: ui.AttnUnapplied}}
	if got := frame(80); !strings.Contains(got, "Ready for review") || !strings.Contains(got, "[a] Open") || body != s.layout(Options{}, 80, 24).body {
		t.Fatal(got)
	}
	p.Run.Generated = &api.RunTitle{Text: "Report host utilisation"}
	if got := frame(80); !strings.Contains(got, "✦ Report host utilisation") || !strings.Contains(got, "Ready for review") || body != s.layout(Options{}, 80, 24).body {
		t.Fatal(got)
	}
	if got := Render(s, Options{Scrub: true}, 80, 24); strings.Contains(got, "✦") || !strings.Contains(got, p.Run.Title) {
		t.Fatal("scrub must use the original purpose")
	}
}

func TestLiveTitlesRemainScrubbableAcrossRedraws(t *testing.T) {
	p := briefRun().Page
	p.Agents[1].Title = "Review  /tmp/demo/one.go"
	p.Agents[2].Title = "Review\n/tmp/other/one.go"
	stats := summarizeRun(p)
	for _, scrub := range []bool{true, false, true} {
		got := currentWork(p, stats, p.Run.Title, NewScrubber(scrub), 120)
		want := "Review /tmp/demo/one.go · Review /tmp/other/one.go"
		if scrub {
			want = "Review one.go +1"
		}
		if got != want {
			t.Fatalf("scrub=%v: got %q, want %q", scrub, got, want)
		}
	}
}

func TestPickerLivePreview(t *testing.T) {
	s := briefRun()
	p := s.Page
	s.Picking, s.PickerID = true, p.Run.ID
	s.Runs = []api.RunSummary{
		{ID: model.RunID(p.Run.ID), Goal: p.Run.Title, Status: model.StatusOpen},
		{ID: "testing", Goal: "Validate input", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 2}, Waiting: 1, ActiveChecks: 1},
	}
	p.Run.Generated = &api.RunTitle{Text: "Measure machine load"}
	p.Attention = []ui.Attention{{Kind: ui.AttnQuestion, Agent: "worker02", Text: "Use UTC?"}}
	got := sgr.ReplaceAllString(Render(s, Options{}, 110, 24), "")
	for _, v := range []string{"PURPOSE", "✦ Measure machine load", "? Question", "◌ Checking", p.Run.Title, "1 of 3 settled", "Use UTC?"} {
		if !strings.Contains(got, v) {
			t.Errorf("missing %q in %s", v, got)
		}
	}
	if strings.Contains(got, "[a]") {
		t.Fatal("picker has no attention shortcut")
	}
	s.PickerID = "testing"
	if got = Render(s, Options{}, 110, 24); strings.Contains(got, "Measure machine load") || strings.Contains(got, "Use UTC?") || strings.Contains(got, "1 of 3 settled") {
		t.Fatal("stale preview from a different run")
	}
}

func TestPickerMakesRoomForFacts(t *testing.T) {
	s := briefRun()
	p := s.Page
	s.Picking, s.PickerID = true, p.Run.ID
	s.Runs = []api.RunSummary{{ID: model.RunID(p.Run.ID), Goal: p.Run.Title, Status: model.StatusOpen}}
	const title = "Measure peak concurrency and total host usage"
	p.Run.Generated = &api.RunTitle{Text: title}
	p.Agents[0].Checks = []ui.CheckRow{{Check: client.Check{State: "done"}}, {Check: client.Check{State: "failed"}}}
	draw := func(w int) string { return sgr.ReplaceAllString(Render(s, Options{}, w, 24), "") }
	if got := draw(137); strings.Count(got, title) != 1 || !strings.Contains(got, "1/2 checks passed") || !strings.Contains(got, "alpha, beta") || !strings.Contains(got, p.Run.Title) {
		t.Fatalf("wide picker should show evidence alongside the title:\n%s", got)
	}
	if got := draw(80); !strings.Contains(got, title) || !strings.Contains(got, p.Run.Title) {
		t.Fatalf("clipped title missing from preview:\n%s", got)
	}
}

func TestPickerActionStaysPutWhenTitleArrives(t *testing.T) {
	s := briefRun()
	p := s.Page
	s.Picking, s.PickerID = true, p.Run.ID
	p.Attention = []ui.Attention{{Kind: ui.AttnQuestion, Agent: p.Agents[1].ID, Text: "Use UTC?"}}
	s.Runs = []api.RunSummary{{ID: model.RunID(p.Run.ID), Goal: p.Run.Title, Status: model.StatusOpen}}
	for _, w := range []int{80, 139} {
		actionRow := func(title *api.RunTitle) int {
			p.Run.Generated = title
			for i, line := range strings.Split(Render(s, Options{}, w, 24), "\n") {
				if strings.Contains(line, "Use UTC?") {
					return i
				}
			}
			t.Fatal("missing live question")
			return -1
		}
		before := actionRow(nil)
		if after := actionRow(&api.RunTitle{Text: "Report host capacity and overlapping work intervals"}); after != before {
			t.Errorf("at %d columns the question moved from row %d to %d", w, before, after)
		}
	}
}

func TestPickerStatusBeforeHighlight(t *testing.T) {
	for _, tc := range []struct{ kind, want string }{
		{ui.AttnUnapplied, "Review"}, {ui.AttnCheck, "Check failed"}, {ui.AttnFailed, "Failed"},
		{ui.AttnQuestion, "Question"}, {"", "Settled"},
	} {
		r := api.RunSummary{Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateDone: 1}, AttentionKind: tc.kind}
		if got, _ := pickerStatus(r, nil, runStats{}); !strings.Contains(got, tc.want) {
			t.Errorf("unselected %q: %s, want %s", tc.kind, got, tc.want)
		}
	}
	r := api.RunSummary{Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 1}, AttentionKind: ui.AttnUnapplied}
	if got, _ := pickerStatus(r, nil, runStats{}); !strings.Contains(got, "1 active") {
		t.Errorf("review hid live agent: %q", got)
	}
	r.AttentionKind = ui.AttnQuestion
	s := briefRun()
	got, _ := pickerStatus(r, s.Page, summarizeRun(s.Page))
	r.AttentionKind, r.Tasks[model.StateRunning] = "", 2
	unselected, _ := pickerStatus(r, nil, runStats{})
	if got != unselected || !strings.Contains(got, "2 active") {
		t.Errorf("selection changed the status or kept a stale question: %q to %q", unselected, got)
	}
}

func TestTitleWaitsForStableSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := briefRun()
		s.Picking, s.PickerID = true, s.Page.Run.ID
		var loader titleLoader
		update := func(opts Options) { loader.update(s, opts, s.layout(opts, 105, 24)) }
		update(Options{})
		first := loader.due
		if first == nil {
			t.Fatal("no request scheduled")
		}
		time.Sleep(250 * time.Millisecond)
		update(Options{})
		if loader.due != first {
			t.Fatal("new frame postponed an unchanged request")
		}
		s.PickerID = "other"
		update(Options{})
		if loader.due != nil {
			t.Fatal("kept old selection")
		}
		s.PickerID = s.Page.Run.ID
		update(Options{})
		time.Sleep(350 * time.Millisecond)
		select {
		case <-loader.due:
			t.Fatal("scheduled while scrolling")
		default:
		}
		time.Sleep(200 * time.Millisecond)
		select {
		case <-loader.due:
		default:
			t.Fatal("missing request after settling")
		}
		loader.due = nil
		s.Picking = false
		update(Options{})
		if loader.due != nil {
			t.Fatal("Enter must reuse the same request")
		}
		for _, o := range []Options{{Scrub: true}, {PanesOnly: true}} {
			update(o)
			if loader.due != nil {
				t.Fatal("generated during a demo")
			}
		}
		s.Page.Run.Title = "User goal"
		update(Options{})
		if loader.due != nil {
			t.Fatal("asked to rewrite an explicit goal")
		}
	})
}

func TestTitleArrivesOverRunWatch(t *testing.T) {
	v := fakeView(1, fakeAgent{id: "measure", state: model.StateRunning}, fakeAgent{id: "validate", state: model.StateRunning})
	v.Run.Spec.Goal = "Measure queue times"
	v.Run.Tasks["measure"].Spec.Title = v.Run.Spec.Goal
	v.Run.Tasks["validate"].Spec.Title = "Validate percentiles"
	f := newFakeSwarm(v)
	var calls atomic.Int32
	requested := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.Handle("/", f.handler(t))
	mux.HandleFunc("POST /v1/runs/r-1/title", func(w http.ResponseWriter, req *http.Request) {
		if req.ContentLength != 0 || req.URL.RawQuery != "" {
			t.Error("title request sent content")
		}
		if calls.Add(1) == 1 {
			requested <- struct{}{}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	buf := new(lockedBuffer)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := Run(ctx, Config{API: c, RunID: "r-1", Out: buf}); err != nil {
			t.Error(err)
		}
	})
	defer func() { cancel(); wg.Wait() }()
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		t.Fatal("no title request")
	}
	if !strings.Contains(buf.String(), "Measure queue times") || !strings.Contains(buf.String(), "Validate percentiles") {
		t.Fatal("missing initial facts")
	}
	next := *v
	next.Title = &api.RunTitle{Text: "Measure tail latency"}
	next.Version++
	f.bump(&next)
	if !waitFor(time.Second, func() bool { return strings.Contains(buf.String(), "✦ Measure tail latency") }) {
		t.Fatal("title absent from next frame")
	}
	if calls.Load() != 1 {
		t.Fatal("duplicate request")
	}
}

func TestProgressCountsUnshownWork(t *testing.T) {
	s := briefRun()
	s.Page.Agents[0].State, s.Page.Agents[0].Settled = "running", false
	got := strings.Split(sgr.ReplaceAllString(Render(s, Options{}, 80, 24), ""), "\n")[1]
	if !strings.Contains(got, "Count overlapping tasks +1") || strings.Contains(got, "+2") {
		t.Fatal(got)
	}
}

func TestRunPriorityUsesExecutingAgents(t *testing.T) {
	live := api.RunSummary{ID: "live", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 1}}
	waiting := api.RunSummary{ID: "waiting", Status: model.StatusOpen, Created: time.Now(), Tasks: map[model.TaskState]int{model.StateRunning: 1}, Waiting: 1}
	checks := api.RunSummary{ID: "checks", Status: model.StatusOpen, Created: time.Now(), Tasks: map[model.TaskState]int{model.StatePlaced: 1}, ActiveChecks: 1}
	r := newRunner(Config{})
	r.choice = chooseOnStart
	r.applyRuns([]api.RunSummary{waiting, checks, live})
	if r.activeID != "live" || r.choice != followRun {
		t.Fatalf("startup chose %q, want executing run", r.activeID)
	}
	press(r, 27)
	press(r, '0')
	if r.activeID != "live" {
		t.Fatal("0 followed nonexecuting work")
	}
}

func TestPurposeReportsMixedOutcomes(t *testing.T) {
	s := gridSnapshot(1)
	row := &s.Page.Agents[0]
	s.Page.Run.Title = row.Title
	row.State, row.Settled = "done", true
	row.Checks = []ui.CheckRow{{Check: client.Check{Name: "unit", State: "done"}}, {Check: client.Check{Name: "build", State: "failed"}}}
	got := strings.Split(sgr.ReplaceAllString(Render(s, Options{}, 105, 24), ""), "\n")[1]
	if strings.Contains(got, "Work complete") || strings.Contains(got, "passed") {
		t.Fatal("reported success despite a failed check:", got)
	}
}

func TestPreviewFailureVisible(t *testing.T) {
	r := newRunner(Config{})
	r.choice = browseRuns
	r.applyRuns([]api.RunSummary{{ID: "r-1", Goal: "Keep the current row"}})
	r.page = gridSnapshot(1).Page
	r.errText = "run r-1: unavailable"
	s := r.snapshot(time.Now())
	frame := Render(s, Options{}, 120, 24)
	if s.Page != nil || !strings.Contains(frame, "Keep the current row") || !strings.Contains(frame, "unavailable") {
		t.Fatal("preview error or original purpose missing")
	}
}

func TestPurposeReviewWhileRunning(t *testing.T) {
	s := briefRun()
	s.Page.Attention = []ui.Attention{{Kind: ui.AttnUnapplied, Agent: "summary"}}
	got := strings.Split(sgr.ReplaceAllString(Render(s, Options{}, 158, 36), ""), "\n")[1]
	for _, label := range []string{s.Page.Run.Title, "Count overlapping tasks", "Ready for review", "summary", "[a] Open"} {
		if !strings.Contains(got, label) {
			t.Errorf("missing %q during concurrent work: %s", label, got)
		}
	}
	s.Picking, s.PickerID = true, s.Page.Run.ID
	s.Runs = []api.RunSummary{{ID: model.RunID(s.PickerID), Goal: s.Page.Run.Title, Status: model.StatusOpen}}
	if got := Render(s, Options{}, 125, 24); !strings.Contains(got, "Count overlapping tasks") || !strings.Contains(got, "Ready for review") {
		t.Error("picker review displaced live work")
	}
}

func TestReviewNamesTheDeliverableWithoutAModel(t *testing.T) {
	s := briefRun()
	p := s.Page
	p.Run.Title, p.Agents[0].Title = "Count peak workers by host", "Count peak workers by host"
	p.Agents[2].Title = "Build the fleet capacity report"
	for i := range p.Agents {
		p.Agents[i].State, p.Agents[i].Settled = "done", true
	}
	p.Attention = []ui.Attention{{Kind: ui.AttnUnapplied, Agent: p.Agents[2].ID, Text: "patch not applied"}}
	line := func() string { return strings.Split(sgr.ReplaceAllString(Render(s, Options{}, 130, 24), ""), "\n")[1] }
	if got := line(); !strings.Contains(got, p.Run.Title) || !strings.Contains(got, p.Agents[2].Title) || !strings.Contains(got, "[a] Open") {
		t.Fatal(got)
	}
	p.Run.Generated = &api.RunTitle{Text: p.Agents[2].Title}
	if got := line(); strings.Count(got, p.Agents[2].Title) != 1 {
		t.Fatal(got)
	}
}
