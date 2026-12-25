package model

import "slices"

func (r *Run) checkDeclare(b *TaskDeclared) error {
	if err := r.checkOpen(); err != nil {
		return err
	}
	s := &b.Spec
	if b.DefaultReason != "" && !r.canFreezeHarness(s) {
		return invalid("task %s cannot select the run default", s.ID)
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if r.Tasks[s.ID] != nil {
		return errf(ErrDuplicate, "task %s", s.ID)
	}
	if s.Role != "" {
		if _, ok := r.Spec.Roles[s.Role]; !ok {
			return invalid("task %s: unknown role %q", s.ID, s.Role)
		}
	}
	if s.ChildRole != "" {
		if _, ok := r.Spec.Roles[s.ChildRole]; !ok {
			return invalid("task %s: unknown child_role %q", s.ID, s.ChildRole)
		}
	}
	// Dependencies must already exist, which is what keeps initial declaration acyclic.
	for _, d := range s.deps() {
		if r.Tasks[d] == nil {
			return errf(ErrUnknown, "task %s: from/ref task %s", s.ID, d)
		}
	}
	for _, d := range s.From {
		dt := r.Tasks[d]
		if dt.Spec.ReadOnly {
			return invalid("task %s: %s is read-only and produces no code patch; use ref to read its report and published files", s.ID, d)
		}
		if dt.Spec.Kind == KindCheck {
			return invalid("task %s: %s produces no code patch; use ref to read its report and published files", s.ID, d)
		}
	}
	if err := r.checkFromBase(s); err != nil {
		return err
	}
	var parent *Task
	if s.Parent != "" {
		if parent = r.Tasks[s.Parent]; parent == nil {
			return errf(ErrUnknown, "task %s: parent %s", s.ID, s.Parent)
		}
		// A finished task cannot gain children: nobody would wait for them.
		if parent.State.Terminal() {
			return errf(ErrIllegal, "task %s: parent %s is %s", s.ID, s.Parent, parent.State)
		}
		if anc := r.DependsOnLiveAncestor(s.Parent, s.deps()); anc != "" {
			return invalid("task %s: cannot depend on live ancestor %s", s.ID, anc)
		}
	}
	if s.Kind == KindAgent {
		return r.checkBudget(s, parent)
	}
	return nil
}

// checkFromBase ensures all from inputs share the same EffectiveBase and that s
// starts from that same base.
func (r *Run) checkFromBase(s *TaskSpec) error {
	if len(s.From) == 0 {
		return nil
	}
	first := r.EffectiveBase(r.Tasks[s.From[0]])
	for _, d := range s.From[1:] {
		b := r.EffectiveBase(r.Tasks[d])
		if b.Commit != first.Commit || b.Tree != first.Tree {
			return invalid("task %s: from inputs %s and %s have different base snapshots (%s vs %s)",
				s.ID, s.From[0], d, first.Commit, b.Commit)
		}
	}
	eff := r.effectiveBaseSpec(s)
	if eff.Commit != first.Commit || eff.Tree != first.Tree {
		return invalid("task %s: base commit %s does not match from input %s base commit %s",
			s.ID, eff.Commit, s.From[0], first.Commit)
	}
	return nil
}

// checkBudget applies the run's budgets to a new agent task. Check tasks are
// not counted: they bound no spend that the agent tasks did not already.
func (r *Run) checkBudget(s *TaskSpec, parent *Task) error {
	p := r.Spec.Policy
	if depth := r.depth(s); depth > p.MaxDepth {
		return errf(ErrBudget, "task %s: depth %d exceeds policy.max_depth = %d", s.ID, depth, p.MaxDepth)
	}
	if n := r.AgentTasks(); n >= p.MaxTasks {
		return errf(ErrBudget, "task %s: the run already holds policy.max_tasks = %d agents", s.ID, p.MaxTasks)
	}
	if parent == nil {
		return nil
	}
	if parent.Spec.MaxChildren == 0 {
		return errf(ErrBudget, "task %s: %s may not start agents of its own (its max_children is 0)", s.ID, parent.Spec.ID)
	}
	if n := r.agentChildren(parent); n >= parent.Spec.MaxChildren {
		return errf(ErrBudget, "task %s: %s already has as many agents as its max_children = %d allows",
			s.ID, parent.Spec.ID, parent.Spec.MaxChildren)
	}
	if s.MaxChildren > parent.Spec.MaxChildren {
		return errf(ErrBudget, "task %s: max_children %d exceeds the parent's %d",
			s.ID, s.MaxChildren, parent.Spec.MaxChildren)
	}
	return nil
}

func (r *Run) depth(s *TaskSpec) int {
	if s.Parent == "" {
		return 1
	}
	return r.Tasks[s.Parent].Depth + 1
}

// agentChildren counts t's agent children that were not cancelled. A failed
// manager's unfinished children are cancelled with it, so its retry may
// delegate again; policy.max_tasks, which counts every agent task, still
// bounds the spend.
func (r *Run) agentChildren(t *Task) int {
	n := 0
	for _, c := range t.Children {
		if ct := r.Tasks[c]; ct.Spec.Kind == KindAgent && ct.Cancelled == nil {
			n++
		}
	}
	return n
}

func (r *Run) declare(e Event, b *TaskDeclared) {
	r.freezeHarness(b.Spec, b.DefaultReason)
	s := b.Spec.Clone()
	r.Tasks[s.ID] = &Task{Spec: s, SpecRev: e.Seq, Depth: r.depth(&s), By: e.Actor, Declared: e.Time}
	r.Order = append(r.Order, s.ID)
	r.indexCheck(r.Tasks[s.ID])
	if s.Parent != "" {
		p := r.Tasks[s.Parent]
		p.Children = append(p.Children, s.ID)
	}
}

func (r *Run) checkUpdate(b *TaskUpdated) error {
	if err := r.checkOpen(); err != nil {
		return err
	}
	t := r.Tasks[b.Task]
	if t == nil {
		return errf(ErrUnknown, "task %q", b.Task)
	}
	if t.Spec.Kind != KindAgent {
		return errf(ErrIllegal, "task %s: only agent tasks may be updated", t.Spec.ID)
	}
	if t.State == StateDone || t.State == StateCancelled {
		return errf(ErrIllegal, "task %s is %s", t.Spec.ID, t.State)
	}
	if t.Accepted != nil {
		return errf(ErrIllegal, "task %s is accepted", t.Spec.ID)
	}
	if t.Applied {
		return errf(ErrIllegal, "task %s is already applied", t.Spec.ID)
	}
	for _, a := range t.Attempts {
		if a.Active() && a.Lost == nil {
			return errf(ErrIllegal, "task %s: attempt %s is still %s", t.Spec.ID, a.ID, a.Phase)
		}
	}
	s := &b.Spec
	switch {
	case s.ID != b.Task || s.ID != t.Spec.ID:
		return invalid("task %s: id is immutable (got %q)", t.Spec.ID, s.ID)
	case s.Kind != t.Spec.Kind:
		return invalid("task %s: kind is immutable", t.Spec.ID)
	case s.Parent != t.Spec.Parent:
		return invalid("task %s: parent is immutable", t.Spec.ID)
	case s.ReadOnly != t.Spec.ReadOnly:
		return invalid("task %s: read_only is immutable", t.Spec.ID)
	case t.HasStartedAttempt() && s.Hold:
		return invalid("task %s: cannot hold a task after it has already run", t.Spec.ID)
	}
	if b.DefaultReason != "" && !r.canFreezeHarness(s) {
		return invalid("task %s cannot select the run default", s.ID)
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if s.Role != "" {
		if _, ok := r.Spec.Roles[s.Role]; !ok {
			return invalid("task %s: unknown role %q", s.ID, s.Role)
		}
	}
	if s.ChildRole != "" {
		if _, ok := r.Spec.Roles[s.ChildRole]; !ok {
			return invalid("task %s: unknown child_role %q", s.ID, s.ChildRole)
		}
	}
	for _, d := range s.deps() {
		if r.Tasks[d] == nil {
			return errf(ErrUnknown, "task %s: from/ref task %s", s.ID, d)
		}
	}
	for _, d := range s.From {
		dt := r.Tasks[d]
		if dt.Spec.ReadOnly {
			return invalid("task %s: %s is read-only and produces no code patch; use ref to read its report and published files", s.ID, d)
		}
		if dt.Spec.Kind == KindCheck {
			return invalid("task %s: %s produces no code patch; use ref to read its report and published files", s.ID, d)
		}
	}
	if r.wouldCycle(t.Spec.ID, s.deps()) {
		return invalid("task %s: dependency cycle", t.Spec.ID)
	}
	if s.Parent != "" {
		if anc := r.DependsOnLiveAncestor(s.Parent, s.deps()); anc != "" {
			return invalid("task %s: cannot depend on live ancestor %s", s.ID, anc)
		}
	}
	if err := r.checkFromBase(s); err != nil {
		return err
	}
	oldBase := r.EffectiveBase(t)
	newBase := r.effectiveBaseSpec(s)
	if oldBase.Commit != newBase.Commit || oldBase.Tree != newBase.Tree {
		for _, depID := range r.Order {
			dep := r.Tasks[depID]
			if dep.Cancelled == nil && slices.Contains(dep.Spec.From, t.Spec.ID) {
				return errf(ErrIllegal, "task %s: cannot change base while %s depends on it via from", t.Spec.ID, depID)
			}
		}
	}
	if s.Parent != "" {
		parent := r.Tasks[s.Parent]
		if s.MaxChildren > parent.Spec.MaxChildren {
			return errf(ErrBudget, "task %s: max_children %d exceeds the parent's %d",
				s.ID, s.MaxChildren, parent.Spec.MaxChildren)
		}
	}
	if n := r.agentChildren(t); s.MaxChildren < n {
		return errf(ErrBudget, "task %s: max_children %d is below its %d active children", s.ID, s.MaxChildren, n)
	}
	return nil
}

func (r *Run) canFreezeHarness(s *TaskSpec) bool {
	return r.Spec.Defaults.Harness == AutoHarness && s.Kind == KindAgent &&
		!s.HarnessExplicit && r.Spec.Roles[s.Role].Harness == ""
}

// The declaring event carries both the selected harness and its provenance.
// Replay never consults live node or session state.
func (r *Run) freezeHarness(spec TaskSpec, reason string) {
	if reason != "" && r.Spec.Defaults.Harness == AutoHarness {
		r.Spec.Defaults.Harness = spec.Harness
		r.Spec.Defaults.HarnessReason = reason
	}
}

func (r *Run) update(e Event, b *TaskUpdated) {
	r.freezeHarness(b.Spec, b.DefaultReason)
	t := r.Tasks[b.Task]
	t.PriorSpecs = append(t.PriorSpecs, SpecRevision{Seq: t.SpecRev, Spec: t.Spec.Clone()})
	t.Spec = b.Spec.Clone()
	t.SpecRev = e.Seq
	if e.Actor != "" {
		t.UpdatedBy = e.Actor
	}
}

func (r *Run) checkAccept(b *TaskAccepted) error {
	if err := r.checkOpen(); err != nil {
		return err
	}
	t := r.Tasks[b.Task]
	if t == nil {
		return errf(ErrUnknown, "task %q", b.Task)
	}
	if t.Spec.Kind != KindAgent {
		return errf(ErrIllegal, "task %s: only agent tasks may be accepted", t.Spec.ID)
	}
	if !t.State.Terminal() || t.State == StateDone || t.State == StateCancelled {
		return errf(ErrIllegal, "task %s is %s; only terminal failed/timed_out/oom/stopped/input_conflict tasks may be accepted",
			t.Spec.ID, t.State)
	}
	if t.Accepted != nil {
		return errf(ErrIllegal, "task %s is already accepted", t.Spec.ID)
	}
	a := r.Deciding(t)
	if a == nil || a.ID != b.Attempt {
		return errf(ErrIllegal, "attempt %s is not the deciding attempt of task %s", b.Attempt, t.Spec.ID)
	}
	if !UsableOutput(a) {
		return errf(ErrIllegal, "attempt %s produced no usable patch, published file, or result", b.Attempt)
	}
	return nil
}

func (r *Run) accept(e Event, b *TaskAccepted) {
	t := r.Tasks[b.Task]
	t.Accepted = &Mark{Time: e.Time, By: e.Actor, Reason: b.Reason}
	t.AcceptedAttempt = b.Attempt
	t.AcceptedSeq = e.Seq
}

// checkCancel judges one task. Descendants are the reconciler's business: it
// appends one task.cancelled per descendant.
func (r *Run) checkCancel(b *TaskCancelled) error {
	t := r.Tasks[b.Task]
	if t == nil {
		return errf(ErrUnknown, "task %q", b.Task)
	}
	if t.State == StateDone || t.State == StateCancelled {
		return errf(ErrIllegal, "task %s is %s", t.Spec.ID, t.State)
	}
	if t.Accepted != nil {
		return errf(ErrIllegal, "task %s is accepted", t.Spec.ID)
	}
	return nil
}
