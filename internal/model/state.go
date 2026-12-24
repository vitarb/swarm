package model

import "time"

// State is what the fold produces. Every field here is a pure function of the
// run's events; nothing else may write to it.

type RunStatus string

const (
	StatusOpen   RunStatus = "open"
	StatusClosed RunStatus = "closed"
)

type TaskState string

const (
	StateBlocked       TaskState = "blocked" // waiting for from/ref tasks
	StatePending       TaskState = "pending" // ready, not yet on a node
	StatePlaced        TaskState = "placed"
	StateRunning       TaskState = "running"
	StateDone          TaskState = "done"
	StateFailed        TaskState = "failed"
	StateTimedOut      TaskState = "timed_out"
	StateOOM           TaskState = "oom"
	StateStopped       TaskState = "stopped"
	StateInputConflict TaskState = "input_conflict"
	StateCancelled     TaskState = "cancelled"
)

// AllTaskStates lists every task state, for exhaustiveness tests.
var AllTaskStates = []TaskState{
	StateBlocked, StatePending, StatePlaced, StateRunning,
	StateDone, StateFailed, StateTimedOut, StateOOM, StateStopped, StateInputConflict, StateCancelled,
}

// Terminal reports whether nothing more happens to a task in this state
// unless someone asks for a retry.
func (s TaskState) Terminal() bool {
	switch s {
	case StateDone, StateFailed, StateTimedOut, StateOOM, StateStopped, StateInputConflict, StateCancelled:
		return true
	}
	return false
}

type AttemptPhase string

const (
	PhaseCreated  AttemptPhase = "created"
	PhasePlaced   AttemptPhase = "placed"
	PhaseRunning  AttemptPhase = "running"
	PhaseFinished AttemptPhase = "finished"
)

// Mark is who did something, when, and why.
type Mark struct {
	Time   time.Time `json:"t"`
	By     string    `json:"by,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// SpecRevision records a superseded task spec so draining attempts, stats,
// and reference GC remain accurate after task.updated.
type SpecRevision struct {
	Seq  uint64   `json:"seq"`
	Spec TaskSpec `json:"spec"`
}

type Attempt struct {
	ID          AttemptID        `json:"id"`
	Task        TaskID           `json:"task"`
	N           int              `json:"n"` // 1-based ordinal within the task
	Cause       string           `json:"cause"`
	SpecRev     uint64           `json:"spec_rev"`
	From        []Input          `json:"from,omitempty"`
	Ref         []Input          `json:"ref,omitempty"`
	OptionalRef []OptionalInput  `json:"optional_ref,omitempty"`
	Demoted     []TaskID         `json:"demoted,omitempty"`
	Board       *BoardExposure   `json:"board,omitempty"`
	Phase       AttemptPhase     `json:"phase"`
	Node        NodeID           `json:"node,omitempty"`
	Epoch       uint64           `json:"epoch,omitempty"`
	Model       string           `json:"model,omitempty"` // concrete node-local model selector when resolved from an alias
	StartTree   GitHash          `json:"start_tree,omitempty"`
	Lost        *Mark            `json:"lost,omitempty"`
	Created     time.Time        `json:"created"`
	Placed      time.Time        `json:"placed,omitzero"`
	Started     time.Time        `json:"started,omitzero"`
	Finished    time.Time        `json:"finished,omitzero"`
	FinishedSeq uint64           `json:"finished_seq,omitempty"`
	Result      *AttemptFinished `json:"result,omitempty"` // set in PhaseFinished
}

// Active reports whether the attempt may still be using a node.
func (a *Attempt) Active() bool { return a.Phase != PhaseFinished }

// UnplacedRetired reports whether this attempt was retired before ever being
// placed on a node and superseded by a newer task specification revision.
func (a *Attempt) UnplacedRetired(specRev uint64) bool {
	return a != nil && a.Node == "" && a.Phase == PhaseFinished &&
		a.Result != nil && a.Result.Outcome == OutcomeStopped && a.SpecRev < specRev
}

// GoverningAttempt returns the latest attempt that still governs the task's
// current specification. An unplaced attempt retired by a newer SpecRev ceases
// to determine readiness so the task re-evaluates dependencies and hold state.
func (t *Task) GoverningAttempt() *Attempt {
	if t == nil || len(t.Attempts) == 0 {
		return nil
	}
	cur := t.Attempts[len(t.Attempts)-1]
	if cur.UnplacedRetired(t.SpecRev) {
		return nil
	}
	return cur
}

// PlacedAttempts returns how many attempts of this task were actually placed
// on a node (excluding unplaced created or retired attempts).
func (t *Task) PlacedAttempts() int {
	if t == nil {
		return 0
	}
	n := 0
	for _, a := range t.Attempts {
		if a.Node != "" {
			n++
		}
	}
	return n
}

// HasStartedAttempt reports whether any attempt of this task has ever been
// placed on a node.
func (t *Task) HasStartedAttempt() bool {
	return t.PlacedAttempts() > 0
}

// ResolvedModel returns the concrete model selector executed by this attempt,
// falling back to spec.Model (or the first preferred candidate in spec.Models)
// when no placement resolution occurred yet.
func (a *Attempt) ResolvedModel(spec TaskSpec) string {
	if a != nil && a.Model != "" {
		return a.Model
	}
	if spec.Model != "" {
		return spec.Model
	}
	if len(spec.Models) > 0 {
		return spec.Models[0]
	}
	return ""
}

type Task struct {
	Spec            TaskSpec       `json:"spec"`
	SpecRev         uint64         `json:"spec_rev"`
	PriorSpecs      []SpecRevision `json:"prior_specs,omitempty"`
	Depth           int            `json:"depth"`                // 1 for a task with no parent
	By              string         `json:"by"`                   // actor that declared it
	UpdatedBy       string         `json:"updated_by,omitempty"` // actor that most recently updated its spec
	Declared        time.Time      `json:"declared"`
	State           TaskState      `json:"state"`
	BlockedOn       []TaskID       `json:"blocked_on,omitempty"` // from/ref tasks without usable output yet
	GateReadySeq    uint64         `json:"gate_ready_seq,omitempty"`
	Cancelled       *Mark          `json:"cancelled,omitempty"`
	CancelledSeq    uint64         `json:"cancelled_seq,omitempty"`
	Accepted        *Mark          `json:"accepted,omitempty"`
	AcceptedAttempt AttemptID      `json:"accepted_attempt,omitempty"`
	AcceptedSeq     uint64         `json:"accepted_seq,omitempty"`
	Children        []TaskID       `json:"children,omitempty"` // tasks whose Parent is this task, in declaration order
	Attempts        []*Attempt     `json:"attempts,omitempty"`
	Winner          AttemptID      `json:"winner,omitempty"` // first attempt of current SpecRev that finished done
	Applied         bool           `json:"applied,omitempty"`
	AppliedIn       []ApplyReceipt `json:"applied_in,omitempty"` // per-checkout application receipts
}

// AppliedInCheckout reports whether a receipt exists for checkout.
func (t *Task) AppliedInCheckout(checkout string) bool {
	if t == nil {
		return false
	}
	if checkout == "" {
		return t.Applied
	}
	for _, r := range t.AppliedIn {
		if r.Checkout == checkout {
			return true
		}
	}
	return false
}

// LastAuthor returns the actor that most recently edited this task's spec,
// or its original creator if the spec has not been updated.
func (t *Task) LastAuthor() string {
	if t == nil {
		return ""
	}
	if t.UpdatedBy != "" {
		return t.UpdatedBy
	}
	return t.By
}

// SpecAt returns the task spec at revision rev, falling back to the current spec.
func (t *Task) SpecAt(rev uint64) TaskSpec {
	if rev == 0 || rev == t.SpecRev {
		return t.Spec
	}
	for i := len(t.PriorSpecs) - 1; i >= 0; i-- {
		if t.PriorSpecs[i].Seq == rev {
			return t.PriorSpecs[i].Spec
		}
	}
	return t.Spec
}

// Member is a named participant joined to a run.
type Member struct {
	ID       string       `json:"id"`
	ClientID string       `json:"client_id"`
	Status   MemberStatus `json:"status,omitempty"`
	Focus    string       `json:"focus,omitempty"`
	Scope    []string     `json:"scope,omitempty"`
	Checkout string       `json:"checkout,omitempty"`
	Rev      uint64       `json:"rev"`
	Joined   time.Time    `json:"joined"`
	Updated  time.Time    `json:"updated"`
	Left     *time.Time   `json:"left,omitempty"`
}

// Active reports whether the member is currently joined.
func (m *Member) Active() bool { return m != nil && m.Left == nil }

// PeerUpdate records one membership transition so other active sessions wake
// and discover joins, member updates, primary transfers, or departures.
type PeerUpdate struct {
	Seq    uint64       `json:"seq"`
	Time   time.Time    `json:"t"`
	Member string       `json:"member"`
	Status MemberStatus `json:"status,omitempty"`
	Action string       `json:"action"` // joined, updated, primary, left
	Focus  string       `json:"focus,omitempty"`
	Scope  []string     `json:"scope,omitempty"`
	Reason string       `json:"reason,omitempty"`
	By     string       `json:"by,omitempty"`
}

// ApplyReceipt records that a task's patch landed in a specific checkout.
type ApplyReceipt struct {
	Seq      uint64    `json:"seq"`
	Time     time.Time `json:"t"`
	By       string    `json:"by,omitempty"`
	Attempt  AttemptID `json:"attempt,omitempty"`
	Patch    Digest    `json:"patch"`
	Checkout string    `json:"checkout,omitempty"`
	Head     GitHash   `json:"head,omitempty"`
}

type Message struct {
	Seq  uint64    `json:"seq"` // seq of the event that posted it
	Time time.Time `json:"t"`
	MessagePosted
}

type Applied struct {
	Seq  uint64    `json:"seq,omitempty"`
	Time time.Time `json:"t"`
	By   string    `json:"by,omitempty"`
	IntegrationApplied
}

type checkKey struct {
	agent TaskID
	name  string
}

type boardStanding struct {
	validity     BoardValidity
	supersededBy string
}

// Run is the folded state of one run.
type Run struct {
	ID             RunID              `json:"id"`
	Spec           RunSpec            `json:"spec"`
	Base           Base               `json:"base"`
	Status         RunStatus          `json:"status"`
	Created        time.Time          `json:"created"`
	Closed         *Mark              `json:"closed,omitempty"`
	Seq            uint64             `json:"seq"` // seq of the last applied event
	Primary        string             `json:"primary,omitempty"`
	Members        map[string]*Member `json:"members,omitempty"`
	MemberOrder    []string           `json:"member_order,omitempty"`
	PeerUpdates    []PeerUpdate       `json:"peer_updates,omitempty"`
	Tasks          map[TaskID]*Task   `json:"tasks"`
	Order          []TaskID           `json:"order"` // declaration order
	Messages       []Message          `json:"messages,omitempty"`
	Applied        []Applied          `json:"applied,omitempty"`
	BoardChangeSeq map[string]uint64  `json:"board_change_seq,omitempty"` // replayable last validity-transition seq per board message ID

	attempts   map[AttemptID]*Attempt   // index over Tasks[*].Attempts
	messages   map[string]int           // message id -> index in Messages
	checks     map[checkKey]*Task       // run-owned checks by input agent and check name
	questions  map[TaskID][]int         // sender -> indexes in Messages, in posting order
	answered   map[string]bool          // answered question IDs
	hasBoard   bool                     // true once any AddrBoard message has been folded
	boardState map[string]boardStanding // last folded (validity, supersededBy) per board message ID
}
