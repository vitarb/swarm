package client

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func i64p(n int64) *int64 { return &n }

// declareAgent declares an agent task naming a model and effort, the way a
// spawn with --model and --effort would.
func declareAgent(b *runBuilder, id, mdl, eff string) {
	b.t.Helper()
	spec := model.ResolveTask(&b.run.Spec, model.TaskSpec{
		ID: model.TaskID(id), Kind: model.KindAgent, Title: "do " + id,
		Model: mdl, Effort: eff, Prompt: digestOf(id), MaxChildren: 5,
	})
	b.apply(model.ActorLead, &model.TaskDeclared{Spec: spec})
}

func TestProjectMetrics(t *testing.T) {
	t.Run("running shows live progress", func(t *testing.T) {
		b := newRunBuilder(t)
		declareAgent(b, "a1", "opus", "high")
		aid := b.attempt("a1", model.PhaseRunning)
		v := b.view()
		v.Live = map[model.AttemptID]api.Live{aid: {Node: "n1", Stage: api.StageRunning, Progress: api.Progress{
			Turns: 3, ToolCalls: 5, ToolErrors: 1,
			Usage: model.Usage{InputTokens: i64p(100), OutputTokens: i64p(20), CacheReadTokens: i64p(7), CacheWriteTokens: i64p(3)},
		}}}
		ag := Project(v, b.now)[0]
		if ag.Model != "opus" || ag.Effort != "high" {
			t.Errorf("model %q effort %q, want opus high", ag.Model, ag.Effort)
		}
		if ag.Turns != 3 || ag.ToolCalls != 5 || ag.ToolErrors != 1 {
			t.Errorf("live metrics turns %d tools %d errors %d, want 3 5 1", ag.Turns, ag.ToolCalls, ag.ToolErrors)
		}
		want := api.TokenUsage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 7, CacheWriteTokens: 3}
		if ag.Usage == nil || *ag.Usage != want {
			t.Errorf("usage %+v, want %+v", ag.Usage, want)
		}
		if ag.Tokens != 130 {
			t.Errorf("tokens %d, want 130", ag.Tokens)
		}
	})
	t.Run("codex normalizes inclusive input tokens without double counting", func(t *testing.T) {
		b := newRunBuilder(t)
		spec := model.ResolveTask(&b.run.Spec, model.TaskSpec{
			ID: "cx", Kind: model.KindAgent, Title: "do cx", Harness: "codex", Prompt: digestOf("cx"),
		})
		b.apply(model.ActorLead, &model.TaskDeclared{Spec: spec})
		b.finish(b.attempt("cx", model.PhaseRunning), model.OutcomeDone, func(f *model.AttemptFinished) {
			f.Usage = model.Usage{InputTokens: i64p(29066), OutputTokens: i64p(143), CacheReadTokens: i64p(14464)}
		})
		ag := Project(b.view(), b.now)[0]
		want := api.TokenUsage{InputTokens: 14602, OutputTokens: 143, CacheReadTokens: 14464}
		if ag.Usage == nil || *ag.Usage != want || ag.Tokens != 29209 {
			t.Errorf("codex tokens=%d usage=%+v, want 29209 %+v", ag.Tokens, ag.Usage, want)
		}
	})
	t.Run("stale live clears ephemeral activity while retaining cumulative metrics", func(t *testing.T) {
		b := newRunBuilder(t)
		declareAgent(b, "a1", "opus", "high")
		aid := b.attempt("a1", model.PhaseRunning)
		v := b.view()
		v.Live = map[model.AttemptID]api.Live{aid: {
			Node: "n1", Stale: true, Waiting: true, Stage: api.StageRunning,
			Progress: api.Progress{
				Phase: "tool", LastAction: "old action", Turns: 2, ToolCalls: 4,
				Usage: model.Usage{InputTokens: i64p(80), OutputTokens: i64p(20)},
			},
		}}
		ag := Project(v, b.now)[0]
		if ag.Activity == nil || ag.Activity.Phase != "reconnecting" || ag.Activity.Doing != "" || ag.Activity.Waiting {
			t.Errorf("stale activity mismatch: %+v", ag.Activity)
		}
		if ag.Turns != 2 || ag.ToolCalls != 4 || ag.Tokens != 100 {
			t.Errorf("stale live dropped cumulative metrics: turns=%d tools=%d tokens=%d", ag.Turns, ag.ToolCalls, ag.Tokens)
		}
	})
	t.Run("finished shows the result's metrics", func(t *testing.T) {
		b := newRunBuilder(t)
		declareAgent(b, "a1", "", "")
		b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeDone, func(f *model.AttemptFinished) {
			f.Result = digestOf("answer a1")
			f.Metrics.Turns = 4
			f.Metrics.ToolCalls = 9
			f.Metrics.ToolErrors = 2
			f.Usage = model.Usage{InputTokens: i64p(500), OutputTokens: i64p(150)}
		})
		ag := Project(b.view(), b.now)[0]
		if ag.Model != "" || ag.Effort != "" {
			t.Errorf("model %q effort %q, want unset", ag.Model, ag.Effort)
		}
		if ag.Turns != 4 || ag.ToolCalls != 9 || ag.ToolErrors != 2 {
			t.Errorf("metrics turns %d tools %d errors %d, want 4 9 2", ag.Turns, ag.ToolCalls, ag.ToolErrors)
		}
		want := api.TokenUsage{InputTokens: 500, OutputTokens: 150}
		if ag.Usage == nil || *ag.Usage != want {
			t.Errorf("usage %+v, want %+v", ag.Usage, want)
		}
		if ag.Seconds != 42 || ag.Tokens != 650 {
			t.Errorf("seconds %d tokens %d, want 42 650", ag.Seconds, ag.Tokens)
		}
	})
	t.Run("nothing reported is left out", func(t *testing.T) {
		b := newRunBuilder(t)
		b.agent("a1", "")
		b.done("a1") // no metrics beyond the duration, no usage
		ag := Project(b.view(), b.now)[0]
		if ag.Turns != 0 || ag.ToolCalls != 0 || ag.ToolErrors != 0 || ag.Usage != nil {
			t.Errorf(" %+v", ag)
		}
		body, err := json.Marshal(ag)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{`"usage"`, `"turns"`, `"tool_calls"`, `"tool_errors"`, `"model"`, `"effort"`} {
			if strings.Contains(string(body), k) {
				t.Errorf("status JSON has %s: %s", k, body)
			}
		}
		// A running agent without live telemetry reports no metrics either.
		b2 := newRunBuilder(t)
		b2.agent("a2", "")
		b2.attempt("a2", model.PhaseRunning)
		if ag := Project(b2.view(), b2.now)[0]; ag.Usage != nil || ag.Turns != 0 || ag.ToolCalls != 0 || ag.ToolErrors != 0 {
			t.Errorf("running without progress: %+v", ag)
		}
		// Nonnil zero pointers are still numbers the harness left at zero:
		// the breakdown stays out rather than showing an empty object.
		b3 := newRunBuilder(t)
		b3.agent("a3", "")
		b3.finish(b3.attempt("a3", model.PhaseRunning), model.OutcomeDone, func(f *model.AttemptFinished) {
			f.Usage = model.Usage{InputTokens: i64p(0), OutputTokens: i64p(0)}
		})
		if ag := Project(b3.view(), b3.now)[0]; ag.Usage != nil {
			t.Errorf("zero usage kept: %+v", *ag.Usage)
		}
	})
}

var testCheck = model.CheckSpec{Name: "test", Command: "go test ./...", Required: true,
	Resources: model.Resources{CPU: 1, MemoryMiB: 256, PIDs: 64, TimeoutSeconds: 60}}

// lintCheck is advisory: it runs, but its failure does not block an apply.
var lintCheck = model.CheckSpec{Name: "lint", Command: "golint ./...",
	Resources: model.Resources{CPU: 1, MemoryMiB: 256, PIDs: 64, TimeoutSeconds: 60}}

func TestProject(t *testing.T) {
	type want struct {
		state    model.TaskState
		settled  bool
		why      string // substring; "-" means empty
		checks   []Check
		patch    bool
		summary  string
		activity *Activity
		children map[string]int
		attempts int
	}
	cases := []struct {
		name   string
		checks []model.CheckSpec
		build  func(b *runBuilder) *api.RunView
		id     string
		want   want
	}{
		{name: "blocked on a running input", id: "a2",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.agent("a2", "", "a1")
				b.attempt("a1", model.PhaseRunning)
				return b.view()
			},
			want: want{state: model.StateBlocked, why: "waiting for a1"}},
		{name: "blocked on a failed input is settled", id: "a2",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.agent("a2", "", "a1")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeFailed, nil)
				return b.view()
			},
			want: want{state: model.StateBlocked, settled: true, why: "can never start: its input a1 ended failed; `swarm retry a1`, `swarm update a2`, or `swarm cancel a2`"}},
		{name: "transitively blocked on a failed upstream is settled", id: "a3",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.agent("a2", "", "a1")
				b.agent("a3", "", "a2")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeFailed, nil)
				return b.view()
			},
			want: want{state: model.StateBlocked, settled: true, why: "can never start: upstream input a1 ended failed (via a2); `swarm retry a1`, `swarm update a3`, or `swarm cancel a3`"}},
		{name: "pending with the scheduler's reason", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.attempt("a1", model.PhaseCreated)
				v := b.view()
				v.Pending = map[model.TaskID]string{"a1": "no node offers harness fake"}
				return v
			},
			want: want{state: model.StatePending, why: "no node offers harness fake"}},
		{name: "pending without a reason", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.attempt("a1", model.PhaseCreated)
				return b.view()
			},
			want: want{state: model.StatePending, why: "waiting for a node"}},
		{name: "placed", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.attempt("a1", model.PhasePlaced)
				return b.view()
			},
			want: want{state: model.StatePlaced, why: "starting on n1", activity: &Activity{Node: "n1"}}},
		{name: "running with live progress", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				aid := b.attempt("a1", model.PhaseRunning)
				v := b.view()
				v.Live = map[model.AttemptID]api.Live{aid: {Node: "n1", Stage: api.StageRunning,
					Progress: api.Progress{Phase: "tool", LastAction: "Bash: go test\nmore", IdleSeconds: 3}}}
				return v
			},
			want: want{state: model.StateRunning, why: "-",
				activity: &Activity{Node: "n1", Phase: "tool", Doing: "Bash: go test", Quiet: 3}}},
		{name: "running and waiting", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				aid := b.attempt("a1", model.PhaseRunning)
				v := b.view()
				v.Live = map[model.AttemptID]api.Live{aid: {Node: "n1", Stage: api.StageRunning, Waiting: true}}
				return v
			},
			want: want{state: model.StateRunning, why: "-", activity: &Activity{Node: "n1", Phase: "waiting", Waiting: true}}},
		{name: "materializing shows the node's stage", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				aid := b.attempt("a1", model.PhaseRunning)
				v := b.view()
				v.Live = map[model.AttemptID]api.Live{aid: {Node: "n1", Stage: api.StageMaterializing}}
				return v
			},
			want: want{state: model.StateRunning, why: "-", activity: &Activity{Node: "n1", Phase: "materializing"}}},
		{name: "done without checks", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.done("a1")
				return b.view()
			},
			want: want{state: model.StateDone, settled: true, why: "-", patch: true, summary: "the answer of a1"}},
		{name: "done with no changes has no patch", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeDone, func(f *model.AttemptFinished) {
					f.Patch = &model.Patch{Digest: digestOf(""), Commit: hash40("c"), Tree: hash40("tree")}
				})
				return b.view()
			},
			want: want{state: model.StateDone, settled: true, why: "-"}},
		{name: "done, check not declared yet", id: "a1", checks: []model.CheckSpec{testCheck},
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.done("a1")
				return b.view()
			},
			want: want{state: model.StateDone, why: "waiting for its checks: test", patch: true, summary: "the answer of a1",
				checks: []Check{{Name: "test", State: "pending"}}}},
		{name: "done, check running", id: "a1", checks: []model.CheckSpec{testCheck},
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.done("a1")
				b.attempt(b.check("test", "a1"), model.PhaseRunning)
				return b.view()
			},
			want: want{state: model.StateDone, why: "waiting for its checks: test", patch: true, summary: "the answer of a1",
				checks: []Check{{Name: "test", State: "running"}}}},
		{name: "done, check failed", id: "a1", checks: []model.CheckSpec{testCheck},
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.done("a1")
				ca := b.attempt(b.check("test", "a1"), model.PhaseRunning)
				b.finish(ca, model.OutcomeFailed, func(f *model.AttemptFinished) {
					f.Exit = exit(2)
					f.Check = &model.CheckResult{Name: "test", Exit: 2, Log: digestOf("log")}
				})
				return b.view()
			},
			want: want{state: model.StateDone, settled: true, why: "check test failed (exit 2)", patch: true, summary: "the answer of a1",
				checks: []Check{{Name: "test", State: "failed", Exit: exit(2)}}}},
		{name: "done, check passed", id: "a1", checks: []model.CheckSpec{testCheck},
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.done("a1")
				ca := b.attempt(b.check("test", "a1"), model.PhaseRunning)
				b.finish(ca, model.OutcomeDone, func(f *model.AttemptFinished) {
					f.Exit = exit(0)
					f.Check = &model.CheckResult{Name: "test", Exit: 0}
				})
				return b.view()
			},
			want: want{state: model.StateDone, settled: true, why: "-", patch: true, summary: "the answer of a1",
				checks: []Check{{Name: "test", State: "done", Exit: exit(0)}}}},
		{name: "done, advisory check failed, required passed", id: "a1", checks: []model.CheckSpec{lintCheck, testCheck},
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.done("a1")
				b.finish(b.attempt(b.check("test", "a1"), model.PhaseRunning), model.OutcomeDone, func(f *model.AttemptFinished) {
					f.Check = &model.CheckResult{Name: "test", Exit: 0}
				})
				b.finish(b.attempt(b.check("lint", "a1"), model.PhaseRunning), model.OutcomeFailed, func(f *model.AttemptFinished) {
					f.Check = &model.CheckResult{Name: "lint", Exit: 1}
				})
				return b.view()
			},
			want: want{state: model.StateDone, settled: true, why: "-", patch: true, summary: "the answer of a1",
				checks: []Check{{Name: "lint", State: "failed", Exit: exit(1), Advisory: true}, {Name: "test", State: "done", Exit: exit(0)}}}},
		{name: "done, advisory check still running", id: "a1", checks: []model.CheckSpec{lintCheck, testCheck},
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.done("a1")
				b.finish(b.attempt(b.check("test", "a1"), model.PhaseRunning), model.OutcomeDone, func(f *model.AttemptFinished) {
					f.Check = &model.CheckResult{Name: "test", Exit: 0}
				})
				b.attempt(b.check("lint", "a1"), model.PhaseRunning)
				return b.view()
			},
			want: want{state: model.StateDone, why: "waiting for its checks: lint", patch: true, summary: "the answer of a1",
				checks: []Check{{Name: "lint", State: "running", Advisory: true}, {Name: "test", State: "done", Exit: exit(0)}}}},
		{name: "failed shows the error's first line", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeFailed, func(f *model.AttemptFinished) {
					f.Exit = exit(1)
					f.Error = &model.Failure{Code: "exit", Message: "harness exited 1\nstack..."}
				})
				return b.view()
			},
			want: want{state: model.StateFailed, settled: true, why: "harness exited 1"}},
		{name: "failed with only an exit code", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeFailed, func(f *model.AttemptFinished) { f.Exit = exit(3) })
				return b.view()
			},
			want: want{state: model.StateFailed, settled: true, why: "exit 3"}},
		{name: "timed out", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeTimedOut, nil)
				return b.view()
			},
			want: want{state: model.StateTimedOut, settled: true, why: "timed out after 120s"}},
		{name: "out of memory", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeOOM, nil)
				return b.view()
			},
			want: want{state: model.StateOOM, settled: true, why: "out of memory (limit 256 MiB)"}},
		{name: "stopped", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeStopped, nil)
				return b.view()
			},
			want: want{state: model.StateStopped, settled: true, why: "stopped"}},
		{name: "input conflict", id: "a3",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.agent("a2", "")
				b.done("a1")
				b.done("a2")
				b.agent("a3", "", "a1", "a2")
				b.finish(b.attempt("a3", model.PhaseCreated), model.OutcomeInputConflict, nil)
				return b.view()
			},
			want: want{state: model.StateInputConflict, settled: true, why: "its inputs conflict"}},
		{name: "unschedulable", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseCreated), model.OutcomeFailed, func(f *model.AttemptFinished) {
					f.Error = &model.Failure{Code: model.FailUnschedulable}
				})
				return b.view()
			},
			want: want{state: model.StateFailed, settled: true, why: "unschedulable"}},
		{name: "cancelled with a reason", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.attempt("a1", model.PhaseRunning)
				b.apply(model.ActorLead, &model.TaskCancelled{Task: "a1", Reason: "not needed\nany more"})
				return b.view()
			},
			want: want{state: model.StateCancelled, settled: true, why: "cancelled: not needed"}},
		{name: "children counted by state", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.attempt("a1", model.PhaseRunning)
				b.agent("a1.1", "a1")
				b.agent("a1.2", "a1")
				b.agent("a1.1.1", "a1.1")
				b.done("a1.2")
				b.attempt("a1.1", model.PhaseRunning)
				return b.view()
			},
			want: want{state: model.StateRunning, why: "-", activity: &Activity{Node: "n1"},
				children: map[string]int{"done": 1, "running": 1, "pending": 1}}},
		{name: "a retry counts attempts", id: "a1",
			build: func(b *runBuilder) *api.RunView {
				b.agent("a1", "")
				b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeFailed, nil)
				b.done("a1")
				return b.view()
			},
			want: want{state: model.StateDone, settled: true, why: "-", patch: true, summary: "the answer of a1", attempts: 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newRunBuilder(t, tc.checks...)
			v := tc.build(b)
			answers := map[model.Digest]answerSummary{digestOf("answer a1"): {text: "the answer of a1"}}
			var got *Agent
			for _, ag := range project(v, answers, model.AddrLead, "", b.now, HintsCLI) {
				if ag.ID == tc.id {
					got = &ag
				}
				if strings.HasPrefix(ag.ID, "check.") {
					t.Errorf("check task %s projected as an agent", ag.ID)
				}
			}
			if got == nil {
				t.Fatalf("no agent %s", tc.id)
			}
			w := tc.want
			if got.State != string(w.state) || got.Settled != w.settled {
				t.Errorf("state %s settled %v, want %s %v", got.State, got.Settled, w.state, w.settled)
			}
			if w.why == "-" && got.Why != "" || w.why != "-" && !strings.Contains(got.Why, w.why) {
				t.Errorf("why %q, want %q", got.Why, w.why)
			}
			if !reflect.DeepEqual(got.Checks, w.checks) {
				t.Errorf("checks %+v, want %+v", got.Checks, w.checks)
			}
			if (got.Patch != nil) != w.patch {
				t.Errorf("patch %+v, want present=%v", got.Patch, w.patch)
			}
			if got.Summary != w.summary {
				t.Errorf("summary %q, want %q", got.Summary, w.summary)
			}
			if !reflect.DeepEqual(got.Activity, w.activity) {
				t.Errorf("activity %+v, want %+v", got.Activity, w.activity)
			}
			if !reflect.DeepEqual(got.Children, w.children) {
				t.Errorf("children %v, want %v", got.Children, w.children)
			}
			if got.Attempts != w.attempts {
				t.Errorf("attempts %d, want %d", got.Attempts, w.attempts)
			}
			if got.Run != "r1" || got.Harness != "fake" || got.Title != "do "+tc.id {
				t.Errorf("identity %q %q %q", got.Run, got.Harness, got.Title)
			}
		})
	}
}

func TestProjectPatchInputs(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("base", "")
	b.done("base")
	b.agent("middle", "", "base")
	b.done("middle")
	b.agent("final", "", "base", "middle")
	b.done("final")
	ag := Project(b.view(), b.now)[2]
	if ag.Node != "n1" || !reflect.DeepEqual(ag.Includes, []string{"base", "middle"}) {
		t.Errorf("before applying the base: %+v", ag)
	}
	b.apply(model.ActorLead, &model.IntegrationApplied{Tasks: []model.TaskID{"base"}, Patch: digestOf("patch base")})
	if ag := Project(b.view(), b.now)[2]; !reflect.DeepEqual(ag.Includes, []string{"middle"}) {
		t.Errorf("after applying the base: %+v", ag)
	}
}

func TestUnscheduledCheck(t *testing.T) {
	b := newRunBuilder(t, testCheck)
	b.agent("a1", "")
	b.done("a1")
	check := b.check("test", "a1")
	aid := b.attempt(check, model.PhaseCreated)
	const cause = "no machine has label gpu=true"
	v := b.view()
	v.Pending = map[model.TaskID]string{check: cause}
	if ag := Project(v, b.now)[0]; ag.Settled || !strings.Contains(ag.Why, cause) {
		t.Errorf("waiting for check: %+v", ag)
	}
	b.apply(model.ActorSystem, &model.AttemptFinished{Attempt: aid, Outcome: model.OutcomeFailed,
		Error: &model.Failure{Code: model.FailUnschedulable, Message: cause}})
	v = b.view()
	ag := Project(v, b.now)[0]
	if !ag.Settled || !strings.Contains(ag.Why, cause) {
		t.Errorf("check failed: %+v", ag)
	}
	f := found{view: v, task: v.Run.Tasks["a1"]}
	in, err := new(Session).checksView(t.Context(), f, defaultMaxBytes)
	if err != nil || !strings.Contains(in.Text, cause) {
		t.Fatalf("check inspection without a node or log: %+v, %v", in, err)
	}
	_, _, _, err = applicable(f, ag, "", HintsCLI, false)
	mustErr(t, err, cause, "swarm inspect a1 checks")
	if strings.Contains(err.Error(), "spawn a fix") {
		t.Errorf("suggested a code change for a placement failure: %v", err)
	}
}

func TestProjectQuestions(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("a1", "")
	b.attempt("a1", model.PhaseRunning)
	b.agent("a1.1", "a1")
	b.attempt("a1.1", model.PhaseRunning)
	q1 := b.post("a1", model.AddrLead, model.MsgQuestion, "", "which file?")
	b.post("a1", model.AddrLead, model.MsgNote, "", "fyi")
	q2 := b.post("a1", model.AddrLead, model.MsgQuestion, "", "and which line?")
	q3 := b.post("a1.1", "a1", model.MsgQuestion, "", "child asks its parent")
	b.post(model.AddrLead, "a1", model.MsgAnswer, q1, "main.go")

	byID := func(ags []Agent, id string) Agent {
		for _, a := range ags {
			if a.ID == id {
				return a
			}
		}
		t.Fatalf("no %s", id)
		return Agent{}
	}
	lead := project(b.view(), nil, model.AddrLead, "", b.now, HintsCLI)
	qs := byID(lead, "a1").Questions
	if len(qs) != 1 || qs[0].ID != q2 || qs[0].Body != "and which line?" || qs[0].From != "a1" || qs[0].Kind != "question" {
		t.Errorf("lead sees questions %+v, want only %s", qs, q2)
	}
	if qs := byID(lead, "a1.1").Questions; len(qs) != 0 {
		t.Errorf("a question to a1 shows to the Lead: %+v", qs)
	}
	// Inside a1, its child's question is a1's to answer.
	if qs := byID(project(b.view(), nil, "a1", "", b.now, HintsCLI), "a1.1").Questions; len(qs) != 1 || qs[0].ID != q3 {
		t.Errorf("a1 sees %+v, want %s", qs, q3)
	}
}

func TestProjectRunningTime(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("a1", "")
	b.attempt("a1", model.PhaseRunning)
	got := project(b.view(), nil, model.AddrLead, "", b.now.Add(90*time.Second), HintsCLI)[0]
	if got.Seconds != 90 {
		t.Errorf("seconds %d, want 90", got.Seconds)
	}
	b.finish(b.run.Tasks["a1"].Attempts[0].ID, model.OutcomeDone, func(f *model.AttemptFinished) {
		in, out := int64(10), int64(5)
		f.Usage = model.Usage{InputTokens: &in, OutputTokens: &out}
	})
	got = project(b.view(), nil, model.AddrLead, "", b.now, HintsCLI)[0]
	if got.Seconds != 42 || got.Tokens != 15 {
		t.Errorf("seconds %d tokens %d, want 42 and 15", got.Seconds, got.Tokens)
	}
}

func TestSummarize(t *testing.T) {
	if got := summarize("  short\n", false, 8); got.text != "short" || got.truncated {
		t.Errorf("got %+v", got)
	}
	long := strings.Repeat("word ", 600) // 3000 characters
	got := summarize(long, false, int64(len(long)))
	if !got.truncated || got.totalBytes != int64(len(long)) {
		t.Fatalf("got %+v, want truncated total=%d", got, len(long))
	}
	if n := len([]rune(got.text)); n > summaryLen || n < summaryLen*4/5 {
		t.Errorf("summary of %d runes ends %q", n, got.text[len(got.text)-10:])
	}
	if strings.HasSuffix(got.text, "wor") {
		t.Errorf("cut inside a word: %q", got.text[len(got.text)-10:])
	}
	if got := summarize(strings.Repeat("é", 3000), false, 6000); !got.truncated || len([]rune(got.text)) != summaryLen {
		t.Errorf("multibyte cut to %d runes (truncated=%v)", len([]rune(got.text)), got.truncated)
	}
	// Multi-turn progress chatter followed by final report must keep the tail visible.
	multi := strings.Repeat("progress update line\n", 160) + "FINAL VERIFICATION: 27/27 tests passed.\n"
	tailGot := summarize(multi, false, int64(len(multi)))
	if !tailGot.truncated || !strings.Contains(tailGot.text, "FINAL VERIFICATION: 27/27 tests passed.") {
		t.Errorf("tail lost in summary: %q", tailGot.text)
	}
	cli := formatSummary(got, "audit", HintsCLI)
	if !strings.Contains(cli, "of 3000 bytes") || !strings.Contains(cli, "`swarm inspect audit result`") {
		t.Errorf("CLI truncation notice = %q", cli)
	}
	mcp := formatSummary(got, "audit", HintsMCP)
	if !strings.Contains(mcp, "of 3000 bytes") || !strings.Contains(mcp, "`inspect_agent(audit, \"result\")`") {
		t.Errorf("MCP truncation notice = %q", mcp)
	}
}

// TestAdvisoryCheckDoesNotBlockApply: every check runs on a done agent, but
// only a failed required one refuses its apply.
func TestAdvisoryCheckDoesNotBlockApply(t *testing.T) {
	for _, failing := range []string{"lint", "test"} {
		b := newRunBuilder(t, lintCheck, testCheck)
		b.agent("a1", "")
		b.done("a1")
		for _, name := range []string{"lint", "test"} {
			outcome, code := model.OutcomeDone, 0
			if name == failing {
				outcome, code = model.OutcomeFailed, 1
			}
			b.finish(b.attempt(b.check(name, "a1"), model.PhaseRunning), outcome, func(f *model.AttemptFinished) {
				f.Check = &model.CheckResult{Name: name, Exit: code}
			})
		}
		v := b.view()
		f := found{view: v, task: v.Run.Tasks["a1"]}
		ag := projectAgent(v, f.task, nil, model.AddrLead, "", b.now, HintsCLI)
		_, _, _, err := applicable(f, ag, "", HintsCLI, false)
		switch failing {
		case "lint":
			if err != nil || !ag.Settled || ag.Why != "" {
				t.Errorf("a failed advisory check: settled %v why %q, apply %v", ag.Settled, ag.Why, err)
			}
		case "test":
			mustErr(t, err, "required check test failed on a1 (exit 1)", "`swarm inspect a1 checks`", "`swarm spawn --from a1")
		}
	}
}

// TestRunningRequiredCheckBlocksApply: a required check that has not finished
// yet blocks apply; a still-running advisory check does not.
func TestRunningRequiredCheckBlocksApply(t *testing.T) {
	b := newRunBuilder(t, lintCheck, testCheck)
	b.agent("a1", "")
	b.done("a1")
	b.attempt(b.check("lint", "a1"), model.PhaseRunning)
	testAttempt := b.attempt(b.check("test", "a1"), model.PhaseRunning)

	v := b.view()
	f := found{view: v, task: v.Run.Tasks["a1"]}
	ag := projectAgent(v, f.task, nil, model.AddrLead, "", b.now, HintsCLI)
	_, _, _, err := applicable(f, ag, "", HintsCLI, false)
	mustErr(t, err, "required check test is still running on a1", "`swarm wait a1`")

	// Once the required check passes, a still-running advisory check does not block apply.
	b.finish(testAttempt, model.OutcomeDone, func(fin *model.AttemptFinished) {
		fin.Check = &model.CheckResult{Name: "test", Exit: 0}
	})
	v = b.view()
	f = found{view: v, task: v.Run.Tasks["a1"]}
	ag = projectAgent(v, f.task, nil, model.AddrLead, "", b.now, HintsCLI)
	if _, _, _, err := applicable(f, ag, "", HintsCLI, false); err != nil {
		t.Errorf("running advisory check blocked apply: %v", err)
	}
}

// TestAttempts: the status view lists each attempt; one that never ran has
// no duration.
func TestAttempts(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("a1", "")
	b.finish(b.attempt("a1", model.PhaseCreated), model.OutcomeFailed, func(f *model.AttemptFinished) {
		f.Error = &model.Failure{Code: model.FailUnschedulable, Message: "no node has claude installed"}
	})
	b.finish(b.attempt("a1", model.PhaseRunning), model.OutcomeFailed, func(f *model.AttemptFinished) { f.Exit = exit(7) })
	got := attempts(&api.RunView{Run: b.run}, b.run.Tasks["a1"], b.now)
	baseShort := shortCommit(b.run.Base.Commit)
	qOneSec := int64(1000)
	dur42 := int64(42000)
	want := []Attempt{
		{N: 1, ID: "r1-1", SpecRev: 2, Cause: model.CauseInitial, Harness: "fake", CPU: 1, MemoryMiB: 256, TimeoutSeconds: 120, EffectiveBase: baseShort, Phase: "finished", Outcome: "failed", ErrorCode: model.FailUnschedulable, CreatedAt: b.run.Tasks["a1"].Attempts[0].Created, FinishedAt: b.run.Tasks["a1"].Attempts[0].Finished, Reason: "no node has claude installed"},
		{N: 2, ID: "r1-2", SpecRev: 2, Cause: model.CauseInitial, Harness: "fake", CPU: 1, MemoryMiB: 256, TimeoutSeconds: 120, EffectiveBase: baseShort, Node: "n1", Phase: "finished", Outcome: "failed", Exit: exit(7), CreatedAt: b.run.Tasks["a1"].Attempts[1].Created, PlacedAt: b.run.Tasks["a1"].Attempts[1].Placed, StartedAt: b.run.Tasks["a1"].Attempts[1].Started, FinishedAt: b.run.Tasks["a1"].Attempts[1].Finished, QueueMS: &qOneSec, DurationMS: &dur42, Seconds: 42},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("attempts\n got %+v\nwant %+v", got, want)
	}
}

func TestBlockedUnderSettledAncestorDoesNotRecommendRetry(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("manager", "")
	mgrA := b.attempt("manager", model.PhaseRunning)
	b.agent("child", "manager")
	childA := b.attempt("child", model.PhaseRunning)
	b.agent("join", "", "child")
	b.finish(childA, model.OutcomeFailed, func(f *model.AttemptFinished) { f.Exit = exit(1) })
	b.finish(mgrA, model.OutcomeDone, func(f *model.AttemptFinished) { f.Result = digestOf("done") })

	ags := project(b.view(), nil, model.AddrLead, "", b.now, HintsCLI)
	for _, ag := range ags {
		if ag.ID == "join" {
			if strings.Contains(ag.Why, "swarm retry child") {
				t.Fatalf("join recommended ineligible retry under settled manager: %q", ag.Why)
			}
			if !strings.Contains(ag.Why, "ancestor manager is done") || !strings.Contains(ag.Why, "swarm cancel join") {
				t.Fatalf("join why missing ancestor explanation or cancel hint: %q", ag.Why)
			}
			return
		}
	}
	t.Fatal("missing join")
}

func TestImplicitWaitReportsCancelledDependentsAfterBlockedSettlement(t *testing.T) {
	b := newRunBuilder(t)
	b.agent("root", "")
	ra := b.attempt("root", model.PhaseRunning)
	b.agent("dep", "", "root")
	b.finish(ra, model.OutcomeFailed, func(f *model.AttemptFinished) { f.Exit = exit(1) })

	// Step 1: dep is reported settled while blocked on failed root (0 attempts).
	cur := cursors{
		Spawned: map[string]bool{
			reportKey(b.run.ID, "root"): true,
			reportKey(b.run.ID, "dep"):  true,
		},
	}
	cur.markReported(b.run.ID, b.run.Tasks["root"])
	cur.markReported(b.run.ID, b.run.Tasks["dep"])
	if !cur.reported(b.run.ID, b.run.Tasks["dep"]) {
		t.Fatal("dep should be reported while still blocked")
	}

	// Step 2: dep is cancelled (still 0 attempts). Implicit wait targets must
	// re-select dep so the Lead sees the cancellation instead of 0 agents.
	b.apply(model.ActorSystem, &model.TaskCancelled{Task: "dep", Reason: "input root was cancelled"})
	if cur.reported(b.run.ID, b.run.Tasks["dep"]) {
		t.Fatal("cursor suppressed cancelled dep after prior blocked settlement")
	}
	s := &Session{me: model.AddrLead, hints: HintsCLI, now: time.Now}
	v := b.view()
	scope := map[model.RunID]bool{v.Run.ID: true}
	ops := map[model.RunID]opContext{v.Run.ID: {run: v.Run.ID, actor: model.AddrLead}}
	targets, err := s.targets([]*api.RunView{v}, scope, nil, cur, ops)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].id != "dep" {
		t.Fatalf("implicit wait targets = %+v, want [dep]", targets)
	}
}

func TestAgentJSONTokenCoverage(t *testing.T) {
	for _, tc := range []struct {
		name              string
		usage             model.Usage
		reported, partial bool
	}{
		{"unknown", model.Usage{}, false, false},
		{"zero", model.Usage{InputTokens: i64p(0), OutputTokens: i64p(0)}, true, false},
		{"missing output", model.Usage{InputTokens: i64p(300)}, true, true},
		{"interrupted", model.Usage{InputTokens: i64p(300), OutputTokens: i64p(50), Partial: true}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newRunBuilder(t)
			b.agent("a", "")
			b.finish(b.attempt("a", model.PhaseRunning), model.OutcomeFailed, func(f *model.AttemptFinished) { f.Usage = tc.usage })
			data, err := json.Marshal(Project(b.view(), b.now)[0])
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Reported bool `json:"token_reported"`
				Partial  bool `json:"token_partial"`
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Reported != tc.reported || got.Partial != tc.partial {
				t.Errorf("coverage in %s", data)
			}
		})
	}
}
