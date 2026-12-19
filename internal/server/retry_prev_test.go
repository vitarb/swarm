package server

import (
	"slices"
	"testing"

	"github.com/vitarb/swarm/internal/model"
)

// partialPatch is a captured patch of a non-empty partial workspace.
func partialPatch(label string) *model.Patch {
	return &model.Patch{Digest: dg("patch " + label), Commit: gh("commit " + label), Tree: gh("tree " + label), Bytes: 42}
}

func filePaths(fs []model.File) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Path)
	}
	return out
}

// TestAssignmentRetryMountsPrevOutputs: a manual retry after a timed-out
// attempt with a partial patch, an answer and published files gets them as
// structured Prev outputs (captured patch/answer plus a disjoint published
// subtree), without touching From or the base.
func TestAssignmentRetryMountsPrevOutputs(t *testing.T) {
	b := newRB(t, testSpec())
	b.agent("a").running("a", "n1")
	b.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeTimedOut,
		Result: dg("answer p1"), Patch: partialPatch("p1"),
		Published: []model.File{{Path: "notes.md", Digest: dg("notes p1"), Size: 5}}})
	b.attempt("a", model.CauseManual).place("r1-2", "n2")
	asg := assignment(b.run, b.run.Attempt("r1-2"))
	if asg.PrevAttempt != 1 {
		t.Errorf("PrevAttempt = %d, want 1", asg.PrevAttempt)
	}
	if asg.PrevPatch == nil || asg.PrevPatch.Digest != dg("patch p1") {
		t.Errorf("PrevPatch = %+v, want the captured patch", asg.PrevPatch)
	}
	if asg.PrevResult == nil || asg.PrevResult.Digest != dg("answer p1") {
		t.Errorf("PrevResult = %+v, want the answer digest", asg.PrevResult)
	}
	if got := filePaths(asg.PrevPublished); !slices.Equal(got, []string{"notes.md"}) {
		t.Errorf("PrevPublished paths = %v, want [notes.md]", got)
	}
	// The retry starts clean: no From merge and the run's own base.
	if len(asg.From) != 0 {
		t.Errorf("From = %+v, want none", asg.From)
	}
	if asg.Base != testBase() {
		t.Errorf("Base = %+v, want the run's base %+v", asg.Base, testBase())
	}
}

// TestAssignmentRetryPrevCollisionImpossible: a failed attempt with a
// captured patch AND published files named diff.patch/notes.md and
// result.md/notes.md keeps the captured outputs and the published files
// apart: published files mount under published/, so no path can block the
// retry's materialization.
func TestAssignmentRetryPrevCollisionImpossible(t *testing.T) {
	b := newRB(t, testSpec())
	b.agent("a").running("a", "n1")
	b.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeFailed,
		Error:  &model.Failure{Code: "exit"},
		Patch:  partialPatch("p1"),
		Result: dg("answer p1"),
		Published: []model.File{
			{Path: "diff.patch/notes.md", Digest: dg("trap1"), Size: 4},
			{Path: "result.md/notes.md", Digest: dg("trap2"), Size: 4},
		}})
	b.attempt("a", model.CauseManual).place("r1-2", "n2")
	asg := assignment(b.run, b.run.Attempt("r1-2"))
	if asg.PrevAttempt != 1 || asg.PrevPatch == nil || asg.PrevResult == nil {
		t.Fatalf("Prev = %+v, want attempt 1 with patch and answer", asg)
	}
	want := []string{"diff.patch/notes.md", "result.md/notes.md"}
	if got := filePaths(asg.PrevPublished); !slices.Equal(got, want) {
		t.Errorf("PrevPublished paths = %v, want %v (mounted under published/, disjoint from the captured outputs)", got, want)
	}
}

// TestAssignmentRetryPrevPublishedDiffPatchIsNotAPatch: with no captured
// workspace patch, a published file named diff.patch must NOT become
// PrevPatch (the brief's git-apply recommendation keys off PrevPatch alone).
func TestAssignmentRetryPrevPublishedDiffPatchIsNotAPatch(t *testing.T) {
	b := newRB(t, testSpec())
	b.agent("a").running("a", "n1")
	b.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeFailed,
		Error:     &model.Failure{Code: "exit"},
		Published: []model.File{{Path: "diff.patch", Digest: dg("pubdiff"), Size: 9}}})
	b.attempt("a", model.CauseManual).place("r1-2", "n2")
	asg := assignment(b.run, b.run.Attempt("r1-2"))
	if asg.PrevAttempt != 1 {
		t.Fatalf("PrevAttempt = %d, want 1", asg.PrevAttempt)
	}
	if asg.PrevPatch != nil {
		t.Errorf("PrevPatch = %+v, want nil: a published diff.patch is not a captured workspace patch", asg.PrevPatch)
	}
	if got := filePaths(asg.PrevPublished); !slices.Equal(got, []string{"diff.patch"}) {
		t.Errorf("PrevPublished paths = %v, want [diff.patch]", got)
	}
}

// TestAssignmentRetryFallsBackPastResultlessAttempt: an attempt that died
// without finishing (lost, infra) has no Result; the scan skips it and falls
// back to the most recent prior attempt that left outputs.
func TestAssignmentRetryFallsBackPastResultlessAttempt(t *testing.T) {
	b := newRB(t, testSpec())
	b.agent("a").running("a", "n1")
	b.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: "exit"}, Patch: partialPatch("p1")})
	b.attempt("a", model.CauseLost).place("r1-2", "n2").lose("r1-2") // never finished: no Result
	b.attempt("a", model.CauseManual).place("r1-3", "n2")
	asg := assignment(b.run, b.run.Attempt("r1-3"))
	if asg.PrevAttempt != 1 {
		t.Errorf("PrevAttempt = %d, want 1 (r1-2 left nothing)", asg.PrevAttempt)
	}
	if asg.PrevPatch == nil {
		t.Errorf("PrevPatch = nil, want the captured patch")
	}
	if len(asg.PrevPublished) != 0 {
		t.Errorf("PrevPublished = %+v, want none", asg.PrevPublished)
	}
}

// TestAssignmentRetryFindsMostRecentPrev: with two prior finished attempts,
// the newest one wins.
func TestAssignmentRetryFindsMostRecentPrev(t *testing.T) {
	b := newRB(t, testSpec())
	b.agent("a").running("a", "n1")
	b.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: "exit"}, Patch: partialPatch("p1")})
	b.attempt("a", model.CauseRetry)
	b.do(&model.AttemptFinished{Attempt: "r1-2", Outcome: model.OutcomeOOM,
		Error: &model.Failure{Code: "oom"}, Patch: partialPatch("p2"),
		Published: []model.File{{Path: "half.txt", Digest: dg("half"), Size: 2}}})
	b.attempt("a", model.CauseManual).place("r1-3", "n2")
	asg := assignment(b.run, b.run.Attempt("r1-3"))
	if asg.PrevAttempt != 2 {
		t.Errorf("PrevAttempt = %d, want 2", asg.PrevAttempt)
	}
	if asg.PrevPatch == nil || asg.PrevPatch.Digest != dg("patch p2") {
		t.Errorf("PrevPatch = %+v, want the newest captured patch", asg.PrevPatch)
	}
	if got := filePaths(asg.PrevPublished); !slices.Equal(got, []string{"half.txt"}) {
		t.Errorf("PrevPublished paths = %v, want [half.txt]", got)
	}
}

// TestAssignmentNoPrevOutputs: a first attempt, a retry with nothing to
// salvage, and a check task all omit the prev outputs.
func TestAssignmentNoPrevOutputs(t *testing.T) {
	// First attempt.
	b := newRB(t, testSpec())
	b.agent("a").done("a").agent("x").running("x", "n1")
	asg := assignment(b.run, b.run.Attempt("r1-2"))
	if asg.PrevAttempt != 0 || asg.PrevPatch != nil || asg.PrevResult != nil || asg.PrevPublished != nil {
		t.Errorf("first attempt of x: %+v", asg)
	}
	// Retry after an attempt that finished with nothing to hand over.
	b2 := newRB(t, testSpec())
	b2.agent("a").running("a", "n1")
	b2.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: "spawn", Message: "unit failed", Infra: true}})
	b2.attempt("a", model.CauseRetry).place("r1-2", "n2")
	asg2 := assignment(b2.run, b2.run.Attempt("r1-2"))
	if asg2.PrevAttempt != 0 || asg2.PrevPatch != nil || asg2.PrevResult != nil || asg2.PrevPublished != nil {
		t.Errorf("retry with nothing to salvage: %+v", asg2)
	}
	// Checks never carry prev outputs, even on a retry.
	b3 := newRB(t, testSpec())
	spec := model.TaskSpec{ID: "c", Kind: model.KindCheck, Check: "read", Command: "true", Resources: res(1, 512)}
	b3.declare(spec)
	b3.running("c", "n1")
	b3.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: "exit"}})
	b3.attempt("c", model.CauseManual).place("r1-2", "n2")
	asg3 := assignment(b3.run, b3.run.Attempt("r1-2"))
	if asg3.PrevAttempt != 0 || asg3.PrevPatch != nil || asg3.PrevResult != nil || asg3.PrevPublished != nil {
		t.Errorf("check retry: %+v", asg3)
	}
}

// TestAssignmentRetryCarriesPrevCommitOnZeroByteRevert: a downstream attempt
// that edited files back to the run base has Patch.Bytes == 0 vs base, yet
// still carries PrevCommit and PrevStartTree so the node can compute the
// start-tree-relative revert delta.
func TestAssignmentRetryCarriesPrevCommitOnZeroByteRevert(t *testing.T) {
	b := newRB(t, testSpec())
	b.agent("u1").done("u1").agent("a", "u1").running("a", "n1")
	startTree := b.run.Attempt("r1-2").StartTree
	b.do(&model.AttemptFinished{
		Attempt: "r1-2",
		Outcome: model.OutcomeFailed,
		Error:   &model.Failure{Code: "exit"},
		Patch:   &model.Patch{Digest: dg("empty"), Commit: gh("rev-commit"), Tree: testBase().Tree, Bytes: 0},
	})
	b.attempt("a", model.CauseManual).place("r1-3", "n2")
	asg := assignment(b.run, b.run.Attempt("r1-3"))
	if asg.PrevAttempt != 1 || asg.PrevPatch != nil {
		t.Fatalf("PrevAttempt=%d PrevPatch=%+v, want 1 and nil", asg.PrevAttempt, asg.PrevPatch)
	}
	if asg.PrevCommit != gh("rev-commit") || asg.PrevStartTree != startTree {
		t.Fatalf("PrevCommit=%s PrevStartTree=%s, want %s and %s", asg.PrevCommit, asg.PrevStartTree, gh("rev-commit"), startTree)
	}
}
