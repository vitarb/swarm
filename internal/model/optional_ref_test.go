package model

import (
	"slices"
	"testing"
)

func TestOptionalRefSettlementAndReplay(t *testing.T) {
	t.Run("usable_partial_absent_cancelled_and_autoretry", func(t *testing.T) {
		s := newScript(t)
		s.do(ActorLead, &RunCreated{Run: "r1", Spec: testRunSpec(), Base: testBase()})

		// Declare 4 optional producers + 1 consumer depending on all 4.
		for _, id := range []TaskID{"p-done", "p-partial", "p-absent", "p-cancel"} {
			s.do(ActorLead, &TaskDeclared{Spec: agentSpec(id, 0)})
		}
		consumer := agentSpec("worker", 0)
		consumer.OptionalRef = []TaskID{"p-done", "p-partial", "p-absent", "p-cancel"}
		s.do(ActorLead, &TaskDeclared{Spec: consumer})

		if got := s.run.Tasks["worker"].State; got != StateBlocked {
			t.Fatalf("worker state = %s, want blocked", got)
		}

		// 1. p-done succeeds -> OptUsable.
		s.do(ActorSystem, &AttemptCreated{Task: "p-done", Attempt: "a1", Cause: CauseInitial, SpecRev: s.run.Tasks["p-done"].SpecRev})
		s.do(ActorSystem, &AttemptPlaced{Attempt: "a1", Node: "n1", Epoch: 1})
		s.do(ActorNode("n1"), &AttemptFinished{Attempt: "a1", Outcome: OutcomeDone, Result: dg("done-res")})
		if opt, _, ok := s.run.OptionalInputReady("p-done"); !ok || opt.Disposition != OptUsable || opt.Attempt != "a1" {
			t.Fatalf("p-done ready = (%+v, %v), want usable/a1", opt, ok)
		}

		// 2. p-partial first hits an infra error (auto-retryable) -> MUST NOT unblock yet!
		s.do(ActorSystem, &AttemptCreated{Task: "p-partial", Attempt: "a2", Cause: CauseInitial, SpecRev: s.run.Tasks["p-partial"].SpecRev})
		s.do(ActorSystem, &AttemptPlaced{Attempt: "a2", Node: "n1", Epoch: 1})
		s.do(ActorNode("n1"), &AttemptFinished{
			Attempt: "a2", Outcome: OutcomeFailed,
			Error:     &Failure{Code: FailInfra, Message: "transient", Infra: true},
			Published: []File{{Path: "plan.md", Digest: dg("plan-v1"), Size: 10}},
		})
		if _, _, ok := s.run.OptionalInputReady("p-partial"); ok {
			t.Fatal("auto-retryable infra failure must NOT settle optional_ref producer")
		}
		// Second attempt times out (non-infra) with published plan.md -> OptPartial.
		s.do(ActorSystem, &AttemptCreated{Task: "p-partial", Attempt: "a3", Cause: CauseRetry, SpecRev: s.run.Tasks["p-partial"].SpecRev})
		s.do(ActorSystem, &AttemptPlaced{Attempt: "a3", Node: "n1", Epoch: 1})
		s.do(ActorNode("n1"), &AttemptFinished{
			Attempt: "a3", Outcome: OutcomeTimedOut,
			Error:     &Failure{Code: FailTimeout, Message: "timeout"},
			Published: []File{{Path: "plan.md", Digest: dg("plan-v2"), Size: 42}},
		})
		if opt, _, ok := s.run.OptionalInputReady("p-partial"); !ok || opt.Disposition != OptPartial || opt.Attempt != "a3" {
			t.Fatalf("p-partial ready = (%+v, %v), want partial/a3", opt, ok)
		}

		// 3. p-absent fails with ONLY a code patch (no result.md, no /publish/*) -> OptAbsent!
		s.do(ActorSystem, &AttemptCreated{Task: "p-absent", Attempt: "a4", Cause: CauseInitial, SpecRev: s.run.Tasks["p-absent"].SpecRev})
		s.do(ActorSystem, &AttemptPlaced{Attempt: "a4", Node: "n1", Epoch: 1})
		s.do(ActorNode("n1"), &AttemptFinished{
			Attempt: "a4", Outcome: OutcomeFailed,
			Error: &Failure{Code: FailExit, Message: "exit 1"},
			Patch: &Patch{Digest: dg("broken-patch"), Commit: gh("c-broken"), Tree: gh("t-broken"), Bytes: 120, Files: 1},
		})
		if opt, _, ok := s.run.OptionalInputReady("p-absent"); !ok || opt.Disposition != OptAbsent || opt.Attempt != "a4" {
			t.Fatalf("p-absent ready = (%+v, %v), want absent/a4", opt, ok)
		}

		// Still blocked only on p-cancel.
		if got := s.run.Tasks["worker"].BlockedOn; !slices.Equal(got, []TaskID{"p-cancel"}) {
			t.Fatalf("worker BlockedOn = %v, want [p-cancel]", got)
		}

		// 4. p-cancel is cancelled -> Dependents("p-cancel") MUST NOT include worker; worker unblocks!
		if deps := s.run.Dependents("p-cancel"); len(deps) != 0 {
			t.Fatalf("Dependents(p-cancel) = %v, want empty (optional_ref must not cascade cancel)", deps)
		}
		s.do(ActorLead, &TaskCancelled{Task: "p-cancel", Reason: "skip"})
		if got := s.run.Tasks["worker"].State; got != StatePending {
			t.Fatalf("worker state after all optional_ref settled = %s, want pending", got)
		}

		from, ref, opt, ok := s.run.ResolveAttemptInputs("worker", CauseInitial)
		if !ok || len(from) != 0 || len(ref) != 0 || len(opt) != 4 {
			t.Fatalf("ResolveAttemptInputs = (%v, %v, %+v, %v)", from, ref, opt, ok)
		}
		want := []OptionalInput{
			{Task: "p-done", Attempt: "a1", Disposition: OptUsable},
			{Task: "p-partial", Attempt: "a3", Disposition: OptPartial},
			{Task: "p-absent", Attempt: "a4", Disposition: OptAbsent},
			{Task: "p-cancel", Disposition: OptCancelled},
		}
		if !slices.Equal(opt, want) {
			t.Fatalf("pinned OptionalRef = %+v, want %+v", opt, want)
		}

		// Creating consumer attempt pins opt; mismatched opt is rejected.
		s.reject(ActorSystem, &AttemptCreated{
			Task: "worker", Attempt: "a5", Cause: CauseInitial, SpecRev: s.run.Tasks["worker"].SpecRev,
		}, ErrInvalid)
		s.do(ActorSystem, &AttemptCreated{
			Task: "worker", Attempt: "a5", Cause: CauseInitial, SpecRev: s.run.Tasks["worker"].SpecRev,
			OptionalRef: opt,
		})

		// Full replay from event log matches live folded state byte-for-byte.
		replayed, err := Fold(s.events)
		if err != nil {
			t.Fatalf("Fold replay failed: %v", err)
		}
		if string(runJSON(t, replayed)) != string(runJSON(t, s.run)) {
			t.Fatalf("replayed run differs from live fold")
		}
	})

	t.Run("validation_self_dup_cycle_and_live_ancestor", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*TaskSpec)
		}{
			{"self", func(s *TaskSpec) { s.OptionalRef = []TaskID{"a"} }},
			{"dup optional", func(s *TaskSpec) { s.OptionalRef = []TaskID{"x", "x"} }},
			{"dup ref+optional", func(s *TaskSpec) { s.Ref = []TaskID{"x"}; s.OptionalRef = []TaskID{"x"} }},
			{"dup from+optional", func(s *TaskSpec) { s.From = []TaskID{"x"}; s.OptionalRef = []TaskID{"x"} }},
		} {
			sp := agentSpec("a", 0)
			tc.edit(&sp)
			if err := sp.Validate(); err == nil {
				t.Errorf("%s: expected validation error, got nil", tc.name)
			}
		}

		s := newScript(t)
		s.do(ActorLead, &RunCreated{Run: "r1", Spec: testRunSpec(), Base: testBase()})
		s.do(ActorLead, &TaskDeclared{Spec: agentSpec("mgr", 2)})
		kid := childSpec("kid", "mgr")
		kid.OptionalRef = []TaskID{"mgr"}
		s.reject(ActorLead, &TaskDeclared{Spec: kid}, ErrInvalid)
	})
}

func TestOptionalRefRewireAndGateSequence(t *testing.T) {
	s := newScript(t)
	s.do(ActorLead, &RunCreated{Run: "r1", Spec: testRunSpec(), Base: testBase()})

	// Declare consumer BEFORE producer to test out-of-order rewiring & single-pass derive().
	consumer := agentSpec("consumer", 0)
	consumer.Hold = true
	s.do(ActorLead, &TaskDeclared{Spec: consumer})
	s.do(ActorLead, &TaskDeclared{Spec: agentSpec("planner", 0)})

	// Rewire consumer -> optional_ref: [planner] (out of declaration order).
	upd := s.run.Tasks["consumer"].Spec.Clone()
	upd.OptionalRef = []TaskID{"planner"}
	s.do(ActorLead, &TaskUpdated{Task: "consumer", Spec: upd})

	if got := s.run.Tasks["consumer"].BlockedOn; !slices.Equal(got, []TaskID{"planner"}) {
		t.Fatalf("after rewire BlockedOn = %v, want [planner]", got)
	}
	if s.run.ReadyGate(s.run.Tasks["consumer"]) {
		t.Fatal("consumer gate must not be ready while planner is unstarted")
	}

	// Cycle check via update: planner -> optional_ref: [consumer] must fail.
	cyc := s.run.Tasks["planner"].Spec.Clone()
	cyc.OptionalRef = []TaskID{"consumer"}
	s.reject(ActorLead, &TaskUpdated{Task: "planner", Spec: cyc}, ErrInvalid)

	// Cancel planner -> consumer gate becomes ready with GateReadySeq == planner.CancelledSeq!
	s.do(ActorLead, &TaskCancelled{Task: "planner", Reason: "budget"})
	cancelSeq := s.run.Seq
	if !s.run.ReadyGate(s.run.Tasks["consumer"]) {
		t.Fatalf("consumer gate not ready after planner cancelled (state=%s blocked=%v)",
			s.run.Tasks["consumer"].State, s.run.Tasks["consumer"].BlockedOn)
	}
	if got := s.run.Tasks["consumer"].GateReadySeq; got != cancelSeq {
		t.Fatalf("GateReadySeq = %d, want cancelSeq %d", got, cancelSeq)
	}

	// Clearing optional_ref to empty keeps gate ready and bumps GateReadySeq to SpecRev.
	cleared := s.run.Tasks["consumer"].Spec.Clone()
	cleared.OptionalRef = nil
	s.do(ActorLead, &TaskUpdated{Task: "consumer", Spec: cleared})
	if len(s.run.Tasks["consumer"].Spec.OptionalRef) != 0 {
		t.Fatalf("OptionalRef not cleared: %v", s.run.Tasks["consumer"].Spec.OptionalRef)
	}
	if got := s.run.Tasks["consumer"].GateReadySeq; got != s.run.Seq {
		t.Fatalf("GateReadySeq after clear = %d, want %d", got, s.run.Seq)
	}
}
