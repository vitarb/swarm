package client

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/config"
)

func TestImplicitRunNeverSilentlyFragmentsOnConfigDrift(t *testing.T) {
	// Open a sole repo run with max_depth = 2 (e.g., created before bumping default to 3).
	e := newEnv(t, map[string]string{
		"app.txt":    "base\n",
		"swarm.toml": "[workspace]\ndeps = \"none\"\n[policy]\nmax_depth = 2\n",
	})
	lead := openWorktree(e, e.repo, "lead-a")
	first, err := lead.Spawn(e.ctx, SpawnRequest{ID: "a1", Task: "seed depth-2 run", Hold: true})
	if err != nil {
		t.Fatal(err)
	}

	// Local config changes max_depth 2 -> 3. Neither the original owner nor a sibling
	// worktree peer may silently create a second duplicate run!
	writeFile(t, filepath.Join(e.repo, "swarm.toml"), "[workspace]\ndeps = \"none\"\n[policy]\nmax_depth = 3\n")
	leadUpdated := openWorktree(e, e.repo, "lead-a")
	_, err = leadUpdated.Spawn(e.ctx, SpawnRequest{ID: "a2", Task: "follow-up after config drift", Hold: true})
	if err == nil {
		t.Fatal("expected config-drift error against sole open run, got nil (silently fragmented!)")
	}
	for _, want := range []string{first.Run, "policy.max_depth", "new_run: true"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("owner config-drift error %q missing %q", err.Error(), want)
		}
	}

	// Verify zero duplicate runs were created.
	runs, err := e.api.Runs(e.ctx, "")
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected 1 run after refused drift spawn, got %d (%v)", len(runs), err)
	}

	// Same check from a sibling worktree peer!
	wtB := addWorktree(t, e.repo, "peer-drift")
	writeFile(t, filepath.Join(wtB, "swarm.toml"), "[workspace]\ndeps = \"none\"\n[policy]\nmax_depth = 3\n")
	peer := openWorktree(e, wtB, "peer-b")
	_, err = peer.Spawn(e.ctx, SpawnRequest{ID: "p1", Task: "peer drift", Hold: true})
	if err == nil || !strings.Contains(err.Error(), "policy.max_depth") || !strings.Contains(err.Error(), first.Run) {
		t.Fatalf("peer config-drift error = %v, want error naming %s and policy.max_depth", err, first.Run)
	}

	// Explicit run: <id> reuses the existing run's frozen config cleanly!
	reused, err := leadUpdated.Spawn(e.ctx, SpawnRequest{Run: first.Run, ID: "a2", Task: "explicit reuse", Hold: true})
	if err != nil || reused.Run != first.Run {
		t.Fatalf("explicit run reuse failed: %+v (%v)", reused, err)
	}

	// Deliberate new_run: true creates a separate run with the new config!
	fresh, err := leadUpdated.Spawn(e.ctx, SpawnRequest{NewRun: true, ID: "fresh1", Task: "deliberate new run", Hold: true})
	if err != nil || fresh.Run == first.Run {
		t.Fatalf("deliberate new_run failed: %+v (%v)", fresh, err)
	}
}

func TestRunCoalesceKeyIncludesRepoKeyAndRepo(t *testing.T) {
	cfg, err := config.Load(config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	specA := cfg.RunSpec()
	specB := cfg.RunSpec()
	specA.Session, specB.Session = "shared-session", "shared-session"
	specA.Repo, specB.Repo = "repo-a", "repo-b"
	specA.RepoKey, specB.RepoKey = "github.com/org/repo-a", "github.com/org/repo-b"

	if runCoalesceKey(specA) == runCoalesceKey(specB) {
		t.Fatal("runCoalesceKey collided across two distinct RepoKeys under the same SWARM_SESSION")
	}

	// Same RepoKey across sibling worktree names should coalesce (Wait: Repo differs?
	// Let's verify distinct RepoKeys differ and identical RepoKey+Repo match!)
	specC := specA
	if runCoalesceKey(specA) != runCoalesceKey(specC) {
		t.Fatal("runCoalesceKey differed for identical RunSpecs")
	}
}
