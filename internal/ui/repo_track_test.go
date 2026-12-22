package ui

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestCardRepoKeyAndAncestorDisplayTrack(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	c := CardOf(api.RunSummary{
		ID:      "r1",
		Repo:    "swarm-wt-iter8",
		RepoKey: "github.com/vitarb/swarm",
		Status:  model.StatusOpen,
		Created: now,
		Updated: now,
		Agents:  3,
	})
	if c.RepoKey != "github.com/vitarb/swarm" || c.RepoLabel != "swarm" {
		t.Fatalf("CardOf canonical repo = (key=%q label=%q), want (github.com/vitarb/swarm, swarm)", c.RepoKey, c.RepoLabel)
	}

	// Build a Depth-3 org tree where root has Track="wave-a", sub-lead has empty Track,
	// and Depth-3 leaf has its own Track="sub-detail":
	// DisplayTrack MUST inherit top-level ancestor Track="wave-a" without mutating stored Row.Track!
	run := &model.Run{
		ID:      "r-org",
		Status:  model.StatusOpen,
		Created: now,
		Spec: model.RunSpec{
			Repo:    "swarm-wt-iter8",
			RepoKey: "github.com/vitarb/swarm",
		},
		Order: []model.TaskID{"root", "sub", "leaf", "solo"},
		Tasks: map[model.TaskID]*model.Task{
			"root": {Spec: model.TaskSpec{ID: "root", Kind: model.KindAgent, Track: "wave-a"}, Depth: 1, State: model.StateRunning},
			"sub":  {Spec: model.TaskSpec{ID: "sub", Kind: model.KindAgent, Parent: "root"}, Depth: 2, State: model.StateRunning},
			"leaf": {Spec: model.TaskSpec{ID: "leaf", Kind: model.KindAgent, Parent: "sub", Track: "sub-detail"}, Depth: 3, State: model.StateDone},
			"solo": {Spec: model.TaskSpec{ID: "solo", Kind: model.KindAgent, Track: "wave-b"}, Depth: 1, State: model.StateDone},
		},
	}

	page := Project(&api.RunView{Run: run}, now)
	if page.Run.RepoKey != "github.com/vitarb/swarm" || page.Run.RepoLabel != "swarm" {
		t.Fatalf("Page.Run canonical repo = (key=%q label=%q), want (github.com/vitarb/swarm, swarm)", page.Run.RepoKey, page.Run.RepoLabel)
	}
	byID := map[string]Row{}
	for _, r := range page.Agents {
		byID[r.ID] = r
	}
	if byID["root"].DisplayTrack != "wave-a" || byID["sub"].DisplayTrack != "wave-a" || byID["leaf"].DisplayTrack != "wave-a" {
		t.Fatalf("ancestor-derived DisplayTrack failed: root=%q sub=%q leaf=%q",
			byID["root"].DisplayTrack, byID["sub"].DisplayTrack, byID["leaf"].DisplayTrack)
	}
	// Stored TaskSpec.Track must remain untouched!
	if byID["sub"].Track != "" || byID["leaf"].Track != "sub-detail" {
		t.Fatalf("stored Track mutated: sub=%q leaf=%q", byID["sub"].Track, byID["leaf"].Track)
	}
	if byID["solo"].DisplayTrack != "wave-b" {
		t.Fatalf("solo DisplayTrack = %q, want wave-b", byID["solo"].DisplayTrack)
	}
}
