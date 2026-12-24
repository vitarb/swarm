package model

import (
	"slices"
	"testing"
)

func TestRefs(t *testing.T) {
	s := newScript(t).create()
	s.declare(agentSpec("a", 0))
	s.runTask("a", "a-1", OutcomeDone)
	s.declare(checkSpec("chk", "a"))
	s.runTask("chk", "chk-1", OutcomeDone)
	s.declare(agentSpec("b", 0))
	s.attempt("b", "b-1", CauseInitial)
	s.place("b-1")
	s.do(ActorNode("node-a"), &AttemptFinished{Attempt: "b-1", Outcome: OutcomeDone, Result: dg("result a-1"),
		Patch:     &Patch{Digest: dg("patch b"), Commit: gh("commit b"), Tree: gh("tree b")},
		Published: []File{{Path: "x.md", Digest: dg("pub")}}})
	s.do(ActorLead, &MessagePosted{ID: "m1", From: AddrLead, To: "a", Recipients: []string{"a"}, Kind: MsgNote,
		Artifacts: []File{{Path: "y", Digest: dg("attach")}}})
	s.do(ActorLead, &IntegrationApplied{Tasks: []TaskID{"a"}, Patch: dg("applied")})

	artifacts, commits := s.run.Refs()
	if a, c := EventRefs(s.events); !slices.Equal(a, artifacts) || !slices.Equal(c, commits) {
		t.Errorf("event references differ from run: %v %v", a, c)
	}
	want := []Digest{
		dg("prompt a"), dg("prompt b"), dg("result a-1"), dg("patch a-1"), dg("log"),
		dg("patch b"), dg("pub"), dg("attach"), dg("applied"),
	}
	slices.Sort(want)
	if !slices.Equal(artifacts, want) {
		t.Errorf("artifacts\n got %v\nwant %v", artifacts, want)
	}
	wantCommits := []GitHash{testBase().Commit, gh("commit a-1"), gh("commit b")}
	slices.Sort(wantCommits)
	if !slices.Equal(commits, wantCommits) {
		t.Errorf("commits\n got %v\nwant %v", commits, wantCommits)
	}
}

func TestRefsIncludesPriorSpecsAndDiffInputsAcrossJSONRoundTrip(t *testing.T) {
	s := newScript(t).create()
	sp := agentSpec("a", 0)
	sp.Base = &Base{Tree: gh("base1-tree"), Commit: gh("base1-commit")}
	sp.DiffBase = "HEAD~1"
	sp.DiffInputs = []File{{Path: "diff.patch", Digest: dg("diff1"), Size: 42}}
	sp.InputFiles = []File{{Path: "notes.md", Digest: dg("in1"), Size: 11}}
	s.declare(sp)

	sp2 := sp.Clone()
	sp2.Prompt = dg("prompt a v2")
	sp2.Base = &Base{Tree: gh("base2-tree"), Commit: gh("base2-commit")}
	sp2.DiffInputs = []File{{Path: "diff.patch", Digest: dg("diff2"), Size: 84}}
	sp2.InputFiles = []File{{Path: "notes.md", Digest: dg("in2"), Size: 22}}
	s.do(ActorLead, &TaskUpdated{Task: "a", Spec: sp2})

	raw := runJSON(t, s.run)
	var restored Run
	if err := restored.UnmarshalJSON(raw); err != nil {
		t.Fatal(err)
	}
	arts, commits := restored.Refs()
	if a, c := EventRefs(s.events); !slices.Equal(a, arts) || !slices.Equal(c, commits) {
		t.Errorf("event references differ from run: %v %v", a, c)
	}
	for _, want := range []Digest{dg("prompt a"), dg("prompt a v2"), dg("diff1"), dg("diff2"), dg("in1"), dg("in2")} {
		if !slices.Contains(arts, want) {
			t.Errorf("missing artifact digest %s in %v", want, arts)
		}
	}
	for _, want := range []GitHash{testBase().Commit, gh("base1-commit"), gh("base2-commit")} {
		if !slices.Contains(commits, want) {
			t.Errorf("missing commit %s in %v", want, commits)
		}
	}
}
