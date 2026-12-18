package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/ui"
)

func TestPickerSizeAndSelectedIdentityAt80Columns(t *testing.T) {
	now := time.Now()
	s := Snapshot{Now: now, Picking: true, Runs: []api.RunSummary{
		{ID: "r-261216-194917-5rmj", Repo: "aurora", Session: "night-service", Goal: "Coordinate the night service in the city centre", Status: model.StatusOpen, Agents: 4, Tokens: 35_678, TokenReported: true, Attention: 1, AttentionKind: ui.AttnUnapplied, Updated: now.Add(-3 * time.Hour)},
		{ID: "r-261216-194917-5rmk", Repo: "aurora", Session: "night-service", Goal: "Coordinate the next morning in the city centre", Status: model.StatusOpen, Agents: 13, Tokens: 20_252_000, TokenReported: true, TokenPartial: true, Attention: 3, AttentionKind: ui.AttnFailed, Updated: now.Add(-36 * time.Second)},
	}}
	for i, r := range s.Runs {
		s.PickerID = string(r.ID)
		frame := sgr.ReplaceAllString(Render(s, Options{}, 80, 24), "")
		rows := strings.Split(frame, "\n")
		for _, want := range []string{"AGENTS", "TOKENS", "UPDATED", "2 need you", "aurora / night-service", r.Goal, string(r.ID)} {
			if !strings.Contains(frame, want) {
				t.Fatalf("missing %q in\n%s", want, frame)
			}
		}
		if strings.Contains(frame, string(s.Runs[1-i].ID)) || strings.Contains(frame, s.Runs[1-i].Goal) {
			t.Fatalf("preview should reserve the full goal and ID for the selected run\n%s", frame)
		}
		if strings.Contains(frame, "* partial usage") != r.TokenPartial {
			t.Fatalf("partial usage not explained for the right row\n%s", frame)
		}
		for row, wants := range [][]string{{"Coordinate the night", "◇ Review", " 4 ", "35.7k", "3h"}, {"Coordinate the next", "× Failed +2", " 13 ", "20.3M*", "36s"}} {
			for _, want := range wants {
				if !strings.Contains(rows[row+2], want) {
					t.Fatalf("row %d missing %q in %s", row, want, rows[row+2])
				}
			}
		}
	}
}

func TestPickerSortIndependentFromFollow(t *testing.T) {
	r := newRunner(Config{})
	r.choice = browseRuns
	active := api.RunSummary{ID: "working", Status: model.StatusOpen, Tasks: map[model.TaskState]int{model.StateRunning: 1}, Agents: 2}
	large := api.RunSummary{ID: "large", Status: model.StatusOpen, Agents: 1, TokenReported: true, Tokens: 375_119}
	many := api.RunSummary{ID: "many", Status: model.StatusOpen, Agents: 5, TokenReported: true, Tokens: 35_678}
	zero := api.RunSummary{ID: "zero", Status: model.StatusOpen, Agents: 1, TokenReported: true}
	r.applyRuns([]api.RunSummary{many, active, large, zero})
	check := func(sort runSort, ids ...model.RunID) {
		t.Helper()
		s := r.snapshot(time.Now())
		var got []model.RunID
		for _, v := range s.Runs {
			got = append(got, v.ID)
		}
		if !slices.Equal(got, ids) || s.PickerSort != sort || r.pickerID != "working" || r.runs[0].ID != "working" {
			t.Fatalf("picker=%q sort=%d order=%v want %v", r.pickerID, s.PickerSort, got, ids)
		}
	}
	check(byActivity, "working", "zero", "many", "large")
	press(r, 's')
	check(byTokens, "large", "many", "zero", "working")
	frame := sgr.ReplaceAllString(Render(r.snapshot(time.Now()), Options{}, 80, 24), "")
	for _, want := range []string{"TOKENS↓", "375.1k", "35.7k", "s Sort · Tokens"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q in\n%s", want, frame)
		}
	}
	many.Tokens = 450_000
	r.applyRuns([]api.RunSummary{many, active, large, zero})
	check(byTokens, "many", "large", "zero", "working")
	press(r, 's')
	check(byAgents, "many", "working", "zero", "large")
	press(r, 's')
	check(byActivity, "working", "zero", "many", "large")
	press(r, 's')
	press(r, keyHome)
	press(r, '\r')
	if r.activeID != "many" || r.choice != fixedRun {
		t.Fatal("opened a different row from the one displayed")
	}
	press(r, 27)
	press(r, '0')
	if r.activeID != "working" || r.choice != followRun {
		t.Fatal("size ordering stole follow")
	}
}

func TestReportedTokenVolumes(t *testing.T) {
	if reportedTokens(0, false, false) != "—" || reportedTokens(0, true, false) != "0" || reportedTokens(35_678, true, true) != "35.7k*" {
		t.Fatal("unreported, zero and partial usage must be distinguishable")
	}
	s := gridSnapshot(2)
	s.Page.Run.Totals = ui.Totals{Tokens: 35_678, TokenReported: true, TokenPartial: true}
	for _, width := range []int{80, 130, 180} {
		line := strings.Split(sgr.ReplaceAllString(Render(s, Options{}, width, 24), ""), "\n")[0]
		if !strings.Contains(line, "35.7k* tok") {
			t.Fatal(line)
		}
	}
}

func TestPickerSortAndColumnsUseSameSnapshot(t *testing.T) {
	r := newRunner(Config{})
	r.choice, r.pickerSort = browseRuns, byTokens
	r.page = gridSnapshot(4).Page
	r.page.Run.Totals = ui.Totals{Tokens: 120_000, TokenReported: true, TokenPartial: true}
	r.pickerID = r.page.Run.ID
	r.applyRuns([]api.RunSummary{
		{ID: "large", Goal: "Other", Agents: 3, Tokens: 100_000, TokenReported: true},
		{ID: model.RunID(r.pickerID), Goal: "Selected", Agents: 2, Tokens: 50_000, TokenReported: true},
	})
	for _, order := range []runSort{byTokens, byAgents} {
		r.pickerSort = order
		frame := sgr.ReplaceAllString(Render(r.snapshot(time.Now()), Options{}, 80, 24), "")
		rows := strings.Split(frame, "\n")
		if !strings.Contains(rows[2], "Selected") || !strings.Contains(rows[3], "Other") ||
			!strings.Contains(rows[2], " 4 ") || !strings.Contains(rows[2], "120.0k*") || !strings.Contains(frame, "* partial usage") {
			t.Errorf("sort %s disagrees with the live numbers:\n%s", order.label(), frame)
		}
	}
	r.errText = "preview unavailable"
	got := r.snapshot(time.Now()).Runs
	if got[0].ID != "large" || got[1].Agents != 2 || got[1].Tokens != 50_000 {
		t.Errorf("stale watch changed the underlying run list: %+v", got)
	}
}

func TestPickerUnreportedAgentCount(t *testing.T) {
	s := Snapshot{Picking: true, Runs: []api.RunSummary{
		{ID: "unknown", Tasks: map[model.TaskState]int{model.StateRunning: 1}},
		{ID: "empty"},
	}}
	rows := strings.Split(sgr.ReplaceAllString(Render(s, Options{}, 80, 24), ""), "\n")
	agents := func(row string) string {
		fields := strings.Fields(row)
		return fields[len(fields)-3]
	}
	if agents(rows[2]) != "—" || agents(rows[3]) != "0" {
		t.Fatalf("expected separate unknown and empty counts: %q", rows[2:4])
	}
}

func TestPickerHighlightPreservesCheckStatus(t *testing.T) {
	for _, tc := range []struct {
		state        model.TaskState
		lost, active int
		want         string
	}{
		{model.StatePending, 0, 0, "Queued"},
		{model.StateRunning, 1, 0, "Lost"},
		{model.StateRunning, 0, 1, "Checking"},
	} {
		s := api.RunSummary{Status: model.StatusOpen, Agents: 1, Lost: tc.lost, ActiveChecks: tc.active,
			Tasks: map[model.TaskState]int{model.StateDone: 1, tc.state: 1}}
		p := gridSnapshot(1).Page
		p.Agents[0].State = string(model.StateDone)
		p.Agents[0].Why = "waiting for its checks: test"
		p.Agents[0].Checks = []ui.CheckRow{{Check: client.Check{Name: "test", State: string(tc.state)}}}
		if tc.active > 0 {
			p.Agents[0].Checks[0].Node = "worker"
		}
		stats := summarizeRun(p)
		before, _ := pickerStatus(s, nil, runStats{})
		after, _ := pickerStatus(s, p, stats)
		if before != after || !strings.Contains(after, tc.want) {
			t.Errorf("expected %s both before and after highlighting, got %q then %q", tc.want, before, after)
		}
		if text := currentWork(p, stats, "", Scrubber{}, 80); strings.Contains(text, "Running test checks") != (tc.active > 0) {
			t.Errorf("preview for %s claims %q", tc.want, text)
		}
	}
}

func TestPickerScrubsShortNodeIDsAndEmptyGoalShowsFacts(t *testing.T) {
	p := gridSnapshot(1).Page
	p.Run.Title = ""
	p.Agents[0].Node = "n1"
	p.Agents[0].Attempts = []ui.Bar{{ID: "a1", Node: "n1"}}
	p.Agents[0].Files = []model.File{{Path: "out.md"}}
	sc := NewScrubber(true, "n1", "n2")
	facts := pickerFacts(p, sc)
	if strings.Contains(facts, "n1") || !strings.Contains(facts, "Agents on ") {
		t.Fatalf("pickerFacts leaked short node id under --scrub: %q", facts)
	}
	s := Snapshot{
		Page: p, PickerID: p.Run.ID, Picking: true, Now: time.Now(),
		Runs: []api.RunSummary{{ID: model.RunID(p.Run.ID), Status: model.StatusOpen, Agents: 1}},
	}
	got := sgr.ReplaceAllString(strings.Join(pickerPreview(s, s.Runs[0], "", p.Run.ID, summarizeRun(p), sc, 80, 6), "\n"), "")
	if !strings.Contains(got, "1 published file") || strings.Contains(got, "n1") {
		t.Fatalf("empty goal preview skipped facts or leaked host: %q", got)
	}
}
