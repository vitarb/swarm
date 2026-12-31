package model

import (
	"encoding/json"
	"fmt"
	"time"
)

type EventType string

const (
	EvRunCreated         EventType = "run.created"
	EvRunClosed          EventType = "run.closed"
	EvMemberJoined       EventType = "member.joined"
	EvMemberLeft         EventType = "member.left"
	EvTaskDeclared       EventType = "task.declared"
	EvTaskUpdated        EventType = "task.updated"
	EvTaskAccepted       EventType = "task.accepted"
	EvTaskCancelled      EventType = "task.cancelled"
	EvAttemptCreated     EventType = "attempt.created"
	EvAttemptPlaced      EventType = "attempt.placed"
	EvAttemptStarted     EventType = "attempt.started"
	EvAttemptLost        EventType = "attempt.lost"
	EvAttemptFinished    EventType = "attempt.finished"
	EvMessagePosted      EventType = "message.posted"
	EvIntegrationApplied EventType = "integration.applied"
)

// AllEventTypes lists every event type. Tests range over it so that a type
// added here without a body, a fold case and a transition test fails the suite.
var AllEventTypes = []EventType{
	EvRunCreated, EvRunClosed,
	EvMemberJoined, EvMemberLeft,
	EvTaskDeclared, EvTaskUpdated, EvTaskAccepted, EvTaskCancelled,
	EvAttemptCreated, EvAttemptPlaced, EvAttemptStarted, EvAttemptLost, EvAttemptFinished,
	EvMessagePosted, EvIntegrationApplied,
}

// Body is the typed payload of an event.
type Body interface{ EventType() EventType }

// Event is one record of a run's append-only log.
type Event struct {
	Seq   uint64    // per run, gapless from 1; assigned by the store
	Time  time.Time // stamped by the server
	Actor string    // ActorLead, ActorSystem, ActorTask(id) or ActorNode(id)
	Key   string    // idempotency key; empty if the event cannot be duplicated
	Body  Body
}

func (e Event) Type() EventType { return e.Body.EventType() }

type wireEvent struct {
	Seq   uint64          `json:"seq"`
	Time  time.Time       `json:"t"`
	Type  EventType       `json:"type"`
	Actor string          `json:"actor,omitempty"`
	Key   string          `json:"key,omitempty"`
	Body  json.RawMessage `json:"body"`
}

func (e Event) MarshalJSON() ([]byte, error) {
	if e.Body == nil {
		return nil, fmt.Errorf("model: event %d has no body", e.Seq)
	}
	body, err := json.Marshal(e.Body)
	if err != nil {
		return nil, err
	}
	return json.Marshal(wireEvent{e.Seq, e.Time, e.Body.EventType(), e.Actor, e.Key, body})
}

func (e *Event) UnmarshalJSON(data []byte) error {
	var w wireEvent
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	body, err := NewBody(w.Type)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(w.Body, body); err != nil {
		return fmt.Errorf("model: %s body: %w", w.Type, err)
	}
	*e = Event{Seq: w.Seq, Time: w.Time, Actor: w.Actor, Key: w.Key, Body: body}
	return nil
}

// NewBody returns an empty payload for an event type. Bodies are always
// handled as pointers.
func NewBody(t EventType) (Body, error) {
	switch t {
	case EvRunCreated:
		return &RunCreated{}, nil
	case EvRunClosed:
		return &RunClosed{}, nil
	case EvMemberJoined:
		return &MemberJoined{}, nil
	case EvMemberLeft:
		return &MemberLeft{}, nil
	case EvTaskDeclared:
		return &TaskDeclared{}, nil
	case EvTaskUpdated:
		return &TaskUpdated{}, nil
	case EvTaskAccepted:
		return &TaskAccepted{}, nil
	case EvTaskCancelled:
		return &TaskCancelled{}, nil
	case EvAttemptCreated:
		return &AttemptCreated{}, nil
	case EvAttemptPlaced:
		return &AttemptPlaced{}, nil
	case EvAttemptStarted:
		return &AttemptStarted{}, nil
	case EvAttemptLost:
		return &AttemptLost{}, nil
	case EvAttemptFinished:
		return &AttemptFinished{}, nil
	case EvMessagePosted:
		return &MessagePosted{}, nil
	case EvIntegrationApplied:
		return &IntegrationApplied{}, nil
	}
	return nil, fmt.Errorf("model: unknown event type %q", t)
}

// Base identifies the tree a run starts from.
type Base struct {
	Tree   GitHash `json:"tree"`           // the base's identity; every node verifies it
	Commit GitHash `json:"commit"`         // snapshot commit that carries the tree
	Head   GitHash `json:"head,omitempty"` // HEAD of the Lead's checkout, for display
	Dirty  bool    `json:"dirty"`          // the checkout had changes beyond HEAD
}

// MemberStatus describes how a named participant is currently working.
// Default routing responsibility is tracked separately by Run.Primary.
type MemberStatus string

const (
	MemberActive   MemberStatus = "active"
	MemberPlanning MemberStatus = "planning"
)

func (s MemberStatus) Valid() bool { return s == MemberActive || s == MemberPlanning }

// MemberJoined registers a participant or updates their status, focus, scope,
// or primary assignment on an open run.
type MemberJoined struct {
	ID       string       `json:"id"`
	ClientID string       `json:"client_id"`
	Status   MemberStatus `json:"status,omitempty"`
	Focus    string       `json:"focus,omitempty"`
	Scope    []string     `json:"scope,omitempty"`
	Checkout string       `json:"checkout,omitempty"`
	Primary  bool         `json:"primary,omitempty"`
}

// MemberLeft marks an active participant as departed from an open run.
type MemberLeft struct {
	ID     string `json:"id"`
	Reason string `json:"reason,omitempty"`
}

type RunCreated struct {
	Run     RunID         `json:"run"`
	Spec    RunSpec       `json:"spec"`
	Base    Base          `json:"base"`
	Primary *MemberJoined `json:"primary,omitempty"`
}

type RunClosed struct {
	Reason string `json:"reason,omitempty"`
}

type TaskDeclared struct {
	DefaultReason string   `json:"default_reason,omitempty"` // only on first use of an automatic default
	Spec          TaskSpec `json:"spec"`
}

type TaskUpdated struct {
	DefaultReason string   `json:"default_reason,omitempty"` // only on first use of an automatic default
	Task          TaskID   `json:"task"`
	Spec          TaskSpec `json:"spec"`
}

type TaskAccepted struct {
	Task    TaskID    `json:"task"`
	Attempt AttemptID `json:"attempt"`
	Reason  string    `json:"reason,omitempty"`
}

type TaskCancelled struct {
	Task   TaskID `json:"task"`
	Reason string `json:"reason,omitempty"`
}

// Input pins one dependency of an attempt: the exact attempt and patch it
// builds on. A later retry of the dependency cannot change it.
type Input struct {
	Task    TaskID    `json:"task"`
	Attempt AttemptID `json:"attempt"`
	Patch   Digest    `json:"patch,omitempty"` // empty when the dependency produced no patch
}

// OptionalInput dispositions record how an optional_ref producer settled when
// the consumer's attempt was created.
const (
	OptUsable    = "usable"    // producer won or was accepted
	OptPartial   = "partial"   // producer ended terminal non-done with advisory outputs (result.md or /publish/*)
	OptAbsent    = "absent"    // producer ended terminal non-done with no advisory outputs
	OptCancelled = "cancelled" // producer was cancelled
)

// OptionalInput pins one optional_ref dependency of an attempt at creation
// time. Automatic retries retain the pinned optional inputs so a later manual
// retry of the producer never mutates or faults the consumer.
type OptionalInput struct {
	Task        TaskID    `json:"task"`
	Attempt     AttemptID `json:"attempt,omitempty"`
	Disposition string    `json:"disposition"`
}

// Why an attempt was created.
const (
	CauseInitial = "initial"
	CauseRetry   = "retry"  // automatic, after an infrastructure failure
	CauseLost    = "lost"   // replaces an attempt marked lost
	CauseManual  = "manual" // requested by the Lead or the parent
)

type AttemptCreated struct {
	Task        TaskID          `json:"task"`
	Attempt     AttemptID       `json:"attempt"`
	Cause       string          `json:"cause"`
	SpecRev     uint64          `json:"spec_rev"`               // task SpecRev this attempt executes
	From        []Input         `json:"from,omitempty"`         // same order as the task's From
	Ref         []Input         `json:"ref,omitempty"`          // same order as the task's Ref
	OptionalRef []OptionalInput `json:"optional_ref,omitempty"` // same order as the task's OptionalRef
}

type AttemptPlaced struct {
	Attempt AttemptID `json:"attempt"`
	Node    NodeID    `json:"node"`
	Epoch   uint64    `json:"epoch"`           // the node agent's epoch at placement
	Model   string    `json:"model,omitempty"` // concrete node-local model selector when resolved from an alias
}

// BoardExposure records the exact immutable /inputs/_board.md snapshot that
// materialized for an attempt.
type BoardExposure struct {
	Through uint64   `json:"through"`
	IDs     []string `json:"ids,omitempty"`
	Bytes   int      `json:"bytes"`
	Omitted int      `json:"omitted,omitempty"`
}

type AttemptStarted struct {
	Attempt   AttemptID      `json:"attempt"`
	StartTree GitHash        `json:"start_tree"`
	Demoted   []TaskID       `json:"demoted,omitempty"` // from inputs skipped due to from_conflict=ref
	Board     *BoardExposure `json:"board,omitempty"`   // materialized run board snapshot, when instrumented
}

type AttemptLost struct {
	Attempt AttemptID `json:"attempt"`
	Reason  string    `json:"reason,omitempty"`
}

// Outcome is how an attempt ended.
type Outcome string

const (
	OutcomeDone          Outcome = "done"
	OutcomeFailed        Outcome = "failed"
	OutcomeTimedOut      Outcome = "timed_out"
	OutcomeOOM           Outcome = "oom"
	OutcomeStopped       Outcome = "stopped"
	OutcomeInputConflict Outcome = "input_conflict"
)

var AllOutcomes = []Outcome{
	OutcomeDone, OutcomeFailed, OutcomeTimedOut, OutcomeOOM, OutcomeStopped, OutcomeInputConflict,
}

// Failure codes. Error.Code says which part of the system ended the attempt
// and why; Error.Message is for people.
const (
	// Assigned by the server.
	FailAuthorization = "authorization" // no permission to dispatch this assignment
	FailUnschedulable = "unschedulable" // no node could take the task before the pending timeout
	FailLost          = "lost"          // its node went away and no replacement was left

	// Assigned by the node.
	FailInfra         = "infra"          // the node could not run the attempt; may be retried elsewhere
	FailPrepare       = "prepare"        // the harness could not be prepared on this node; retry only on another node
	FailInputConflict = "input_conflict" // the from results do not merge
	FailSetup         = "setup"          // the dependency setup command failed
	FailTimeout       = "timeout"        // the wall-clock limit
	FailOOM           = "oom"            // the memory limit
	FailStopped       = "stopped"        // a stop swarm asked for

	// Assigned by the supervisor, from what the worker did.
	FailExit        = "exit"         // the command exited non-zero
	FailResultError = "result-error" // the harness reported its own result as an error
	FailRefusal     = "refusal"      // the provider's safety/policy classifier refused the prompt or turn
	FailIncomplete  = "incomplete"   // the stream ended where its last answer may be partial
	FailNoOutput    = "no-output"    // the stream ended without an answer
)

// Failure explains a non-done outcome.
type Failure struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	Infra   bool   `json:"infra,omitempty"` // not the task's fault; eligible for automatic retry
}

// Usage is token usage as the harness reported it. A nil field means the
// harness did not report that number. Partial is set when usage was recovered
// from progress telemetry after an interrupted attempt without a final result.
type Usage struct {
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	// ReasoningTokens is an optional diagnostic subset of OutputTokens when
	// reported separately by a harness (excluded from TokenUsage.Total).
	ReasoningTokens *int64 `json:"reasoning_tokens,omitempty"`
	Partial         bool   `json:"partial,omitempty"`
}

type Metrics struct {
	DurationMS         int64   `json:"duration_ms"`
	AgentMS            *int64  `json:"agent_ms,omitempty"`             // harness execution duration excluding dependency setup
	ToolMS             *int64  `json:"tool_ms,omitempty"`              // exact union of active tool execution spans
	ToolTimingComplete bool    `json:"tool_timing_complete,omitempty"` // true when all tool spans balanced without truncation/orphans
	FirstEventMS       *int64  `json:"first_event_ms,omitempty"`       // ms from harness launch to first stdout line
	CPUSeconds         float64 `json:"cpu_seconds,omitempty"`
	PeakMemoryMiB      int     `json:"peak_memory_mib,omitempty"`
	Turns              int     `json:"turns,omitempty"`
	ToolCalls          int     `json:"tool_calls,omitempty"`
	ToolErrors         int     `json:"tool_errors,omitempty"`
	BoardRead          *bool   `json:"board_read,omitempty"` // tri-state: true=observed read of /inputs/_board.md, false=instrumented without read, nil=unknown/partial
	Partial            bool    `json:"partial,omitempty"`
}

// Patch is the cumulative diff from the run base to the result tree.
// Digest names the bytes a person reviews and approves. A zero-byte patch
// means the result tree equals the run base.
type Patch struct {
	Digest     Digest   `json:"digest"`
	Commit     GitHash  `json:"commit"` // result commit; its parent is the start commit
	Tree       GitHash  `json:"tree"`   // the tree after the patch
	Bytes      int64    `json:"bytes"`
	Files      int      `json:"files"`
	Insertions int      `json:"insertions"`
	Deletions  int      `json:"deletions"`
	Paths      []string `json:"paths,omitempty"` // changed file paths (sorted, capped at 64)
}

// File is a named artifact: a published file or a message attachment.
type File struct {
	Path   string `json:"path"`
	Digest Digest `json:"digest"`
	Size   int64  `json:"size"`
}

// CheckResult is the evidence of a check task.
type CheckResult struct {
	Name string `json:"name"`
	Exit int    `json:"exit"`
	Log  Digest `json:"log,omitempty"` // bounded combined output
}

// Pull records that an attempt merged another task's result into its
// workspace.
type Pull struct {
	Task    TaskID    `json:"task"`
	Attempt AttemptID `json:"attempt"`
	Tree    GitHash   `json:"tree"` // the pulled attempt's final tree
}

type AttemptFinished struct {
	Attempt   AttemptID    `json:"attempt"`
	Outcome   Outcome      `json:"outcome"`
	Exit      *int         `json:"exit,omitempty"`
	Error     *Failure     `json:"error,omitempty"`
	Metrics   Metrics      `json:"metrics"`
	Usage     Usage        `json:"usage"`
	Result    Digest       `json:"result,omitempty"` // the worker's final message
	Patch     *Patch       `json:"patch,omitempty"`  // nil for checks and for attempts that never started
	Check     *CheckResult `json:"check,omitempty"`
	Published []File       `json:"published,omitempty"`
	Pulled    []Pull       `json:"pulled,omitempty"`
}

type MessageKind string

const (
	MsgNote       MessageKind = "note"
	MsgQuestion   MessageKind = "question"
	MsgAnswer     MessageKind = "answer"
	MsgFinding    MessageKind = "finding"
	MsgWarning    MessageKind = "warning"
	MsgDecision   MessageKind = "decision"
	MsgRetraction MessageKind = "retraction"
)

// IsBoard reports whether k is a Run Blackboard publication kind.
func (k MessageKind) IsBoard() bool {
	switch k {
	case MsgFinding, MsgWarning, MsgDecision, MsgRetraction:
		return true
	}
	return false
}

// MessagePosted is one message between the Lead and tasks, or a Run Blackboard
// publication (To == AddrBoard, empty Recipients). For addressed messages, To
// is the address as written (AddrLead, AddrParent, AddrChildren, AddrPeers or
// a task id) and Recipients is what the server resolved it to when posted.
type MessagePosted struct {
	ID             string      `json:"id"`
	From           string      `json:"from"` // AddrLead, lead:<member>, or a task id
	To             string      `json:"to"`
	Recipients     []string    `json:"recipients,omitempty"`      // concrete deliverable addresses; empty for AddrBoard
	NotifyAttempts []AttemptID `json:"notify_attempts,omitempty"` // board-only: attempt-scoped active notification targets
	Kind           MessageKind `json:"kind"`
	ReplyTo        string      `json:"reply_to,omitempty"`
	Body           string      `json:"body,omitempty"`
	Artifacts      []File      `json:"artifacts,omitempty"`
	Attempt        AttemptID   `json:"attempt,omitempty"`    // originating attempt for worker board posts
	Track          string      `json:"track,omitempty"`      // exact coordination scope for board posts ("" = Lead run-wide)
	Supersedes     string      `json:"supersedes,omitempty"` // prior board message ID replaced or retracted
}

// IntegrationApplied records that a member applied a patch to a specific
// checkout. Applying a result finalizes the task and records a checkout receipt.
type IntegrationApplied struct {
	Tasks    []TaskID  `json:"tasks"`              // one task, or several merged in order
	Attempt  AttemptID `json:"attempt,omitempty"`  // deciding attempt whose patch was applied
	Patch    Digest    `json:"patch"`              // what was approved and applied
	Checkout string    `json:"checkout,omitempty"` // canonical <node>:<path> receiving the patch
	Head     GitHash   `json:"head,omitempty"`     // HEAD of the checkout it was applied to
}

func (*RunCreated) EventType() EventType         { return EvRunCreated }
func (*RunClosed) EventType() EventType          { return EvRunClosed }
func (*MemberJoined) EventType() EventType       { return EvMemberJoined }
func (*MemberLeft) EventType() EventType         { return EvMemberLeft }
func (*TaskDeclared) EventType() EventType       { return EvTaskDeclared }
func (*TaskUpdated) EventType() EventType        { return EvTaskUpdated }
func (*TaskAccepted) EventType() EventType       { return EvTaskAccepted }
func (*TaskCancelled) EventType() EventType      { return EvTaskCancelled }
func (*AttemptCreated) EventType() EventType     { return EvAttemptCreated }
func (*AttemptPlaced) EventType() EventType      { return EvAttemptPlaced }
func (*AttemptStarted) EventType() EventType     { return EvAttemptStarted }
func (*AttemptLost) EventType() EventType        { return EvAttemptLost }
func (*AttemptFinished) EventType() EventType    { return EvAttemptFinished }
func (*MessagePosted) EventType() EventType      { return EvMessagePosted }
func (*IntegrationApplied) EventType() EventType { return EvIntegrationApplied }
