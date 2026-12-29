// Package client is the Lead's side of swarm: a session that makes agents on
// swarm feel like local subagents. One call starts an agent (or an atomic
// batch graph), one call says everything needed to decide about it, one call
// applies its patch. Runs, snapshots, uploads and the server itself are
// handled behind these calls.
//
// The CLI and the MCP server are two faces of the same Lead interface, and
// the types here are what both show: their JSON field names are the names a
// Lead sees, so keep them short and plain.
package client

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/vitarb/swarm/internal/api"
	"github.com/vitarb/swarm/internal/model"
)

// Lead is everything a Lead does with its agents (15 clean single-verb actions).
type Lead interface {
	// Status returns compact run, repo-runs, cluster, members, agents, roles, flows, and fleet/budget state.
	Status(ctx context.Context, r StatusRequest) (*StatusResult, error)
	// JoinRun joins an active run, updates member status or focus/scope, or leaves.
	JoinRun(ctx context.Context, r JoinRunRequest) (*JoinRunResult, error)
	// Spawn starts one agent and returns at once.
	Spawn(ctx context.Context, r SpawnRequest) (*Agent, error)
	// SpawnBatch declares a graph of agents atomically in one run.
	SpawnBatch(ctx context.Context, r SpawnBatchRequest) (*SpawnBatchResult, error)
	// SpawnFlow expands a built-in flow or [flows.*] preset into an atomic DAG (or previews it).
	SpawnFlow(ctx context.Context, r SpawnFlowRequest) (*SpawnFlowResult, error)
	// Wait blocks until agents settle, a held gate becomes ready, a peer updates, or a message arrives.
	Wait(ctx context.Context, r WaitRequest) (*WaitResult, error)
	// Message sends a note to an agent or peer lead(s), or answers a worker question.
	Message(ctx context.Context, r MessageRequest) (*Message, error)
	// Inspect shows one aspect of an agent in full.
	Inspect(ctx context.Context, r InspectRequest) (*Inspection, error)
	// Update modifies or releases an unstarted (blocked/held) agent in place.
	Update(ctx context.Context, r UpdateRequest) (*Agent, error)
	// Retry starts a new attempt of a terminal non-done agent, with optional overrides.
	Retry(ctx context.Context, r RetryRequest) (*Agent, error)
	// Accept permanently promotes a terminal non-done agent's partial output.
	Accept(ctx context.Context, r AcceptRequest) (*Agent, error)
	// Cancel stops an agent and everything it started.
	Cancel(ctx context.Context, r CancelRequest) (*Agent, error)
	// Interrupt sends SIGINT to active child tool subprocesses of a running agent without killing the worker.
	Interrupt(ctx context.Context, r InterruptRequest) (*Agent, error)
	// Apply merges an agent's patch into the Lead's checkout.
	Apply(ctx context.Context, r ApplyRequest) (*ApplyResult, error)
	// CloseRun closes an open run once settled (or with Force on CLI).
	CloseRun(ctx context.Context, r CloseRunRequest) (*RunInfo, error)
}

// StatusRequest selects optional scope for Status.
type StatusRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	View    string `json:"view,omitempty"` // "" or "full" (default), or "progress" for compact run monitoring
}

// RunInfo describes one run in compact form.
type RunInfo struct {
	ID              string    `json:"id"`
	Goal            string    `json:"goal,omitempty"`
	Repo            string    `json:"repo,omitempty"`
	RepoKey         string    `json:"repo_key,omitempty"`
	Primary         string    `json:"primary,omitempty"`
	Status          string    `json:"status"`
	Scratch         bool      `json:"scratch,omitempty"`
	Created         time.Time `json:"created"`
	BaseHead        string    `json:"base_head,omitempty"`
	BaseDirty       bool      `json:"base_dirty,omitempty"`
	MaxTasks        int       `json:"max_tasks"`
	MaxParallel     int       `json:"max_parallel,omitempty"`
	Agents          int       `json:"agents"`
	BudgetRemaining int       `json:"budget_remaining"`
	Stages          []string  `json:"stages,omitempty"`
}

// OpenRunSummary summarizes an open run on the same session/checkout so
// concurrent sessions and peers can stay aware of parallel work.
type OpenRunSummary struct {
	ID         string         `json:"id"`
	Goal       string         `json:"goal,omitempty"`
	Repo       string         `json:"repo,omitempty"`
	Active     bool           `json:"active,omitempty"`
	Joined     bool           `json:"joined,omitempty"`
	Primary    string         `json:"primary,omitempty"`
	Scratch    bool           `json:"scratch,omitempty"`
	Stages     []string       `json:"stages,omitempty"`
	Agents     map[string]int `json:"agents,omitempty"`
	ReadyGates []string       `json:"ready_gates,omitempty"`
	BoardCount int            `json:"board_count,omitempty"`
	BoardSeq   uint64         `json:"board_seq,omitempty"`
}

// MemberInfo describes one active participant in a run.
type MemberInfo struct {
	ID       string    `json:"id"`
	Status   string    `json:"status,omitempty"`
	Primary  bool      `json:"primary,omitempty"`
	You      bool      `json:"you,omitempty"`
	Focus    string    `json:"focus,omitempty"`
	Scope    []string  `json:"scope,omitempty"`
	Checkout string    `json:"checkout,omitempty"`
	Rev      uint64    `json:"rev,omitempty"`
	LastSeen time.Time `json:"last_seen,omitzero"`
	Stale    bool      `json:"stale,omitempty"`
}

// PeerUpdateInfo surfaces a peer member join, update, primary transfer,
// or departure.
type PeerUpdateInfo struct {
	Run      string               `json:"run"`
	Seq      uint64               `json:"seq"`
	Member   string               `json:"member"`
	Status   string               `json:"status,omitempty"`
	Action   string               `json:"action"` // joined, updated, primary, left
	Focus    string               `json:"focus,omitempty"`
	Scope    []string             `json:"scope,omitempty"`
	Overlaps []model.ScopeOverlap `json:"overlaps,omitempty"`
	Time     time.Time            `json:"time"`
}

// RepoRunSummary summarizes an open run discovered on the same canonical RepoKey
// (across sibling worktrees or hosts).
type RepoRunSummary struct {
	ID         string              `json:"id"`
	Session    string              `json:"session,omitempty"`
	Goal       string              `json:"goal,omitempty"`
	Repo       string              `json:"repo,omitempty"`
	Primary    string              `json:"primary,omitempty"`
	Joined     bool                `json:"joined,omitempty"`
	Members    []api.MemberSummary `json:"members,omitempty"`
	Stages     []string            `json:"stages,omitempty"`
	Agents     map[string]int      `json:"agents,omitempty"`
	ReadyGates []string            `json:"ready_gates,omitempty"`
	BoardCount int                 `json:"board_count,omitempty"`
	BoardSeq   uint64              `json:"board_seq,omitempty"`
}

// ClusterRunSummary summarizes an open run on another repository so leads can
// see why shared local models or nodes are busy.
type ClusterRunSummary struct {
	ID      string         `json:"id"`
	Repo    string         `json:"repo,omitempty"`
	Goal    string         `json:"goal,omitempty"`
	Primary string         `json:"primary,omitempty"`
	Agents  map[string]int `json:"agents,omitempty"`
}

// FlowInfo describes one available built-in flow or [flows.<name>] preset.
type FlowInfo struct {
	Name        string `json:"name"`
	Flow        string `json:"flow,omitempty"`
	Description string `json:"description,omitempty"`
}

// JoinRunRequest joins an active run, updates member status or focus and
// scope, transfers primary, removes a stale member, or leaves.
type JoinRunRequest struct {
	Dir          string   `json:"dir,omitempty"`
	Session      string   `json:"session,omitempty"`
	Run          string   `json:"run,omitempty"`
	Name         string   `json:"name,omitempty"`
	Status       string   `json:"status,omitempty"` // active | planning
	Focus        string   `json:"focus,omitempty"`
	Scope        []string `json:"scope,omitempty"`
	Primary      bool     `json:"primary,omitempty"`
	Takeover     bool     `json:"takeover,omitempty"`
	ExpectedRev  uint64   `json:"expected_rev,omitempty"`
	Leave        bool     `json:"leave,omitempty"`
	RemoveMember string   `json:"remove_member,omitempty"`
}

// JoinRunResult reports the resulting membership, active peers, and any scope
// overlaps discovered on join or update.
type JoinRunResult struct {
	Run               string               `json:"run"`
	Left              bool                 `json:"left,omitempty"`
	Removed           string               `json:"removed,omitempty"`
	Primary           string               `json:"primary,omitempty"`
	Member            *MemberInfo          `json:"member,omitempty"`
	Members           []MemberInfo         `json:"members,omitempty"`
	Overlaps          []model.ScopeOverlap `json:"overlaps,omitempty"`
	OverlapsTruncated bool                 `json:"overlaps_truncated,omitempty"`
}

// RoleCandidateInfo exposes server-computed 4-axis operational economics and
// live run-aware capacity for one concrete candidate backing a role.
type RoleCandidateInfo struct {
	Node                  string   `json:"node"`
	Harness               string   `json:"harness"`
	Model                 string   `json:"model"`
	Locality              string   `json:"locality,omitempty"`
	QualityTier           string   `json:"quality_tier,omitempty"`
	SpeedTier             string   `json:"speed_tier,omitempty"`
	SpeedTierSource       string   `json:"speed_tier_source,omitempty"`
	Billing               string   `json:"billing,omitempty"`
	CostTier              string   `json:"cost_tier,omitempty"`
	BasketUSD             *float64 `json:"basket_usd,omitempty"`
	Availability          string   `json:"availability"`
	EffectiveFreeSlots    *int     `json:"effective_free_slots,omitempty"`
	TotalSlots            *int     `json:"total_slots,omitempty"`
	InferenceState        string   `json:"inference_state,omitempty"`
	InferenceBusy         *int     `json:"inference_busy,omitempty"`
	ParkedBlockers        []string `json:"parked_blockers,omitempty"`
	Samples               int      `json:"samples,omitempty"`
	Calibration           string   `json:"calibration,omitempty"`
	MedianWallS           float64  `json:"median_wall_s,omitempty"`
	EffectiveOutTokS      float64  `json:"effective_out_tok_s,omitempty"`
	TimeoutRate           float64  `json:"timeout_rate,omitempty"`
	RequiredCheckPassRate *float64 `json:"required_check_pass_rate,omitempty"`
	RequiredCheckCoverage int      `json:"required_check_coverage,omitempty"`
}

// RoleInfo describes one configured [roles.<name>] preset plus live candidate economics.
type RoleInfo struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Harness     string              `json:"harness,omitempty"`
	Model       string              `json:"model,omitempty"`
	Models      []string            `json:"models,omitempty"`
	Effort      string              `json:"effort,omitempty"`
	ReadOnly    *bool               `json:"read_only,omitempty"`
	MaxChildren *int                `json:"max_children,omitempty"`
	Node        string              `json:"node,omitempty"`
	Labels      map[string]string   `json:"labels,omitempty"`
	Candidates  []RoleCandidateInfo `json:"candidates,omitempty"`
}

// FleetHarness describes one harness offered by a node.
type FleetHarness struct {
	Ready         bool              `json:"ready"`
	Models        []string          `json:"models,omitempty"`
	DefaultModel  string            `json:"default_model,omitempty"`
	Aliases       map[string]string `json:"aliases,omitempty"`
	MaxConcurrent int               `json:"max_concurrent,omitempty"`
	Detail        string            `json:"detail,omitempty"`
}

// FleetModel summarizes live local inference residency and GPU exclusivity for one model on a node.
type FleetModel struct {
	Model          string   `json:"model"`
	State          string   `json:"state"`
	Slots          int      `json:"slots,omitempty"`
	Busy           int      `json:"busy,omitempty"`
	BusyUnknown    bool     `json:"busy_unknown,omitempty"`
	Queued         int      `json:"queued,omitempty"`
	ContextWindow  int      `json:"context_window,omitempty"`
	ParkedBlockers []string `json:"parked_blockers,omitempty"`
	GPUSlots       []string `json:"gpu_slots,omitempty"`
	GPUWildcard    bool     `json:"gpu_wildcard,omitempty"`
	GPUUnknown     bool     `json:"gpu_unknown,omitempty"`
}

// FleetNode summarizes one registered node's capacity and model/harness limits.
type FleetNode struct {
	ID           string                  `json:"id"`
	State        string                  `json:"state"`
	Priority     int                     `json:"priority,omitempty"`
	Labels       map[string]string       `json:"labels,omitempty"`
	CPU          float64                 `json:"cpu"`
	MemoryMiB    int                     `json:"memory_mib"`
	MaxTasks     int                     `json:"max_tasks"`
	FreeTasks    int                     `json:"free_tasks,omitempty"`
	Attempts     int                     `json:"attempts"`
	Waiting      int                     `json:"waiting,omitempty"`
	Updating     bool                    `json:"updating,omitempty"`
	Outdated     bool                    `json:"outdated,omitempty"`
	Problems     []string                `json:"problems,omitempty"`
	Harnesses    map[string]FleetHarness `json:"harnesses,omitempty"`
	ModelLimits  map[string]int          `json:"model_limits,omitempty"`
	ActiveModels []api.ActiveModel       `json:"active_models,omitempty"`
	Inference    []FleetModel            `json:"inference,omitempty"`
}

// BudgetInfo summarizes an in-sandbox manager's remaining delegation budget.
type BudgetInfo struct {
	MaxChildren             int `json:"max_children"`
	UsedChildren            int `json:"used_children"`
	RemainingChildren       int `json:"remaining_children"`
	EffectiveChildAllowance int `json:"effective_child_allowance"`
	RemainingRunBudget      int `json:"remaining_run_budget"`
	Depth                   int `json:"depth"`
	MaxDepth                int `json:"max_depth"`
}

// AttentionItem summarizes one unresolved Lead action on the focused run.
type AttentionItem struct {
	Kind       string `json:"kind"` // question, gate, failed, check, unapplied
	Agent      string `json:"agent"`
	Check      string `json:"check,omitempty"`
	QuestionID string `json:"question_id,omitempty"`
}

// StatusResult is the unified structured status view shared by `swarm status --json`
// and MCP `swarm_status`.
type StatusResult struct {
	Worker            *api.WorkerChoice    `json:"worker,omitempty"`
	Session           string               `json:"session"`
	RepoKey           string               `json:"repo_key,omitempty"`
	Run               *RunInfo             `json:"run,omitempty"`
	OpenRuns          []OpenRunSummary     `json:"open_runs,omitempty"`
	RepoRuns          []RepoRunSummary     `json:"repo_runs,omitempty"`
	Cluster           []ClusterRunSummary  `json:"cluster,omitempty"`
	Members           []MemberInfo         `json:"members,omitempty"`
	PeerUpdates       []PeerUpdateInfo     `json:"peer_updates,omitempty"`
	Overlaps          []model.ScopeOverlap `json:"overlaps,omitempty"`
	OverlapsTruncated bool                 `json:"overlaps_truncated,omitempty"`
	UnreadMessages    []Message            `json:"unread_messages,omitempty"`
	Board             []api.BoardEntry     `json:"board,omitempty"`
	BoardCount        int                  `json:"board_count,omitempty"`
	BoardSeq          uint64               `json:"board_seq,omitempty"`
	BoardOmitted      int                  `json:"board_omitted,omitempty"`
	Attention         []AttentionItem      `json:"attention,omitempty"`
	Agents            []Agent              `json:"agents"`
	Peers             []api.PeerRef        `json:"peers,omitempty"`
	Roles             []RoleInfo           `json:"roles,omitempty"`
	Flows             []FlowInfo           `json:"flows,omitempty"`
	Fleet             []FleetNode          `json:"fleet,omitempty"`
	FleetError        string               `json:"fleet_error,omitempty"`
	Leases            []api.Lease          `json:"leases,omitempty"`
	PolicyRev         uint64               `json:"policy_rev,omitempty"`
	ReplayCoverage    *api.ReplayCoverage  `json:"replay_coverage,omitempty"`
	Alerts            []api.InsightFinding `json:"alerts,omitempty"`
	Budget            *BudgetInfo          `json:"budget,omitempty"`
	Warnings          []string             `json:"warnings,omitempty"`
}

// SpawnRequest describes one agent. Only Task is required: everything else
// defaults from the named role (if any) and swarm.toml.
type SpawnRequest struct {
	Dir         string `json:"dir,omitempty"`          // checkout path; defaults to the MCP/CLI directory
	Session     string `json:"session,omitempty"`      // session name; defaults to the MCP/CLI session
	Goal        string `json:"goal,omitempty"`         // run goal when creating a new run
	NewRun      bool   `json:"new_run,omitempty"`      // explicitly start a fresh run
	Run         string `json:"run,omitempty"`          // target a specific open run
	MaxTasks    int    `json:"max_tasks,omitempty"`    // run agent cap when creating a new run
	MaxParallel *int   `json:"max_parallel,omitempty"` // max concurrent running agents when creating a new run
	Workspace   string `json:"workspace,omitempty"`    // "" (repo checkout) or "none" (scratch run outside git)
	Lease       string `json:"lease,omitempty"`        // optional pre-acquired lease ID to bind before declaring tasks

	Task     string `json:"task"`               // the agent's whole assignment
	ID       string `json:"id,omitempty"`       // its name in this session; generated when empty
	Title    string `json:"title,omitempty"`    // a short label; the task's first line when empty
	Role     string `json:"role,omitempty"`     // named [roles.<name>] preset
	Stage    string `json:"stage,omitempty"`    // phase label (e.g. scout, plan, build, review)
	Track    string `json:"track,omitempty"`    // logical workstream/wave grouping for peer isolation
	Isolated bool   `json:"isolated,omitempty"` // opt out of sibling peers broadcast & discovery
	Hold     bool   `json:"hold,omitempty"`     // wait at a gate until released via update
	Key      string `json:"key,omitempty"`      // optional server idempotency key
	Harness  string `json:"harness,omitempty"`  // claude, codex, agy or pi
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`

	// From names agents whose results this one starts from.
	From         []string `json:"from,omitempty"`
	FromConflict string   `json:"from_conflict,omitempty"`
	// Ref names agents whose published files this one may read.
	Ref []string `json:"ref,omitempty"`
	// OptionalRef names advisory agents whose result.md and /publish/* files
	// are mounted best-effort once settled (usable, partial, absent, or cancelled).
	OptionalRef []string `json:"optional_ref,omitempty"`
	// DiffBase is a git ref or "run_base" whose immutable diff against the
	// task's snapshot base is mounted under /inputs/_diff/ (tasks without from).
	DiffBase string `json:"diff_base,omitempty"`
	// InputFiles are local host files (PATH or DEST=PATH) uploaded as immutable
	// artifacts and mounted read-only under /inputs/_files/.
	InputFiles []string `json:"input_files,omitempty"`

	// ReadOnly mounts /workspace read-only, skips post-agent checks, and produces
	// no patch. Pointer preserves explicit false over a role's read_only = true.
	ReadOnly *bool `json:"read_only,omitempty"`
	// SkipChecks skips post-agent run checks on this task (useful for
	// intermediate fan-out slices whose combined tree is checked downstream).
	SkipChecks bool `json:"skip_checks,omitempty"`
	// MaxChildren lets the agent delegate to that many agents of its own.
	// Pointer preserves explicit 0 over a role's max_children > 0.
	MaxChildren *int `json:"max_children,omitempty"`
	// ChildRole is the default role inherited by agent children when they omit
	// role and harness (propagated to delegating sub-leads when omitted).
	ChildRole      string            `json:"child_role,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	CPU            float64           `json:"cpu,omitempty"`
	MemoryMiB      int               `json:"memory_mib,omitempty"`
	Node           string            `json:"node,omitempty"`   // run on this node
	Labels         map[string]string `json:"labels,omitempty"` // run on a node with these labels
}

// BatchTaskSpec is one task inside SpawnBatchRequest.
type BatchTaskSpec struct {
	ID             string            `json:"id,omitempty"`
	Title          string            `json:"title,omitempty"`
	Task           string            `json:"task"`
	Role           string            `json:"role,omitempty"`
	Stage          string            `json:"stage,omitempty"`
	Track          string            `json:"track,omitempty"`
	Isolated       bool              `json:"isolated,omitempty"`
	Hold           bool              `json:"hold,omitempty"`
	DiffBase       string            `json:"diff_base,omitempty"`
	InputFiles     []string          `json:"input_files,omitempty"`
	Harness        string            `json:"harness,omitempty"`
	Model          string            `json:"model,omitempty"`
	Effort         string            `json:"effort,omitempty"`
	From           []string          `json:"from,omitempty"`
	FromConflict   string            `json:"from_conflict,omitempty"`
	Ref            []string          `json:"ref,omitempty"`
	OptionalRef    []string          `json:"optional_ref,omitempty"`
	ReadOnly       *bool             `json:"read_only,omitempty"`
	SkipChecks     bool              `json:"skip_checks,omitempty"`
	MaxChildren    *int              `json:"max_children,omitempty"`
	ChildRole      string            `json:"child_role,omitempty"`
	ChildResources model.Resources   `json:"child_resources,omitzero"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	CPU            float64           `json:"cpu,omitempty"`
	MemoryMiB      int               `json:"memory_mib,omitempty"`
	Node           string            `json:"node,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
}

// SpawnBatchRequest declares a graph of agents atomically in one run.
type SpawnBatchRequest struct {
	Dir         string          `json:"dir,omitempty"`
	Session     string          `json:"session,omitempty"`
	Goal        string          `json:"goal,omitempty"`
	NewRun      bool            `json:"new_run,omitempty"`
	Run         string          `json:"run,omitempty"`
	MaxTasks    int             `json:"max_tasks,omitempty"`
	MaxParallel *int            `json:"max_parallel,omitempty"`
	Workspace   string          `json:"workspace,omitempty"`
	Lease       string          `json:"lease,omitempty"`
	Key         string          `json:"key,omitempty"`
	Tasks       []BatchTaskSpec `json:"tasks"`
}

// SpawnBatchResult is the result of an atomic batch spawn.
type SpawnBatchResult struct {
	Run      string   `json:"run"`
	Agents   []Agent  `json:"agents"`
	Warnings []string `json:"warnings,omitempty"`
}

// FlowResources specifies optional sandbox resource overrides for a flow step
// or slice. Zero fields inherit from wider flow defaults, roles, or swarm.toml.
type FlowResources struct {
	CPU            float64 `json:"cpu,omitempty"`
	MemoryMiB      int     `json:"memory_mib,omitempty"`
	TimeoutSeconds int     `json:"timeout_seconds,omitempty"`
}

// FlowSlice is one parallel worker slice (implement-accept) or advisory work
// item (implement-concurrent) in SpawnFlowRequest.
type FlowSlice struct {
	ID             string  `json:"id,omitempty"`
	Task           string  `json:"task"`
	Role           string  `json:"role,omitempty"`
	Harness        string  `json:"harness,omitempty"`
	Model          string  `json:"model,omitempty"`
	Effort         string  `json:"effort,omitempty"`
	CPU            float64 `json:"cpu,omitempty"`
	MemoryMiB      int     `json:"memory_mib,omitempty"`
	TimeoutSeconds int     `json:"timeout_seconds,omitempty"`
}

// SpawnFlowRequest expands a built-in DAG recipe (implement-accept,
// implement-concurrent) or [flows.<name>] preset into an atomic batch.
type SpawnFlowRequest struct {
	Dir            string                   `json:"dir,omitempty"`
	Session        string                   `json:"session,omitempty"`
	Flow           string                   `json:"flow"`
	Task           string                   `json:"task"`
	Prefix         string                   `json:"prefix,omitempty"`
	Harness        string                   `json:"harness,omitempty"`
	Slices         []FlowSlice              `json:"slices,omitempty"`
	Roles          map[string]string        `json:"roles,omitempty"`
	CPU            float64                  `json:"cpu,omitempty"`
	MemoryMiB      int                      `json:"memory_mib,omitempty"`
	TimeoutSeconds int                      `json:"timeout_seconds,omitempty"`
	StepResources  map[string]FlowResources `json:"step_resources,omitempty"`
	Gate           *bool                    `json:"gate,omitempty"`
	From           []string                 `json:"from,omitempty"`
	Ref            []string                 `json:"ref,omitempty"`
	Workspace      string                   `json:"workspace,omitempty"`
	Preview        bool                     `json:"preview,omitempty"`
	Goal           string                   `json:"goal,omitempty"`
	MaxTasks       int                      `json:"max_tasks,omitempty"`
	MaxParallel    *int                     `json:"max_parallel,omitempty"`
	NewRun         bool                     `json:"new_run,omitempty"`
	Run            string                   `json:"run,omitempty"`
	Lease          string                   `json:"lease,omitempty"`
	Key            string                   `json:"key,omitempty"`
}

// FlowTaskPreview summarizes one expanded task returned by SpawnFlow(preview: true).
type FlowTaskPreview struct {
	ID             string          `json:"id"`
	Title          string          `json:"title"`
	Role           string          `json:"role,omitempty"`
	Stage          string          `json:"stage,omitempty"`
	Track          string          `json:"track,omitempty"`
	Harness        string          `json:"harness,omitempty"`
	Model          string          `json:"model,omitempty"`
	Models         []string        `json:"models,omitempty"`
	Effort         string          `json:"effort,omitempty"`
	ReadOnly       bool            `json:"read_only,omitempty"`
	SkipChecks     bool            `json:"skip_checks,omitempty"`
	Hold           bool            `json:"hold,omitempty"`
	Isolated       bool            `json:"isolated,omitempty"`
	MaxChildren    int             `json:"max_children,omitempty"`
	ChildRole      string          `json:"child_role,omitempty"`
	ChildResources model.Resources `json:"child_resources,omitzero"`
	CPU            float64         `json:"cpu,omitempty"`
	MemoryMiB      int             `json:"memory_mib,omitempty"`
	TimeoutSeconds int             `json:"timeout_seconds,omitempty"`
	From           []string        `json:"from,omitempty"`
	FromConflict   string          `json:"from_conflict,omitempty"`
	Ref            []string        `json:"ref,omitempty"`
	OptionalRef    []string        `json:"optional_ref,omitempty"`
}

// SpawnFlowResult is returned by SpawnFlow (both preview and real declarations).
type SpawnFlowResult struct {
	Worker                    *api.WorkerChoice `json:"worker,omitempty"`
	Run                       string            `json:"run,omitempty"`
	Flow                      string            `json:"flow"`
	Prefix                    string            `json:"prefix"`
	Preview                   bool              `json:"preview,omitempty"`
	TaskCount                 int               `json:"task_count"`
	PotentialFirstGenChildren int               `json:"potential_first_gen_children,omitempty"`
	RemainingBudget           int               `json:"remaining_budget,omitempty"`
	EffectiveChildAllowance   int               `json:"effective_child_allowance,omitempty"`
	Tasks                     []FlowTaskPreview `json:"tasks,omitempty"`
	Agents                    []Agent           `json:"agents,omitempty"`
	Warnings                  []string          `json:"warnings,omitempty"`
}

// UpdateRequest edits or releases an unstarted (blocked/held) agent in place.
type UpdateRequest struct {
	Dir            string             `json:"dir,omitempty"`
	Session        string             `json:"session,omitempty"`
	Run            string             `json:"run,omitempty"`
	ID             string             `json:"id"`
	ExpectedRev    uint64             `json:"expected_rev,omitempty"`
	Title          *string            `json:"title,omitempty"`
	Role           *string            `json:"role,omitempty"`
	Stage          *string            `json:"stage,omitempty"`
	Harness        *string            `json:"harness,omitempty"`
	Model          *string            `json:"model,omitempty"`
	Effort         *string            `json:"effort,omitempty"`
	Task           *string            `json:"task,omitempty"`
	PromptAppend   string             `json:"prompt_append,omitempty"`
	From           *[]string          `json:"from,omitempty"`
	FromConflict   *string            `json:"from_conflict,omitempty"`
	Ref            *[]string          `json:"ref,omitempty"`
	OptionalRef    *[]string          `json:"optional_ref,omitempty"`
	DiffBase       *string            `json:"diff_base,omitempty"`
	MaxChildren    *int               `json:"max_children,omitempty"`
	TimeoutSeconds *int               `json:"timeout_seconds,omitempty"`
	CPU            *float64           `json:"cpu,omitempty"`
	MemoryMiB      *int               `json:"memory_mib,omitempty"`
	Node           *string            `json:"node,omitempty"`
	Labels         *map[string]string `json:"labels,omitempty"`
	Hold           *bool              `json:"hold,omitempty"`
}

// RetryRequest retries a terminal non-done agent with optional spec overrides.
type RetryRequest struct {
	Dir            string             `json:"dir,omitempty"`
	Session        string             `json:"session,omitempty"`
	Run            string             `json:"run,omitempty"`
	ID             string             `json:"id"`
	Title          *string            `json:"title,omitempty"`
	Role           *string            `json:"role,omitempty"`
	Harness        *string            `json:"harness,omitempty"`
	Model          *string            `json:"model,omitempty"`
	Effort         *string            `json:"effort,omitempty"`
	Task           *string            `json:"task,omitempty"`
	PromptAppend   string             `json:"prompt_append,omitempty"`
	FromConflict   *string            `json:"from_conflict,omitempty"`
	TimeoutSeconds *int               `json:"timeout_seconds,omitempty"`
	CPU            *float64           `json:"cpu,omitempty"`
	MemoryMiB      *int               `json:"memory_mib,omitempty"`
	Node           *string            `json:"node,omitempty"`
	Labels         *map[string]string `json:"labels,omitempty"`
}

// AcceptRequest permanently promotes a terminal non-done agent's partial output.
type AcceptRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	ID      string `json:"id"`
	Attempt string `json:"attempt,omitempty"` // optional; defaults to deciding attempt
	Reason  string `json:"reason,omitempty"`
}

// CloseRunRequest closes an open run.
type CloseRunRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Force   bool   `json:"force,omitempty"` // CLI only
}

// ApplyReceiptInfo records one checkout into which an agent's patch was applied.
type ApplyReceiptInfo struct {
	Checkout string    `json:"checkout,omitempty"`
	By       string    `json:"by,omitempty"`
	Attempt  string    `json:"attempt,omitempty"`
	Time     time.Time `json:"time"`
}

// Agent is what a Lead needs to know about one agent to decide what to do
// next. Fields that do not apply are left out.
type Agent struct {
	Warnings        []string `json:"warnings,omitempty"`
	ID              string   `json:"id"`
	Run             string   `json:"run"`
	Title           string   `json:"title,omitempty"`
	Role            string   `json:"role,omitempty"`
	Stage           string   `json:"stage,omitempty"`
	Track           string   `json:"track,omitempty"`
	By              string   `json:"by,omitempty"`
	ProposedBy      string   `json:"proposed_by,omitempty"`
	LastAuthor      string   `json:"last_author,omitempty"`
	Hold            bool     `json:"hold,omitempty"`
	ReadyGate       bool     `json:"ready_gate,omitempty"`
	Accepted        bool     `json:"accepted,omitempty"`
	AcceptedReason  string   `json:"accepted_reason,omitempty"`
	SpecRev         uint64   `json:"spec_rev,omitempty"`
	EffectiveBase   string   `json:"effective_base,omitempty"`
	Harness         string   `json:"harness,omitempty"`
	Model           string   `json:"model,omitempty"`
	Models          []string `json:"models,omitempty"`
	ResolvedModel   string   `json:"resolved_model,omitempty"` // concrete node-local model when Model resolved from an alias or models list
	Effort          string   `json:"effort,omitempty"`
	ReadOnly        bool     `json:"read_only,omitempty"`
	Parent          string   `json:"parent,omitempty"` // the agent that started it; empty for the Lead's own
	From            []string `json:"from,omitempty"`
	Ref             []string `json:"ref,omitempty"`
	OptionalRef     []string `json:"optional_ref,omitempty"`
	Demoted         []string `json:"demoted,omitempty"`          // from inputs demoted by from_conflict=ref
	Node            string   `json:"node,omitempty"`             // the deciding attempt's node
	PlacementReason string   `json:"placement_reason,omitempty"` // decision-time explanation of why this node was chosen
	Includes        []string `json:"includes,omitempty"`         // unapplied inputs that would land with this patch

	// State is blocked, pending, placed, running, done, failed, timed_out,
	// oom, stopped, input_conflict or cancelled.
	State string `json:"state"`
	// Settled: nothing more will happen on its own. The agent has finished
	// and so have its checks, or it is blocked on a dead upstream task.
	Settled bool `json:"settled"`
	// HasActiveAttempts is true while any non-lost attempt of this task has not
	// yet delivered its terminal receipt (including after cancellation).
	HasActiveAttempts bool `json:"has_active_attempts,omitempty"`
	// Why says, in one line, why it is not running yet or why it did not
	// end as done.
	Why          string `json:"why,omitempty"`
	RetryBlocked string `json:"retry_blocked,omitempty"` // reason a failed agent cannot be retried

	Activity    *Activity          `json:"activity,omitempty"`     // while it runs
	Summary     string             `json:"summary,omitempty"`      // the start of its final answer; view "result" has all of it
	ResultReady bool               `json:"result_ready,omitempty"` // true when a final answer is stored and omitted from compact view; use inspect_agent(view:"result")
	Patch       *Patch             `json:"patch,omitempty"`
	Published   []string           `json:"published,omitempty"` // paths written to /publish/; view "files" reads them
	Checks      []Check            `json:"checks,omitempty"`    // the checks run on its result
	Applied     bool               `json:"applied,omitempty"`   // its patch was applied to at least one checkout
	AppliedHere bool               `json:"applied_here,omitempty"`
	AppliedIn   []ApplyReceiptInfo `json:"applied_in,omitempty"`

	Children  map[string]int `json:"children,omitempty"`  // agents it started, counted by state
	Questions []Message      `json:"questions,omitempty"` // questions it asked the Lead that have no answer yet

	Attempts      int             `json:"attempts,omitempty"`       // more than 1 after a retry
	Seconds       int             `json:"seconds,omitempty"`        // how long it ran
	TokenReported bool            `json:"token_reported,omitempty"` // distinguishes a reported zero from no data
	TokenPartial  bool            `json:"token_partial,omitempty"`  // incomplete or recovered usage
	Tokens        int64           `json:"tokens,omitempty"`         // total processed tokens, normalized per harness
	Turns         int             `json:"turns,omitempty"`
	ToolCalls     int             `json:"tool_calls,omitempty"`
	ToolErrors    int             `json:"tool_errors,omitempty"`
	Usage         *api.TokenUsage `json:"usage,omitempty"` // normalized token breakdown (uncached input, output, cache read/write)
}

// Activity is what a running agent is doing right now.
type Activity struct {
	Node              string   `json:"node,omitempty"`
	Phase             string   `json:"phase,omitempty"` // preparing, thinking, tool, writing, waiting, ...
	Doing             string   `json:"doing,omitempty"` // its last action, one line
	Quiet             int      `json:"quiet_seconds,omitempty"`
	Waiting           bool     `json:"waiting,omitempty"` // blocked on its own agents or on an answer
	ActiveTool        string   `json:"active_tool,omitempty"`
	ActiveToolSeconds int      `json:"active_tool_seconds,omitempty"`
	ActiveToolCount   int      `json:"active_tool_count,omitempty"`
	EditedFiles       []string `json:"edited_files,omitempty"` // observed repo-relative paths recently edited (bounded sample)
	EditCount         int      `json:"edit_count,omitempty"`   // observed successful edit operations in this attempt
}

// Patch is an agent's deliverable in brief. SHA is what apply expects.
type Patch struct {
	SHA        string   `json:"sha"`
	Files      int      `json:"files"`
	Insertions int      `json:"insertions"`
	Deletions  int      `json:"deletions"`
	Paths      []string `json:"paths,omitempty"`
}

// Check is the result of one check on an agent's result.
type Check struct {
	Name   string `json:"name"`
	State  string `json:"state"`            // pending, running, done (passed), failed, ...
	Exit   *int   `json:"exit,omitempty"`   // the command's exit code once it ran
	Reason string `json:"reason,omitempty"` // why the check is waiting or could not run to completion
	// Advisory: not required, so its failure is shown but does not block
	// applying the patch.
	Advisory bool `json:"advisory,omitempty"`
}

// Message is a note, question, answer, or Run Blackboard publication.
type Message struct {
	ID         string    `json:"id"`
	Run        string    `json:"run,omitempty"`
	From       string    `json:"from"` // an agent id, "lead", or "lead:<member>"
	To         string    `json:"to,omitempty"`
	Kind       string    `json:"kind"` // note, question, answer, finding, warning, decision, retraction
	ReplyTo    string    `json:"reply_to,omitempty"`
	Attempt    string    `json:"attempt,omitempty"`
	Track      string    `json:"track,omitempty"`
	Supersedes string    `json:"supersedes,omitempty"`
	Validity   string    `json:"validity,omitempty"`
	Notified   int       `json:"notified,omitempty"`
	Body       string    `json:"body"`
	Time       time.Time `json:"time"`
}

// WaitRequest says what to wait for. With no IDs it is every agent of the
// session not yet reported as settled, which is what a Lead wants in a loop.
type WaitRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	// Run waits on one run explicitly (read-only for a Lead: any run the
	// operator token can read, without joining it). Attempts stay pinned to
	// their own run.
	Run  string   `json:"run,omitempty"`
	IDs  []string `json:"ids,omitempty"`
	View string   `json:"view,omitempty"` // "" or "full" (default), or "progress" (skips answer artifact reads)
	// All waits until every one of them has settled. The default returns as
	// soon as one settles. Either way a new message, peer update, stall, or
	// ready gate wakes the wait immediately.
	All bool `json:"all,omitempty"`
	// WaitMessages blocks for incoming peer notes, questions, peer updates, or
	// proposed gates even when the caller has zero active tasks (e.g. a joined
	// planning member coordinating with a lead).
	WaitMessages bool `json:"wait_messages,omitempty"`
	// TimeoutSeconds bounds the call; 0 means 10 minutes.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// StallSeconds wakes the wait early when any running, non-waiting agent
	// has produced no output for at least this many seconds (0 uses
	// defaults.wait_stall_seconds; negative values disable it). Repeated waits
	// on owned runs re-alert at most once per StallSeconds per attempt.
	StallSeconds int `json:"stall_seconds,omitempty"`
	// OnProgress receives compact single-line live progress summaries while
	// Wait is blocked (used by MCP progress notifications). Never serialized.
	OnProgress func(string) `json:"-"`
}

// WaitResult is what happened. An agent appears in Settled once per session
// unless it is asked for by id.
type WaitResult struct {
	Settled      []Agent          `json:"settled,omitempty"`
	Running      []Agent          `json:"running,omitempty"`       // not settled yet, in brief
	Gates        []Agent          `json:"gates,omitempty"`         // held agents whose upstream inputs are ready for release
	Stalled      []Agent          `json:"stalled,omitempty"`       // running agents quiet >= StallSeconds
	Messages     []Message        `json:"messages,omitempty"`      // new for the Lead; answer a question with its id as reply_to
	Board        []api.BoardEntry `json:"board,omitempty"`         // unseen Run Blackboard updates (new entries and validity/retraction changes) on an independent cursor
	BoardOmitted int              `json:"board_omitted,omitempty"` // older routine board entries skipped by the 16-entry bounded digest (use `swarm messages --board` to inspect all)
	PeerUpdates  []PeerUpdateInfo `json:"peer_updates,omitempty"`  // peer member joins, focus/scope updates, promotions, or departures
	TimedOut     bool             `json:"timed_out,omitempty"`
	// Note says, when there was nothing to wait for, so an empty result
	// is not mistaken for one to poll again.
	Note string `json:"note,omitempty"`
}

// MessageRequest sends Text to an agent, peer lead(s), or the Run Blackboard
// ("board"). ReplyTo makes it the answer to a question, which is what unblocks
// an agent that asked one.
type MessageRequest struct {
	Dir          string `json:"dir,omitempty"`
	Session      string `json:"session,omitempty"`
	Run          string `json:"run,omitempty"`
	To           string `json:"to"`
	Kind         string `json:"kind,omitempty"` // note (default) or board kind: finding, warning, decision, retraction
	Text         string `json:"text"`
	ReplyTo      string `json:"reply_to,omitempty"`
	Track        string `json:"track,omitempty"`         // board track scope ("" = Lead run-wide)
	Supersedes   string `json:"supersedes,omitempty"`    // prior board message ID replaced or retracted
	NotifyActive bool   `json:"notify_active,omitempty"` // with board post: also notify active eligible attempts
}

// MessagesRequest lists recorded messages for a run (open or closed).
type MessagesRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	Task    string `json:"task,omitempty"`  // optional filter: sender, target, or recipient matches task id
	Board   bool   `json:"board,omitempty"` // show only Run Blackboard entries
	Limit   int    `json:"limit,omitempty"` // optional tail cap (>0 returns at most the newest Limit messages)
}

// MessagesResult is the chronological message log of one run.
type MessagesResult struct {
	Run      string    `json:"run"`
	Messages []Message `json:"messages"`
}

// Views of an agent.
const (
	ViewStatus  = "status"  // the Agent, and every attempt's outcome
	ViewPrompt  = "prompt"  // its current stored task prompt (including unstarted held gates)
	ViewDiff    = "diff"    // its patch
	ViewResult  = "result"  // its final answer in full
	ViewLog     = "log"     // what it did, step by step, and its stderr if it failed
	ViewChecks  = "checks"  // the output of its checks, failed ones first
	ViewFiles   = "files"   // what it published; with Path, one file's content
	ViewHandoff = "handoff" // selected attempt, checks, patch and published path samples, and a short report
	ViewHistory = "history" // current waits, actions and milestones in its run
)

// Views lists the views in the order help shows them.
var Views = []string{ViewStatus, ViewPrompt, ViewDiff, ViewResult, ViewLog, ViewChecks, ViewFiles, ViewHistory, ViewHandoff}

type InspectRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	// Run scopes the lookup to a run (read-only): a bare ID resolves within
	// it, and a qualified "<other-run>/<task>" ID conflicts with it.
	Run     string `json:"run,omitempty"`
	ID      string `json:"id"`
	View    string `json:"view,omitempty"`    // status when empty
	Path    string `json:"path,omitempty"`    // with view files
	Attempt int    `json:"attempt,omitempty"` // optional 1-based attempt number; 0 = deciding attempt
	// MaxBytes bounds Text; 0 means 60000. A log is cut at its start, so
	// its end is always shown; everything else is cut at its end.
	MaxBytes int  `json:"max_bytes,omitempty"`
	Verbose  bool `json:"verbose,omitempty"` // with view log: show full captured shell output tails and fast tool durations
	Live     bool `json:"live,omitempty"`    // with view diff: capture a live working-tree diff from a running attempt
	Stat     bool `json:"stat,omitempty"`    // with view diff: return a compact per-file +/- diffstat summary instead of the full patch
}

// Inspection is one view. Text is ready to read.
type Inspection struct {
	Agent     *Agent    `json:"agent,omitempty"`    // view status
	Attempts  []Attempt `json:"attempts,omitempty"` // view status: every attempt, oldest first
	Text      string    `json:"text,omitempty"`
	Files     []File    `json:"files,omitempty"` // view files without a path
	Truncated bool      `json:"truncated,omitempty"`
	Bytes     int64     `json:"bytes,omitempty"` // the full size when truncated
}

// Attempt is the canonical per-attempt receipt for one execution of an agent.
// An agent has several after retries, or when a node was lost under it.
type Attempt struct {
	N              int             `json:"n"`
	ID             string          `json:"id,omitempty"`
	SpecRev        uint64          `json:"spec_rev,omitempty"`
	Cause          string          `json:"cause,omitempty"`
	Role           string          `json:"role,omitempty"`
	Harness        string          `json:"harness,omitempty"`
	Model          string          `json:"model,omitempty"`
	RequestedModel string          `json:"requested_model,omitempty"` // logical alias requested when Model resolved to a concrete selector
	Effort         string          `json:"effort,omitempty"`
	CPU            float64         `json:"cpu,omitempty"`
	MemoryMiB      int             `json:"memory_mib,omitempty"`
	TimeoutSeconds int             `json:"timeout_seconds,omitempty"`
	EffectiveBase  string          `json:"effective_base,omitempty"`
	Demoted        []string        `json:"demoted,omitempty"`
	Node           string          `json:"node,omitempty"`
	Phase          string          `json:"phase,omitempty"` // created, placed, running, finished
	Outcome        string          `json:"outcome"`         // done, failed, timed_out, ...; its phase while it runs
	ErrorCode      string          `json:"error_code,omitempty"`
	Exit           *int            `json:"exit,omitempty"`
	Lost           bool            `json:"lost,omitempty"`
	LostAt         *time.Time      `json:"lost_at,omitempty"`
	CreatedAt      time.Time       `json:"created_at,omitzero"`
	PlacedAt       time.Time       `json:"placed_at,omitzero"`
	StartedAt      time.Time       `json:"started_at,omitzero"`
	FinishedAt     time.Time       `json:"finished_at,omitzero"`
	QueueMS        *int64          `json:"queue_ms,omitempty"`
	DurationMS     *int64          `json:"duration_ms,omitempty"`
	Seconds        int             `json:"seconds,omitempty"` // how long it ran; absent when it never started
	Reason         string          `json:"reason,omitempty"`  // why it did not end done, when there is more to say
	TokenReported  bool            `json:"token_reported,omitempty"`
	TokenPartial   bool            `json:"token_partial,omitempty"`
	Tokens         int64           `json:"tokens,omitempty"`
	Usage          *api.TokenUsage `json:"usage,omitempty"`
	Turns          int             `json:"turns,omitempty"`
	ToolCalls      int             `json:"tool_calls,omitempty"`
	ToolErrors     int             `json:"tool_errors,omitempty"`
	CPUSeconds     *float64        `json:"cpu_seconds,omitempty"`
	PeakMemoryMiB  *int            `json:"peak_memory_mib,omitempty"`
	MetricsPartial bool            `json:"metrics_partial,omitempty"`
	PatchSHA       string          `json:"patch_sha,omitempty"`
	ResultSHA      string          `json:"result_sha,omitempty"`
	Published      []string        `json:"published,omitempty"`
}

// File is something an agent published.
type File struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type CancelRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	ID      string `json:"id"`
	Reason  string `json:"reason,omitempty"`
}

type InterruptRequest struct {
	Dir     string `json:"dir,omitempty"`
	Session string `json:"session,omitempty"`
	Run     string `json:"run,omitempty"`
	ID      string `json:"id"`
}

// ApplyRequest applies one agent's patch. ExpectedSHA is the patch sha the
// Lead reviewed; anything else is refused, so what is applied is what was
// read.
type ApplyRequest struct {
	Dir         string `json:"dir,omitempty"`
	Session     string `json:"session,omitempty"`
	Run         string `json:"run,omitempty"`
	ID          string `json:"id"`
	ExpectedSHA string `json:"expected_sha"`
	DryRun      bool   `json:"dry_run,omitempty"` // say what would change and whether it conflicts; write nothing
	Force       bool   `json:"force,omitempty"`   // bypass failing/pending required checks or apply a reviewed partial patch from a terminal non-done agent
}

// ApplyResult lists what changed in the checkout.
type ApplyResult struct {
	SHA   string   `json:"sha"`
	Paths []string `json:"paths"`
	// Exact: the checkout now equals the tree the agent (and its checks)
	// ended with. False when the checkout had other changes that the merge
	// kept, so the checks did not see exactly this tree.
	Exact bool `json:"exact"`
	// Includes are the agents this one was started from whose work landed
	// with it: its tree contains theirs. They are recorded as applied too.
	Includes []string `json:"includes,omitempty"`
	// BypassedChecks lists required checks that were not done when Force was used.
	BypassedChecks []string `json:"bypassed_checks,omitempty"`
	DryRun         bool     `json:"dry_run,omitempty"`
	Note           string   `json:"note,omitempty"` // when nothing changed: why
}

// ApplyTarget pairs one agent ID with its reviewed patch SHA for batch apply.
type ApplyTarget struct {
	ID          string `json:"id"`
	ExpectedSHA string `json:"expected_sha"`
}

// ApplyBatchRequest applies multiple settled patches sequentially into the
// Lead's checkout. Either Targets or AllSettled must be set.
type ApplyBatchRequest struct {
	Dir           string        `json:"dir,omitempty"`
	Session       string        `json:"session,omitempty"`
	Run           string        `json:"run,omitempty"`
	Targets       []ApplyTarget `json:"targets,omitempty"`
	AllSettled    bool          `json:"all_settled,omitempty"`
	DryRun        bool          `json:"dry_run,omitempty"`
	Force         bool          `json:"force,omitempty"`
	SkipConflicts bool          `json:"skip_conflicts,omitempty"`
}

// ApplyBatchItem records one patch that succeeded in an ApplyBatch call.
type ApplyBatchItem struct {
	ID     string      `json:"id"`
	Result ApplyResult `json:"result"`
}

// ApplyBatchIssue identifies a skipped conflict or the patch that stopped a batch.
type ApplyBatchIssue struct {
	ID           string       `json:"id"`
	SHA          string       `json:"sha,omitempty"`
	Reason       string       `json:"reason"`
	Paths        []string     `json:"paths,omitempty"`
	Written      *ApplyResult `json:"written,omitempty"`       // complete patch landed, receipt failed
	PartialPaths []string     `json:"partial_paths,omitempty"` // incomplete mid-write mutations on disk
}

// ApplyBatchResult summarizes a multi-patch apply pass.
type ApplyBatchResult struct {
	Run     string            `json:"run,omitempty"`
	DryRun  bool              `json:"dry_run,omitempty"`
	Applied []ApplyBatchItem  `json:"applied"`
	Skipped []ApplyBatchIssue `json:"skipped,omitempty"`
	Failed  *ApplyBatchIssue  `json:"failed,omitempty"`
}

// ConflictError refuses an apply that does not merge cleanly. Nothing was
// written.
type ConflictError struct {
	ID     string
	Paths  []string
	byHand string // how to apply it by hand, in the surface's syntax
}

func (e *ConflictError) Error() string {
	msg := fmt.Sprintf("the patch of %s conflicts with the checkout in %s; nothing was changed by this patch. "+
		"Start an agent from the current tree to redo it, or resolve by hand", e.ID, strings.Join(e.Paths, ", "))
	if e.byHand != "" {
		msg += ": " + e.byHand
	}
	return msg
}
