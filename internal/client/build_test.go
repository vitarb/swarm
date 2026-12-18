package client

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

// runBuilder folds events into a run, the way the server would, so
// projection tests start from states the fold can actually reach.
type runBuilder struct {
	t   *testing.T
	run *model.Run
	n   int // attempts so far
	now time.Time
}

var t0 = time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)

func hash40(s string) model.GitHash {
	sum := sha256.Sum256([]byte(s))
	return model.GitHash(hex.EncodeToString(sum[:])[:40])
}

func digestOf(s string) model.Digest {
	sum := sha256.Sum256([]byte(s))
	return model.Digest(hex.EncodeToString(sum[:]))
}

func newRunBuilder(t *testing.T, checks ...model.CheckSpec) *runBuilder {
	t.Helper()
	spec := model.RunSpec{
		Session: "s",
		Defaults: model.Defaults{Harness: "fake",
			Resources: model.Resources{CPU: 1, MemoryMiB: 256, PIDs: 64, TimeoutSeconds: 120}},
		Checks:    checks,
		Workspace: model.Workspace{Deps: model.DepsNone},
		Policy:    model.Policy{MaxParallel: 4, MaxTasks: 20, MaxDepth: 3, MaxAttempts: 3, PendingTimeoutSeconds: 60},
	}
	b := &runBuilder{t: t, run: new(model.Run), now: t0}
	b.apply(model.ActorLead, &model.RunCreated{Run: "r1", Spec: spec, Base: model.Base{Tree: hash40("tree"), Commit: hash40("commit")}})
	return b
}

func (b *runBuilder) apply(actor string, body model.Body) {
	b.t.Helper()
	b.now = b.now.Add(time.Second)
	if err := b.run.Apply(model.Event{Seq: b.run.Seq + 1, Time: b.now, Actor: actor, Body: body}); err != nil {
		b.t.Fatal(err)
	}
}

// agent declares an agent task; parent may be empty.
func (b *runBuilder) agent(id, parent string, from ...model.TaskID) {
	b.t.Helper()
	spec := model.ResolveTask(&b.run.Spec, model.TaskSpec{
		ID: model.TaskID(id), Kind: model.KindAgent, Title: "do " + id, Parent: model.TaskID(parent),
		From: from, Prompt: digestOf(id), MaxChildren: 5,
	})
	actor := model.ActorLead
	if parent != "" {
		actor = model.ActorTask(model.TaskID(parent))
	}
	b.apply(actor, &model.TaskDeclared{Spec: spec})
}

// check declares the run-owned task of a required check, as the reconciler
// does.
func (b *runBuilder) check(name, agent string) model.TaskID {
	b.t.Helper()
	id := server.CheckTaskID(name, model.TaskID(agent))
	spec := model.ResolveTask(&b.run.Spec, model.TaskSpec{
		ID: id, Kind: model.KindCheck, Check: name, From: []model.TaskID{model.TaskID(agent)},
	})
	b.apply(model.ActorSystem, &model.TaskDeclared{Spec: spec})
	return id
}

// attempt creates an attempt and moves it to phase (created, placed or
// running).
func (b *runBuilder) attempt(task model.TaskID, phase model.AttemptPhase) model.AttemptID {
	b.t.Helper()
	b.n++
	aid := model.AttemptID(fmt.Sprintf("r1-%d", b.n))
	from, ref, _ := b.run.WinningInputs(task)
	b.apply(model.ActorSystem, &model.AttemptCreated{Task: task, Attempt: aid, SpecRev: b.run.Tasks[task].SpecRev, Cause: model.CauseInitial, From: from, Ref: ref})
	if phase == model.PhaseCreated {
		return aid
	}
	b.apply(model.ActorSystem, &model.AttemptPlaced{Attempt: aid, Node: "n1", Epoch: 1})
	if phase == model.PhasePlaced {
		return aid
	}
	b.apply(model.ActorNode("n1"), &model.AttemptStarted{Attempt: aid, StartTree: hash40("tree")})
	return aid
}

// finish ends an attempt; edit adjusts the payload.
func (b *runBuilder) finish(aid model.AttemptID, outcome model.Outcome, edit func(*model.AttemptFinished)) {
	b.t.Helper()
	f := &model.AttemptFinished{Attempt: aid, Outcome: outcome, Metrics: model.Metrics{DurationMS: 42_000}}
	if edit != nil {
		edit(f)
	}
	b.apply(model.ActorNode("n1"), f)
}

// done runs an agent to done with a one-file patch and an answer.
func (b *runBuilder) done(task string) model.AttemptID {
	b.t.Helper()
	aid := b.attempt(model.TaskID(task), model.PhaseRunning)
	b.finish(aid, model.OutcomeDone, func(f *model.AttemptFinished) {
		f.Result = digestOf("answer " + task)
		f.Patch = &model.Patch{Digest: digestOf("patch " + task), Commit: hash40("c" + task), Tree: hash40("t" + task),
			Bytes: 100, Files: 1, Insertions: 3, Deletions: 1}
	})
	return aid
}

func (b *runBuilder) post(from, to string, kind model.MessageKind, replyTo, body string) string {
	b.t.Helper()
	id := fmt.Sprintf("m%d", b.run.Seq+1)
	actor := model.ActorLead
	if from != model.AddrLead {
		actor = model.ActorTask(model.TaskID(from))
	}
	b.apply(actor, &model.MessagePosted{ID: id, From: from, To: to, Recipients: []string{to}, Kind: kind, ReplyTo: replyTo, Body: body})
	return id
}

func (b *runBuilder) view() *api.RunView {
	return &api.RunView{Run: b.run, Version: b.run.Seq}
}

func exit(n int) *int { return &n }
