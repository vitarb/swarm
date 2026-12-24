package model

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestForkAtEveryRevision(t *testing.T) {
	board := newScript(t).create()
	board.do(ActorMember("main"), &MemberJoined{ID: "main", ClientID: "c1", Status: MemberActive, Primary: true})
	board.do(ActorLead, &MessagePosted{ID: "warn", From: AddrLead, To: AddrBoard, Kind: MsgWarning, Body: "verify"})
	board.do(ActorMember("main"), &MemberJoined{ID: "main", ClientID: "c1", Status: MemberPlanning, Focus: "test"})
	board.do(ActorLead, &MessagePosted{ID: "clear", From: AddrLead, To: AddrBoard, Kind: MsgRetraction, Supersedes: "warn"})

	for name, events := range map[string][]Event{"workflow": replayScenario(t).events, "board": board.events} {
		t.Run(name, func(t *testing.T) {
			r := new(Run)
			for i, ev := range events {
				if err := r.Apply(ev); err != nil {
					t.Fatal(err)
				}
				prefix := runJSON(t, r)
				var restored Run
				if err := json.Unmarshal(prefix, &restored); err != nil {
					t.Fatal(err)
				}
				fork := r.Fork()
				if !bytes.Equal(prefix, runJSON(t, fork)) {
					t.Fatalf("fork changed state at seq %d", ev.Seq)
				}
				for _, next := range events[i+1:] {
					if err := fork.Apply(next); err != nil {
						t.Fatalf("fork at seq %d applying %d: %v", ev.Seq, next.Seq, err)
					}
					if err := restored.Apply(next); err != nil {
						t.Fatal(err)
					}
				}
				checkInvariants(t, fork)
				if !bytes.Equal(runJSON(t, fork), runJSON(t, &restored)) {
					t.Fatalf("fork at seq %d differs from restored run", ev.Seq)
				}
				if !bytes.Equal(prefix, runJSON(t, r)) {
					t.Fatalf("fork modified source at seq %d", ev.Seq)
				}
			}
		})
	}
}

// Appending different events to each branch must not let one branch reuse
// the other's spare capacity in its event-derived lists.
func TestForkDivergingAppends(t *testing.T) {
	s := newScript(t).create()
	post := func(id string) {
		s.do(ActorLead, &MessagePosted{ID: id, From: AddrLead, To: AddrBoard, Kind: MsgWarning, Body: id})
	}
	post("one")
	post("two")
	post("three")
	fork := s.run.Fork()
	post("original")
	ev := s.events[len(s.events)-1]
	ev.Body = &MessagePosted{ID: "branch", From: AddrLead, To: AddrBoard, Kind: MsgWarning, Body: "branch"}
	if err := fork.Apply(ev); err != nil {
		t.Fatal(err)
	}
	if s.run.Messages[3].ID != "original" || fork.Messages[3].ID != "branch" {
		t.Fatal("appending to fork overwrote original messages")
	}
	if _, ok := s.run.BoardChangeSeq["branch"]; ok {
		t.Fatal("appending to fork modified original board")
	}
}
