package ui

import (
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestProjectDirectUnblocks(t *testing.T) {
	v := representative(t)
	f := fixture{t: t}
	f.agent(520, "consumer", "", "Consume code", 0, []model.TaskID{"c2"}, nil)
	f.agent(521, "reviewer", "", "Review report", 0, nil, []model.TaskID{"c2"})
	f.agent(522, "joint", "", "Combine", 0, []model.TaskID{"c2", "ask"}, nil)
	for _, e := range f.evs {
		e.Seq = v.Run.Seq + 1
		if err := v.Run.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int) {
		t.Helper()
		for _, r := range Project(v, tNow).Agents {
			switch r.ID {
			case "c2":
				if r.Unblocks != want || !r.Executing {
					t.Errorf("c2 unblocks %d, executing %t, want %d, true", r.Unblocks, r.Executing, want)
				}
			case "joint":
				if r.DisplayState != "blocked" || r.Executing {
					t.Errorf("joint is %s, executing %t", r.DisplayState, r.Executing)
				}
			default:
				if r.Unblocks != 0 {
					t.Errorf("%s incorrectly unblocks %d", r.ID, r.Unblocks)
				}
			}
		}
	}
	check(2)
	if err := v.Run.Apply(model.Event{Seq: v.Run.Seq + 1, Time: tNow, Actor: model.ActorLead,
		Body: &model.TaskCancelled{Task: "consumer"}}); err != nil {
		t.Fatal(err)
	}
	check(1)
}

func TestProjectActiveCheckPlacement(t *testing.T) {
	v := representative(t)
	agent := v.Run.Tasks["fix"]
	agent.Applied, agent.AppliedIn = false, nil
	ct := v.Run.CheckTask("test", "fix")
	a := ct.Current()
	row := func() Row {
		for _, r := range Project(v, tNow).Agents {
			if r.ID == "fix" {
				return r
			}
		}
		t.Fatal("missing agent")
		return Row{}
	}
	if r := row(); r.DisplayState != "review" || r.Checks[0].Node != "" {
		t.Fatalf("finished check left a live node or lost review: %+v", r)
	}
	ct.State, ct.Winner = model.StatePlaced, ""
	a.Node, a.Phase, a.Result = "check-host", model.PhasePlaced, nil
	if r := row(); r.DisplayState != "checking" || r.Executing || r.Checks[0].Node != "check-host" || r.Node != "n1" {
		t.Fatalf("incorrect active check placement: %+v", r)
	}
	ct.State, a.Phase = model.StateRunning, model.PhaseRunning
	v.Live[a.ID] = api.Live{Waiting: true}
	if row().Checks[0].Node != "" {
		t.Error("waiting check still occupies a slot")
	}
	delete(v.Live, a.ID)
	a.Lost = &model.Mark{Time: tNow}
	if row().Checks[0].Node != "" {
		t.Error("lost check still occupies a slot")
	}
}

func TestDefaultSelection(t *testing.T) {
	p := Page{}
	if p.DefaultIndex() != -1 {
		t.Fatal("empty run has a selection")
	}
	for _, id := range []string{"load", "peaks", "review", "unrelated"} {
		var row Row
		row.ID, row.State, row.Settled, row.Result = id, "done", true, "report"
		p.Agents = append(p.Agents, row)
	}
	assertIndex := func(want int) {
		t.Helper()
		if i := p.DefaultIndex(); i != want {
			t.Fatalf("default index %d, want %d", i, want)
		}
	}
	assertIndex(0)
	p.Agents[2].Ref = []string{"load", "peaks"}
	assertIndex(2)
	p.Agents[3].Parent = "review"
	p.Agents[3].From = []string{"load", "peaks"}
	assertIndex(2)
	p.Agents[1].State, p.Agents[1].Settled = "blocked", false
	assertIndex(1)
	p.Attention = []Attention{{Kind: AttnQuestion, Agent: "unrelated"}}
	assertIndex(3)
	p.Agents[1].State = "running"
	assertIndex(1)
}

// The worker's own measurement can exclude startup and collection time.
// Both monitors should time the attempt the same way their bars do.
func TestAgentTimeMatchesAttemptClock(t *testing.T) {
	v := representative(t)
	a := v.Run.Tasks["c1"].Current()
	a.Result.Metrics.DurationMS = 6900
	a.Started = a.Finished.Add(-7010 * time.Millisecond)
	for _, r := range Project(v, tNow).Agents {
		if r.ID == "c1" {
			if r.Seconds != 7 {
				t.Fatalf("elapsed seconds = %d, want 7", r.Seconds)
			}
			return
		}
	}
	t.Fatal("missing agent")
}

func TestProjectDecidingTokens(t *testing.T) {
	v := representative(t)
	task := v.Run.Tasks["bench"]
	task.Current().Result.Usage = model.Usage{InputTokens: new(int64)}
	before := Project(v, tNow).Run.Totals.Tokens
	v.Live[task.Attempts[0].ID] = api.Live{Progress: api.Progress{Usage: usage(400, 30)}}
	p := Project(v, tNow)
	for _, r := range p.Agents {
		if r.ID == "bench" {
			if prior := r.Attempts[0]; prior.Usage == nil || prior.Tokens != 430 || prior.Usage.Total() != prior.Tokens || prior.Harness == "" {
				t.Errorf("missing prior attempt usage %+v", prior)
			}
			if !r.TokenReported || !r.TokenPartial || r.Tokens != 0 || p.Run.Totals.Tokens != before+430 {
				t.Errorf("deciding tokens %d, partial %v, reported %v, run total %d", r.Tokens, r.TokenPartial, r.TokenReported, p.Run.Totals.Tokens)
			}
			return
		}
	}
	t.Fatal("missing agent")
}

func TestReconnectingPeerQuestionAndLateWinningCheck(t *testing.T) {
	v := representative(t)
	// Mark c2's live entry stale (node disconnected/reconnecting): must surface
	// as reconnecting and never count as executing.
	c2a := v.Run.Tasks["c2"].Current().ID
	l := v.Live[c2a]
	l.Stale = true
	v.Live[c2a] = l

	// Mark c1's winning done/exit-0 check attempt historically lost:
	// terminal outcome must take precedence over historical loss.
	ck := v.Run.CheckTask("test", "c1")
	ck.Current().Lost = &model.Mark{Time: t0.Add(220 * time.Second), Reason: "brief drop"}

	// Post an unanswered peer question from c2? Use ask -> mgr (non-Lead peer) on a fresh task.
	f := &fixture{t: t}
	f.add(0, model.ActorLead, &model.RunCreated{
		Run:  runID,
		Base: model.Base{Tree: gh("b"), Commit: gh("c"), Head: gh("h")},
		Spec: model.RunSpec{
			Goal: "peer check", Defaults: model.Defaults{Harness: "pi", Resources: res()},
			Workspace: model.Workspace{Deps: model.DepsNone},
			Policy:    model.Policy{MaxParallel: 4, MaxTasks: 10, MaxDepth: 2, MaxAttempts: 3, PendingTimeoutSeconds: 600},
		},
	})
	f.agent(1, "peer", "", "Peer", 0, nil, nil)
	f.start(1, 2, "peer", model.CauseInitial, "n1", nil, nil)
	f.agent(2, "asker", "", "Asker", 0, nil, nil)
	f.start(2, 3, "asker", model.CauseInitial, "n1", nil, nil)
	f.add(5, model.ActorTask("asker"), &model.MessagePosted{
		ID: "mp1", From: "asker", To: "peer", Recipients: []string{"peer"}, Kind: model.MsgQuestion, Body: "Schema ready?",
	})
	peerRun, err := model.Fold(f.evs)
	if err != nil {
		t.Fatal(err)
	}
	peerPage := Project(&api.RunView{Run: peerRun, Version: 1}, t0.Add(10*time.Second))
	for _, r := range peerPage.Agents {
		if r.ID == "asker" {
			if r.DisplayState != "waiting" || r.Executing {
				t.Fatalf("peer question agent should be waiting (not executing): state=%q executing=%v", r.DisplayState, r.Executing)
			}
		}
	}

	p := Project(v, tNow)
	for _, r := range p.Agents {
		switch r.ID {
		case "c2":
			if r.DisplayState != "reconnecting" || r.Executing {
				t.Fatalf("stale live c2 should be reconnecting (not executing): state=%q executing=%v", r.DisplayState, r.Executing)
			}
		case "c1":
			if len(r.Checks) == 0 || r.Checks[0].State != "done" || r.Checks[0].Lost || !r.Checks[0].LostAt.IsZero() {
				t.Fatalf("late winning check must not stay marked lost: %+v", r.Checks)
			}
		}
	}
}
