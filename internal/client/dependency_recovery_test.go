package client

import (
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestDependencyRecoveryHints(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		report, commit, from, kid bool
		retry, accept             bool
	}{
		{name: "no output", retry: true},
		{name: "report for ref", report: true, retry: true, accept: true},
		{name: "report cannot supply code", report: true, from: true, retry: true},
		{name: "settled parent prevents retry only", commit: true, from: true, kid: true, accept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newRunBuilder(t)
			var parent string
			var mgr model.AttemptID
			if tc.kid {
				parent = "manager"
				b.agent(parent, "")
				mgr = b.attempt("manager", model.PhaseRunning)
			}
			b.agent("source", parent)
			reader := model.ResolveTask(&b.run.Spec, model.TaskSpec{
				ID: "reader", Kind: model.KindAgent, Prompt: digestOf("review"), Ref: []model.TaskID{"source"},
			})
			b.apply(model.ActorLead, &model.TaskDeclared{Spec: reader})
			if tc.from {
				b.agent("build", "", "source")
			}
			b.finish(b.attempt("source", model.PhaseRunning), model.OutcomeFailed, func(f *model.AttemptFinished) {
				if tc.report {
					f.Result = digestOf("partial report")
				}
				if tc.commit {
					f.Patch = &model.Patch{Digest: digestOf("edit"), Commit: hash40("commit"), Tree: hash40("tree"), Files: 1}
				}
			})
			if tc.kid {
				b.finish(mgr, model.OutcomeDone, nil)
			}
			for _, h := range []Hints{HintsCLI, HintsMCP} {
				retry, accept := "swarm retry", "swarm accept"
				if h == HintsMCP {
					retry, accept = "retry_agent", "accept_agent"
				}
				ag := projectAgent(b.view(), b.run.Tasks["reader"], nil, model.AddrLead, "", b.now, h)
				if ag.State != "blocked" || strings.Contains(ag.Why, retry) != tc.retry || strings.Contains(ag.Why, accept) != tc.accept {
					t.Errorf("%s: retry=%t accept=%t, got %q", ag.ID, tc.retry, tc.accept, ag.Why)
				}
			}
		})
	}
}

func TestProposedFromNeedsCommit(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("source", "")
	b.finish(b.attempt("source", model.PhaseRunning), model.OutcomeFailed, func(f *model.AttemptFinished) {
		f.Result = digestOf("partial report")
	})
	source := b.run.Tasks["source"]
	for _, surface := range []Hints{HintsCLI, HintsMCP} {
		s := &Session{hints: surface}
		err := s.checkDependency(b.run, nil, source, true)
		mustErr(t, err, "retry")
		if strings.Contains(err.Error(), "accept") {
			t.Errorf("accepting a report cannot unlock a new from edge: %v", err)
		}
		mustErr(t, s.checkDependency(b.run, nil, source, false), "retry", "accept")
	}
}

func TestConflictRecoveryHints(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("left", "")
	b.agent("right", "")
	b.done("left")
	b.done("right")
	b.agent("merge", "", "left", "right")
	b.agent("consumer", "", "merge")
	b.finish(b.attempt("merge", model.PhasePlaced), model.OutcomeInputConflict, nil)
	for surface, want := range map[Hints]string{
		HintsCLI: "swarm retry merge --from-conflict ref",
		HintsMCP: `retry_agent(id: "merge", from_conflict: "ref")`,
	} {
		s := &Session{hints: surface}
		merge := b.run.Task("merge")
		mustErr(t, s.checkDependency(b.run, nil, merge, true), want)
		if err := s.checkDependency(b.run, b.run.Task("consumer"), merge, true); err != nil {
			t.Errorf("retaining an existing edge during repair: %v", err)
		}
	}
}

func TestMixedDeadInputsVisible(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("manager", "")
	b.attempt("manager", model.PhaseRunning)
	b.agent("root", "")
	b.agent("child", "manager")
	b.agent("join", "", "root", "child")
	b.agent("publish", "", "join", "child")
	b.finish(b.attempt("root", model.PhaseRunning), model.OutcomeFailed, nil)
	b.finish(b.attempt("child", model.PhaseRunning), model.OutcomeTimedOut, nil)
	want := []model.LeadItem{{Kind: model.AttnFailed, Agent: "root"}, {Kind: model.AttnFailed, Agent: "join"}}
	if items := b.run.LeadAttention(); !slices.Equal(items, want) {
		t.Errorf("expected one action per dead root, got %+v", items)
	}
	for _, id := range []model.TaskID{"join", "publish"} {
		ag := projectAgent(b.view(), b.run.Tasks[id], nil, model.AddrLead, "", b.now, HintsCLI)
		for _, cause := range []string{"root ended failed", "child ended timed_out"} {
			if !strings.Contains(ag.Why, cause) {
				t.Errorf("%s missing %q in %q", ag.ID, cause, ag.Why)
			}
		}
	}
}

func TestSpawnStrandedInput(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("source", "")
	b.agent("build", "", "source")
	b.agent("join", "", "build")
	a := b.attempt("source", model.PhaseRunning)
	s := &Session{}
	preflight := func(from bool) error {
		opts := runSelectOpts{}
		if from {
			opts.ExternalFrom = []string{"join"}
		} else {
			opts.ExternalRef = []string{"join"}
		}
		_, err := s.resolveRunTarget(t.Context(), []*api.RunView{b.view()}, opts, nil)
		return err
	}
	for _, from := range []bool{true, false} {
		if err := preflight(from); err != nil {
			t.Fatalf("live dependencies must be allowed: %v", err)
		}
	}
	b.finish(a, model.OutcomeFailed, nil)
	for _, from := range []bool{true, false} {
		mustErr(t, preflight(from), "join", "source", "failed")
	}
	b.attempt("source", model.PhaseRunning)
	for _, from := range []bool{true, false} {
		if err := preflight(from); err != nil {
			t.Fatalf("retried dependencies must be allowed: %v", err)
		}
	}
}
