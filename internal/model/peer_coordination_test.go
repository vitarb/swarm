package model

import (
	"errors"
	"fmt"
	"slices"
	"testing"
)

func TestEligiblePeersSymmetricAndIsolated(t *testing.T) {
	s := newScript(t).create()
	mk := func(id TaskID, by, track, stage string, isolated bool) {
		sp := agentSpec(id, 0)
		sp.Track = track
		sp.Stage = stage
		sp.Isolated = isolated
		s.do(by, &TaskDeclared{Spec: sp})
	}
	mk("w1", ActorMember("a"), "auth", "build", false)
	mk("w2", ActorMember("a"), "auth", "build", false)
	mk("w3", ActorMember("a"), "auth", "", false)       // different stage (empty vs "build") -> NOT peer!
	mk("w4", ActorMember("b"), "auth", "build", false)  // different By -> NOT peer!
	mk("w5", ActorMember("a"), "other", "build", false) // different Track -> NOT peer!
	mk("w6", ActorMember("a"), "auth", "build", true)   // Isolated -> NOT peer!

	// Exact symmetry between w1 and w2; w3 (empty stage) must NOT match w1/w2!
	gotW1 := taskIDs(s.run.EligiblePeers("w1", true))
	gotW2 := taskIDs(s.run.EligiblePeers("w2", true))
	gotW3 := taskIDs(s.run.EligiblePeers("w3", true))
	gotW6 := taskIDs(s.run.EligiblePeers("w6", true))
	if !slices.Equal(gotW1, []TaskID{"w2"}) {
		t.Fatalf("EligiblePeers(w1) = %v, want [w2]", gotW1)
	}
	if !slices.Equal(gotW2, []TaskID{"w1"}) {
		t.Fatalf("EligiblePeers(w2) = %v, want [w1]", gotW2)
	}
	if len(gotW3) != 0 {
		t.Fatalf("EligiblePeers(w3 empty stage) = %v, want empty (symmetric)", gotW3)
	}
	if len(gotW6) != 0 {
		t.Fatalf("EligiblePeers(w6 isolated) = %v, want empty", gotW6)
	}

	// Finish w2: activeOnly=true excludes it, activeOnly=false includes it for inspection.
	s.runTask("w2", "w2-1", OutcomeDone)
	if got := taskIDs(s.run.EligiblePeers("w1", true)); len(got) != 0 {
		t.Fatalf("active EligiblePeers(w1) after w2 done = %v, want empty", got)
	}
	if got := taskIDs(s.run.EligiblePeers("w1", false)); !slices.Equal(got, []TaskID{"w2"}) {
		t.Fatalf("all EligiblePeers(w1) after w2 done = %v, want [w2]", got)
	}
}

func TestScopeOverlapsAndTruncation(t *testing.T) {
	s := newScript(t).create()
	s.do(ActorMember("main"), &MemberJoined{
		ID: "main", ClientID: "c1", Status: MemberActive, Primary: true,
		Focus: "auth", Scope: []string{"internal/auth/", "./internal/api/types.go"},
	})
	// Declare a finished unapplied task by main that touched 64 paths (capped).
	s.do(ActorMember("main"), &TaskDeclared{Spec: agentSpec("w1", 0)})
	s.attempt("w1", "w1-1", CauseInitial)
	s.place("w1-1")
	s.start("w1-1")
	paths := make([]string, MaxPatchPaths)
	for i := range paths {
		paths[i] = fmt.Sprintf("internal/metrics/f%02d.go", i)
	}
	s.do(ActorNode("node-a"), &AttemptFinished{
		Attempt: "w1-1", Outcome: OutcomeDone,
		Patch: &Patch{Digest: dg("p1"), Commit: gh("c1"), Tree: gh("t1"), Bytes: 10, Files: len(paths), Paths: paths},
	})

	overlaps, truncated := s.run.ScopeOverlaps("metrics", []string{"internal/auth/oauth.go", "internal/metrics"})
	if !truncated {
		t.Fatalf("expected truncated=true when patch reached MaxPatchPaths=%d", MaxPatchPaths)
	}
	if len(overlaps) != 2 {
		t.Fatalf("expected 2 overlaps (scope + patch), got %+v", overlaps)
	}
	if overlaps[0].With != "lead:main" || overlaps[0].Kind != "scope" || !slices.Equal(overlaps[0].Paths, []string{"internal/auth/oauth.go"}) {
		t.Fatalf("unexpected scope overlap: %+v", overlaps[0])
	}
	if overlaps[1].With != "w1" || overlaps[1].Kind != "patch" || len(overlaps[1].Paths) != 16 {
		t.Fatalf("unexpected patch overlap (should cap hits at 16): %+v", overlaps[1])
	}
}

func TestHeldFixDoesNotHideUpstreamPatchAndNamedLeadQuestion(t *testing.T) {
	s := newScript(t).create()
	s.do(ActorMember("main"), &MemberJoined{ID: "main", ClientID: "c1", Status: MemberActive, Primary: true})
	s.do(ActorMember("main"), &TaskDeclared{Spec: agentSpec("impl", 0)})
	s.runTask("impl", "impl-1", OutcomeDone)
	for _, cName := range []string{"lint", "test"} {
		cid := TaskID("chk-impl-" + cName)
		s.declare(ResolveTask(&s.run.Spec, TaskSpec{ID: cid, Kind: KindCheck, Check: cName, From: []TaskID{"impl"}}))
		s.runTask(cid, AttemptID(string(cid)+"-1"), OutcomeDone)
	}
	fix := agentSpec("fix", 0)
	fix.From = []TaskID{"impl"}
	fix.Hold = true
	s.do(ActorMember("main"), &TaskDeclared{Spec: fix})

	// Named lead question from an active task must also surface in LeadAttention.
	s.do(ActorMember("main"), &TaskDeclared{Spec: agentSpec("ask1", 0)})
	s.attempt("ask1", "ask1-1", CauseInitial)
	s.do(ActorTask("ask1"), &MessagePosted{
		ID: "m1", From: "ask1", To: "lead", Recipients: []string{"lead:main"}, Kind: MsgQuestion, Body: "clarify?",
	})

	items := s.run.LeadAttention()
	var sawQ, sawGate, sawImpl bool
	for _, it := range items {
		switch {
		case it.Kind == AttnQuestion && it.Agent == "ask1":
			sawQ = true
		case it.Kind == AttnGate && it.Agent == "fix":
			sawGate = true
		case it.Kind == AttnUnapplied && it.Agent == "impl":
			sawImpl = true
		}
	}
	if !sawQ || !sawGate || !sawImpl {
		t.Fatalf("expected question+gate+unapplied impl, got %+v", items)
	}
}

func TestCheckoutReceiptsAndAttemptVerification(t *testing.T) {
	s := newScript(t).create()
	s.declare(agentSpec("w1", 0))
	s.runTask("w1", "w1-1", OutcomeDone)

	// Stale/wrong digest for attempt must be rejected.
	err := s.try(ActorLead, &IntegrationApplied{
		Tasks: []TaskID{"w1"}, Attempt: "w1-1", Patch: dg("wrong"), Checkout: "host-a:/repo-a",
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("mismatched attempt patch err = %v, want ErrInvalid", err)
	}

	// Checkout A and Checkout B can both record receipts independently.
	wantDigest := s.run.Attempt("w1-1").Result.Patch.Digest
	s.do(ActorMember("a"), &IntegrationApplied{
		Tasks: []TaskID{"w1"}, Attempt: "w1-1", Patch: wantDigest, Checkout: "host-a:/repo-a",
	})
	s.do(ActorMember("b"), &IntegrationApplied{
		Tasks: []TaskID{"w1"}, Attempt: "w1-1", Patch: wantDigest, Checkout: "host-a:/repo-b",
	})
	tk := s.run.Tasks["w1"]
	if !tk.Applied || !tk.AppliedInCheckout("host-a:/repo-a") || !tk.AppliedInCheckout("host-a:/repo-b") || tk.AppliedInCheckout("host-a:/repo-c") {
		t.Fatalf("AppliedIn = %+v", tk.AppliedIn)
	}
}

func taskIDs(tasks []*Task) []TaskID {
	out := make([]TaskID, len(tasks))
	for i, t := range tasks {
		out[i] = t.Spec.ID
	}
	return out
}
