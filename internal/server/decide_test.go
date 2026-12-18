package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func rep(a model.AttemptID) api.AttemptReport {
	return api.AttemptReport{Attempt: a, Stage: api.StageRunning}
}

func waiting(a model.AttemptID) api.AttemptReport {
	return api.AttemptReport{Attempt: a, Stage: api.StageRunning, Waiting: true}
}

func n1(reports ...api.AttemptReport) *NodeState {
	return liveNode("n1", nodeInfo(1, 4, 8192, 4), reports...)
}

// TestDecide is the reconciler's decision table: each case builds a run and a
// cluster, calls Decide once at now, and lists the batch it must return.
func TestDecide(t *testing.T) {
	mins := func(m int) time.Duration { return time.Duration(m) * time.Minute }
	tests := []struct {
		name  string
		spec  func(model.RunSpec) model.RunSpec
		build func(b *rb) *Cluster
		now   time.Duration
		stale bool // keep nodes last seen at t0; otherwise they were seen at now
		want  []string
	}{
		// Rule 1: close.
		{
			name: "closed run cancels every unsettled task",
			build: func(b *rb) *Cluster {
				b.agent("a").done("a").agent("b").running("b", "n1").agent("c", "b").agent("d").close()
				return cluster(n1(rep("r1-2")))
			},
			want: []string{"cancel b", "cancel c", "cancel d"},
		},
		{
			name: "open run with work in flight: nothing to do",
			build: func(b *rb) *Cluster {
				b.agent("a").done("a").agent("b").running("b", "n1").agent("c", "b")
				return cluster(n1(rep("r1-2")))
			},
		},
		// Rule 2: cascade.
		{
			name: "parent done cancels its unsettled descendants, not finished ones",
			build: func(b *rb) *Cluster {
				b.child("p", "", 2).running("p", "n1")
				b.child("c1", "p", 1).done("c1")
				b.child("c2", "p", 1).child("g", "c2", 0)
				b.finish("r1-1", model.OutcomeDone)
				return cluster(n1())
			},
			want: []string{"cancel c2", "cancel g"},
		},
		{
			name: "parent failed for good cancels its children",
			build: func(b *rb) *Cluster {
				b.child("p", "", 1).running("p", "n1").child("c", "p", 0).finish("r1-1", model.OutcomeFailed)
				return cluster(n1())
			},
			want: []string{"cancel c"},
		},
		{
			name: "parent failed on infra with attempts left is retried, children kept",
			build: func(b *rb) *Cluster {
				b.child("p", "", 1).running("p", "n1").child("c", "p", 0).infra("r1-1")
				return cluster(n1())
			},
			want: []string{"create r1-2 p retry", "create r1-3 c initial"},
		},
		{
			name: "cancelled task cancels tasks that take it as input",
			build: func(b *rb) *Cluster {
				b.agent("a").agent("b", "a").agent("c", "b").cancel("a")
				return cluster(n1())
			},
			want: []string{"cancel b"},
		},
		{
			name: "failed input leaves its dependent blocked",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").finish("r1-1", model.OutcomeFailed).agent("b", "a")
				return cluster(n1())
			},
		},
		// Rule 3: required checks.
		{
			// required only decides whether a failure blocks applying.
			name: "done agent task gets one task per check, required or not",
			spec: func(s model.RunSpec) model.RunSpec {
				return withCheck(withCheck(s, "lint", false), "test", true)
			},
			build: func(b *rb) *Cluster { b.agent("a").done("a"); return cluster(n1()) },
			want:  []string{"declare check.lint.a", "declare check.test.a"},
		},
		{
			name: "existing check task is not declared again",
			spec: func(s model.RunSpec) model.RunSpec { return withCheck(s, "test", true) },
			build: func(b *rb) *Cluster {
				b.agent("a").done("a")
				b.declare(model.ResolveTask(&b.run.Spec, model.TaskSpec{ID: "check.test.a", Kind: model.KindCheck,
					Check: "test", From: []model.TaskID{"a"}}))
				b.cancel("check.test.a")
				return cluster(n1())
			},
		},
		{
			name: "read-only done agent skips checks",
			spec: func(s model.RunSpec) model.RunSpec { return withCheck(s, "test", true) },
			build: func(b *rb) *Cluster {
				b.declare(model.ResolveTask(&b.run.Spec, model.TaskSpec{
					ID: "audit", Kind: model.KindAgent, Prompt: dg("audit"), ReadOnly: true,
				}))
				b.done("audit")
				return cluster(n1())
			},
		},
		{
			name: "no checks for failed agents, check tasks or closed runs",
			spec: func(s model.RunSpec) model.RunSpec { return withCheck(s, "test", true) },
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").finish("r1-1", model.OutcomeFailed)
				b.declare(model.ResolveTask(&b.run.Spec, model.TaskSpec{ID: "k", Kind: model.KindCheck, Check: "test"}))
				b.done("k")
				b.agent("z").done("z").close()
				return cluster(n1())
			},
		},
		// Rule 4: lost.
		{
			name: "placed and not acknowledged within the placed timeout",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "n1")
				return cluster(n1())
			},
			now:  mins(3) + time.Second,
			want: []string{"lost r1-1: not acknowledged within 3m0s"},
		},
		{
			name: "placed on a node the server does not know, past the placed timeout",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "gone")
				return cluster(n1())
			},
			now:  mins(3) + time.Second,
			want: []string{"lost r1-1: not acknowledged within 3m0s"},
		},
		{
			name: "placed and still inside the placed timeout",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "n1")
				return cluster(n1())
			},
			now: mins(3),
		},
		{
			name: "acknowledged and preparing for 30 minutes is not lost",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "n1")
				return cluster(n1(rep("r1-1")))
			},
			now: mins(30),
		},
		{
			name: "placed before a server restart: the timeout counts from the start",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "n1")
				cl := cluster()
				cl.Since = t0.Add(mins(5))
				return cl
			},
			now: mins(7),
		},
		{
			name: "placed before a restart and re-reported within the window",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "n1")
				cl := cluster(n1(rep("r1-1")))
				cl.Since = t0.Add(mins(60))
				return cl
			},
			now: mins(90),
		},
		{
			name: "node lease expired for longer than the lost timeout",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1")
				return cluster(n1(rep("r1-1")))
			},
			stale: true,
			now:   mins(11) + time.Second,
			want:  []string{"lost r1-1: node n1 offline for over 11m0s"},
		},
		{
			name: "node offline but not for long enough",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1")
				return cluster(n1(rep("r1-1")))
			},
			stale: true,
			now:   mins(11),
		},
		{
			name:  "node never seen since the server started counts from the start",
			build: func(b *rb) *Cluster { b.agent("a").running("a", "gone"); return cluster() },
			now:   mins(11) + time.Second,
			want:  []string{"lost r1-1: node gone offline for over 11m0s"},
		},
		{
			name: "node acknowledged the attempt and no longer reports it",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1")
				n := n1()
				n.Acked["r1-1"] = true
				return cluster(n)
			},
			want: []string{"lost r1-1: node n1 no longer reports it"},
		},
		{
			name: "fresh placement not yet acknowledged is not lost",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "n1")
				return cluster(n1())
			},
		},
		{
			name: "node restarted with a new epoch and does not report it",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1")
				return cluster(liveNode("n1", nodeInfo(2, 4, 8192, 4)))
			},
			want: []string{"lost r1-1: node n1 no longer reports it"},
		},
		{
			name: "node restarted but has not reported yet",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1")
				n := liveNode("n1", nodeInfo(2, 4, 8192, 4))
				n.Reported = false
				return cluster(n)
			},
		},
		{
			name: "a lost attempt is not lost twice",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").lose("r1-1").attempt("a", model.CauseLost).place("r1-2", "n1")
				return cluster(n1(rep("r1-2")))
			},
		},
		// Rule 5: unschedulable. Cluster.Starved says since when an attempt
		// has been starved without a break.
		{
			name: "no feasible node, starved past the pending timeout",
			build: func(b *rb) *Cluster {
				s := agentSpec("a")
				s.Placement.Labels = map[string]string{"gpu": "true"}
				b.declare(s).attempt("a", model.CauseInitial)
				return markStarved(cluster(n1()), "r1-1", t0)
			},
			now:  mins(10) + time.Second,
			want: []string{"finish r1-1 failed unschedulable: no machine has label gpu=true"},
		},
		{
			name: "no feasible node but inside the pending timeout",
			build: func(b *rb) *Cluster {
				s := agentSpec("a")
				s.Placement.Labels = map[string]string{"gpu": "true"}
				b.declare(s).attempt("a", model.CauseInitial)
				return markStarved(cluster(n1()), "r1-1", t0)
			},
			now: mins(10),
		},
		{
			name: "pending for long but starved only lately: a short node gap",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").agent("b").attempt("b", model.CauseInitial)
				n := liveNode("n1", nodeInfo(1, 4, 8192, 1), rep("r1-1"))
				n.LastSeen = t0.Add(mins(60) - 70*time.Second) // its lease lapsed 10 s ago
				return markStarved(cluster(n), "r1-2", t0.Add(mins(60)-10*time.Second))
			},
			now:   mins(60),
			stale: true,
		},
		{
			name: "starved but never marked: the clock starts now",
			build: func(b *rb) *Cluster {
				s := agentSpec("a")
				s.Placement.Labels = map[string]string{"gpu": "true"}
				b.declare(s).attempt("a", model.CauseInitial)
				return cluster(n1())
			},
			now: mins(60),
		},
		{
			name: "busy cluster never times a task out",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").agent("b").attempt("b", model.CauseInitial)
				return markStarved(cluster(liveNode("n1", nodeInfo(1, 4, 8192, 1), rep("r1-1"))), "r1-2", t0)
			},
			now: mins(60),
		},
		{
			name: "node held only by waiting attempts starves the task",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").agent("b").attempt("b", model.CauseInitial)
				return markStarved(cluster(liveNode("n1", nodeInfo(1, 4, 1024, 1), waiting("r1-1"))), "r1-2", t0)
			},
			now:  mins(10) + time.Second,
			want: []string{"finish r1-2 failed unschedulable: waiting for capacity on n1 (memory 1024+1024/1024 MiB)"},
		},
		{
			name: "waiting at the run's parallel cap is not starvation",
			spec: func(s model.RunSpec) model.RunSpec { s.Policy.MaxParallel = 1; return s },
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").agent("b").attempt("b", model.CauseInitial)
				return cluster(n1(rep("r1-1")))
			},
			now: mins(60),
		},
		// Rule 6: attempts.
		{
			name:  "ready tasks get a first attempt, blocked ones do not",
			build: func(b *rb) *Cluster { b.agent("a").agent("b").agent("c", "a"); return cluster(n1()) },
			want:  []string{"create r1-1 a initial", "create r1-2 b initial"},
		},
		{
			name: "a lost attempt is replaced",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").lose("r1-1")
				return cluster(n1())
			},
			want: []string{"create r1-2 a lost"},
		},
		{
			name: "a lost attempt past max_attempts 1 is finished as lost",
			spec: func(s model.RunSpec) model.RunSpec { s.Policy.MaxAttempts = 1; return s },
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").lose("r1-1")
				return cluster(n1())
			},
			want: []string{"finish r1-1 failed lost: test"},
		},
		{
			name: "a lost replacement past max_attempts 2 is finished as lost",
			spec: func(s model.RunSpec) model.RunSpec { s.Policy.MaxAttempts = 2; return s },
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").lose("r1-1").attempt("a", model.CauseLost)
				b.place("r1-2", "n1").start("r1-2").lose("r1-2")
				return cluster(n1())
			},
			want: []string{"finish r1-2 failed lost: test"},
		},
		{
			name: "a lost attempt of a cancelled task is left alone",
			spec: func(s model.RunSpec) model.RunSpec { s.Policy.MaxAttempts = 1; return s },
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").lose("r1-1").cancel("a")
				return cluster(n1())
			},
		},
		{
			name: "finished as lost cascades like any failure",
			spec: func(s model.RunSpec) model.RunSpec { s.Policy.MaxAttempts = 1; return s },
			build: func(b *rb) *Cluster {
				b.child("p", "", 1).running("p", "n1").child("c", "p", 0).lose("r1-1")
				b.do(&model.AttemptFinished{Attempt: "r1-1", Outcome: model.OutcomeFailed,
					Error: &model.Failure{Code: model.FailLost, Infra: true}})
				return cluster(n1())
			},
			want: []string{"cancel c"},
		},
		{
			name: "infra failure is retried",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").infra("r1-1")
				return cluster(n1())
			},
			want: []string{"create r1-2 a retry"},
		},
		{
			name: "infra failure is not retried past max_attempts",
			spec: func(s model.RunSpec) model.RunSpec { s.Policy.MaxAttempts = 2; return s },
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").infra("r1-1").attempt("a", model.CauseRetry)
				b.place("r1-2", "n1").start("r1-2").infra("r1-2")
				return cluster(n1())
			},
		},
		{
			name: "a task failure is not retried",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").finish("r1-1", model.OutcomeFailed)
				return cluster(n1())
			},
		},
		{
			name: "lost and then finished uses the finish",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").lose("r1-1").finish("r1-1", model.OutcomeTimedOut)
				return cluster(n1())
			},
		},
		// Rule 7: placement.
		{
			name: "created attempts are placed",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).agent("b").attempt("b", model.CauseInitial)
				return cluster(n1())
			},
			want: []string{"place r1-1 n1", "place r1-2 n1"},
		},
		{
			name: "deps = bind pins attempts to the origin node",
			spec: func(s model.RunSpec) model.RunSpec {
				s.Workspace = model.Workspace{Deps: model.DepsBind, Origin: &model.Origin{Node: "n2", Path: "/src"}}
				return s
			},
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial)
				return cluster(n1(), liveNode("n2", nodeInfo(1, 4, 8192, 4)))
			},
			want: []string{"place r1-1 n2"},
		},
		{
			name: "a from chain stays where its predecessor won",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).place("r1-1", "n2").start("r1-1").
					finish("r1-1", model.OutcomeDone).agent("b", "a").attempt("b", model.CauseInitial)
				return cluster(n1(), liveNode("n2", nodeInfo(1, 4, 8192, 4)))
			},
			want: []string{"place r1-2 n2"},
		},
		{
			name: "a created attempt of a cancelled task is not placed but stopped",
			build: func(b *rb) *Cluster {
				b.agent("a").attempt("a", model.CauseInitial).cancel("a")
				return cluster(n1())
			},
			want: []string{"finish r1-1 stopped stopped: never started: the task is cancelled"},
		},
		{
			name: "a created replacement is stopped when the lost attempt comes back done",
			build: func(b *rb) *Cluster {
				b.agent("a").running("a", "n1").lose("r1-1").attempt("a", model.CauseLost).
					finish("r1-1", model.OutcomeDone)
				return cluster(n1())
			},
			want: []string{"finish r1-2 stopped stopped: never started: the task is done"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := testSpec()
			if tt.spec != nil {
				spec = tt.spec(spec)
			}
			b := newRB(t, spec)
			cl := tt.build(b)
			cl.Holdings, cl.Queue = nil, nil
			for _, n := range cl.Nodes {
				if !tt.stale {
					n.LastSeen = t0.Add(tt.now)
				}
			}
			got := describe(Decide(b.run, cl, t0.Add(tt.now)).Events)
			if !slices.Equal(got, tt.want) {
				t.Errorf("got\n%s\nwant\n%s", joined(got), joined(tt.want))
			}
		})
	}
}

func markStarved(cl *Cluster, a model.AttemptID, since time.Time) *Cluster {
	cl.Starved = map[model.AttemptID]time.Time{a: since}
	return cl
}

// settleRun applies Decide until it returns nothing, like the engine.
func settleRun(t *testing.T, run *model.Run, cl *Cluster, now time.Time) (all []string, d Decision) {
	t.Helper()
	for range 100 {
		d = Decide(run, cl, now)
		if len(d.Events) == 0 {
			return all, d
		}
		for _, e := range d.Events {
			e.Seq, e.Time = run.Seq+1, now
			if err := run.Apply(e); err != nil {
				t.Fatalf("apply %v: %v", describe([]model.Event{e}), err)
			}
		}
		all = append(all, describe(d.Events)...)
	}
	t.Fatal("Decide did not settle")
	return nil, d
}

func TestDecideSettlesInRuleOrder(t *testing.T) {
	b := newRB(t, withCheck(testSpec(), "test", true))
	b.agent("a").done("a").agent("b", "a").agent("c").cancel("c").agent("d", "c")
	got, d := settleRun(t, b.run, cluster(n1()), t0)
	want := []string{
		"cancel d",
		"declare check.test.a",
		"create r1-2 b initial", "create r1-3 check.test.a initial",
		"place r1-2 n1", "place r1-3 n1",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", joined(got), joined(want))
	}
	if d.Pending != nil {
		t.Errorf("pending = %v, want none", d.Pending)
	}
}

func TestDecidePendingReasons(t *testing.T) {
	b := newRB(t, testSpec())
	s := agentSpec("gpu")
	s.Placement.Labels = map[string]string{"gpu": "true"}
	b.declare(s).agent("big")
	b.run.Tasks["big"].Spec.Resources = res(1, 4096)
	b.agent("fits")
	cl := cluster(liveNode("n1", nodeInfo(1, 4, 5000, 4), rep("r1-9")))
	cl.Holdings = []Holding{{Run: "other", Node: "n1", Res: res(1, 2000)}}
	_, d := settleRun(t, b.run, cl, t0)
	want := map[model.TaskID]string{
		"gpu": "no machine has label gpu=true",
		"big": "waiting for capacity on n1 (memory 3024+4096/5000 MiB)",
	}
	if len(d.Pending) != len(want) || d.Pending["gpu"] != want["gpu"] || d.Pending["big"] != want["big"] {
		t.Errorf("pending = %v, want %v", d.Pending, want)
	}
	if st := b.run.Tasks["fits"].State; st != model.StatePlaced {
		t.Errorf("fits is %s, want placed: a task that does not fit must not block later ones", st)
	}
}

func TestCheckTaskID(t *testing.T) {
	if got := CheckTaskID("test", "a"); got != "check.test.a" {
		t.Errorf("short id = %s", got)
	}
	long := model.TaskID(strings.Repeat("x", 60))
	a, b := CheckTaskID("test", long), CheckTaskID("test", long+"y")
	for _, id := range []model.TaskID{a, b} {
		if len(id) != maxName || !model.ValidName(string(id)) || !strings.HasPrefix(string(id), "check.test.xxx") {
			t.Errorf("long id %q is not a valid %d-character name", id, maxName)
		}
	}
	if a == b || a != CheckTaskID("test", long) {
		t.Errorf("long ids must be distinct and deterministic: %s %s", a, b)
	}
}

func TestIDs(t *testing.T) {
	id := newRunID(t0)
	if !model.ValidName(string(id)) || !strings.HasPrefix(string(id), "r-260304-050607-") || len(id) != 20 {
		t.Errorf("run id %q", id)
	}
	if got := attemptID(id, 12); got != model.AttemptID(id+"-12") || !model.ValidName(string(got)) {
		t.Errorf("attempt id %q", got)
	}
}
