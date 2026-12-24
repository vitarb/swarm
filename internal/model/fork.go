package model

import (
	"maps"
	"slices"
)

// Fork copies a fold for independent Apply calls. Event payloads (including
// specs, results and prior revisions) remain immutable; our append-only lists
// may share their prefixes but must not share spare capacity with the writer.
func (r *Run) Fork() *Run {
	f := *r
	f.MemberOrder = slices.Clip(r.MemberOrder)
	f.PeerUpdates = slices.Clip(r.PeerUpdates)
	f.Members = make(map[string]*Member, len(r.Members))
	for k, member := range r.Members {
		f.Members[k] = new(*member)
	}
	f.Order = slices.Clip(r.Order)
	f.Messages = slices.Clip(r.Messages)
	f.Applied = slices.Clip(r.Applied)
	f.Tasks = make(map[TaskID]*Task, len(r.Tasks))
	for id, t := range r.Tasks {
		task := *t
		task.Children = slices.Clip(t.Children)
		task.AppliedIn = slices.Clip(t.AppliedIn)
		task.PriorSpecs = slices.Clip(t.PriorSpecs)
		if len(t.Attempts) != 0 {
			task.Attempts = make([]*Attempt, len(t.Attempts))
			for i, a := range t.Attempts {
				task.Attempts[i] = new(*a)
			}
		}
		f.Tasks[id] = &task
	}
	f.BoardChangeSeq = maps.Clone(r.BoardChangeSeq)
	f.reindex()
	return &f
}
