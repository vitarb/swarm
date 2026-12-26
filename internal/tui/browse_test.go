package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/scaletest"
	"github.com/vitarb/swarm/internal/ui"
)

func scaleRunner(cfg scaletest.Scenario) *runner {
	p := ui.Project(cfg.View(0), scaletest.Now)
	r := newRunner(Config{RunID: p.Run.ID})
	r.page, r.index, r.nodes = &p, indexPage(&p), cfg.Nodes()
	return r
}

func pressKeys(t *testing.T, r *runner, keys ...key) Snapshot {
	t.Helper()
	s := r.snapshot(scaletest.Now)
	for _, k := range keys {
		if r.handleKey(k, s, r.width, r.height) {
			t.Fatalf("key %d exited the monitor", k)
		}
		s = r.snapshot(scaletest.Now)
	}
	return s
}

func TestScaleTerminal(t *testing.T) {
	r := scaleRunner(scaletest.Scenario{Agents: 2000})
	for _, size := range [][2]int{{48, 12}, {80, 24}, {120, 40}, {180, 52}} {
		w, h := size[0], size[1]
		r.resize(w, h)
		s := r.snapshot(scaletest.Now)
		frame := csiRe.ReplaceAllString(Render(s, Options{}, w, h), "")
		lines := strings.Split(strings.TrimPrefix(frame, "\x1b[H"), "\n")
		if len(lines) != h {
			t.Errorf("at %dx%d got %d lines", w, h, len(lines))
		}
		for i, line := range lines {
			if visibleLen(line) != w {
				t.Errorf("at %dx%d row %d has %d cells", w, h, i, visibleLen(line))
			}
		}
		if w >= 80 && (!strings.Contains(frame, "indexing") || !strings.Contains(frame, "/ Find") || !strings.Contains(frame, "LIVE AGENTS")) {
			t.Errorf("missing rollup, keys or tiles at %dx%d", w, h)
		}

	}
	s := pressKeys(t, r, ' ', keyDown)
	if g := s.currentHeading(); g == nil || g.ID != "parent:agent-0001" {
		t.Fatalf("first nested heading %v", g)
	}
	s = pressKeys(t, r, '\r', keyDown)
	if s.SelectedID != "agent-0001" || s.currentHeading() != nil {
		t.Fatal("expected direct agent after nested heading")
	}
	s = pressKeys(t, r, ' ')
	if g := s.currentHeading(); g == nil || g.ID != "parent:agent-0001" || s.outline.rows[s.outline.cursor].open {
		t.Fatal("Space did not fold the parent")
	}
	s = pressKeys(t, r, 'z', keyEnd)
	if s.outline != nil || s.SelectedID != s.Page.Agents[1999].ID {
		t.Fatal("flat view must reach final agent")
	}
	s = pressKeys(t, r, 'z')
	if s.currentHeading() != nil || s.outline.rows[s.outline.cursor].agent != 1999 {
		t.Fatal("regrouping lost the cursor")
	}
	// Moving up onto the enclosing auto-revealed open group heading must keep
	// it open rather than collapsing the group out from under the cursor.
	owner := s.index.owners[s.SelectedID]
	if owner == "" {
		t.Fatalf("expected %s to belong to a group", s.SelectedID)
	}
	for s.outline.cursor > 0 && (s.currentHeading() == nil || s.currentHeading().ID != owner) {
		s = pressKeys(t, r, keyUp)
	}
	if g := s.currentHeading(); g == nil || g.ID != owner {
		t.Fatalf("did not reach enclosing group heading %q via keyUp (got %v)", owner, g)
	} else if !s.outline.rows[s.outline.cursor].open || !r.browser.expanded[g.ID] {
		t.Fatalf("auto-revealed group %s collapsed on keyUp onto its heading (open=%v expanded=%v)",
			g.ID, s.outline.rows[s.outline.cursor].open, r.browser.expanded[g.ID])
	}
}

func TestFindAndFollowAcrossGroups(t *testing.T) {
	r := scaleRunner(scaletest.Scenario{Agents: 2000})
	s := pressKeys(t, r, '/', 'q', 'q', 'q', '\r')
	if s.selectedIndex(Options{}) != -1 || !strings.Contains(Render(s, Options{}, 80, 24), "No matching agents") {
		t.Fatal("empty search")
	}
	if targets, _ := r.tailTargets(); len(targets) != 0 {
		t.Fatal("empty result must not read logs")
	}
	s = pressKeys(t, r, '/', 21, '0', '0', '0', '3', '\r')
	if s.SelectedID != "agent-0003" || len(s.outline.matches) != 1 {
		t.Fatalf("find selected %q among %d matches", s.SelectedID, len(s.outline.matches))
	}
	s = pressKeys(t, r, 'u')
	if !s.outline.outside || s.SelectedID != "agent-0002" || !strings.Contains(Render(s, Options{}, 80, 24), "Outside filter") {
		t.Fatal("parent outside query should remain visible")
	}
	s = pressKeys(t, r, 27)
	if s.outline.outside || s.Page.Agents[s.selectedIndex(Options{})].ID != "agent-0003" {
		t.Fatal("Esc must return to results")
	}
	s = pressKeys(t, r, 27, 's')
	if len(s.outline.matches) != len(s.index.live) {
		t.Fatal("state filter omitted live agents")
	}
	s = pressKeys(t, r, 'a')
	if s.PinnedID == "" || !s.outline.outside {
		t.Fatal("attention hidden by running filter")
	}
	s = pressKeys(t, r, 27, 27, 27)
	if s.browser.filtered() || s.Picking {
		t.Fatal("Esc should return to grouped run")
	}
	r.sel = selection{id: "agent-0011"}
	s = pressKeys(t, r, ',')
	if s.SelectedID != "agent-0001" {
		t.Fatalf("input %q", s.SelectedID)
	}
	s = pressKeys(t, r, ',')
	if s.SelectedID != "agent-0002" {
		t.Fatalf("next input %q", s.SelectedID)
	}
	s = pressKeys(t, r, '.')
	if s.SelectedID != "agent-0011" {
		t.Fatalf("dependent %q", s.SelectedID)
	}
}

func TestVisibleLogBudget(t *testing.T) {
	r := scaleRunner(scaletest.Scenario{Agents: 2000, Flat: true, AllRunning: true})
	for _, k := range []key{'g', keyRight, keyEnd, keyHome} {
		s := pressKeys(t, r, k)
		l := s.layout(Options{}, r.width, r.height)
		targets, _ := r.tailTargets()
		if len(targets) > maxVisibleTiles || len(targets) != len(l.page.visible()) {
			t.Fatalf("key %d reads %d logs for %d mounts", k, len(targets), len(l.page.visible()))
		}
		for _, a := range targets {
			if !slices.Contains(l.page.visible(), s.index.byID[a.ID]) {
				t.Fatalf("offscreen read for %s", a.ID)
			}
		}
	}
	s := pressKeys(t, r, '/', '1', '7', '9', '9', '\r')
	targets, _ := r.tailTargets()
	if len(targets) != 1 || targets[0].ID != "agent-1799" || s.SelectedID != targets[0].ID {
		t.Fatal("expected only the selected log")
	}
}

func BenchmarkScaleTerminal(b *testing.B) {
	for _, n := range []int{64, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			r := scaleRunner(scaletest.Scenario{Agents: n})
			b.ReportAllocs()
			for b.Loop() {
				s := r.snapshot(scaletest.Now)
				l := s.layout(r.cfg.Options, r.width, r.height)
				renderFrame(s, r.cfg.Options, l, r.width)
			}
		})
	}
}

func TestGridSelectionSurvivesWaiting(t *testing.T) {
	r := scaleRunner(scaletest.Scenario{Agents: 2000, Flat: true, AllRunning: true})
	s := pressKeys(t, r, 'g', keyRight)
	idx := s.selectedIndex(Options{})
	if idx != maxVisibleTiles {
		t.Fatalf("page two started at %d", idx)
	}
	for _, tc := range []struct{ current, want int }{{idx, idx + 1}, {1999, 1998}} {
		// Replace the cached page as a monitor response would. Keep the
		// selected ID so a later retry brings the cursor back to that agent.
		p := *r.page
		p.Agents = slices.Clone(p.Agents)
		p.Agents[tc.current].Settled = true
		r.sel = selection{id: p.Agents[tc.current].ID}
		r.page, r.index = &p, indexPage(&p)
		next := r.snapshot(scaletest.Now)
		if got := next.selectedIndex(Options{}); got != tc.want {
			t.Fatalf("while %d stopped: selected %d, want %d", tc.current, got, tc.want)
		}
	}
}
