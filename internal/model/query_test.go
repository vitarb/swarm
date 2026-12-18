package model

import (
	"slices"
	"testing"
)

func TestQueries(t *testing.T) {
	r := replayScenario(t).run
	if r.Task("ghost") != nil || r.Attempt("ghost") != nil {
		t.Error("unknown ids found")
	}
	if got := r.Descendants("mgr"); !slices.Equal(got, []TaskID{"kid1", "kid2"}) {
		t.Errorf("descendants of mgr: %v", got)
	}
	if got := r.Descendants("kid1"); got != nil {
		t.Errorf("descendants of a leaf: %v", got)
	}
	if got := r.Dependents("base"); !slices.Equal(got, []TaskID{"check-base", "feature"}) {
		t.Errorf("dependents of base: %v", got)
	}
	if got := r.Dependents("kid1"); !slices.Equal(got, []TaskID{"kid2", "feature"}) {
		t.Errorf("dependents of kid1: %v", got)
	}
	if got := r.AgentTasks(); got != 6 {
		t.Errorf("agent tasks: %d", got)
	}
	from, ref, ok := r.WinningInputs("feature")
	if !ok || !slices.Equal(from, []Input{{Task: "base", Attempt: "b2", Patch: dg("patch b2")}}) ||
		!slices.Equal(ref, []Input{{Task: "kid1", Attempt: "k1", Patch: dg("patch k1")}}) {
		t.Errorf("winning inputs of feature: %v %v %v", from, ref, ok)
	}
	if _, _, ok := r.WinningInputs("ghost"); ok {
		t.Error("winning inputs of an unknown task")
	}
}

func TestLeadAttentionWaitsForChecks(t *testing.T) {
	s := newScript(t).create()
	s.declare(agentSpec("build", 0))
	s.runTask("build", "a", OutcomeDone)
	assert := func(want ...LeadItem) {
		t.Helper()
		if got := s.run.LeadAttention(); !slices.Equal(got, want) {
			t.Fatalf("lead actions %+v, want %+v", got, want)
		}
	}
	assert() // both checks still undeclared
	for _, name := range []string{"test", "lint"} {
		s.declare(ResolveTask(&s.run.Spec, TaskSpec{ID: TaskID(name), Kind: KindCheck, Check: name, From: []TaskID{"build"}}))
	}
	s.runTask("test", "b", OutcomeFailed)
	assert() // advisory check is still pending
	s.attempt("lint", "c", CauseInitial)
	s.place("c")
	s.start("c")
	assert()
	result := finished(s.run, "c", OutcomeFailed)
	result.Check.Name = "lint"
	s.do(ActorNode("node-a"), result)
	assert(LeadItem{Kind: AttnCheck, Agent: "build", Check: "test"})
	s.runTask("test", "d", OutcomeDone)
	assert(LeadItem{Kind: AttnUnapplied, Agent: "build"})
}

func TestDescendantsAreTransitive(t *testing.T) {
	s := newScript(t)
	spec := testRunSpec()
	spec.Policy.MaxDepth = 3
	s.do(ActorLead, &RunCreated{Run: "r1", Spec: spec, Base: testBase()})
	s.declare(agentSpec("a", 2))
	s.declare(agentSpec("other", 1))
	b := childSpec("b", "a")
	b.MaxChildren = 1
	s.declare(b)
	s.declare(childSpec("x", "other"))
	s.declare(childSpec("c", "b"))
	s.declare(childSpec("d", "a"))
	if got := s.run.Descendants("a"); !slices.Equal(got, []TaskID{"b", "c", "d"}) {
		t.Errorf("descendants of a: %v", got)
	}
}

func TestWinningInputsWhileBlocked(t *testing.T) {
	s := newScript(t)
	aRunning(s)
	b := agentSpec("b", 0)
	b.Ref = []TaskID{"a"}
	s.declare(b)
	if _, _, ok := s.run.WinningInputs("b"); ok {
		t.Error("inputs offered while a dependency runs")
	}
	if from, ref, ok := s.run.WinningInputs("a"); !ok || from != nil || ref != nil {
		t.Errorf("task without dependencies: %v %v %v", from, ref, ok)
	}
}

func TestCurrentAndActiveAttempts(t *testing.T) {
	s := newScript(t)
	withA(s)
	a := s.run.Task("a")
	if a.Current() != nil || a.ActiveAttempts() != nil {
		t.Fatal("task without attempts has a current attempt")
	}
	s.attempt("a", "a1", CauseInitial)
	s.place("a1")
	s.lose("a1")
	s.attempt("a", "a2", CauseLost)
	if a.Current().ID != "a2" || len(a.ActiveAttempts()) != 2 {
		t.Errorf("current %s, active %d", a.Current().ID, len(a.ActiveAttempts()))
	}
	s.finish("a1", OutcomeStopped)
	if got := a.ActiveAttempts(); len(got) != 1 || got[0].ID != "a2" {
		t.Errorf("active after a1 finished: %v", got)
	}
}
func TestDeadDependencyChainsAndLeadAttention(t *testing.T) {
	t.Run("from chain A->B->C surfaces root once and recovers on retry", func(t *testing.T) {
		s := newScript(t).create()
		s.declare(agentSpec("a", 0))
		b := agentSpec("b", 0)
		b.From = []TaskID{"a"}
		s.declare(b)
		c := agentSpec("c", 0)
		c.From = []TaskID{"b"}
		s.declare(c)

		s.runTask("a", "a1", OutcomeFailed)
		if got := s.run.DeadRoots(s.run.Task("b")); !slices.Equal(got, []TaskID{"a"}) {
			t.Fatalf("DeadRoots(b) = %v, want [a]", got)
		}
		if got := s.run.DeadRoots(s.run.Task("c")); !slices.Equal(got, []TaskID{"a"}) {
			t.Fatalf("DeadRoots(c) = %v, want [a]", got)
		}
		if root, via := s.run.DeadInputHop(s.run.Task("c")); root != "a" || via != "b" {
			t.Fatalf("DeadInputHop(c) = (%q, %q), want (a, b)", root, via)
		}
		want := []LeadItem{{Kind: AttnFailed, Agent: "a"}}
		if got := s.run.LeadAttention(); !slices.Equal(got, want) {
			t.Fatalf("LeadAttention = %+v, want %+v", got, want)
		}

		// Retrying a immediately clears transitive dead inputs without cancelling b/c.
		s.attempt("a", "a2", CauseManual)
		if got := s.run.DeadInput(s.run.Task("b")); got != "" {
			t.Fatalf("DeadInput(b) after retry = %q, want empty", got)
		}
		if got := s.run.DeadInput(s.run.Task("c")); got != "" {
			t.Fatalf("DeadInput(c) after retry = %q, want empty", got)
		}
		if got := s.run.LeadAttention(); len(got) != 0 {
			t.Fatalf("LeadAttention after retry = %+v, want empty", got)
		}
	})

	t.Run("ref chain A->B->C does not duplicate failures", func(t *testing.T) {
		s := newScript(t).create()
		s.declare(agentSpec("a", 0))
		b := agentSpec("b", 0)
		b.Ref = []TaskID{"a"}
		s.declare(b)
		c := agentSpec("c", 0)
		c.Ref = []TaskID{"b"}
		s.declare(c)

		s.runTask("a", "a1", OutcomeFailed)
		if got := s.run.DeadRoots(s.run.Task("c")); !slices.Equal(got, []TaskID{"a"}) {
			t.Fatalf("DeadRoots(c) = %v, want [a]", got)
		}
		want := []LeadItem{{Kind: AttnFailed, Agent: "a"}}
		if got := s.run.LeadAttention(); !slices.Equal(got, want) {
			t.Fatalf("LeadAttention = %+v, want %+v", got, want)
		}
	})

	t.Run("multiple failed roots surface each root once", func(t *testing.T) {
		s := newScript(t).create()
		s.declare(agentSpec("a1", 0))
		s.declare(agentSpec("a2", 0))
		b := agentSpec("b", 0)
		b.From = []TaskID{"a1", "a2"}
		s.declare(b)
		c := agentSpec("c", 0)
		c.From = []TaskID{"b"}
		s.declare(c)

		s.runTask("a1", "x1", OutcomeFailed)
		s.runTask("a2", "x2", OutcomeTimedOut)
		if got := s.run.DeadRoots(s.run.Task("c")); !slices.Equal(got, []TaskID{"a1", "a2"}) {
			t.Fatalf("DeadRoots(c) = %v, want [a1 a2]", got)
		}
		want := []LeadItem{{Kind: AttnFailed, Agent: "a1"}, {Kind: AttnFailed, Agent: "a2"}}
		if got := s.run.LeadAttention(); !slices.Equal(got, want) {
			t.Fatalf("LeadAttention = %+v, want %+v", got, want)
		}
		// Retrying only a1 leaves c blocked on a2.
		s.attempt("a1", "x3", CauseManual)
		if got := s.run.DeadRoots(s.run.Task("c")); !slices.Equal(got, []TaskID{"a2"}) {
			t.Fatalf("DeadRoots(c) after retrying a1 = %v, want [a2]", got)
		}
		want = []LeadItem{{Kind: AttnFailed, Agent: "a2"}}
		if got := s.run.LeadAttention(); !slices.Equal(got, want) {
			t.Fatalf("LeadAttention after retrying a1 = %+v, want %+v", got, want)
		}
	})

	t.Run("cancelled root surfaces first stranded dependent once", func(t *testing.T) {
		s := newScript(t).create()
		s.declare(agentSpec("a", 0))
		b := agentSpec("b", 0)
		b.From = []TaskID{"a"}
		s.declare(b)
		c := agentSpec("c", 0)
		c.From = []TaskID{"b"}
		s.declare(c)

		s.do(ActorLead, &TaskCancelled{Task: "a", Reason: "dropped"})
		want := []LeadItem{{Kind: AttnFailed, Agent: "b"}}
		if got := s.run.LeadAttention(); !slices.Equal(got, want) {
			t.Fatalf("LeadAttention = %+v, want %+v", got, want)
		}
	})

	t.Run("stopped agent surfaces and child never hides top-level root", func(t *testing.T) {
		s := newScript(t)
		spec := testRunSpec()
		spec.Policy.MaxDepth = 2
		s.do(ActorLead, &RunCreated{Run: "r1", Spec: spec, Base: testBase()})
		s.declare(agentSpec("mgr", 1))
		s.attempt("mgr", "m1", CauseInitial)
		s.place("m1")
		s.start("m1")
		s.declare(agentSpec("root", 0))
		s.runTask("root", "r1a", OutcomeStopped)
		kid := childSpec("kid", "mgr")
		kid.From = []TaskID{"root"}
		s.declare(kid)

		want := []LeadItem{{Kind: AttnFailed, Agent: "root"}}
		if got := s.run.LeadAttention(); !slices.Equal(got, want) {
			t.Fatalf("LeadAttention = %+v, want %+v", got, want)
		}
	})

	t.Run("ready gate precedes carried and demoted input stays unapplied", func(t *testing.T) {
		s2 := newScript(t).create()
		s2.declare(agentSpec("w1", 0))
		s2.declare(agentSpec("w2", 0))
		s2.runTask("w1", "w1-1", OutcomeDone)
		s2.runTask("w2", "w2-1", OutcomeDone)
		for _, cName := range []string{"lint", "test"} {
			for _, w := range []TaskID{"w1", "w2"} {
				cid := TaskID("chk-" + string(w) + "-" + cName)
				s2.declare(ResolveTask(&s2.run.Spec, TaskSpec{ID: cid, Kind: KindCheck, Check: cName, From: []TaskID{w}}))
				s2.runTask(cid, AttemptID(string(cid)+"-1"), OutcomeDone)
			}
		}
		// Integrator merges w1,w2 with w2 demoted: w2 must NOT be marked carried.
		integ := agentSpec("integ", 0)
		integ.From = []TaskID{"w1", "w2"}
		integ.FromConflict = "ref"
		s2.declare(integ)
		s2.attempt("integ", "i1", CauseInitial)
		s2.place("i1")
		s2.do(ActorNode("node-a"), &AttemptStarted{Attempt: "i1", StartTree: gh("si"), Demoted: []TaskID{"w2"}})
		s2.finish("i1", OutcomeDone)
		for _, cName := range []string{"lint", "test"} {
			cid := TaskID("chk-integ-" + cName)
			s2.declare(ResolveTask(&s2.run.Spec, TaskSpec{ID: cid, Kind: KindCheck, Check: cName, From: []TaskID{"integ"}}))
			s2.runTask(cid, AttemptID(string(cid)+"-1"), OutcomeDone)
		}

		// Held gate downstream of integ + another task carrying it.
		g := agentSpec("gate", 0)
		g.From = []TaskID{"integ"}
		g.Hold = true
		s2.declare(g)
		after := agentSpec("after", 0)
		after.From = []TaskID{"gate"}
		s2.declare(after)

		items := s2.run.LeadAttention()
		var sawGate, sawW2Unapplied, sawW1Unapplied bool
		for _, it := range items {
			if it.Kind == AttnGate && it.Agent == "gate" {
				sawGate = true
			}
			if it.Kind == AttnUnapplied && it.Agent == "w2" {
				sawW2Unapplied = true
			}
			if it.Kind == AttnUnapplied && it.Agent == "w1" {
				sawW1Unapplied = true
			}
		}
		if !sawGate {
			t.Errorf("expected AttnGate for gate, got %+v", items)
		}
		if !sawW2Unapplied {
			t.Errorf("demoted w2 must remain unapplied attention item, got %+v", items)
		}
		if sawW1Unapplied {
			t.Errorf("carried w1 must not be listed as unapplied, got %+v", items)
		}
	})
}
