package server

import (
	"slices"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

func TestMustStop(t *testing.T) {
	tests := []struct {
		name  string
		build func(b *rb) model.AttemptID
		stop  bool
	}{
		{"running, nothing happened", func(b *rb) model.AttemptID { b.agent("a").running("a", "n1"); return "r1-1" }, false},
		{"task cancelled", func(b *rb) model.AttemptID { b.agent("a").running("a", "n1").cancel("a"); return "r1-1" }, true},
		{"run closed", func(b *rb) model.AttemptID { b.agent("a").running("a", "n1").close(); return "r1-1" }, true},
		{"another attempt won", func(b *rb) model.AttemptID {
			b.agent("a").running("a", "n1").lose("r1-1").attempt("a", model.CauseLost).place("r1-2", "n2").
				start("r1-2").finish("r1-1", model.OutcomeDone)
			return "r1-2"
		}, true},
		{"lost, still running, nobody won", func(b *rb) model.AttemptID {
			b.agent("a").running("a", "n1").lose("r1-1").attempt("a", model.CauseLost)
			return "r1-1"
		}, false},
		{"another task done", func(b *rb) model.AttemptID {
			b.agent("a").done("a").agent("b").running("b", "n1")
			return "r1-2"
		}, false},
	}
	for _, tt := range tests {
		b := newRB(t, testSpec())
		a := tt.build(b)
		if got := MustStop(b.run, b.run.Attempt(a)); got != tt.stop {
			t.Errorf("%s: MustStop = %v, want %v", tt.name, got, tt.stop)
		}
	}
}

func TestInboxDeliveryAcrossRestartAndRetry(t *testing.T) {
	h := newHarness(t)
	n := h.node("n1", nodeInfo(1, 4, 8192, 4))
	run := h.run(testSpec())
	h.declare(run, Caller{}, agentReq("a"), agentReq("b"))
	var a, b model.AttemptID
	for _, asg := range n.poll().Assignments {
		if asg.Task.ID == "a" {
			a = asg.Attempt
		} else {
			b = asg.Attempt
		}
		n.start(asg.Attempt)
	}
	post := func(to, body string) api.MessageResponse {
		t.Helper()
		m, err := h.e.Post(run, Caller{}, api.MessageRequest{To: to, Kind: model.MsgNote, Body: body, NotifyActive: to == model.AddrBoard})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := post("a", "first")
	both := post(model.AddrChildren, "both")
	other := post("b", "other")
	board := post(model.AddrBoard, "shared")
	check := func(wantA, wantB []string) {
		t.Helper()
		got := map[model.AttemptID][]string{}
		for _, d := range n.poll().Deliveries {
			for _, m := range d.Messages {
				got[d.Attempt] = append(got[d.Attempt], m.ID)
			}
		}
		if !slices.Equal(got[a], wantA) || !slices.Equal(got[b], wantB) {
			t.Fatalf("deliveries %v, want %s=%v and %s=%v", got, a, wantA, b, wantB)
		}
	}
	check([]string{first.ID, both.ID, board.ID}, []string{both.ID, other.ID, board.ID})
	ack := func(id model.AttemptID, seq uint64) {
		r := n.held[id]
		r.Inbox = seq
		n.held[id] = r
	}
	ack(a, first.Seq)
	ack(b, board.Seq)
	h.restart()
	n.register()
	last := post("a", "last")
	check([]string{both.ID, board.ID, last.ID}, nil)
	ack(a, last.Seq)
	check(nil, nil)

	// Direct notes follow the task. The board notice targeted only the
	// original attempt, even when the retry starts with an empty inbox.
	n.finish(a, model.AttemptFinished{Outcome: model.OutcomeFailed})
	if _, err := h.e.Retry(run, Caller{}, "a", api.RetryRequest{}); err != nil {
		t.Fatal(err)
	}
	ids := n.assigned()
	if len(ids) != 1 {
		t.Fatalf("retry assignments %v, want one", ids)
	}
	a = ids[0]
	n.start(a)
	check([]string{first.ID, both.ID, last.ID}, nil)
}

func TestAssignmentPinsInputs(t *testing.T) {
	b := newRB(t, testSpec())
	b.agent("a").done("a").agent("r").running("r", "n1")
	b.do(&model.AttemptFinished{Attempt: "r1-2", Outcome: model.OutcomeDone, Patch: donePatch("r"),
		Published: []model.File{{Path: "notes.md", Digest: dg("notes"), Size: 5}}})
	s := agentSpec("b", "a")
	s.Ref = []model.TaskID{"r"}
	b.declare(s).attempt("b", model.CauseInitial).place("r1-3", "n1")
	asg := assignment(b.run, b.run.Attempt("r1-3"))
	if asg.Run != "r1" || asg.Attempt != "r1-3" || asg.N != 1 || asg.Epoch != 1 || asg.Task.ID != "b" {
		t.Errorf("assignment header %+v", asg)
	}
	if len(asg.From) != 1 || asg.From[0].Attempt != "r1-1" || asg.From[0].Tree != donePatch("r1-1").Tree {
		t.Errorf("from = %+v", asg.From)
	}
	if len(asg.Inputs) != 2 || asg.Inputs[0].Task != "a" || asg.Inputs[0].Files[0].Path != PromptFile ||
		asg.Inputs[1].Task != "r" || len(asg.Inputs[1].Files) != 2 ||
		asg.Inputs[1].Files[0].Path != PromptFile || asg.Inputs[1].Files[1].Path != "notes.md" {
		t.Errorf("inputs = %+v", asg.Inputs)
	}
}

func TestInputFiles(t *testing.T) {
	answer, patch, notes, other := dg("answer"), dg("patch"), dg("notes"), dg("other")
	paths := func(fs []model.File) (out []string) {
		for _, f := range fs {
			out = append(out, f.Path+"="+string(f.Digest))
		}
		return out
	}
	tests := []struct {
		name string
		r    *model.AttemptFinished
		want []string
	}{
		{"not finished", nil, nil},
		{"nothing to hand over", &model.AttemptFinished{}, nil},
		{"answer only", &model.AttemptFinished{Result: answer}, []string{"result.md=" + string(answer)}},
		{"answer and patch first", &model.AttemptFinished{
			Result:    answer,
			Patch:     &model.Patch{Digest: patch, Bytes: 42},
			Published: []model.File{{Path: "notes.md", Digest: notes}},
		}, []string{"result.md=" + string(answer), "diff.patch=" + string(patch), "notes.md=" + string(notes)}},
		{"empty patch omitted", &model.AttemptFinished{
			Result: answer,
			Patch:  &model.Patch{Digest: patch, Bytes: 0},
		}, []string{"result.md=" + string(answer)}},
		{"a published result.md gives way to the answer", &model.AttemptFinished{Result: answer,
			Published: []model.File{{Path: "result.md", Digest: other}}}, []string{"result.md=" + string(answer)}},
		{"a published diff.patch gives way to the patch", &model.AttemptFinished{
			Patch:     &model.Patch{Digest: patch, Bytes: 12},
			Published: []model.File{{Path: "diff.patch", Digest: other}}}, []string{"diff.patch=" + string(patch)}},
		{"a published result.md stands without an answer", &model.AttemptFinished{
			Published: []model.File{{Path: "result.md", Digest: other}}}, []string{"result.md=" + string(other)}},
	}
	for _, tt := range tests {
		if got := paths(inputFiles(tt.r)); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}

	// Revision-pinned prompt.md mounts alongside result/patch and reserves
	// both exact matches and descendant paths against published collisions.
	promptDig := dg("task prompt")
	gotWithPrompt := paths(inputFilesWithSpec(
		model.TaskSpec{Prompt: promptDig},
		&model.AttemptFinished{
			Result: answer,
			Patch:  &model.Patch{Digest: patch, Bytes: 12},
			Published: []model.File{
				{Path: "prompt.md", Digest: other},
				{Path: "prompt.md/nested.txt", Digest: other},
				{Path: "diff.patch/nested.txt", Digest: other},
				{Path: "notes.md", Digest: notes},
			},
		},
	))
	wantWithPrompt := []string{
		"result.md=" + string(answer),
		"diff.patch=" + string(patch),
		"prompt.md=" + string(promptDig),
		"notes.md=" + string(notes),
	}
	if !slices.Equal(gotWithPrompt, wantWithPrompt) {
		t.Errorf("inputFilesWithSpec = %v, want %v", gotWithPrompt, wantWithPrompt)
	}
}

func TestAssignmentAutoChecksEligibility(t *testing.T) {
	checks := []model.CheckSpec{
		{Name: "unit", Command: "go test ./...", Required: true},
		{Name: "lint", Command: "golangci-lint run", Required: false},
	}
	baseRun := func(scratch bool) *model.Run {
		r := &model.Run{
			ID: "r1",
			Spec: model.RunSpec{
				Workspace: model.Workspace{Scratch: scratch},
				Checks:    checks,
			},
			Tasks: map[model.TaskID]*model.Task{},
		}
		return r
	}
	makeAtt := func(r *model.Run, id model.TaskID, spec model.TaskSpec) *model.Attempt {
		spec.ID = id
		att := &model.Attempt{ID: model.AttemptID("r1-" + string(id)), Task: id, N: 1, SpecRev: 1}
		r.Tasks[id] = &model.Task{Spec: spec, SpecRev: 1, Attempts: []*model.Attempt{att}}
		return att
	}

	r := baseRun(false)
	// Eligible writable agent gets both required and optional checks.
	aElig := makeAtt(r, "accept", model.TaskSpec{Kind: model.KindAgent, Stage: "accept"})
	got := assignment(r, aElig)
	if len(got.AutoChecks) != 2 || got.AutoChecks[0].Name != "unit" || !got.AutoChecks[0].Required || got.AutoChecks[1].Name != "lint" || got.AutoChecks[1].Required {
		t.Fatalf("eligible agent AutoChecks = %+v, want [unit(req), lint(opt)]", got.AutoChecks)
	}
	// ReadOnly, SkipChecks, and KindCheck must NOT receive AutoChecks.
	for _, tc := range []struct {
		id   model.TaskID
		spec model.TaskSpec
	}{
		{"ro", model.TaskSpec{Kind: model.KindAgent, ReadOnly: true}},
		{"builder", model.TaskSpec{Kind: model.KindAgent, SkipChecks: true}},
		{"chk", model.TaskSpec{Kind: model.KindCheck, Check: "unit"}},
	} {
		att := makeAtt(r, tc.id, tc.spec)
		if ac := assignment(r, att).AutoChecks; len(ac) != 0 {
			t.Errorf("%s unexpectedly got AutoChecks = %+v", tc.id, ac)
		}
	}
	// Scratch runs must NOT receive AutoChecks.
	rs := baseRun(true)
	aScratch := makeAtt(rs, "accept", model.TaskSpec{Kind: model.KindAgent})
	if ac := assignment(rs, aScratch).AutoChecks; len(ac) != 0 {
		t.Errorf("scratch run unexpectedly got AutoChecks = %+v", ac)
	}
}
