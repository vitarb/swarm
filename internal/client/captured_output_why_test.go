package client

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func fakeHash(tag string) model.GitHash {
	sum := sha256.Sum256([]byte(tag))
	return model.GitHash(hex.EncodeToString(sum[:])[:40])
}

func fakeDigest(tag string) model.Digest {
	sum := sha256.Sum256([]byte(tag))
	return model.Digest("sha256:" + hex.EncodeToString(sum[:]))
}

func TestCapturedOutputHintsOnAgentWhy(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	startTree := fakeHash("start")
	editedTree := fakeHash("edited")
	commitHash := fakeHash("commit")

	makeRun := func(state model.TaskState, att *model.Attempt, accepted *model.Mark, cancelled *model.Mark, downstreamFrom bool) *api.RunView {
		tk := &model.Task{
			Spec: model.TaskSpec{
				ID:        "w1",
				Kind:      model.KindAgent,
				Resources: model.Resources{TimeoutSeconds: 600, MemoryMiB: 4096},
			},
			State:     state,
			Accepted:  accepted,
			Cancelled: cancelled,
			Attempts:  []*model.Attempt{att},
		}
		if accepted != nil {
			tk.AcceptedAttempt = att.ID
		}
		tasks := map[model.TaskID]*model.Task{"w1": tk}
		order := []model.TaskID{"w1"}
		if downstreamFrom {
			tasks["d1"] = &model.Task{
				Spec:  model.TaskSpec{ID: "d1", Kind: model.KindAgent, From: []model.TaskID{"w1"}},
				State: model.StateBlocked,
			}
			order = append(order, "d1")
		}
		return &api.RunView{
			Run: &model.Run{
				ID:      "r1",
				Status:  model.StatusOpen,
				Order:   order,
				Tasks:   tasks,
				Created: now,
			},
		}
	}

	// 1. Timed out with NEW edits (Patch.Tree != StartTree) -> partial patch + accept hint (CLI & MCP).
	attNew := &model.Attempt{
		ID: "r1-1", N: 1, Task: "w1", Phase: model.PhaseFinished, StartTree: startTree,
		Result: &model.AttemptFinished{
			Outcome: model.OutcomeTimedOut,
			Patch: &model.Patch{
				Digest: fakeDigest("p1"), Commit: commitHash, Tree: editedTree,
				Bytes: 500, Files: 3, Insertions: 142, Deletions: 12,
			},
		},
	}
	vNew := makeRun(model.StateTimedOut, attNew, nil, nil, false)
	cliAg := project(vNew, nil, model.AddrLead, "", now, HintsCLI)[0]
	for _, want := range []string{"timed out after 600s", "partial patch +142 −12 (3 files)", "`swarm accept w1`"} {
		if !strings.Contains(cliAg.Why, want) {
			t.Errorf("CLI new-edits Why = %q, missing %q", cliAg.Why, want)
		}
	}
	mcpAg := project(vNew, nil, model.AddrLead, "", now, HintsMCP)[0]
	if !strings.Contains(mcpAg.Why, "`accept_agent(id: \"w1\")`") {
		t.Errorf("MCP new-edits Why = %q, missing MCP accept hint", mcpAg.Why)
	}

	// 2. Timed out with INHERITED-ONLY diff (Patch.Tree == StartTree) -> must NOT falsely claim new partial edits!
	attInh := &model.Attempt{
		ID: "r1-2", N: 1, Task: "w1", Phase: model.PhaseFinished, StartTree: startTree,
		From: []model.Input{{Task: "u1", Attempt: "u1-1"}},
		Result: &model.AttemptFinished{
			Outcome: model.OutcomeTimedOut,
			Patch: &model.Patch{
				Digest: fakeDigest("p2"), Commit: commitHash, Tree: startTree,
				Bytes: 500, Files: 3, Insertions: 142, Deletions: 12,
			},
		},
	}
	vInh := makeRun(model.StateTimedOut, attInh, nil, nil, false)
	inhAg := project(vInh, nil, model.AddrLead, "", now, HintsCLI)[0]
	if !strings.Contains(inhAg.Why, "inherited diff only, no new edits") || strings.Contains(inhAg.Why, "partial patch") {
		t.Errorf("inherited-only Why = %q, want 'inherited diff only, no new edits' without 'partial patch'", inhAg.Why)
	}

	// 3. Failed with published files only -> surfaces published count + accept hint.
	exit1 := 1
	attPub := &model.Attempt{
		ID: "r1-3", N: 1, Task: "w1", Phase: model.PhaseFinished, StartTree: startTree,
		Result: &model.AttemptFinished{
			Outcome: model.OutcomeFailed,
			Exit:    &exit1,
			Published: []model.File{
				{Path: "a.md", Digest: fakeDigest("a"), Size: 10},
				{Path: "b.md", Digest: fakeDigest("b"), Size: 20},
			},
		},
	}
	vPub := makeRun(model.StateFailed, attPub, nil, nil, false)
	pubAg := project(vPub, nil, model.AddrLead, "", now, HintsCLI)[0]
	if !strings.Contains(pubAg.Why, "2 published") || !strings.Contains(pubAg.Why, "`swarm accept w1`") {
		t.Errorf("published-only Why = %q, want '2 published' + accept hint", pubAg.Why)
	}

	// 4. Failed with result text only while downstream `from` consumer blocks CheckAcceptance ->
	// surfaces "result captured" WITHOUT an invalid accept hint!
	attResOnly := &model.Attempt{
		ID: "r1-4", N: 1, Task: "w1", Phase: model.PhaseFinished, StartTree: startTree,
		Result: &model.AttemptFinished{
			Outcome: model.OutcomeFailed,
			Exit:    &exit1,
			Result:  fakeDigest("res"),
		},
	}
	vResBlocked := makeRun(model.StateFailed, attResOnly, nil, nil, true)
	resAg := project(vResBlocked, nil, model.AddrLead, "", now, HintsCLI)[0]
	if !strings.Contains(resAg.Why, "result captured") {
		t.Errorf("result-only Why = %q, want 'result captured'", resAg.Why)
	}
	if strings.Contains(resAg.Why, "accept") {
		t.Errorf("result-only Why = %q must omit accept hint when downstream `from` blocks CheckAcceptance", resAg.Why)
	}

	// 5. Already accepted -> shows (accepted: ...) and NO duplicate captured suffix.
	vAcc := makeRun(model.StateTimedOut, attNew, &model.Mark{Time: now, By: "lead", Reason: "usable"}, nil, false)
	accAg := project(vAcc, nil, model.AddrLead, "", now, HintsCLI)[0]
	if !strings.Contains(accAg.Why, "(accepted: usable)") || strings.Contains(accAg.Why, "captured:") {
		t.Errorf("accepted Why = %q, want clean (accepted: usable) without captured suffix", accAg.Why)
	}

	// 6. Cancelled -> shows cancelled and NO captured suffix.
	vCan := makeRun(model.StateCancelled, attNew, nil, &model.Mark{Time: now, By: "lead", Reason: "no longer needed"}, false)
	canAg := project(vCan, nil, model.AddrLead, "", now, HintsCLI)[0]
	if strings.Contains(canAg.Why, "captured:") {
		t.Errorf("cancelled Why = %q must not include captured suffix", canAg.Why)
	}
}
