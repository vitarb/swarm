package ui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/client"
	"github.com/vitarb/swarm/internal/model"
)

var update = flag.Bool("update", false, "rewrite testdata/page.golden.json")

var t0 = time.Date(2026, 12, 8, 10, 15, 0, 0, time.UTC)

const runID = model.RunID("r-261208-101500-abcd")

func dg(label string) model.Digest {
	sum := sha256.Sum256([]byte(label))
	return model.Digest(hex.EncodeToString(sum[:]))
}

func gh(label string) model.GitHash { return model.GitHash(dg(label)[:40]) }

func res() model.Resources {
	return model.Resources{CPU: 2, MemoryMiB: 1024, PIDs: 256, TimeoutSeconds: 1800}
}

// fixture builds a run from events, so the fold checks every step.
type fixture struct {
	t   *testing.T
	evs []model.Event
	n   int // attempts so far
}

func (f *fixture) add(sec int, actor string, b model.Body) {
	f.evs = append(f.evs, model.Event{Seq: uint64(len(f.evs) + 1), Time: t0.Add(time.Duration(sec) * time.Second), Actor: actor, Body: b})
}

func (f *fixture) agent(sec int, id, parent, title string, maxChildren int, from, ref []model.TaskID) {
	actor := model.ActorLead
	if parent != "" {
		actor = model.ActorTask(model.TaskID(parent))
	}
	f.add(sec, actor, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: model.TaskID(id), Kind: model.KindAgent, Title: title, Parent: model.TaskID(parent), From: from, Ref: ref,
		Harness: "claude", Model: "opus", Prompt: dg("prompt " + id), MaxChildren: maxChildren, Resources: res(),
	}})
}

func (f *fixture) check(sec int, agent string) {
	f.add(sec, model.ActorSystem, &model.TaskDeclared{Spec: model.TaskSpec{
		ID: model.TaskID("check.test." + agent), Kind: model.KindCheck, Check: "test", Command: "go test ./...",
		From: []model.TaskID{model.TaskID(agent)}, Resources: res(),
	}})
}

// start creates, places and starts an attempt; started < 0 leaves it placed.
func (f *fixture) start(created, started int, task, cause, node string, from, ref []model.Input) model.AttemptID {
	f.n++
	id := model.AttemptID(string(runID) + "-" + string(rune('0'+f.n/10)) + string(rune('0'+f.n%10)))
	var specRev uint64
	for _, ev := range f.evs {
		switch b := ev.Body.(type) {
		case *model.TaskDeclared:
			if b.Spec.ID == model.TaskID(task) {
				specRev = ev.Seq
			}
		case *model.TaskUpdated:
			if b.Task == model.TaskID(task) {
				specRev = ev.Seq
			}
		}
	}
	f.add(created, model.ActorSystem, &model.AttemptCreated{Task: model.TaskID(task), Attempt: id, SpecRev: specRev, Cause: cause, From: from, Ref: ref})
	f.add(created, model.ActorSystem, &model.AttemptPlaced{Attempt: id, Node: model.NodeID(node), Epoch: 1})
	if started >= 0 {
		f.add(started, model.ActorNode(model.NodeID(node)), &model.AttemptStarted{Attempt: id, StartTree: gh("start " + string(id))})
	}
	return id
}

func (f *fixture) finish(sec int, id model.AttemptID, fin model.AttemptFinished) {
	fin.Attempt = id
	f.add(sec, model.ActorNode("n1"), &fin)
}

func patch(label string, files, ins, del int) *model.Patch {
	return &model.Patch{Digest: dg("patch " + label), Commit: gh("commit " + label), Tree: gh("tree " + label),
		Bytes: 100, Files: files, Insertions: ins, Deletions: del}
}

func usage(in, out int64) model.Usage { return model.Usage{InputTokens: &in, OutputTokens: &out} }

func exit(n int) *int { return &n }

// representative is a run with a parent and two children, a `from` chain, a
// `ref`, a retry after a lost attempt, a failed required check, an applied
// patch, an open question to the Lead and a plain failure. Times are seconds
// after t0; the view is taken at t0+600s.
func representative(t *testing.T) *api.RunView {
	f := &fixture{t: t}
	f.add(0, model.ActorLead, &model.RunCreated{Run: runID, Base: model.Base{Tree: gh("base"), Commit: gh("base commit"), Head: gh("head"), Dirty: true},
		Spec: model.RunSpec{
			Goal: "Speed up the parser\nwith details", Repo: "demo", Session: "s1",
			Defaults:  model.Defaults{Harness: "claude", Resources: res()},
			Checks:    []model.CheckSpec{{Name: "test", Command: "go test ./...", Required: true, Resources: res()}},
			Workspace: model.Workspace{Deps: model.DepsNone},
			Policy:    model.Policy{MaxParallel: 4, MaxTasks: 10, MaxDepth: 2, MaxAttempts: 3, PendingTimeoutSeconds: 600},
		}})

	// mgr: a manager with two children; c1 done, c2 still running.
	f.agent(1, "mgr", "", "Split the parser", 2, nil, nil)
	mgr := f.start(1, 3, "mgr", model.CauseInitial, "n1", nil, nil)
	f.agent(20, "c1", "mgr", "Tokenizer", 0, nil, nil)
	c1 := f.start(20, 22, "c1", model.CauseInitial, "n1", nil, nil)
	f.agent(21, "c2", "mgr", "Grammar", 0, nil, nil)
	c2 := f.start(21, 25, "c2", model.CauseInitial, "n2", nil, nil)
	f.finish(140, c1, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("answer c1"), Patch: patch("c1", 2, 30, 4),
		Usage: usage(9000, 1200), Metrics: model.Metrics{DurationMS: 118000, CPUSeconds: 40, PeakMemoryMiB: 300}})
	f.check(140, "c1")
	ck1 := f.start(140, 141, "check.test.c1", model.CauseInitial, "n1",
		[]model.Input{{Task: "c1", Attempt: c1, Patch: dg("patch c1")}}, nil)
	f.finish(170, ck1, model.AttemptFinished{Outcome: model.OutcomeDone, Exit: exit(0),
		Check: &model.CheckResult{Name: "test", Exit: 0, Log: dg("log c1")}, Metrics: model.Metrics{DurationMS: 29000, CPUSeconds: 12, PeakMemoryMiB: 200}})

	// bench: its first attempt is lost, the replacement finishes done, and
	// its required check fails.
	f.agent(2, "bench", "", "Benchmark the parser", 0, nil, nil)
	b1 := f.start(2, 4, "bench", model.CauseInitial, "n2", nil, nil)
	f.add(60, model.ActorSystem, &model.AttemptLost{Attempt: b1, Reason: "node n2 went offline"})
	b2 := f.start(61, 63, "bench", model.CauseLost, "n1", nil, nil)
	f.finish(200, b2, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("answer bench"), Patch: patch("bench", 1, 12, 0),
		Usage: usage(5000, 800), Published: []model.File{{Path: "bench.txt", Digest: dg("bench.txt"), Size: 42}},
		Metrics: model.Metrics{DurationMS: 137000, CPUSeconds: 90, PeakMemoryMiB: 700}})
	f.check(200, "bench")
	ck2 := f.start(200, 201, "check.test.bench", model.CauseInitial, "n1",
		[]model.Input{{Task: "bench", Attempt: b2, Patch: dg("patch bench")}}, nil)
	f.finish(230, ck2, model.AttemptFinished{Outcome: model.OutcomeFailed, Exit: exit(1),
		Error:   &model.Failure{Code: model.FailExit, Message: "exit 1"},
		Check:   &model.CheckResult{Name: "test", Exit: 1, Log: dg("log bench")},
		Metrics: model.Metrics{DurationMS: 29000, CPUSeconds: 20, PeakMemoryMiB: 250}})

	// fix builds on bench (a from chain), passes its check and is applied.
	f.agent(205, "fix", "", "Fix the benchmark", 0, []model.TaskID{"bench"}, nil)
	fx := f.start(205, 207, "fix", model.CauseInitial, "n1", []model.Input{{Task: "bench", Attempt: b2, Patch: dg("patch bench")}}, nil)
	f.finish(300, fx, model.AttemptFinished{Outcome: model.OutcomeDone, Result: dg("answer fix"), Patch: patch("fix", 3, 40, 10),
		Usage: usage(7000, 900), Metrics: model.Metrics{DurationMS: 93000, CPUSeconds: 30, PeakMemoryMiB: 400}})
	f.check(300, "fix")
	ck3 := f.start(300, 301, "check.test.fix", model.CauseInitial, "n1",
		[]model.Input{{Task: "fix", Attempt: fx, Patch: dg("patch fix")}}, nil)
	f.finish(330, ck3, model.AttemptFinished{Outcome: model.OutcomeDone, Exit: exit(0),
		Check: &model.CheckResult{Name: "test", Exit: 0, Log: dg("log fix")}, Metrics: model.Metrics{DurationMS: 29000}})
	f.add(340, model.ActorLead, &model.IntegrationApplied{Tasks: []model.TaskID{"fix"}, Patch: dg("patch fix")})

	// docs reads bench's published files (a ref) and fails.
	f.agent(210, "docs", "", "Document the results", 0, nil, []model.TaskID{"bench"})
	d := f.start(210, 212, "docs", model.CauseInitial, "n2", nil, []model.Input{{Task: "bench", Attempt: b2, Patch: dg("patch bench")}})
	f.finish(260, d, model.AttemptFinished{Outcome: model.OutcomeFailed, Exit: exit(2),
		Error: &model.Failure{Code: model.FailExit, Message: "claude exited 2\nstack"}, Usage: usage(100, 10),
		Metrics: model.Metrics{DurationMS: 48000, CPUSeconds: 5, PeakMemoryMiB: 150}})

	// ask asks the Lead a question nobody has answered; an earlier one was.
	f.agent(400, "ask", "", "Pick a storage format", 0, nil, nil)
	f.start(400, 402, "ask", model.CauseInitial, "n1", nil, nil)
	f.add(450, model.ActorTask("ask"), &model.MessagePosted{ID: "m1", From: "ask", To: "lead", Recipients: []string{"lead"}, Kind: model.MsgQuestion, Body: "JSON or CBOR?"})
	f.add(460, model.ActorLead, &model.MessagePosted{ID: "m2", From: "lead", To: "ask", Recipients: []string{"ask"}, Kind: model.MsgAnswer, ReplyTo: "m1", Body: "JSON."})
	f.add(500, model.ActorTask("ask"), &model.MessagePosted{ID: "m3", From: "ask", To: "lead", Recipients: []string{"lead"}, Kind: model.MsgQuestion, Body: "Keep the old reader?\nIt is slow."})
	f.add(510, model.ActorTask("mgr"), &model.MessagePosted{ID: "m4", From: "mgr", To: "children", Recipients: []string{"c1", "c2"}, Kind: model.MsgNote, Body: "Use the new lexer."})

	run, err := model.Fold(f.evs)
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	return &api.RunView{Run: run, Version: 42,
		Live: map[model.AttemptID]api.Live{
			mgr: {Node: "n1", Stage: api.StageRunning, Waiting: true, Progress: api.Progress{Phase: "tool", LastAction: "swarm wait", CPUSeconds: 3, PeakMemoryMiB: 120, Usage: usage(2000, 100)}},
			c2:  {Node: "n2", Stage: api.StageRunning, Progress: api.Progress{Phase: "tool", LastAction: "Edit: grammar.go", CPUSeconds: 25, PeakMemoryMiB: 500, IdleSeconds: 4, Usage: usage(4000, 300)}},
		}}
}

var tNow = t0.Add(600 * time.Second)

func TestProjectRepresentative(t *testing.T) {
	p := Project(representative(t), tNow)

	var ids []string
	for _, a := range p.Agents {
		ids = append(ids, a.ID)
	}
	if want := []string{"mgr", "c1", "c2", "bench", "fix", "docs", "ask"}; !slices.Equal(ids, want) {
		t.Errorf("tree order %v, want %v", ids, want)
	}
	byID := map[string]Row{}
	for _, a := range p.Agents {
		byID[a.ID] = a
	}
	tests := []struct {
		id, state, attention string
		depth, attempts      int
	}{
		{"mgr", "running", "", 0, 1},
		{"c1", "done", "", 1, 1}, // a child's unapplied patch is its parent's business
		{"c2", "running", "", 1, 1},
		{"bench", "done", "", 0, 2}, // fix continues it and was applied
		{"fix", "done", "", 0, 1},
		{"docs", "failed", AttnFailed, 0, 1},
		{"ask", "running", AttnQuestion, 0, 1},
	}
	for _, tt := range tests {
		a := byID[tt.id]
		if a.State != tt.state || a.Attention != tt.attention || a.Depth != tt.depth || len(a.Attempts) != tt.attempts {
			t.Errorf("%s: state %s attention %q depth %d attempts %d; want %s %q %d %d",
				tt.id, a.State, a.Attention, a.Depth, len(a.Attempts), tt.state, tt.attention, tt.depth, tt.attempts)
		}
	}
	if b := byID["bench"]; !b.Attempts[0].Lost || b.Attempts[0].LostAt.IsZero() || b.Attempts[1].Cause != model.CauseLost ||
		b.Attempt != b.Attempts[1].ID || b.Node != "n1" || len(b.Files) != 1 {
		t.Errorf("bench attempts %+v, deciding %s on %s, files %v", b.Attempts, b.Attempt, b.Node, b.Files)
	}
	if c := byID["bench"].Checks; len(c) != 1 || c[0].State != "failed" || c[0].Log != string(dg("log bench")) || c[0].Attempt == "" {
		t.Errorf("bench checks %+v", c)
	}
	if !byID["fix"].Applied || !slices.Equal(byID["fix"].From, []string{"bench"}) || !slices.Equal(byID["docs"].Ref, []string{"bench"}) {
		t.Errorf("fix applied %v from %v, docs ref %v", byID["fix"].Applied, byID["fix"].From, byID["docs"].Ref)
	}
	if c2 := byID["c2"]; c2.Activity == nil || c2.Activity.Doing != "Edit: grammar.go" || c2.CPUSeconds != 25 || c2.Node != "n2" {
		t.Errorf("c2 live: %+v cpu %v node %s", c2.Activity, c2.CPUSeconds, c2.Node)
	}
	if !byID["mgr"].Attempts[0].Waiting {
		t.Error("mgr's attempt should be marked waiting")
	}

	var kinds []string
	for _, a := range p.Attention {
		kinds = append(kinds, a.Kind+":"+a.Agent)
	}
	if want := []string{"question:ask", "failed:docs"}; !slices.Equal(kinds, want) {
		t.Errorf("attention %v, want %v", kinds, want)
	}
	if p.Attention[0].Text != "Keep the old reader?" || p.Attention[1].Text != "claude exited 2" {
		t.Errorf("attention texts %q, %q", p.Attention[0].Text, p.Attention[1].Text)
	}
	if p.Attention[0].MessageID != "m3" {
		t.Errorf("expected the unanswered question m3, got %+v", p.Attention[0])
	}

	tt := p.Run.Totals
	if tt.Agents["running"] != 3 || tt.Agents["done"] != 3 || tt.Agents["failed"] != 1 {
		t.Errorf("agents by state %v", tt.Agents)
	}
	if tt.CPUSeconds != 3+40+25+12+90+20+30+5 || tt.PeakMemoryMiB != 700 {
		t.Errorf("cpu %v peak %v", tt.CPUSeconds, tt.PeakMemoryMiB)
	}
	if p.Run.Title != "Speed up the parser" || !p.Run.Dirty || p.Run.Head == "" || len(p.Messages) != 4 || p.Version != 42 {
		t.Errorf("head %+v, %d messages, version %d", p.Run, len(p.Messages), p.Version)
	}

	c := CardOf(api.RunSummary{ID: runID, Goal: p.Run.Title, Status: model.StatusOpen, Agents: len(p.Agents),
		Tasks: map[model.TaskState]int{model.StateRunning: 3}, AgentStates: map[model.TaskState]int{model.StateRunning: 3},
		Attention: len(p.Attention), AttentionKind: p.Attention[0].Kind, Waiting: 2})
	if !c.Active || c.Executing != 1 || c.AgentCount != 7 || c.Attention != 2 || c.AttentionKind != AttnQuestion || c.Title != "Speed up the parser" || c.Agents["running"] != 3 {
		t.Errorf("card %+v", c)
	}
}

func TestProjectGolden(t *testing.T) {
	got, err := json.MarshalIndent(Project(representative(t), tNow), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "page.golden.json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/ui -run Golden -update to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("payload differs from %s; if the change is intended, rerun with -update and review the diff", path)
	}
}

func TestAttentionRules(t *testing.T) {
	v := representative(t)

	// In a closed run only a fault is worth a human's attention.
	closed := *v
	run := *v.Run
	run.Status = model.StatusClosed
	closed.Run = &run
	closed.Fault = "reconciler disagrees with the fold\ndetails"
	p := Project(&closed, tNow)
	if len(p.Attention) != 1 || p.Attention[0].Kind != AttnFault || p.Attention[0].Text != "reconciler disagrees with the fold" {
		t.Fatalf("closed run attention %+v", p.Attention)
	}
	card := CardOf(api.RunSummary{Status: model.StatusClosed, Fault: p.Run.Fault,
		Attention: len(p.Attention), AttentionKind: p.Attention[0].Kind})
	if card.Active || card.Activity != "closed" || card.Attention != 1 || card.AttentionKind != AttnFault {
		t.Errorf("closed card %+v", card)
	}

	// edit copies the run so its tasks can be changed, and projects it.
	edit := func(change func(map[model.TaskID]*model.Task)) []string {
		cp := *v
		run := *v.Run
		run.Tasks = map[model.TaskID]*model.Task{}
		for id, t := range v.Run.Tasks {
			c := *t
			run.Tasks[id] = &c
		}
		change(run.Tasks)
		cp.Run = &run
		var kinds []string
		for _, a := range Project(&cp, tNow).Attention {
			kinds = append(kinds, a.Kind+":"+a.Agent)
			if a.Kind == AttnCheck && a.Check != "test" {
				t.Errorf("expected failing check test, got %+v", a)
			}
		}
		return kinds
	}
	emptyPatch := func(task *model.Task) {
		task.Attempts = slices.Clone(task.Attempts)
		i := len(task.Attempts) - 1
		a := *task.Attempts[i]
		fin := *a.Result
		fin.Patch = &model.Patch{Digest: dg("empty")}
		a.Result = &fin
		task.Attempts[i], task.Winner = &a, "" // let the copy decide
	}
	tests := []struct {
		name   string
		change func(map[model.TaskID]*model.Task)
		want   []string
	}{
		{"as it is", func(map[model.TaskID]*model.Task) {}, []string{"question:ask", "failed:docs"}},
		{
			"read-only review leaves the author's patch visible", func(ts map[model.TaskID]*model.Task) {
				ts["fix"].Applied = false
				ts["ask"].Spec.From = []model.TaskID{"fix"}
				ts["ask"].Spec.ReadOnly = true
			},
			[]string{"question:ask", "failed:docs", "unapplied:fix"},
		},
		{
			"finished read-only review leaves the author's patch visible", func(ts map[model.TaskID]*model.Task) {
				ts["fix"].Applied = false
				ts["ask"].Spec.From = []model.TaskID{"fix"}
				ts["ask"].Spec.ReadOnly = true
				ts["ask"].State = model.StateDone
			},
			[]string{"failed:docs", "unapplied:fix"},
		},
		{
			"reverting to the base leaves the original patch visible", func(ts map[model.TaskID]*model.Task) {
				ts["fix"].Applied = false
				emptyPatch(ts["fix"])
			},
			[]string{"question:ask", "failed:docs", "check:bench"},
		},
		{
			// fix carries bench, so bench is listed through fix only.
			"a patch nobody applied", func(ts map[model.TaskID]*model.Task) { ts["fix"].Applied = false },
			[]string{"question:ask", "failed:docs", "unapplied:fix"},
		},
		{
			// Without fix, bench stands for itself: its check failed and its
			// patch is not applied.
			"not carried", func(ts map[model.TaskID]*model.Task) { ts["fix"].Spec.From = nil },
			[]string{"question:ask", "failed:docs", "check:bench"},
		},
		{
			// The server records what an applied agent carried as applied.
			"applied through another", func(ts map[model.TaskID]*model.Task) {
				ts["fix"].Spec.From, ts["bench"].Applied = nil, true
			},
			[]string{"question:ask", "failed:docs"},
		},
		{
			"changed nothing", func(ts map[model.TaskID]*model.Task) {
				ts["fix"].Spec.From = nil
				emptyPatch(ts["bench"])
			},
			[]string{"question:ask", "failed:docs"},
		},
		{
			// A retried agent is pending again; a finished one no longer
			// waits for its answer.
			"retried, and the asker finished", func(ts map[model.TaskID]*model.Task) {
				ts["docs"].State = model.StatePending
				ts["ask"].State = model.StateDone
			},
			nil,
		},
		{
			"ready gate surfaces even when a downstream task depends on it", func(ts map[model.TaskID]*model.Task) {
				ts["docs"].State = model.StateBlocked
				ts["docs"].Attempts = nil
				ts["docs"].Spec.Hold = true
				ts["docs"].BlockedOn = nil
				ts["ask"].Spec.From = []model.TaskID{"docs"}
			},
			[]string{"question:ask", "gate:docs"},
		},
		{
			"accepted failure suppresses AttnFailed", func(ts map[model.TaskID]*model.Task) {
				ts["docs"].Accepted = &model.Mark{By: model.ActorLead, Reason: "complete enough"}
			},
			[]string{"question:ask"},
		},
		{
			"demoted from input is not hidden as carried", func(ts map[model.TaskID]*model.Task) {
				ts["fix"].Applied = false
				ts["fix"].Attempts = slices.Clone(ts["fix"].Attempts)
				last := *ts["fix"].Attempts[len(ts["fix"].Attempts)-1]
				last.Demoted = []model.TaskID{"bench"}
				ts["fix"].Attempts[len(ts["fix"].Attempts)-1] = &last
				ts["fix"].Winner = ""
			},
			[]string{"question:ask", "failed:docs", "check:bench", "unapplied:fix"},
		},
	}
	for _, tt := range tests {
		if got := edit(tt.change); !slices.Equal(got, tt.want) {
			t.Errorf("%s: attention %v, want %v", tt.name, got, tt.want)
		}
	}
	// With the same failure on an advisory check the patch remains reviewable.
	v.Run.Spec.Checks[0].Required = false
	got := edit(func(ts map[model.TaskID]*model.Task) { ts["fix"].Spec.From = nil })
	if !slices.Equal(got, []string{"question:ask", "failed:docs", "unapplied:bench"}) {
		t.Errorf("advisory failure: attention %v", got)
	}
}

// An agent with no attempt yet still gets a list: the page iterates it.
func TestNoAttemptsIsAList(t *testing.T) {
	v := representative(t)
	run := *v.Run
	tasks := map[model.TaskID]*model.Task{}
	for id, t := range v.Run.Tasks {
		cp := *t
		tasks[id] = &cp
	}
	tasks["docs"].Attempts = nil
	run.Tasks = tasks
	v.Run = &run
	for _, r := range Project(v, tNow).Agents {
		if r.ID != "docs" {
			continue
		}
		b, _ := json.Marshal(r)
		if !bytes.Contains(b, []byte(`"attempts":[]`)) {
			t.Errorf("docs encodes as %s", b)
		}
	}
}

func TestTreeOrder(t *testing.T) {
	row := func(id, parent string) client.Agent {
		return client.Agent{ID: id, Parent: parent}
	}
	got := treeOrder([]client.Agent{row("a", ""), row("b", ""), row("a1", "a"), row("b1", "b"), row("a2", "a"), row("a11", "a1"), row("x", "gone")})
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	if want := []string{"a", "a1", "a11", "a2", "b", "b1", "x"}; !slices.Equal(ids, want) {
		t.Errorf("order %v, want %v", ids, want)
	}
}
