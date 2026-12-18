package tui

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestProgressHoldsGeometryAndHighlightsCurrentWait(t *testing.T) {
	s := parallelRun(2)
	p := s.Page
	p.History = []api.Milestone{{Kind: "start", Time: p.Run.Created.Add(43 * time.Second), Text: "Workers started on alpha"}}
	p.Waits = []api.Milestone{{Kind: "wait", Text: "Report waiting on worker02"}}
	narrow := s.layout(Options{}, 80, 24)
	got := sgr.ReplaceAllString(Render(s, Options{}, 80, 24), "")
	for _, want := range []string{"TIMELINE", "RUN PROGRESS", "h History", "Report waiting on worker02", "+00:43", "worker01.go", "worker02.go"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in compact view\n%s", want, got)
		}
	}
	p.Waits = nil
	p.History = append([]api.Milestone{{Kind: "insight", Text: "Audit counts 103 seconds and report counts 159.", Model: "local/qwen", Node: "alpha"}}, p.History...)
	after := s.layout(Options{}, 80, 24)
	if !slices.Equal(narrow.page.rects, after.page.rects) || narrow.left != after.left {
		t.Fatal("new observation moved live tiles")
	}
	for _, scrub := range []bool{true, false} {
		got := sgr.ReplaceAllString(Render(s, Options{Scrub: scrub}, 80, 24), "")
		if strings.Contains(got, "Audit counts") == scrub || !strings.Contains(got, "+00:43") {
			t.Fatalf("unexpected preview with scrub=%t\n%s", scrub, got)
		}
	}
	p.History = append([]api.Milestone{{Kind: "failed", Time: s.Now, Text: "unit check failed"}}, p.History...)
	got = sgr.ReplaceAllString(Render(s, Options{}, 80, 24), "")
	if strings.Contains(got, "Audit counts") || !strings.Contains(got, "unit check failed") {
		t.Fatal("old insight displaced failure")
	}
}

func TestProgressPickerUsesAvailableEvidence(t *testing.T) {
	s := briefRun()
	p := s.Page
	p.Run.Title = "Test grouping"
	s.Picking, s.PickerID = true, p.Run.ID
	s.Runs = []api.RunSummary{{ID: model.RunID(p.Run.ID), Goal: p.Run.Title, Status: model.StatusOpen}}
	p.History = []api.Milestone{{Kind: "insight", Text: "Audit found different totals.", Model: "local/qwen"}}
	if got := Render(s, Options{}, 137, 24); !strings.Contains(got, "✦ Audit found different totals.") {
		t.Fatal(got)
	}
	if got := Render(s, Options{Scrub: true}, 137, 24); strings.Contains(got, "Audit found") {
		t.Fatal("leaked generated preview")
	}
	p.Waits = []api.Milestone{{Kind: "wait", Text: "Integration waiting on storage"}}
	if got := Render(s, Options{}, 137, 24); !strings.Contains(got, "Integration waiting on storage") || strings.Contains(got, "Audit found") {
		t.Fatal(got)
	}
}

func TestSummaryLoaderCoalescesVisibleEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := briefRun()
		var l summaryLoader
		update := func() { l.update(s, Options{}) }
		update()
		if l.due != nil {
			t.Fatal("no evidence")
		}
		s.Page.SummaryPending = 4
		s.Picking = true
		update()
		if l.due != nil {
			t.Fatal("run picker triggered a summary")
		}
		s.Picking = false
		for _, opts := range []Options{{Scrub: true}, {PanesOnly: true}} {
			l.update(s, opts)
			if l.due != nil {
				t.Fatal("generated in a suppressed view")
			}
		}
		update()
		due := l.due
		if due == nil {
			t.Fatal("ignored pending evidence")
		}
		time.Sleep(time.Second)
		update()
		if l.due != due {
			t.Fatal("postponed by an unrelated frame")
		}
		<-l.due
		if string(l.request()) != s.Page.Run.ID {
			t.Fatal("request switched runs")
		}
		s.Page.SummaryPending++
		update()
		select {
		case <-l.due:
			t.Fatal("immediate duplicate")
		case <-time.After(time.Second):
		}
		for i := range s.Page.Agents {
			s.Page.Agents[i].Settled = true
		}
		update()
		select {
		case <-l.due:
		case <-time.After(2 * time.Second):
			t.Fatal("did not check the newly idle model")
		}
		l.request()
		if l.due == nil {
			t.Fatal("missing retry when the last worker still occupies the model")
		}
		<-l.due
		l.request()
		update()
		if l.due != nil {
			t.Fatal("retried a settled run indefinitely")
		}
		s.Page.SummaryPending++
		update()
		s.Page.SummaryPending = 0
		update()
		if l.due != nil {
			t.Fatal("resubmitting processed evidence")
		}
	})
}

func TestSummaryLoaderKeepsDeadlineDuringSteadyUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := parallelRun(2)
		var loader summaryLoader
		var requests []time.Duration
		start := time.Now()
		for time.Since(start) < api.SummaryInterval+2*time.Second {
			s.Page.SummaryPending++
			loader.update(s, Options{})
			time.Sleep(100 * time.Millisecond)
			select {
			case <-loader.due:
				loader.request()
				requests = append(requests, time.Since(start))
			default:
			}
		}
		const first = 1500 * time.Millisecond
		if want := []time.Duration{first, first + api.SummaryInterval}; !slices.Equal(requests, want) {
			t.Fatalf("summary requests at %v, want %v", requests, want)
		}
	})
}

func TestHistoryListPreviewsPinnedResult(t *testing.T) {
	original := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/artifacts/"+original {
			t.Errorf("fetched wrong source %s", r.URL)
		}
		w.Write([]byte("## Original result\n\nA verified finding."))
	}))
	defer srv.Close()
	c, err := api.New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	s := parallelRun(1)
	row := &s.Page.Agents[0]
	row.Result = strings.Repeat("b", 64)
	s.history = historySelection{open: true, items: []api.Milestone{{Kind: "done", Text: "Agent done", Sources: []api.Evidence{{Agent: row.ID, Result: original}}}}}
	var l previewLoader
	var wg sync.WaitGroup
	l.update(t.Context(), &wg, c, &s, s.layout(Options{}, 95, 24))
	if l.done == nil {
		t.Fatal("no preview")
	}
	s.Artifact = <-l.done
	wg.Wait()
	frame := Render(s, Options{}, 95, 24)
	if !strings.Contains(frame, "Original result") || !strings.Contains(frame, "A verified finding.") {
		t.Fatal(frame)
	}
}

func TestRecentInsightFollowsCheckEvidence(t *testing.T) {
	result := api.Evidence{Agent: "a", Attempt: "a1", Result: strings.Repeat("a", 64)}
	items := []api.Milestone{
		{Kind: "check", Seq: 9, Sources: []api.Evidence{{Agent: "a", Check: "build"}, result}},
		{Kind: "insight", Seq: 8, Sources: []api.Evidence{result}},
	}
	if recentInsight(items) != &items[1] {
		t.Fatal("a passing check displaced a finding about its own result")
	}
	items[0].Sources[1].Attempt = "a2"
	if recentInsight(items) != nil {
		t.Fatal("a newer result grouped with its check left an older finding in front")
	}
}

func TestHistoryNamesCompletedWorkWhenItFits(t *testing.T) {
	s := briefRun()
	agent := &s.Page.Agents[1]
	ref := api.Evidence{Agent: agent.ID}
	done := api.Milestone{Kind: "done", Time: s.Now, Text: agent.ID + " finished", Sources: []api.Evidence{ref}}
	s.Page.History = []api.Milestone{done}
	s.history = historySelection{open: true, items: s.Page.History}
	lines := func(w int) string {
		return sgr.ReplaceAllString(strings.Join(progressLines(s, Scrubber{}, w, 2), "\n"), "")
	}
	if wide := lines(56); !strings.Contains(wide, agent.ID+" · "+agent.Title) || strings.Count(wide, "\n") != 1 {
		t.Fatalf("missing task title or moved rows:\n%s", wide)
	}
	if small := lines(32); !strings.Contains(small, done.Text) || strings.Contains(small, "…") {
		t.Fatalf("partial title displaced event:\n%s", small)
	}
	if full := strings.Join(historyLines(s, Scrubber{}, 92, 14), "\n"); strings.Count(full, agent.Title) != 1 {
		t.Fatalf("missing or duplicated title:\n%s", full)
	}
	s.Page.History[0].Sources = append(s.Page.History[0].Sources, api.Evidence{Agent: "other"})
	s.Page.History[0].Text = agent.ID + " + other finished"
	if group := lines(64); !strings.Contains(group, " + other finished") || strings.Contains(group, agent.Title) {
		t.Fatalf("one title claimed a grouped result:\n%s", group)
	}
}
