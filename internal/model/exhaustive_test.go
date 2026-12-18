package model

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
)

// A new event type, task state or outcome must come with its tests; these
// fail until it does.

func TestEveryEventTypeIsCovered(t *testing.T) {
	table := transitions()
	if len(table) != len(AllEventTypes) {
		t.Errorf("transition table has %d event types, AllEventTypes has %d", len(table), len(AllEventTypes))
	}
	for _, typ := range AllEventTypes {
		body, err := NewBody(typ)
		if err != nil || body.EventType() != typ {
			t.Errorf("%s: NewBody gives %T, %v", typ, body, err)
			continue
		}
		var legal, rejected int
		for _, c := range table[typ] {
			if c.err == nil {
				legal++
			} else {
				rejected++
			}
		}
		if legal == 0 || rejected == 0 {
			t.Errorf("%s: %d legal and %d rejected transition cases; need both", typ, legal, rejected)
			continue
		}
		e := Event{Seq: 7, Time: t0, Actor: ActorLead, Key: "k7", Body: firstLegal(t, table[typ]).body}
		first, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		var back Event
		if err := json.Unmarshal(first, &back); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if second, _ := json.Marshal(back); !bytes.Equal(first, second) || back.Type() != typ {
			t.Errorf("%s: JSON round trip changed the event:\n%s\n%s", typ, first, second)
		}
	}
	if _, err := NewBody("task.exploded"); err == nil {
		t.Error("NewBody accepts an unknown type")
	}
}

// statesSeen folds events one at a time and collects every task state seen
// along the way.
func statesSeen(t *testing.T, events []Event, seen map[TaskState]bool) {
	t.Helper()
	r := new(Run)
	for _, e := range events {
		if err := r.Apply(e); err != nil {
			t.Fatal(err)
		}
		for _, tk := range r.Tasks {
			seen[tk.State] = true
		}
	}
}

func TestEveryTaskStateIsReached(t *testing.T) {
	seen := map[TaskState]bool{}
	statesSeen(t, replayScenario(t).events, seen)
	table := transitions()
	for _, typ := range AllEventTypes {
		for _, c := range table[typ] {
			if c.err == nil {
				s, _, _, _ := runTransition(t, c)
				statesSeen(t, s.events, seen)
			}
		}
	}
	for _, st := range AllTaskStates {
		if !seen[st] {
			t.Errorf("no scenario reaches task state %s", st)
		}
	}
	for st := range seen {
		if !slices.Contains(AllTaskStates, st) {
			t.Errorf("fold produced state %q, which AllTaskStates lacks", st)
		}
	}
}

func TestEveryOutcomeMapsToAState(t *testing.T) {
	seen := map[TaskState]Outcome{}
	for _, o := range AllOutcomes {
		st := outcomeState(o)
		if !slices.Contains(AllTaskStates, st) || !st.Terminal() {
			t.Errorf("outcome %s maps to %q, not a terminal task state", o, st)
		}
		if prev, dup := seen[st]; dup {
			t.Errorf("outcomes %s and %s both map to %s", prev, o, st)
		}
		seen[st] = o

		s := newScript(t)
		withA(s)
		s.runTask("a", "a1", o)
		if got := s.state("a"); got != st {
			t.Errorf("task finished %s is %s, want %s", o, got, st)
		}
	}
}
