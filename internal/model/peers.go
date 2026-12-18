package model

// EligiblePeers returns same-wave sibling agents of self in declaration order.
// Eligibility is strictly symmetric: both tasks must be non-isolated agent
// tasks sharing exact (Parent, By, Track, Stage). When activeOnly is true,
// blocked/held and terminal tasks are omitted.
func (r *Run) EligiblePeers(self TaskID, activeOnly bool) []*Task {
	me := r.Tasks[self]
	if me == nil || me.Spec.Kind != KindAgent || me.Spec.Isolated {
		return nil
	}
	var out []*Task
	for _, id := range r.Order {
		if id == self {
			continue
		}
		t := r.Tasks[id]
		if t.Spec.Kind != KindAgent || t.Spec.Isolated {
			continue
		}
		if t.Spec.Parent != me.Spec.Parent ||
			t.By != me.By ||
			t.Spec.Track != me.Spec.Track ||
			t.Spec.Stage != me.Spec.Stage {
			continue
		}
		if activeOnly && (t.State.Terminal() || t.State == StateBlocked) {
			continue
		}
		out = append(out, t)
	}
	return out
}
