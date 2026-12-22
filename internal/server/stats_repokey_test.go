package server

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestStatsCanonicalRepoKeyGroupingAndAliasResolution(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 16, 32768, 8))

	// Helper to run one completed task in a repo with given Repo/RepoKey/duration.
	runOne := func(repo, repoKey string, scratch bool, durMS int64, inTok, outTok int64) {
		t.Helper()
		spec := testSpec()
		spec.Repo = repo
		spec.RepoKey = repoKey
		spec.Workspace.Scratch = scratch
		spec.Roles = map[string]model.RoleSpec{"worker": {Harness: "claude", Model: "m1"}}
		rid := h.run(spec)
		req := agentReq("t1")
		req.Harness = ""
		req.Role = "worker"
		h.declare(rid, Caller{}, req)
		att := h.attempt(rid, "t1")
		n.start(att.ID)
		n.finish(att.ID, model.AttemptFinished{
			Outcome: model.OutcomeDone,
			Metrics: model.Metrics{DurationMS: durMS},
			Usage:   model.Usage{InputTokens: new(inTok), OutputTokens: new(outTok)},
		})
	}

	// Two worktrees of the SAME canonical repo github.com/vitarb/swarm -> MUST merge into 1 bucket!
	runOne("swarm", "github.com/vitarb/swarm", false, 10_000, 100, 50)
	runOne("swarm-wt-iter8", "github.com/vitarb/swarm", false, 30_000, 300, 150)

	// Two DISTINCT repos sharing leaf basename "app" -> collision-safe labels org-a/app & org-b/app!
	runOne("app", "github.com/org-a/app", false, 20_000, 200, 100)
	runOne("app", "github.com/org-b/app", false, 40_000, 400, 200)

	// Local-only RepoKey -> compact label local:anton/012345.
	runOne("scratchpad", "local:anton:0123456789abcdef", false, 5_000, 50, 25)

	// Legacy unkeyed repo sharing basename "swarm" -> MUST NOT merge with keyed github.com/vitarb/swarm!
	runOne("swarm", "", false, 60_000, 600, 300)

	// Unfiltered stats: verify exact buckets, collision-safe labels, pooled medians, and aggregate parity.
	all := h.e.Stats("", time.Time{})
	if all.Summary.Runs != 6 || all.Summary.Attempts != 6 {
		t.Fatalf("Summary = %+v, want 6 runs and 6 attempts", all.Summary)
	}
	if len(all.Rows) != 5 {
		t.Fatalf("expected 5 canonical repo buckets, got %d: %+v", len(all.Rows), all.Rows)
	}

	byRepo := map[string]api.StatsRow{}
	rowAttempts := 0
	for _, r := range all.Rows {
		byRepo[r.Repo] = r
		rowAttempts += r.Attempts
	}
	if rowAttempts != all.Summary.Attempts {
		t.Fatalf("row attempt sum = %d != Summary.Attempts %d", rowAttempts, all.Summary.Attempts)
	}

	// Because legacy unkeyed "swarm" exists alongside keyed "github.com/vitarb/swarm",
	// disambiguation yields "vitarb/swarm" (2 pooled attempts, median 20s) and "swarm" (1 legacy attempt, 60s).
	keyedSwarm, ok := byRepo["vitarb/swarm"]
	if !ok || keyedSwarm.RepoKey != "github.com/vitarb/swarm" || keyedSwarm.Attempts != 2 || keyedSwarm.MedianSeconds != 20 {
		t.Fatalf("keyed swarm bucket = %+v (all=%+v)", keyedSwarm, byRepo)
	}
	legacySwarm, ok := byRepo["swarm"]
	if !ok || legacySwarm.RepoKey != "" || legacySwarm.Attempts != 1 || legacySwarm.MedianSeconds != 60 {
		t.Fatalf("legacy swarm bucket = %+v", legacySwarm)
	}
	if _, ok := byRepo["org-a/app"]; !ok {
		t.Fatalf("missing disambiguated org-a/app row: %+v", byRepo)
	}
	if _, ok := byRepo["org-b/app"]; !ok {
		t.Fatalf("missing disambiguated org-b/app row: %+v", byRepo)
	}
	localRow, ok := byRepo["local:anton/012345"]
	if !ok || localRow.RepoKey != "local:anton:0123456789abcdef" || localRow.Attempts != 1 {
		t.Fatalf("local repo row = %+v", localRow)
	}

	// Pre-aggregation worktree-alias filter: filtering by "--repo swarm-wt-iter8" MUST resolve
	// to github.com/vitarb/swarm BEFORE aggregation and include BOTH worktrees (2 runs, 2 attempts, median 20s)!
	wtFiltered := h.e.Stats("swarm-wt-iter8", time.Time{})
	if wtFiltered.Summary.Runs != 2 || wtFiltered.Summary.Attempts != 2 || len(wtFiltered.Rows) != 1 {
		t.Fatalf("worktree-alias filter failed: summary=%+v rows=%+v", wtFiltered.Summary, wtFiltered.Rows)
	}
	if wtFiltered.Rows[0].Repo != "swarm" || wtFiltered.Rows[0].RepoKey != "github.com/vitarb/swarm" || wtFiltered.Rows[0].MedianSeconds != 20 {
		t.Fatalf("worktree-alias row = %+v, want short label swarm with pooled median 20s", wtFiltered.Rows[0])
	}

	// Filtering by shared basename "--repo app" includes BOTH distinct org-a/app and org-b/app
	// WITHOUT merging them!
	appFiltered := h.e.Stats("app", time.Time{})
	if appFiltered.Summary.Runs != 2 || len(appFiltered.Rows) != 2 {
		t.Fatalf("--repo app = summary %+v rows %+v, want 2 separate rows", appFiltered.Summary, appFiltered.Rows)
	}

	// Filtering by disambiguated label or full canonical key selects ONLY org-a/app!
	for _, q := range []string{"org-a/app", "github.com/org-a/app"} {
		onlyA := h.e.Stats(q, time.Time{})
		if onlyA.Summary.Runs != 1 || len(onlyA.Rows) != 1 || onlyA.Rows[0].RepoKey != "github.com/org-a/app" {
			t.Fatalf("--repo %q = summary %+v rows %+v, want only org-a/app", q, onlyA.Summary, onlyA.Rows)
		}
	}
}
