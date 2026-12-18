package client

import (
	"fmt"
	"strings"
	"testing"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
	"github.com/vitarb/swarm/internal/server"
)

func TestSharedQuestionHandoff(t *testing.T) {
	e := newEnv(t, map[string]string{"file": "base\n"})
	e.startNode("n1")
	main := openWorktree(e, e.repo, "primary-instance")
	peer := openWorktree(e, e.repo, "other-instance")
	ag, err := main.Spawn(e.ctx, SpawnRequest{ID: "worker", Task: "FAKE_SLEEP:60", Harness: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.JoinRun(e.ctx, JoinRunRequest{Run: ag.Run, Name: "other"}); err != nil {
		t.Fatal(err)
	}
	e.until(main, ag.ID, "running", func(a Agent) bool { return a.State == "running" })
	rid := model.RunID(ag.Run)
	v, err := e.api.Run(e.ctx, rid, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	worker := server.Caller{Attempt: v.Run.Tasks["worker"].Current().ID}
	q, err := e.srv.Engine().Post(rid, worker, api.MessageRequest{
		To: "lead:other", Kind: model.MsgQuestion, Body: "Which units?",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Move the primary's message cursor past the question before the handoff.
	if _, err := e.srv.Engine().Post(rid, worker, api.MessageRequest{
		To: model.AddrLead, Kind: model.MsgNote, Body: "Still working",
	}); err != nil {
		t.Fatal(err)
	}
	wait := func(kind string) {
		t.Helper()
		res, err := main.Wait(e.ctx, WaitRequest{TimeoutSeconds: 3})
		if err != nil || len(res.Messages) != 1 || res.Messages[0].Kind != kind {
			t.Fatalf("primary wait, want %s, got %+v (%v)", kind, res, err)
		}
		if msg := res.Messages[0]; msg.Kind == "question" && msg.To != v.Run.PrimaryAddr() {
			t.Errorf("inherited question still addressed to %s in wait, want %s", msg.To, v.Run.PrimaryAddr())
		}
	}
	wait("note")
	status := func(s *Session, open, unread int) {
		t.Helper()
		st, err := s.Status(e.ctx, StatusRequest{})
		if err != nil || len(st.Agents) != 1 {
			t.Fatalf("status %+v (%v)", st, err)
		}
		qs := st.Agents[0].Questions
		if len(qs) != open || len(st.UnreadMessages) != unread || open > 0 && qs[0].ID != q.ID {
			t.Errorf("want %d questions and %d unread, got %+v, %+v", open, unread, qs, st.UnreadMessages)
		}
		if len(qs) == 1 && len(st.UnreadMessages) == 1 && st.UnreadMessages[0].To != qs[0].To {
			t.Errorf("unread question addressed to %s, open question to %s", st.UnreadMessages[0].To, qs[0].To)
		}
	}
	status(main, 0, 0)
	status(peer, 1, 1)
	v, err = e.api.Run(e.ctx, rid, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if qs := Project(v, t0)[0].Questions; len(qs) != 1 || qs[0].ID != q.ID || qs[0].To != "lead:other" {
		t.Errorf("dashboard lost named question: %+v", qs)
	}
	if _, err := peer.JoinRun(e.ctx, JoinRunRequest{Leave: true}); err != nil {
		t.Fatal(err)
	}
	status(main, 1, 1)
	wait("question")
	status(main, 1, 0)
	if _, err := main.Message(e.ctx, MessageRequest{To: ag.ID, ReplyTo: q.ID, Text: "Use milliseconds."}); err != nil {
		t.Fatal(err)
	}
	status(main, 0, 0)
}

func TestEditedGateHints(t *testing.T) {
	e := newEnv(t, map[string]string{"file": "base\n"})
	main := openWorktree(e, e.repo, "primary-instance")
	peer := openWorktree(e, e.repo, "other-instance")
	gate, err := main.Spawn(e.ctx, SpawnRequest{ID: "work", Task: "original", Harness: "fake", Hold: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.JoinRun(e.ctx, JoinRunRequest{Run: gate.Run, Name: "planner"}); err != nil {
		t.Fatal(err)
	}
	id := gate.Run + "/" + gate.ID
	edit, err := peer.Update(e.ctx, UpdateRequest{ID: id, PromptAppend: "revised"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := e.api.Run(e.ctx, model.RunID(gate.Run), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	release := false
	_, refused := main.Update(e.ctx, UpdateRequest{ID: id, Hold: &release})
	if refused == nil {
		t.Fatal("released a peer edit without inspecting its revision")
	}
	rev := edit.SpecRev
	inspect := fmt.Sprintf(`inspect_agent(id: %q, view: "prompt")`, id)
	update := fmt.Sprintf(`update_agent(id: %q, hold: false, expected_rev: %d)`, id, rev)
	for _, tc := range []struct {
		text, inspect, release string
	}{
		{Project(v, t0)[0].Why, "swarm inspect " + id + " prompt", fmt.Sprintf("swarm update %s --release --expected-rev %d", id, rev)},
		{edit.Why, inspect, update},
		{refused.Error(), inspect, update},
	} {
		for _, want := range []string{"lead:planner", tc.inspect, tc.release} {
			if !strings.Contains(tc.text, want) {
				t.Errorf("missing %q from %q", want, tc.text)
			}
		}
	}
	if prompt, err := main.Inspect(e.ctx, InspectRequest{ID: id, View: ViewPrompt}); err != nil || !strings.Contains(prompt.Text, "revised") {
		t.Fatalf("inspect: %+v (%v)", prompt, err)
	}
	if _, err := main.Update(e.ctx, UpdateRequest{ID: id, Hold: &release, ExpectedRev: gate.SpecRev}); err == nil {
		t.Fatal("released using pre-edit revision")
	}
	if ag, err := main.Update(e.ctx, UpdateRequest{ID: id, Hold: &release, ExpectedRev: rev}); err != nil || ag.Hold {
		t.Fatalf("release: %+v (%v)", ag, err)
	}
}
