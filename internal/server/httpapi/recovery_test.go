package httpapi

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

type unreadableRun struct {
	server.Store
	run model.RunID
}

func (s unreadableRun) Events(run model.RunID, after uint64) ([]model.Event, error) {
	if run == s.run {
		return nil, errors.New("run temporarily unreadable")
	}
	return s.Store.Events(run, after)
}

func TestSkippedRunPreservesNodeSpool(t *testing.T) {
	e := newEnv(t, true, server.Config{})
	// Mint a scoped per-node token for n1 so we exercise the scoped-node
	// ownership check across a temporarily unreadable run as well as admin auth.
	tr, err := e.lead.CreateJoinTicket(e.ctx, api.JoinTicketRequest{TTLSeconds: 60, MaxUses: 1})
	if err != nil {
		t.Fatal(err)
	}
	jr, err := e.client(tr.Ticket).Join(e.ctx, api.JoinRequest{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	scoped := e.client(jr.Token)
	n := &fakeNode{t: t, ctx: e.ctx, c: scoped, id: "n1", info: nodeInfo(4, 4, nil),
		held: map[model.AttemptID]api.AttemptReport{}}
	n.register()
	run := e.createRun()
	e.declare(run, task("a"))
	a := n.assignment().Attempt
	n.start(a, e.base.Tree)
	st := e.memory
	e.memory = unreadableRun{st, run}
	e.restart()
	n.c = e.client(jr.Token)
	scoped = n.c
	n.register()

	// Only a genuinely unknown attempt may be discarded.
	const unknown = model.AttemptID("missing-run-1")
	n.order = append(n.order, unknown)
	n.held[unknown] = api.AttemptReport{Attempt: unknown}
	if resp := n.poll(0); !slices.Equal(resp.Unknown, []model.AttemptID{unknown}) || len(resp.Stop) != 0 {
		t.Fatalf("poll with skipped run: %+v", resp)
	}
	delete(n.held, unknown)
	putLog := func(cl *api.Client) error {
		_, err := cl.PutLog(e.ctx, a, api.LogStream, 0, strings.NewReader("output"))
		return err
	}
	// Both operator and scoped node tokens MUST see retryable CodeInternal
	// (never CodeForbidden, which would make the worker discard its spool).
	mustCode(t, putLog(e.lead), api.CodeInternal)
	mustCode(t, putLog(scoped), api.CodeInternal)
	done := model.AttemptFinished{Outcome: model.OutcomeDone}
	_, err = e.lead.Records(e.ctx, a, api.RecordsRequest{Node: n.id, Epoch: n.info.Epoch,
		Records: []api.Record{{Seq: 2, Finished: &done}}})
	mustCode(t, err, api.CodeInternal)
	_, err = scoped.Records(e.ctx, a, api.RecordsRequest{Node: n.id, Epoch: n.info.Epoch,
		Records: []api.Record{{Seq: 2, Finished: &done}}})
	mustCode(t, err, api.CodeInternal)

	e.memory = st
	e.restart()
	n.c = e.client(jr.Token)
	scoped = n.c
	n.register()
	if err := putLog(scoped); err != nil {
		t.Fatal(err)
	}
	n.finish(a, done)
	if got := e.view(run).Run.Tasks["a"].Winner; got != a {
		t.Fatalf("winner after replay %q, want %q", got, a)
	}
}

func TestAppliedRetryAfterRestart(t *testing.T) {
	e := newEnv(t, false, server.Config{}) // reopen the same bbolt file
	n := e.node("n1", nodeInfo(1, 4, nil))
	run := e.createRun()
	e.declare(run, task("base"), task("target", "base"))
	n.done(n.assignment())
	n.done(n.assignment())
	req := api.AppliedRequest{Tasks: []model.TaskID{"base", "target"}, Patch: digest("diff"), Head: e.base.Commit}
	seq, err := e.lead.Applied(e.ctx, run, req)
	if err != nil {
		t.Fatal(err)
	}
	e.restart()
	req.Head = ""
	req.Tasks = []model.TaskID{"target"}
	if got, err := e.lead.Applied(e.ctx, run, req); err != nil || got != seq {
		t.Fatalf("replayed application seq %d, want %d: %v", got, seq, err)
	}
	if apps := e.view(run).Run.Applied; len(apps) != 1 || apps[0].Head != e.base.Commit {
		t.Fatalf("original application changed: %+v", apps)
	}
	req.Patch = digest("different")
	if got, err := e.lead.Applied(e.ctx, run, req); err != nil || got == seq {
		t.Fatalf("different digest seq %d: %v", got, err)
	}
	req.Tasks = []model.TaskID{"base"}
	req.Patch = digest("diff")
	if got, err := e.lead.Applied(e.ctx, run, req); err != nil || got == seq {
		t.Fatalf("different target seq %d: %v", got, err)
	}
}
