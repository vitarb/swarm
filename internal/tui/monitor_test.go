package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/ui"
)

func samplePage(t *testing.T) *ui.Page {
	t.Helper()
	data, err := os.ReadFile("../ui/testdata/page.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var p ui.Page
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestAttentionSurvivesNarrowTerminal(t *testing.T) {
	p := samplePage(t)
	for _, panes := range []bool{false, true} {
		got := Render(Snapshot{Page: p, Now: p.Now}, Options{PanesOnly: panes}, 80, 24)
		for _, want := range []string{"ask", "Question", "docs", "Failed", "Grammar"} {
			if !strings.Contains(got, want) {
				t.Errorf("panes=%t, missing %q", panes, want)
			}
		}
	}
}

func TestSettledRequiredCheckIsVisible(t *testing.T) {
	agent := makeRow("fix", "done", true)
	agent.Patch = &client.Patch{Files: 1, Insertions: 3}
	agent.Attention = ui.AttnCheck
	agent.Why = "check test failed (exit 1)"
	agent.Checks = []ui.CheckRow{{Check: client.Check{Name: "test", State: "failed"}}}
	p := &ui.Page{Agents: []ui.Row{agent}, Attention: []ui.Attention{{Agent: agent.ID, Kind: ui.AttnCheck, Text: agent.Why, Check: "test"}}}
	got := Render(Snapshot{Page: p}, Options{}, 80, 24)
	if !strings.Contains(got, "Check failed") || strings.Contains(got, "Run Complete") {
		t.Error("failed required check looks successful")
	}
}

func TestSelectedCheckShowsBlockerOnce(t *testing.T) {
	agent := makeRow("fix", "done", true)
	agent.Attention = ui.AttnCheck
	agent.Why = "check suite failed (exit 5)"
	agent.Checks = []ui.CheckRow{
		{Check: client.Check{Name: "lint", State: "done"}},
		{Check: client.Check{Name: "suite", State: "failed", Exit: new(5)}},
	}
	s := Snapshot{Page: &ui.Page{Agents: []ui.Row{agent}}}
	for _, h := range []int{3, 8} {
		lines := selectionLines(s, Scrubber{}, 0, 35, h)
		if got := strings.Join(lines, "\n"); strings.Count(got, "suite") != 1 || !strings.Contains(got, "failed (exit 5)") {
			t.Errorf("missing or repeated check at height %d: %s", h, got)
		}
	}
}

func TestSixAgentsAcrossSidebarBreakpoint(t *testing.T) {
	s := Snapshot{Page: &ui.Page{}, Streams: map[string]*AgentStream{}}
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("worker%d", i)
		s.Page.Agents = append(s.Page.Agents, makeRow(id, "running", false))
		s.Streams[id] = &AgentStream{LatestFile: "worker.go", LatestCode: []string{"insertJob"}}
	}
	for _, size := range [][2]int{{104, 14}, {111, 30}, {112, 30}, {120, 40}} {
		for _, hidden := range []bool{false, true} {
			s.HideSidebar = hidden
			frame := Render(s, Options{}, size[0], size[1])
			if !strings.Contains(frame, "worker1") {
				t.Errorf("missing first worker at %v grid=%t", size, hidden)
			}
			if hidden && size[1] >= 30 && strings.Count(frame, "insertJob") != 6 {
				t.Errorf("expected six previews at %v", size)
			}
		}
	}
}

func TestSlotsExcludeWaiters(t *testing.T) {
	s := parallelRun(2)
	s.Nodes[0].Attempts, s.Nodes[0].Waiting = 5, 2
	s.Nodes[1].Info.MaxTasks = 0
	got := Render(s, Options{}, 120, 30)
	for _, want := range []string{"3/4", "2 waiting", "unlimited"} {
		if !strings.Contains(got, want) {
			t.Errorf("slot summary missing %q", want)
		}
	}
}

func TestMonitorFitsViewport(t *testing.T) {
	p := samplePage(t)
	p.Agents[0].Title = "先行 👋🏽 a\u0301\x1b[2J\n\r"
	for _, mode := range []Snapshot{
		{}, {HideSidebar: true}, {PinnedID: p.Agents[0].ID}, {Help: true},
		{Picking: true, Runs: []api.RunSummary{{ID: "run-1", Goal: p.Agents[0].Title}}},
	} {
		mode.Page, mode.Now = p, p.Now
		for _, size := range [][2]int{{1, 1}, {2, 3}, {12, 8}, {30, 7}, {70, 24}, {80, 24}, {120, 30}, {160, 46}} {
			w, h := size[0], size[1]
			frame := Render(mode, Options{}, w, h)
			lines := strings.Split(strings.TrimPrefix(frame, "\x1b[H"), "\n")
			if len(lines) != h || strings.Contains(frame, "\x1b[2J") {
				t.Fatalf("invalid frame at %v: %q", size, frame)
			}
			for i, line := range lines {
				if got := visibleLen(line); got != w {
					t.Fatalf("at %v, row %d: got %d cells in %q", size, i, got, line)
				}
			}
		}
	}
}

func TestStoppedAgentIsNotAFailure(t *testing.T) {
	p := &ui.Page{Agents: []ui.Row{makeRow("worker", "stopped", true)}}
	frame := Render(Snapshot{Page: p}, Options{}, 80, 24)
	if !strings.Contains(frame, "Stopped") || strings.Contains(frame, "failed") {
		t.Fatal(frame)
	}
}

func TestWaitingParentShowsChildrenInsteadOfOldThought(t *testing.T) {
	s := gridSnapshot(3)
	parent := s.Page.Agents[0]
	parent.Activity.Waiting = true
	for i := range s.Page.Agents[1:] {
		s.Page.Agents[i+1].Parent = parent.ID
	}
	s.Page.Agents[0] = parent
	s.Streams[parent.ID].Events = append(s.Streams[parent.ID].Events, api.LogEvent{Kind: "thinking", Summary: "Reasoning..."})
	s.PinnedID = parent.ID
	frame := Render(s, Options{}, 80, 24)
	for _, want := range []string{"worker02", "worker03", "test worker02", "test worker03"} {
		if !strings.Contains(frame, want) {
			t.Errorf("waiting view missing %q", want)
		}
	}
	if strings.Contains(frame, "Reasoning...") {
		t.Error("stale thought shown as current activity")
	}
}

func TestCarriedCheckFailureStaysOnItsOwnAgent(t *testing.T) {
	parent := makeRow("parent", "done", true)
	parent.Checks = []ui.CheckRow{{Check: client.Check{Name: "lint", State: "failed"}}}
	replacement := makeRow("full", "done", true)
	replacement.From = []string{parent.ID}
	replacement.Attention = ui.AttnUnapplied
	p := &ui.Page{Agents: []ui.Row{parent, replacement}, Attention: []ui.Attention{{Agent: replacement.ID, Kind: ui.AttnUnapplied}}}
	out := Render(Snapshot{Page: p}, Options{}, 156, 40)
	if strings.Contains(strings.SplitN(out, "\n", 2)[0], "failed") || !strings.Contains(out, "Ready for review") || !strings.Contains(out, "Check failed") {
		t.Error("a superseded check should be visible beside the original agent only")
	}
}
