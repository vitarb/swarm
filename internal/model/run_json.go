package model

import "encoding/json"

// UnmarshalJSON decodes a run and rebuilds its lookup indexes, so a run read
// back from the API answers queries and accepts further events.
func (r *Run) UnmarshalJSON(data []byte) error {
	type plain Run // drops the method, avoiding recursion
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*r = Run(p)
	r.reindex()
	return nil
}

func (r *Run) reindex() {
	r.attempts = map[AttemptID]*Attempt{}
	r.messages = make(map[string]int, len(r.Messages))
	r.checks = nil
	r.questions = nil
	r.answered = nil
	r.hasBoard = false
	r.boardState = nil
	if r.Members == nil {
		r.Members = map[string]*Member{}
	}
	for _, id := range r.Order {
		if t := r.Tasks[id]; t != nil {
			r.indexCheck(t)
		}
	}
	for _, t := range r.Tasks {
		for _, a := range t.Attempts {
			if a != nil {
				r.attempts[a.ID] = a
			}
		}
	}
	for i := range r.Messages {
		r.indexMessage(i)
	}
	// Seed the previous standings before a new event changes them.
	r.trackBoardChanges(r.Seq)
}
