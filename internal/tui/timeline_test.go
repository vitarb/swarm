package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/ui"
)

func TestReadOnlyLinksDistinctFromCode(t *testing.T) {
	s := parallelRun(3)
	rows := s.Page.Agents
	rows[0].Attempts[0].Finished = s.Page.Run.Created.Add(4 * time.Second)
	rows[0].State, rows[0].Settled = "done", true
	rows[1].Ref = []string{rows[0].ID}
	rows[1].Attempts[0].Created = s.Page.Run.Created.Add(11 * time.Second)
	rows[1].Attempts[0].Started = s.Page.Run.Created.Add(12 * time.Second)
	rows[2].From = []string{rows[0].ID}
	rows[2].Attempts[0].Started = s.Page.Run.Created.Add(15 * time.Second)
	plot := runScale(s, 46).draw(rows, 0, 3, 2)
	if !strings.Contains(plot[2], "◇") || !strings.Contains(plot[4], "▶") {
		t.Fatalf("ambiguous arrivals: %v", plot)
	}
	if !strings.Contains(plot[1], "│") {
		t.Fatalf("shared code link must stay solid: %s", plot[1])
	}
	rows[2].From = nil
	plot = runScale(s, 46).draw(rows, 0, 3, 2)
	if !strings.Contains(plot[1], "┆") || !strings.Contains(plot[1], ansiPurple) || !strings.Contains(plot[2], "┈") {
		t.Fatalf("reference should be a dashed line: %v", plot)
	}
}

func TestTimelineWaitsAndQueueAge(t *testing.T) {
	s := parallelRun(4)
	rows := s.Page.Agents
	rows[0].Unblocks = 2
	rows[1].State, rows[1].Attempts = "blocked", nil
	rows[2].State, rows[2].Attempts = "pending", nil
	rows[3].State = "pending"
	rows[3].Attempts[0].Finished = s.Now.Add(-15 * time.Second)
	rows[3].Attempt = "retry"
	rows[3].Attempts = append(rows[3].Attempts, ui.Bar{ID: "retry", Created: s.Now.Add(-12 * time.Second)})
	header, _, _ := strings.Cut(sgr.ReplaceAllString(Render(s, Options{}, 156, 40), ""), "\n")
	for _, want := range []string{"2 queued", "1 blocked", "1 running"} {
		if !strings.Contains(header, want) {
			t.Errorf("missing %q in %s", want, header)
		}
	}
	chart := timeline(s, Scrubber{}, 0, 65, 4, 2)
	if !strings.Contains(chart[3], "Unblocks 2") || !strings.Contains(chart[9], "Queued") || !strings.Contains(chart[8], "Q12s") {
		t.Errorf("missing downstream counts or queue age: %s", strings.Join(chart, "\n"))
	}
	for _, i := range []int{1, 2} {
		if got := elapsedLabel(rows[i], s.Now); got != "—" {
			t.Errorf("agent %d has no queued attempt, displayed %s", i, got)
		}
	}
}

func TestTimelineStableMetrics(t *testing.T) {
	s := parallelRun(2)
	r := &s.Page.Agents[0]
	for _, w := range []int{35, 49, 50, 55, 61, 72} {
		for _, stride := range []int{1, 2} {
			r.Tokens, r.Patch = 0, nil
			before := timeline(s, Scrubber{}, 1, w, 2, stride)
			r.Tokens = 15200
			r.Patch = &client.Patch{Files: 3, Insertions: 20, Deletions: 51}
			after := timeline(s, Scrubber{}, 1, w, 2, stride)
			if before[1] != after[1] || before[2+stride] != after[2+stride] {
				t.Fatalf("a usage report or patch moved another row at %d columns", w)
			}
			if stride == 2 && !strings.Contains(after[3], "+20 −51") {
				t.Fatalf("lost patch deletions: %s", after[3])
			}
			if w >= 61 && (!strings.Contains(after[1], "TOKENS") || !strings.Contains(after[2], "15.2k")) {
				t.Fatalf("missing tokens at %d columns: %v", w, after)
			}
			for _, line := range after {
				if visibleLen(line) != w {
					t.Errorf("wanted %d cells, got %d: %s", w, visibleLen(line), line)
				}
			}
		}
	}
}

func TestTimelineTokenCoverage(t *testing.T) {
	s := parallelRun(3)
	rows := s.Page.Agents
	rows[0].Tokens, rows[0].TokenReported = 0, true
	rows[1].Tokens, rows[1].TokenReported, rows[1].TokenPartial = 1234, true, true
	rows[2].Tokens, rows[2].TokenReported = 0, false
	chart := timeline(s, Scrubber{}, 0, 65, 3, 1)
	for i, want := range []string{"0", "1.2k*", "—"} {
		values := strings.Fields(sgr.ReplaceAllString(chart[i+2], ""))
		if got := values[len(values)-2]; got != want {
			t.Errorf("wanted %s tokens, got %s in %s", want, got, chart[i+2])
		}
	}
}

func TestRunScaleTicksDuringChecksAndPreservesFinalCheckTime(t *testing.T) {
	s := parallelRun(1)
	r := &s.Page.Agents[0]
	r.State, r.Settled = "done", false
	r.Attempts[0].Finished = s.Page.Run.Created.Add(10 * time.Second)
	r.Checks = []ui.CheckRow{{
		Check:   client.Check{Name: "test", State: "running"},
		Started: s.Page.Run.Created.Add(11 * time.Second),
	}}
	s.Now = s.Page.Run.Created.Add(25 * time.Second)
	if got := runScale(s, 40).end; !got.Equal(s.Now) {
		t.Fatalf("clock froze during active check: end=%s want=%s", got, s.Now)
	}
	// Once the check finishes at +30s, final run duration must preserve +30s (not jump back to +10s).
	checkEnd := s.Page.Run.Created.Add(30 * time.Second)
	r.Settled = true
	r.Checks[0].State = "done"
	r.Checks[0].Finished = checkEnd
	s.Now = s.Page.Run.Created.Add(90 * time.Second)
	if got := runScale(s, 40).end; !got.Equal(checkEnd) {
		t.Fatalf("final run duration jumped back after check finished: end=%s want=%s", got, checkEnd)
	}
}

func TestTimelinePhaseShadingAndAnomalyBadges(t *testing.T) {
	s := parallelRun(2)
	rows := s.Page.Agents
	start := s.Page.Run.Created
	s.Now = start.Add(30 * time.Second)
	rows[0].Attempts[0].Started = start
	rows[0].Attempts[0].Phases = []api.PhaseSpan{
		{Phase: "thinking", Start: start, End: start.Add(10 * time.Second)},
		{Phase: "tool", Start: start.Add(10 * time.Second), End: start.Add(20 * time.Second)},
		{Phase: "writing", Start: start.Add(20 * time.Second)},
	}
	rows[0].ToolErrors = 3
	rows[1].Attempts = append(rows[1].Attempts, ui.Bar{ID: "retry-2", N: 2, Created: start.Add(12 * time.Second), Started: start.Add(13 * time.Second)})

	plot := runScale(s, 36).draw(rows, 0, 2, 2)
	if !strings.Contains(plot[0], ansiPurple) || !strings.Contains(plot[0], ansiCyan) || !strings.Contains(plot[0], ansiGreen) {
		t.Fatalf("expected thinking/tool/writing phase shading in TUI timeline bar: %q", plot[0])
	}

	chart := timeline(s, Scrubber{}, 0, 74, 2, 2)
	plain := sgr.ReplaceAllString(strings.Join(chart, "\n"), "")
	if !strings.Contains(plain, "!3") {
		t.Errorf("missing tool error anomaly badge !3 in:\n%s", plain)
	}
	if !strings.Contains(plain, "↺2") {
		t.Errorf("missing retry anomaly badge ↺2 in:\n%s", plain)
	}
	for _, line := range chart {
		if visibleLen(line) != 74 {
			t.Errorf("wanted width 74, got %d: %s", visibleLen(line), line)
		}
	}
}
