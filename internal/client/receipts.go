package client

import (
	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Receipt describes one finished attempt at its exact position in the run
// log. Winner is the scheduler's decision at that event. Required checks
// can still be pending, and delivery never grants permission to apply.
type Receipt struct {
	Seq     uint64         `json:"seq"`
	Run     model.RunID    `json:"run"`
	Task    model.TaskID   `json:"task"`
	Kind    model.TaskKind `json:"kind"`
	Winner  bool           `json:"winner"`
	Attempt Attempt        `json:"attempt"`
}

// ReceiptStream consumes the complete, ordered log of one run. Replaying the
// prefix pins spec revisions and retry history without any status lookups.
type ReceiptStream struct {
	run model.Run
}

func (s *ReceiptStream) Apply(ev model.Event) (*Receipt, error) {
	if err := s.run.Apply(ev); err != nil {
		return nil, err
	}
	end, ok := ev.Body.(*model.AttemptFinished)
	if !ok {
		return nil, nil
	}
	a := s.run.Attempt(end.Attempt)
	t := s.run.Task(a.Task)
	v := api.RunView{Run: &s.run}
	return &Receipt{
		Seq: ev.Seq, Run: s.run.ID, Task: a.Task, Kind: t.Spec.Kind,
		Winner: t.Winner == a.ID, Attempt: attempts(&v, t, ev.Time)[a.N-1],
	}, nil
}
