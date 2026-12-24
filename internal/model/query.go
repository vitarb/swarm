package model

import (
	"fmt"
	"iter"
	"slices"
)

// Task returns the task with the given id, or nil.
func (r *Run) Task(id TaskID) *Task { return r.Tasks[id] }

// Attempt returns the attempt with the given id, or nil.
func (r *Run) Attempt(id AttemptID) *Attempt { return r.attempts[id] }

// EffectiveBase returns the base snapshot t starts from: its own checkpoint
// Base when set, otherwise the run's Base.
func (r *Run) EffectiveBase(t *Task) Base {
	if t != nil && t.Spec.Base != nil {
		return *t.Spec.Base
	}
	return r.Base
}

func (r *Run) effectiveBaseSpec(s *TaskSpec) Base {
	if s != nil && s.Base != nil {
		return *s.Base
	}
	return r.Base
}

// Deciding is the attempt whose result stands for the task: the winner once
// there is one, else the accepted attempt, else the governing attempt.
func (r *Run) Deciding(t *Task) *Attempt {
	if t.Winner != "" {
		if a := r.Attempt(t.Winner); a != nil {
			return a
		}
	}
	if t.AcceptedAttempt != "" {
		if a := r.Attempt(t.AcceptedAttempt); a != nil {
			return a
		}
	}
	return t.GoverningAttempt()
}

// UsableOutput reports whether a finished attempt produced something usable
// (a patch with a valid commit, at least one published file, or result text)
// that can be promoted via task.accepted.
func UsableOutput(a *Attempt) bool {
	if a == nil || a.Result == nil {
		return false
	}
	if a.HasPatch() && a.HasCommit() {
		return true
	}
	return len(a.Result.Published) > 0 || a.Result.Result != ""
}

// HasCommit reports whether a can supply a from edge. An unchanged workspace
// can have a valid commit even though HasPatch reports no edits.
func (a *Attempt) HasCommit() bool {
	return a != nil && a.Result != nil && a.Result.Patch != nil && a.Result.Patch.Commit.Valid()
}

// CheckAcceptance checks a new request to accept the deciding attempt.
// Accepting a report permanently rules out a retry. Preserve that option
// while a code consumer still needs a commit. This is an admission rule,
// separate from checkAccept so older acceptance events remain replayable.
func (r *Run) CheckAcceptance(t *Task) error {
	if t == nil {
		return errf(ErrUnknown, "task not found")
	}
	a := r.Deciding(t)
	if a == nil {
		return errf(ErrIllegal, "task %s has no attempt to accept", t.Spec.ID)
	}
	if err := r.checkAccept(&TaskAccepted{Task: t.Spec.ID, Attempt: a.ID}); err != nil {
		return err
	}
	if !a.HasCommit() {
		for _, id := range r.Order {
			d := r.Tasks[id]
			if d.Cancelled == nil && !d.HasStartedAttempt() && slices.Contains(d.Spec.From, t.Spec.ID) {
				return errf(ErrIllegal, "cannot accept %s without a commit because %s needs it via from. Rewire %s first", t.Spec.ID, id, id)
			}
		}
	}
	return nil
}

// UsableInput returns the winning or accepted attempt of task id that can
// satisfy a ref dependency. It reads raw fold fields (never t.State) so
// single-pass Run.derive stays exact even after out-of-order rewiring.
func (r *Run) UsableInput(id TaskID) (AttemptID, bool) {
	t := r.Tasks[id]
	if t == nil || t.Cancelled != nil {
		return "", false
	}
	if t.Winner != "" {
		return t.Winner, true
	}
	if t.Accepted != nil && t.AcceptedAttempt != "" {
		return t.AcceptedAttempt, true
	}
	return "", false
}

// FromReady returns the usable attempt of task id when it can satisfy a from
// dependency (which requires a valid result patch commit to merge).
func (r *Run) FromReady(id TaskID) (AttemptID, bool) {
	aid, ok := r.UsableInput(id)
	if !ok {
		return "", false
	}
	if !r.attempts[aid].HasCommit() {
		return "", false
	}
	return aid, true
}

// CheckNewInput validates the current availability of a proposed dependency.
// Keep existing edges editable so a stranded graph can be repaired in stages.
// As with CheckAcceptance, this applies at admission, never during replay.
func (r *Run) CheckNewInput(consumer, src *Task, from bool) error {
	if consumer != nil {
		existing := consumer.Spec.Ref
		if from {
			existing = consumer.Spec.From
		}
		if slices.Contains(existing, src.Spec.ID) {
			return nil
		}
	}
	id := src.Spec.ID
	if from && src.Spec.ReadOnly {
		return invalid("%s is read-only and produces no code patch; use ref instead of from", id)
	}
	if !src.State.Terminal() {
		if root := r.DeadInput(src); root != "" {
			return errf(ErrIllegal, "%s is blocked because %s ended %s", id, root, r.Tasks[root].State)
		}
		return nil
	}
	if _, ok := r.UsableInput(id); !ok {
		return errf(ErrIllegal, "%s ended %s", id, src.State)
	}
	if from && !r.Deciding(src).HasCommit() {
		return errf(ErrIllegal, "%s has no code commit; use ref instead of from", id)
	}
	return nil
}

// ReadyGate reports whether t is a held unstarted agent task whose upstream
// dependencies are all satisfied and is waiting solely for release.
func (r *Run) ReadyGate(t *Task) bool {
	return t != nil && t.Spec.Kind == KindAgent && t.Spec.Hold &&
		t.GoverningAttempt() == nil && !t.HasStartedAttempt() && t.Cancelled == nil && len(t.BlockedOn) == 0
}

// CheckTask finds the run-owned task that runs a required check on agent: a
// check task with no parent, from = [agent], for that check. It is matched
// by what it is, so readers need no copy of the server's naming rule.
func (r *Run) CheckTask(name string, agent TaskID) *Task {
	return r.checks[checkKey{agent, name}]
}

// Check specs are immutable. Keep the first match in declaration order.
func (r *Run) indexCheck(t *Task) {
	s := &t.Spec
	if s.Kind != KindCheck || s.Parent != "" || len(s.From) != 1 {
		return
	}
	if r.checks == nil {
		r.checks = make(map[checkKey]*Task)
	}
	key := checkKey{s.From[0], s.Check}
	if r.checks[key] == nil {
		r.checks[key] = t
	}
}

// Descendants returns the org subtree below id, in declaration order.
func (r *Run) Descendants(id TaskID) []TaskID {
	below := map[TaskID]bool{id: true}
	var out []TaskID
	for _, c := range r.Order {
		if p := r.Tasks[c].Spec.Parent; p != "" && below[p] {
			below[c] = true
			out = append(out, c)
		}
	}
	return out
}

// OptionalInputReady reports whether an optional_ref producer has settled
// (won, accepted, cancelled, or reached a terminal non-done state that will
// not auto-retry). It reads raw fold fields only (never t.State) so single-pass
// Run.derive stays exact even after out-of-order rewiring.
func (r *Run) OptionalInputReady(id TaskID) (OptionalInput, uint64, bool) {
	t := r.Tasks[id]
	if t == nil {
		return OptionalInput{}, 0, false
	}
	if t.Cancelled != nil {
		return OptionalInput{Task: id, Disposition: OptCancelled}, t.CancelledSeq, true
	}
	if t.Winner != "" {
		var seq uint64
		if a := r.attempts[t.Winner]; a != nil {
			seq = a.FinishedSeq
		}
		return OptionalInput{Task: id, Attempt: t.Winner, Disposition: OptUsable}, seq, true
	}
	if t.Accepted != nil && t.AcceptedAttempt != "" {
		return OptionalInput{Task: id, Attempt: t.AcceptedAttempt, Disposition: OptUsable}, t.AcceptedSeq, true
	}
	cur := t.GoverningAttempt()
	if cur == nil || cur.Active() || cur.Result == nil {
		return OptionalInput{}, 0, false
	}
	if r.AutoRetryable(t) {
		return OptionalInput{}, 0, false
	}
	if cur.SpecRev == t.SpecRev && (cur.Result.Result != "" || len(cur.Result.Published) > 0) {
		return OptionalInput{Task: id, Attempt: cur.ID, Disposition: OptPartial}, cur.FinishedSeq, true
	}
	return OptionalInput{Task: id, Attempt: cur.ID, Disposition: OptAbsent}, cur.FinishedSeq, true
}

// Dependents returns the tasks that name id in required inputs (from or ref),
// in declaration order. OptionalRef edges are excluded so cancelling an
// optional producer never cascade-cancels downstream consumers.
func (r *Run) Dependents(id TaskID) []TaskID {
	var out []TaskID
	for _, c := range r.Order {
		if slices.Contains(r.Tasks[c].Spec.requiredDeps(), id) {
			out = append(out, c)
		}
	}
	return out
}

// HasCycle reports whether the data graph (From ∪ Ref) contains a cycle.
func (r *Run) HasCycle() bool {
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	color := make(map[TaskID]int, len(r.Tasks))
	var dfs func(id TaskID) bool
	dfs = func(id TaskID) bool {
		color[id] = visiting
		if t := r.Tasks[id]; t != nil {
			for _, d := range t.Spec.deps() {
				switch color[d] {
				case visiting:
					return true
				case unvisited:
					if dfs(d) {
						return true
					}
				}
			}
		}
		color[id] = done
		return false
	}
	for _, id := range r.Order {
		if color[id] == unvisited && dfs(id) {
			return true
		}
	}
	return false
}

// wouldCycle reports whether setting target's dependencies to deps would create
// a cycle in the data graph (i.e. target is reachable from any d in deps).
func (r *Run) wouldCycle(target TaskID, deps []TaskID) bool {
	visited := make(map[TaskID]bool)
	var walk func(id TaskID) bool
	walk = func(id TaskID) bool {
		if id == target {
			return true
		}
		if visited[id] {
			return false
		}
		visited[id] = true
		if t := r.Tasks[id]; t != nil {
			for _, d := range t.Spec.deps() {
				if walk(d) {
					return true
				}
			}
		}
		return false
	}
	for _, d := range deps {
		if walk(d) {
			return true
		}
	}
	return false
}

// DependsOnLiveAncestor returns the first non-terminal org ancestor of parent
// (including parent itself) reachable directly or transitively via deps, or "".
func (r *Run) DependsOnLiveAncestor(parent TaskID, deps []TaskID) TaskID {
	if parent == "" || len(deps) == 0 {
		return ""
	}
	ancestors := make(map[TaskID]bool)
	for cur := parent; cur != ""; {
		pt := r.Tasks[cur]
		if pt == nil {
			break
		}
		if !pt.State.Terminal() {
			ancestors[cur] = true
		}
		cur = pt.Spec.Parent
	}
	if len(ancestors) == 0 {
		return ""
	}
	visited := make(map[TaskID]bool)
	var walk func(id TaskID) TaskID
	walk = func(id TaskID) TaskID {
		if ancestors[id] {
			return id
		}
		if visited[id] {
			return ""
		}
		visited[id] = true
		if t := r.Tasks[id]; t != nil {
			for _, d := range t.Spec.deps() {
				if hit := walk(d); hit != "" {
					return hit
				}
			}
		}
		return ""
	}
	for _, d := range deps {
		if hit := walk(d); hit != "" {
			return hit
		}
	}
	return ""
}

// UpdateViolatesLiveAncestor checks whether replacing target's dependencies
// with (from, ref, optionalRef) causes target itself or any non-terminal task
// downstream of target in the data graph to depend transitively on one of its
// own non-terminal org ancestors. Used at admission time so historical event
// replay stays unchanged.
func (r *Run) UpdateViolatesLiveAncestor(target TaskID, from, ref, optionalRef []TaskID) (consumer, ancestor TaskID) {
	newDeps := slices.Concat(from, ref, optionalRef)
	if len(newDeps) == 0 {
		return "", ""
	}
	depsOf := func(id TaskID) []TaskID {
		if id == target {
			return newDeps
		}
		if t := r.Tasks[id]; t != nil {
			return t.Spec.deps()
		}
		return nil
	}
	// Collect target and every non-terminal task reachable downstream from target
	// in the proposed data graph (reverse adjacency).
	rev := make(map[TaskID][]TaskID, len(r.Tasks))
	for _, id := range r.Order {
		t := r.Tasks[id]
		if t == nil || t.State.Terminal() {
			continue
		}
		for _, d := range depsOf(id) {
			rev[d] = append(rev[d], id)
		}
	}
	affected := []TaskID{}
	seen := map[TaskID]bool{}
	queue := []TaskID{target}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		if t := r.Tasks[cur]; t != nil && !t.State.Terminal() {
			affected = append(affected, cur)
		}
		for _, next := range rev[cur] {
			if !seen[next] {
				queue = append(queue, next)
			}
		}
	}
	// For each affected task that has an org parent, walk its transitive
	// dependencies in the proposed graph and reject any hit on a live ancestor.
	for _, cid := range affected {
		ct := r.Tasks[cid]
		if ct == nil || ct.Spec.Parent == "" {
			continue
		}
		ancestors := map[TaskID]bool{}
		for cur := ct.Spec.Parent; cur != ""; {
			pt := r.Tasks[cur]
			if pt == nil {
				break
			}
			if !pt.State.Terminal() {
				ancestors[cur] = true
			}
			cur = pt.Spec.Parent
		}
		if len(ancestors) == 0 {
			continue
		}
		vis := map[TaskID]bool{}
		var walk func(TaskID) TaskID
		walk = func(id TaskID) TaskID {
			if ancestors[id] {
				return id
			}
			if vis[id] {
				return ""
			}
			vis[id] = true
			for _, d := range depsOf(id) {
				if hit := walk(d); hit != "" {
					return hit
				}
			}
			return ""
		}
		for _, d := range depsOf(cid) {
			if hit := walk(d); hit != "" {
				return cid, hit
			}
		}
	}
	return "", ""
}

// AgentTasks counts the run's agent tasks, cancelled ones included; this is
// what policy.max_tasks bounds.
func (r *Run) AgentTasks() int {
	n := 0
	for _, t := range r.Tasks {
		if t.Spec.Kind == KindAgent {
			n++
		}
	}
	return n
}

// RemainingRunBudget returns how many additional agent tasks policy.max_tasks permits.
func (r *Run) RemainingRunBudget() int {
	return max(0, r.Spec.Policy.MaxTasks-r.AgentTasks())
}

// ActiveChildCount counts parent's non-cancelled agent children, matching the
// fold budget rule enforced by checkBudget.
func (r *Run) ActiveChildCount(parent TaskID) int {
	t := r.Tasks[parent]
	if t == nil {
		return 0
	}
	return r.agentChildren(t)
}

// TaskDepth returns task id's 1-based depth in the delegation tree, or 0 if unknown.
func (r *Run) TaskDepth(id TaskID) int {
	t := r.Tasks[id]
	if t == nil {
		return 0
	}
	return t.Depth
}

// EffectiveChildAllowance returns how many new first-generation agent children
// parent may currently declare given max_children, policy.max_depth, and
// remaining run task budget.
func (r *Run) EffectiveChildAllowance(parent TaskID) int {
	t := r.Tasks[parent]
	if t == nil || t.Spec.MaxChildren <= 0 || t.Depth >= r.Spec.Policy.MaxDepth {
		return 0
	}
	byParent := max(0, t.Spec.MaxChildren-r.agentChildren(t))
	return min(byParent, r.RemainingRunBudget())
}

// WinningInputs returns the required inputs a new attempt of task id must pin:
// the winning or accepted attempt of each from and ref task. ok is false while
// any dependency (from, ref, or optional_ref) is not ready, or if id is unknown.
func (r *Run) WinningInputs(id TaskID) (from, ref []Input, ok bool) {
	from, ref, _, ok = r.ResolveAttemptInputs(id, CauseInitial)
	return from, ref, ok
}

// ResolveAttemptInputs returns the full pinned inputs (from, ref, and
// optional_ref) for a new attempt of task id under cause. Automatic infra
// retries and lost-attempt replacements (CauseRetry, CauseLost) retain the
// previous governing attempt's pinned optional_ref list so a later manual
// retry of an optional producer never faults or mutates the consumer.
func (r *Run) ResolveAttemptInputs(id TaskID, cause string) (from, ref []Input, opt []OptionalInput, ok bool) {
	t := r.Tasks[id]
	if t == nil {
		return nil, nil, nil, false
	}
	if from, ok = r.pinInputs(t.Spec.From, true); !ok {
		return nil, nil, nil, false
	}
	if ref, ok = r.pinInputs(t.Spec.Ref, false); !ok {
		return nil, nil, nil, false
	}
	if cause == CauseRetry || cause == CauseLost {
		if prev := t.GoverningAttempt(); prev != nil && prev.SpecRev == t.SpecRev {
			return from, ref, slices.Clone(prev.OptionalRef), true
		}
	}
	if opt, ok = r.pinOptionalInputs(t.Spec.OptionalRef); !ok {
		return nil, nil, nil, false
	}
	return from, ref, opt, true
}

func (r *Run) pinOptionalInputs(ids []TaskID) ([]OptionalInput, bool) {
	if len(ids) == 0 {
		return nil, true
	}
	in := make([]OptionalInput, 0, len(ids))
	for _, id := range ids {
		pin, _, ok := r.OptionalInputReady(id)
		if !ok {
			return nil, false
		}
		in = append(in, pin)
	}
	return in, true
}

func (r *Run) pinInputs(ids []TaskID, requireCommit bool) ([]Input, bool) {
	var in []Input
	for _, id := range ids {
		var aid AttemptID
		var ok bool
		if requireCommit {
			aid, ok = r.FromReady(id)
		} else {
			aid, ok = r.UsableInput(id)
		}
		if !ok {
			return nil, false
		}
		w := r.attempts[aid]
		var patch Digest
		if w.Result != nil && w.Result.Patch != nil {
			patch = w.Result.Patch.Digest
		}
		in = append(in, Input{Task: id, Attempt: w.ID, Patch: patch})
	}
	return in, true
}

// Current returns the newest attempt, or nil if there is none.
func (t *Task) Current() *Attempt {
	if len(t.Attempts) == 0 {
		return nil
	}
	return t.Attempts[len(t.Attempts)-1]
}

// ActiveAttempts returns the attempts that may still be using a node, lost
// ones included.
func (t *Task) ActiveAttempts() []*Attempt {
	var out []*Attempt
	for _, a := range t.Attempts {
		if a.Active() {
			out = append(out, a)
		}
	}
	return out
}

// HasPatch distinguishes real changes from an empty patch with a digest.
func (a *Attempt) HasPatch() bool {
	if a == nil || a.Result == nil {
		return false
	}
	p := a.Result.Patch
	return p != nil && (p.Bytes > 0 || p.Files > 0)
}

// WithinAutoRetryBudget reports whether the reconciler still has automatic
// replacement/retry budget remaining under policy.max_attempts. Only placed
// attempts consume execution budget; unplaced attempts retired before placement
// do not.
func (r *Run) WithinAutoRetryBudget(t *Task) bool {
	return t != nil && t.PlacedAttempts() < r.Spec.Policy.MaxAttempts
}

// AutoRetryable reports whether the reconciler will automatically retry t
// (an infra failure or lost attempt within policy.max_attempts).
func (r *Run) AutoRetryable(t *Task) bool {
	if r.Status != StatusOpen || t == nil || t.Cancelled != nil || t.Winner != "" || t.Accepted != nil || t.Applied {
		return false
	}
	a := t.GoverningAttempt()
	if a == nil || !r.WithinAutoRetryBudget(t) {
		return false
	}
	if a.Active() {
		return a.Lost != nil
	}
	return a.Result != nil && a.Result.Error != nil && a.Result.Error.Infra
}

// SettledAncestor returns the nearest ancestor of id in the org tree that has
// settled (reached a terminal state the reconciler will not automatically
// retry), or ("", "") when every ancestor is still active or auto-retrying.
func (r *Run) SettledAncestor(id TaskID) (TaskID, TaskState) {
	t := r.Tasks[id]
	for t != nil && t.Spec.Parent != "" {
		anc := r.Tasks[t.Spec.Parent]
		if anc == nil {
			break
		}
		if anc.State.Terminal() && !r.AutoRetryable(anc) {
			return anc.Spec.ID, anc.State
		}
		t = anc
	}
	return "", ""
}

// CanRetry reports whether task t can legally be retried without immediately
// being cancelled by the reconciler. Returns a human-readable refusal reason
// when retrying is ineligible.
func (r *Run) CanRetry(t *Task) (bool, string) {
	if r.Status != StatusOpen {
		return false, "run is closed"
	}
	if t == nil {
		return false, "task not found"
	}
	if t.Cancelled != nil || t.State == StateCancelled {
		return false, "task was cancelled"
	}
	if t.Applied {
		return false, "task patch was already applied"
	}
	if t.Accepted != nil {
		return false, "task output was already accepted"
	}
	if t.Winner != "" || t.State == StateDone {
		return false, "task is already done"
	}
	if t.Spec.Hold {
		return false, "task is held"
	}
	if anc, st := r.SettledAncestor(t.Spec.ID); anc != "" {
		return false, fmt.Sprintf("ancestor %s is %s", anc, st)
	}
	if a := t.Current(); a != nil && a.Active() && a.Lost == nil {
		return false, "task already has an active attempt"
	}
	if _, _, _, ok := r.ResolveAttemptInputs(t.Spec.ID, CauseManual); !ok {
		return false, "blocked on unfinished inputs"
	}
	return true, ""
}

// DeadDep summarizes why a blocked task can never start on its own, using one
// shared derivation for attention, waits, recovery hints, and retry checks.
type DeadDep struct {
	Root          TaskID
	Via           TaskID
	Roots         []TaskID
	State         TaskState
	Retryable     bool
	NoRetryReason string
}

// DeadDependency analyzes a blocked task's dead upstream roots, propagation
// path, and whether retrying the root is eligible.
func (r *Run) DeadDependency(t *Task) (DeadDep, bool) {
	roots := r.DeadRoots(t)
	if len(roots) == 0 {
		return DeadDep{}, false
	}
	root, via := r.DeadInputHop(t)
	if root == "" {
		root = roots[0]
	}
	rt := r.Tasks[root]
	dep := DeadDep{
		Root:  root,
		Via:   via,
		Roots: roots,
	}
	if rt != nil {
		dep.State = rt.State
		dep.Retryable, dep.NoRetryReason = r.CanRetry(rt)
	}
	return dep, true
}

// DeadRoots returns the terminal upstream tasks that cannot satisfy t's blocked
// dependencies (directly or transitively), deduplicated in declaration order.
// A dependency in BlockedOn is already unsatisfied; if it is terminal, no
// further progress can occur without retry, accept, or rewiring.
func (r *Run) DeadRoots(t *Task) []TaskID {
	if t == nil || t.State != StateBlocked {
		return nil
	}
	visited := map[TaskID]bool{t.Spec.ID: true}
	roots := map[TaskID]bool{}
	var walk func(cur *Task)
	walk = func(cur *Task) {
		for _, id := range cur.BlockedOn {
			if visited[id] {
				continue
			}
			visited[id] = true
			d := r.Tasks[id]
			if d == nil {
				continue
			}
			switch {
			case d.State.Terminal():
				roots[id] = true
			case d.State == StateBlocked:
				walk(d)
			}
		}
	}
	walk(t)
	if len(roots) == 0 {
		return nil
	}
	out := make([]TaskID, 0, len(roots))
	for _, id := range r.Order {
		if roots[id] {
			out = append(out, id)
		}
	}
	return out
}

// DeadInput is the first terminal upstream task preventing a blocked task from
// starting, directly or transitively.
func (r *Run) DeadInput(t *Task) TaskID {
	if roots := r.DeadRoots(t); len(roots) > 0 {
		return roots[0]
	}
	return ""
}

// DeadInputHop returns the root dead upstream task and, when the block is
// transitive, the direct blocked dependency through which it propagates.
func (r *Run) DeadInputHop(t *Task) (root, via TaskID) {
	if t == nil || t.State != StateBlocked {
		return "", ""
	}
	for _, id := range t.BlockedOn {
		if d := r.Tasks[id]; d != nil && d.State.Terminal() {
			return id, ""
		}
	}
	for _, id := range t.BlockedOn {
		if d := r.Tasks[id]; d != nil && d.State == StateBlocked {
			if roots := r.DeadRoots(d); len(roots) > 0 {
				return roots[0], id
			}
		}
	}
	return "", ""
}

func (r *Run) indexMessage(i int) {
	m := &r.Messages[i]
	r.messages[m.ID] = i
	if m.To == AddrBoard {
		r.hasBoard = true
	}
	switch m.Kind {
	case MsgQuestion:
		if r.questions == nil {
			r.questions = make(map[TaskID][]int)
		}
		id := TaskID(m.From)
		r.questions[id] = append(r.questions[id], i)
	case MsgAnswer:
		if r.answered == nil {
			r.answered = make(map[string]bool)
		}
		r.answered[m.ReplyTo] = true
	}
}

// QuestionsFrom yields a task's questions in posting order. Recipients can
// change when a member leaves, so only index the immutable sender.
func (r *Run) QuestionsFrom(id TaskID) iter.Seq[*Message] {
	return func(yield func(*Message) bool) {
		for _, i := range r.questions[id] {
			if !yield(&r.Messages[i]) {
				return
			}
		}
	}
}

// Answered reports whether an answer replies to message id.
func (r *Run) Answered(id string) bool {
	return r.answered[id]
}

// QuestionTarget returns the current addressee and the sequence at which the
// question became theirs. A departing member's primary may already have read
// newer messages, so the handoff itself counts as a delivery event.
func (r *Run) QuestionTarget(m *Message) (string, uint64) {
	if m.Kind != MsgQuestion || len(m.Recipients) != 1 {
		return "", 0
	}
	to := m.Recipients[0]
	if id, ok := MemberFromAddr(to); ok {
		if member := r.Members[id]; member != nil && !member.Active() {
			return r.PrimaryAddr(), max(m.Seq, member.Rev)
		}
	}
	return to, m.Seq
}

// OpenQuestion reports whether recipient still owes this message an answer.
func (r *Run) OpenQuestion(m *Message, recipient string) bool {
	to, _ := r.QuestionTarget(m)
	return to != "" && (to == recipient || to == AddrLead && IsLeadActor(recipient)) && !r.Answered(m.ID)
}
