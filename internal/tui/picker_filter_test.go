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

func TestPickerOpenOnlyAndRepoFilterAndGlobalRPreserved(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	r := newRunner(Config{})
	r.choice = browseRuns
	r.applyRuns([]api.RunSummary{
		// Open IDLE run on repo swarm (via worktree basename) -> MUST stay visible in Open-only!
		{ID: "r-open-idle", Repo: "swarm-wt-a", RepoKey: "github.com/vitarb/swarm", Status: model.StatusOpen, Created: now, Updated: now, Agents: 1},
		// Closed run on repo swarm -> hidden in Open-only!
		{ID: "r-closed-swarm", Repo: "swarm", RepoKey: "github.com/vitarb/swarm", Status: model.StatusClosed, Created: now.Add(-time.Hour), Updated: now.Add(-time.Hour), Agents: 2},
		// Open run on second repo other -> tests picker-scoped `r` repo cycle!
		{ID: "r-open-other", Repo: "other", RepoKey: "github.com/vitarb/other", Status: model.StatusOpen, Created: now.Add(-2 * time.Hour), Updated: now.Add(-2 * time.Hour), Agents: 1},
	})

	snap := r.snapshot(now)
	if len(snap.Runs) != 3 {
		t.Fatalf("initial picker runs = %d, want 3", len(snap.Runs))
	}

	// Press 'o' inside picker -> Open-only (includes idle open run r-open-idle, excludes r-closed-swarm).
	r.handleKey('o', snap, 120, 40)
	snap = r.snapshot(now)
	if !snap.PickerOpenOnly || len(snap.Runs) != 2 {
		t.Fatalf("after 'o': openOnly=%v runs=%d, want true and 2", snap.PickerOpenOnly, len(snap.Runs))
	}
	for _, run := range snap.Runs {
		if run.Status != model.StatusOpen {
			t.Fatalf("closed run %s leaked into open-only filter", run.ID)
		}
	}

	// Press 'r' inside picker -> cycles repo filter (other -> swarm -> all).
	r.handleKey('r', snap, 120, 40)
	snap = r.snapshot(now)
	if snap.PickerRepoLabel != "other" || len(snap.Runs) != 1 || snap.Runs[0].ID != "r-open-other" {
		t.Fatalf("first 'r' cycle: label=%q runs=%+v", snap.PickerRepoLabel, snap.Runs)
	}
	r.handleKey('r', snap, 120, 40)
	snap = r.snapshot(now)
	if snap.PickerRepoLabel != "swarm" || len(snap.Runs) != 1 || snap.Runs[0].ID != "r-open-idle" {
		t.Fatalf("second 'r' cycle: label=%q runs=%+v", snap.PickerRepoLabel, snap.Runs)
	}
	r.handleKey('r', snap, 120, 40)
	snap = r.snapshot(now)
	if snap.PickerRepoLabel != "" || len(snap.Runs) != 2 {
		t.Fatalf("third 'r' cycle should reset to all repos: label=%q runs=%d", snap.PickerRepoLabel, len(snap.Runs))
	}

	// Open a run (Enter), then verify global 'r' STILL opens the run picker!
	r.handleKey('\n', snap, 120, 40)
	snap = r.snapshot(now)
	if snap.Picking {
		t.Fatal("Enter did not exit picker")
	}
	r.handleKey('r', snap, 120, 40)
	snap = r.snapshot(now)
	if !snap.Picking {
		t.Fatal("global 'r' outside picker failed to return to Runs picker")
	}

	// Verify rendered picker frame displays canonical repo label "swarm" (not worktree basename "swarm-wt-a")
	// and active Open filter indicator!
	frame := Render(snap, Options{}, 120, 30)
	if !strings.Contains(frame, "Open") || !strings.Contains(frame, "swarm") {
		t.Fatalf("rendered picker missing Open or canonical swarm label:\n%s", frame)
	}
}

func TestDepth3AgentTreeRailsRendering(t *testing.T) {
	rows := []ui.Row{
		{Agent: client.Agent{ID: "root"}, Depth: 0},
		{Agent: client.Agent{ID: "sub1", Parent: "root"}, Depth: 1},
		{Agent: client.Agent{ID: "leaf1a", Parent: "sub1"}, Depth: 2},
		{Agent: client.Agent{ID: "leaf1b", Parent: "sub1"}, Depth: 2},
		{Agent: client.Agent{ID: "sub2", Parent: "root"}, Depth: 1},
		{Agent: client.Agent{ID: "leaf2a", Parent: "sub2"}, Depth: 2},
	}
	tree := agentTree(rows)
	if len(tree) != len(rows) {
		t.Fatalf("tree len = %d, want %d", len(tree), len(rows))
	}
	// Root has no branch, sub1 opens a continuation rail for sub2, leaves under sub1
	// get 4-rune prefixes ("┃ ┣╸", "┃ ┗╸"), and leaf under last child sub2 gets "  ┗╸".
	wantBranches := []string{
		"",
		"┣╸",
		"┃ ┣╸",
		"┃ ┗╸",
		"┗╸",
		"  ┗╸",
	}
	for i, want := range wantBranches {
		if tree[i].branch != want {
			t.Errorf("row %d (%s): branch = %q, want %q", i, rows[i].ID, tree[i].branch, want)
		}
		if len([]rune(tree[i].branch)) > 4 {
			t.Errorf("row %d (%s): branch %q exceeds 4-rune rail width", i, rows[i].ID, tree[i].branch)
		}
	}
}
