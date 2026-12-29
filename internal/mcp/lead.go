package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/vitarb/swarm/internal/client"
)

// waitProgressEvery is how often wait_agents sends an MCP progress notification
// while blocked, so MCP clients with idle tool-call timeouts stay alive.
var waitProgressEvery = 20 * time.Second

func batchTaskParams() []param {
	return []param{
		{name: "task", kind: kString, desc: "The agent's whole assignment, self-contained."},
		{name: "id", kind: kString, desc: "Name for the agent, unique among open runs in this session. Generated when omitted."},
		{name: "title", kind: kString, desc: "Short label. Default: the task's first line."},
		{name: "role", kind: kString, desc: "Named [roles.<name>] preset from swarm.toml (discover with swarm_status)."},
		{name: "stage", kind: kString, desc: "Optional phase label (e.g. scout, plan, build, review)."},
		{name: "track", kind: kString, desc: "Optional workstream/wave grouping for symmetric peers coordination."},
		{name: "isolated", kind: kBool, desc: "Opt this agent out of sibling peers discovery and broadcast notes."},
		{name: "hold", kind: kBool, desc: "Hold at a gate until released via update_agent(id, hold: false)."},
		{name: "diff_base", kind: kString, desc: "Git ref or \"run_base\" whose diff against this task's base is mounted under /inputs/_diff/ (tasks without from)."},
		{name: "input_files", kind: kStrings, desc: "Host files (PATH or DEST=PATH) uploaded as immutable artifacts and mounted read-only under /inputs/_files/."},
		{name: "harness", kind: kString, desc: "Worker harness override (claude, codex, agy or pi). Omit to inherit the role or run default. See swarm_status.worker."},
		{name: "model", kind: kString, desc: "Model name for that harness."},
		{name: "effort", kind: kString, desc: "Reasoning effort for that harness."},
		{name: "from", kind: kStrings, desc: "Agent ids (in this batch or run) to build on: one to continue/fix its work, several to merge."},
		{name: "from_conflict", kind: kString, desc: "If merging multiple from agents conflicts: fail (default) or ref (keep non-conflicting inputs in /workspace and mount conflicting diffs under /inputs/<id>/).", enum: []string{"fail", "ref"}},
		{name: "ref", kind: kStrings, desc: "Agent ids whose reports and published files this agent may read, under /inputs/<id>/."},
		{name: "optional_ref", kind: kStrings, desc: "Advisory agent ids mounted best-effort under /inputs/<id>/ (result.md and /publish/* only) once settled, even if they timed out, failed, or were cancelled."},
		{name: "read_only", kind: kBool, desc: "Mount the repository read-only, skip checks, and produce no patch. Good for audits and reviews; reports still go to /publish/."},
		{name: "skip_checks", kind: kBool, desc: "Skip post-agent run checks on this task (useful for intermediate fan-out slices whose combined tree is checked downstream)."},
		{name: "max_children", kind: kInt, desc: "Lets it start up to this many agents of its own."},
		{name: "child_role", kind: kString, desc: "Optional default [roles.<name>] inherited by agent children spawned by this task (not an authority boundary)."},
		{name: "timeout_seconds", kind: kInt, desc: "Time limit for the agent."},
		{name: "cpu", kind: kNumber, desc: "CPU cores to reserve."},
		{name: "memory_mib", kind: kInt, desc: "Memory to reserve, in MiB."},
		{name: "node", kind: kString, desc: "Operator hardware override: force placement onto this node (omit for normal scheduling)."},
		{name: "labels", kind: kLabels, desc: "Run on a node with these labels."},
	}
}

func flowResourceParams() []param {
	return []param{
		{name: "cpu", kind: kNumber, desc: "CPU cores to reserve."},
		{name: "memory_mib", kind: kInt, desc: "Memory to reserve, in MiB."},
		{name: "timeout_seconds", kind: kInt, desc: "Time limit in seconds."},
	}
}

func flowSliceParams() []param {
	return []param{
		{name: "task", kind: kString, desc: "The slice's specific assignment, review angle, or proposal angle."},
		{name: "id", kind: kString, desc: "Optional short slice suffix (e.g. api, cli, opt1)."},
		{name: "role", kind: kString, desc: "Optional [roles.<name>] override for this slice."},
		{name: "harness", kind: kString, desc: "Optional harness override: claude, codex, agy or pi."},
		{name: "model", kind: kString, desc: "Optional model override for this slice."},
		{name: "effort", kind: kString, desc: "Optional reasoning effort override for this slice."},
		{name: "cpu", kind: kNumber, desc: "Optional CPU core reservation for this slice."},
		{name: "memory_mib", kind: kInt, desc: "Optional memory reservation in MiB for this slice."},
		{name: "timeout_seconds", kind: kInt, desc: "Optional wall-clock timeout in seconds for this slice."},
	}
}

// Each Lead tool maps to one operation on client.Lead.
// Param names match the request types' JSON tags.
func leadTools(l client.Lead) []*tool {
	return []*tool{
		{
			name: "swarm_status",
			desc: "Return compact status for the focused/joined run (or a named run), repo_runs across worktrees, " +
				"cluster runs on other repos, joined members, unacknowledged peer_updates, scope overlaps, unread messages, " +
				"agents, configured roles, built-in/preset flows, and live fleet capacity/models. " +
				"The worker field explains the default harness choice or why it is unresolved. " +
				"Call first before planning or editing repo code to coordinate with active local runs.",
			params: []param{
				{name: "run", kind: kString, desc: "Optional run id to inspect. Default: joined or active open run."},
				{name: "view", kind: kString, desc: "Projection: \"full\" (default: discovery, worker, roles, flows, fleet, alerts) or \"progress\" (compact run/agent/board monitoring without static fleet/role/economics payloads).", enum: []string{"full", "progress"}},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			readOnly: true,
			run:      data(l.Status),
		},
		{
			name: "join_run",
			desc: "Join a run on this repository as a peer co-lead: every joined member can direct the run — no planner permission wall, no promotion ceremony. " +
				"Status marks you active (default, working now) or planning (preparing; held gates a planning member proposes can wake active members). " +
				"Joining immediately bubbles up your focus/scope and overlaps to peers and pins subsequent operations to that run. " +
				"Also use it to update your focus, scope, or status, transfer primary, remove a stale member, or leave (leave: true).",
			params: []param{
				{name: "run", kind: kString, desc: "Target open run id (default: sole open run on this repo, or currently joined run)."},
				{name: "name", kind: kString, desc: "Short readable member name (e.g. metrics, auth). Generated when omitted."},
				{name: "status", kind: kString, desc: "Member status: active (default, working now) or planning (preparing; your ready held gates can wake active members). Omit to keep the current status when updating focus/scope/primary.", enum: []string{"active", "planning"}},
				{name: "focus", kind: kString, desc: "Short description of the feature/track you are planning or implementing."},
				{name: "scope", kind: kStrings, desc: "Repo-relative file or directory prefixes you plan to touch (used for overlap detection)."},
				{name: "primary", kind: kBool, desc: "Transfer the run's Primary lead routing responsibility to this member."},
				{name: "takeover", kind: kBool, desc: "Reclaim a stale (>15m idle) member name using expected_rev."},
				{name: "expected_rev", kind: kInt, desc: "Expected member revision when using takeover or removing a non-stale member with remove_member."},
				{name: "leave", kind: kBool, desc: "Leave the joined run and clear local pinning."},
				{name: "remove_member", kind: kString, desc: "Remove another member by id."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			run: data(l.JoinRun),
		},
		{
			name: "spawn_agent",
			desc: "Start an agent on swarm and return at once with its id and state. " +
				"Attaches naturally to the joined run, or the sole open run on this repository (uploading a checkpoint base when the tree moved), unless new_run is true for a separate run; " +
				"pass workspace: \"none\" for a repo-less scratch run outside git. " +
				"It sees only task, the workspace, and its declared inputs — not this conversation. Then call wait_agents.",
			params: []param{
				{name: "task", kind: kString, desc: "The agent's whole assignment, self-contained."},
				{name: "id", kind: kString, desc: "Name for the agent, unique within the run. Generated when omitted."},
				{name: "title", kind: kString, desc: "Short label. Default: the task's first line."},
				{name: "role", kind: kString, desc: "Named [roles.<name>] preset from swarm.toml (discover with swarm_status)."},
				{name: "stage", kind: kString, desc: "Optional phase label (e.g. scout, plan, build, review)."},
				{name: "track", kind: kString, desc: "Optional workstream/wave grouping for symmetric peers coordination."},
				{name: "isolated", kind: kBool, desc: "Opt this agent out of sibling peers discovery and broadcast notes."},
				{name: "hold", kind: kBool, desc: "Hold at a gate until released via update_agent(id, hold: false)."},
				{name: "key", kind: kString, desc: "Optional idempotency key for safe declaration retries."},
				{name: "harness", kind: kString, desc: "Worker harness override (claude, codex, agy or pi). Omit to inherit the role or run default. See swarm_status.worker."},
				{name: "model", kind: kString, desc: "Model name for that harness."},
				{name: "effort", kind: kString, desc: "Reasoning effort for that harness."},
				{name: "from", kind: kStrings, desc: "Agent ids to build on: one to continue or fix its work, several to start from their merge."},
				{name: "from_conflict", kind: kString, desc: "If merging multiple from agents conflicts: fail (default) or ref (keep non-conflicting inputs in /workspace and mount conflicting diffs under /inputs/<id>/).", enum: []string{"fail", "ref"}},
				{name: "ref", kind: kStrings, desc: "Agent ids whose reports and published files this agent may read, under /inputs/<id>/."},
				{name: "optional_ref", kind: kStrings, desc: "Advisory agent ids mounted best-effort under /inputs/<id>/ (result.md and /publish/* only) once settled, even if they timed out, failed, or were cancelled."},
				{name: "diff_base", kind: kString, desc: "Git ref or \"run_base\" whose diff against this task's base is mounted under /inputs/_diff/ (tasks without from)."},
				{name: "input_files", kind: kStrings, desc: "Host files (PATH or DEST=PATH) uploaded as immutable artifacts and mounted read-only under /inputs/_files/."},
				{name: "read_only", kind: kBool, desc: "Mount the repository read-only, skip checks, and produce no patch. Good for audits and reviews; reports still go to /publish/."},
				{name: "skip_checks", kind: kBool, desc: "Skip post-agent run checks on this task (useful for intermediate fan-out slices whose combined tree is checked downstream)."},
				{name: "max_children", kind: kInt, desc: "Lets it start up to this many agents of its own."},
				{name: "child_role", kind: kString, desc: "Optional default [roles.<name>] inherited by agent children spawned by this task (not an authority boundary)."},
				{name: "timeout_seconds", kind: kInt, desc: "Time limit for the agent."},
				{name: "cpu", kind: kNumber, desc: "CPU cores to reserve."},
				{name: "memory_mib", kind: kInt, desc: "Memory to reserve, in MiB."},
				{name: "node", kind: kString, desc: "Operator hardware override: force placement onto this node (omit for normal scheduling)."},
				{name: "labels", kind: kLabels, desc: "Run on a node with these labels."},
				{name: "goal", kind: kString, desc: "Run goal when starting a new run."},
				{name: "new_run", kind: kBool, desc: "Start a fresh run instead of reusing the active open run."},
				{name: "run", kind: kString, desc: "Target a specific open run id."},
				{name: "max_tasks", kind: kInt, desc: "Maximum agents allowed in a newly created run."},
				{name: "max_parallel", kind: kInt, desc: "Maximum concurrent running agents allowed in a newly created run."},
				{name: "workspace", kind: kString, desc: "Pass \"none\" for a repo-less scratch run outside git.", enum: []string{"none"}},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"task"},
			run:      data(l.Spawn),
		},
		{
			name: "spawn_agents",
			desc: "Declare a multi-agent DAG atomically in one run (all tasks succeed or none are created). " +
				"Attaches to the joined run, or the sole open run on this repository, unless new_run is true for a separate run. " +
				"Tasks may depend on earlier or sibling tasks in the same batch via from/ref and use hold: true for review gates.",
			params: []param{
				{
					name:         "tasks",
					kind:         kObjects,
					desc:         "Ordered list of agents to declare atomically.",
					itemParams:   batchTaskParams(),
					itemRequired: []string{"task"},
				},
				{name: "goal", kind: kString, desc: "Run goal when starting a new run."},
				{name: "new_run", kind: kBool, desc: "Start a fresh run instead of reusing the active open run."},
				{name: "run", kind: kString, desc: "Target a specific open run id."},
				{name: "max_tasks", kind: kInt, desc: "Maximum agents allowed in a newly created run."},
				{name: "max_parallel", kind: kInt, desc: "Maximum concurrent running agents allowed in a newly created run."},
				{name: "workspace", kind: kString, desc: "Pass \"none\" for a repo-less scratch run outside git.", enum: []string{"none"}},
				{name: "key", kind: kString, desc: "Optional idempotency key for safe batch declaration retries."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"tasks"},
			run:      data(l.SpawnBatch),
		},
		{
			name: "spawn_flow",
			desc: "Expand a built-in DAG recipe (implement-accept, implement-concurrent) or [flows.<name>] preset into an atomic multi-agent graph. " +
				"Attaches to the joined run, or the sole open run on this repository, unless new_run is true for a separate run. " +
				"Pass preview: true to inspect task harnesses, budget impact, and bounded warm-slot capacity advice without creating a run or uploading snapshots. " +
				"Pass slices for parallel implementation workers (implement-accept, with peers coordination) or advisory work items (implement-concurrent).",
			params: []param{
				{name: "flow", kind: kString, desc: "Built-in recipe (implement-accept, implement-concurrent) or [flows.<name>] preset."},
				{name: "task", kind: kString, desc: "Overall task description for the flow."},
				{name: "harness", kind: kString, desc: "Worker harness for flow steps without a slice or role harness (claude, codex, agy, pi)."},
				{name: "prefix", kind: kString, desc: "Optional task id prefix (auto-generated without collisions when omitted)."},
				{
					name:         "slices",
					kind:         kObjects,
					desc:         "Optional parallel slices (builders in implement-accept; advisory items with optional resource hints in implement-concurrent).",
					itemParams:   flowSliceParams(),
					itemRequired: []string{"task"},
				},
				{name: "roles", kind: kLabels, desc: "Optional per-step [roles.<name>] overrides (e.g. {\"impl\": \"worker\", \"accept\": \"owner\"})."},
				{name: "cpu", kind: kNumber, desc: "Optional default CPU cores for flow tasks without step/slice overrides."},
				{name: "memory_mib", kind: kInt, desc: "Optional default memory limit in MiB for flow tasks without step/slice overrides."},
				{name: "timeout_seconds", kind: kInt, desc: "Optional default wall-clock timeout in seconds for flow tasks without step/slice overrides."},
				{
					name:       "step_resources",
					kind:       kObjectMap,
					desc:       "Optional per-step resource overrides keyed by step name (e.g. {\"accept\": {\"cpu\": 8, \"memory_mib\": 16384, \"timeout_seconds\": 2400}}).",
					itemParams: flowResourceParams(),
				},
				{name: "gate", kind: kBool, desc: "Hold the accept (or finalize) task at a gate before running (default false)."},
				{name: "from", kind: kStrings, desc: "Upstream agent ids whose code changes this flow builds on."},
				{name: "ref", kind: kStrings, desc: "Upstream agent ids whose published files this flow references."},
				{name: "preview", kind: kBool, desc: "Side-effect-free dry-run: return expanded tasks, budget check, and capacity advice without creating a run or declaring tasks."},
				{name: "goal", kind: kString, desc: "Run goal when starting a new run."},
				{name: "max_tasks", kind: kInt, desc: "Maximum agents allowed in a newly created run."},
				{name: "max_parallel", kind: kInt, desc: "Maximum concurrent running agents allowed in a newly created run."},
				{name: "new_run", kind: kBool, desc: "Start a fresh run instead of reusing the active open run."},
				{name: "run", kind: kString, desc: "Target a specific open run id."},
				{name: "key", kind: kString, desc: "Optional idempotency key for safe retries."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"flow", "task"},
			run:      data(l.SpawnFlow),
		},
		{
			name: "wait_agents",
			desc: "Block until an agent settles (finished, and its checks too), a held gate becomes ready (including peer-proposed gates), " +
				"a peer member updates scope (live caller-relevant overlaps always wake; routine peer joins/leaves are buffered during explicit-ID or all: true waits unless wait_messages: true), " +
				"a running agent stalls, or an actionable message arrives. " +
				"With all: true, non-blocking worker notes are buffered and delivered together on settlement, actionable events, or timeout unless wait_messages: true is set. " +
				"Returns settled agents, ready gates, peer_updates, running ones in brief, and new messages. Each event is delivered once; timed_out means no wake event occurred before the deadline (buffered updates/notes may still accompany it).",
			params: []param{
				{name: "run", kind: kString, desc: "Scope the lookup to one run without joining it. Agent ids resolve within that run."},
				{name: "ids", kind: kStrings, desc: "Agents to wait for. Default: every agent this member/conversation started not yet reported settled."},
				{name: "all", kind: kBool, desc: "Wait until all of them settle (still wakes immediately on ready gates, live caller-relevant scope overlaps, stalls, questions, or peer-lead notes; buffers non-blocking worker notes and routine peer join/leave updates unless wait_messages is true). Default: return when the first one settles."},
				{name: "wait_messages", kind: kBool, desc: "Block for incoming messages, peer_updates, or proposed gates even when you have zero active tasks (and wake immediately on worker notes and routine peer join/leave updates during explicit-ID or all: true waits)."},
				{name: "timeout_seconds", kind: kInt, desc: "Longest to block. Default 600."},
				{name: "stall_seconds", kind: kInt, desc: "Wake early if any running agent produces no output for this many seconds (0 uses defaults.wait_stall_seconds, -1 disables). Repeated waits on owned runs re-alert at most once per stall_seconds per attempt."},
				{name: "view", kind: kString, desc: "Projection: \"full\" (default) or \"progress\" (skips answer artifact reads; sets result_ready so you can inspect reports via inspect_agent).", enum: []string{"full", "progress"}},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			readOnly: true,
			run:      func(ctx context.Context, c *call) (output, error) { return waitAgents(ctx, l, c) },
		},
		{
			name: "message_agent",
			desc: "Send a note to an agent or peer lead(s) (\"leads\", \"lead\", or \"lead:<member>\"), " +
				"post a discovery/warning/decision to the Run Blackboard (to: \"board\"), " +
				"or answer a worker question by setting reply_to to the question's id. Returns the message sent.",
			params: []param{
				{name: "to", kind: kString, desc: "Agent id, \"board\", or peer-lead target: \"leads\", \"lead\", or \"lead:<id>\"."},
				{name: "text", kind: kString, desc: "The message (may be empty only when kind is \"retraction\" with supersedes)."},
				{name: "kind", kind: kString, desc: "Optional message kind: \"note\" (default) or board kinds \"finding\", \"warning\", \"decision\", \"retraction\".", enum: []string{"note", "finding", "warning", "decision", "retraction"}},
				{name: "track", kind: kString, desc: "Optional track scope for Lead board posts (empty = run-wide)."},
				{name: "supersedes", kind: kString, desc: "Optional prior board message id replaced or retracted by this board post."},
				{name: "notify_active", kind: kBool, desc: "With to: \"board\": also deliver an attempt-scoped inbox notification to currently running/placed eligible workers (default false)."},
				{name: "reply_to", kind: kString, desc: "Id of the worker question this answers."},
				{name: "run", kind: kString, desc: "Optional run id (useful for peer-lead/board messages or disambiguating task ids)."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"to"},
			run:      data(l.Message),
		},
		{
			name: "inspect_agent",
			desc: "Show an agent's status (JSON with attempts, checkout receipts, and demotions), stored prompt (view: \"prompt\"), diff, result, log, checks (failures first) " +
				"or published files (use path to read one). Use handoff for the outcome, patch stats, checks, published paths and a short report. Use history for current waits, items needing attention and recent milestones.",
			params: []param{
				{name: "run", kind: kString, desc: "Scope the lookup to one run without joining it. Agent ids resolve within that run."},
				{name: "id", kind: kString, desc: "Agent id."},
				{name: "view", kind: kString, desc: "Default: status.", enum: client.Views},
				{name: "path", kind: kString, desc: "With view files: the file to show."},
				{name: "attempt", kind: kInt, desc: "Optional 1-based attempt number to inspect instead of the deciding attempt."},
				{name: "max_bytes", kind: kInt, desc: "Cut the text at this size. Default 60000; a log keeps its end."},
				{name: "verbose", kind: kBool, desc: "With view log: show full captured shell output tails and fast tool durations."},
				{name: "live", kind: kBool, desc: "With view diff: capture a live read-only working-tree diff from a running attempt."},
				{name: "stat", kind: kBool, desc: "With view diff: return a compact per-file +/- diffstat summary instead of the full patch."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"id"},
			readOnly: true,
			run:      func(ctx context.Context, c *call) (output, error) { return inspect(ctx, l, c) },
		},
		{
			name: "update_agent",
			desc: "Modify or release an unstarted (blocked, held, or unplaced pending) agent in place: set hold: false to release a ready gate, " +
				"refine its prompt/role/model/resources, or rewire its from/ref dependencies before it starts on a node. " +
				"Any joined member can do this. When releasing a gate peer-proposed or peer-edited, inspect its prompt first and pass expected_rev.",
			params: []param{
				{name: "id", kind: kString, desc: "Agent id."},
				{name: "run", kind: kString, desc: "Optional run id to disambiguate the agent id."},
				{name: "expected_rev", kind: kInt, desc: "Expected spec_rev (required when releasing another member's held gate)."},
				{name: "hold", kind: kBool, desc: "Set false to release a held gate, or true to hold."},
				{name: "title", kind: kString, desc: "New short label."},
				{name: "role", kind: kString, desc: "New [roles.<name>] preset (resets role-derived fields)."},
				{name: "stage", kind: kString, desc: "New phase label."},
				{name: "harness", kind: kString, desc: "New harness: claude, codex, agy or pi."},
				{name: "model", kind: kString, desc: "New model name."},
				{name: "effort", kind: kString, desc: "New reasoning effort."},
				{name: "task", kind: kString, desc: "Replace the agent's prompt completely (mutually exclusive with prompt_append)."},
				{name: "prompt_append", kind: kString, desc: "Append instructions to the existing prompt."},
				{name: "from", kind: kStrings, desc: "Replace from dependencies (empty array clears from and snapshots the checkout)."},
				{name: "from_conflict", kind: kString, desc: "New conflict policy for merging multiple from inputs.", enum: []string{"fail", "ref"}},
				{name: "ref", kind: kStrings, desc: "Replace ref dependencies."},
				{name: "optional_ref", kind: kStrings, desc: "Replace optional_ref dependencies (empty array clears)."},
				{name: "diff_base", kind: kString, desc: "Update diff_base (or empty string to clear; tasks without from)."},
				{name: "max_children", kind: kInt, desc: "New child delegation cap."},
				{name: "timeout_seconds", kind: kInt, desc: "New time limit."},
				{name: "cpu", kind: kNumber, desc: "New CPU reservation."},
				{name: "memory_mib", kind: kInt, desc: "New memory limit in MiB."},
				{name: "node", kind: kString, desc: "Operator hardware override: force target node (or empty string to clear; omit for normal scheduling)."},
				{name: "labels", kind: kLabels, desc: "New node label selector (or empty object to clear)."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"id"},
			run:      data(l.Update),
		},
		{
			name: "retry_agent",
			desc: "Retry a terminal non-done agent (failed, timed_out, oom, stopped, input_conflict), optionally overriding " +
				"title, role, harness/model/effort, prompt, from_conflict, resources, or placement atomically.",
			params: []param{
				{name: "id", kind: kString, desc: "Agent id."},
				{name: "run", kind: kString, desc: "Optional run id to disambiguate the agent id."},
				{name: "title", kind: kString, desc: "Override short label."},
				{name: "role", kind: kString, desc: "Override [roles.<name>] preset."},
				{name: "harness", kind: kString, desc: "Override harness: claude, codex, agy or pi."},
				{name: "model", kind: kString, desc: "Override model name."},
				{name: "effort", kind: kString, desc: "Override reasoning effort."},
				{name: "task", kind: kString, desc: "Replace the prompt completely (mutually exclusive with prompt_append)."},
				{name: "prompt_append", kind: kString, desc: "Append recovery guidance to the existing prompt."},
				{name: "from_conflict", kind: kString, desc: "Override conflict policy for merging multiple from inputs.", enum: []string{"fail", "ref"}},
				{name: "timeout_seconds", kind: kInt, desc: "Override time limit."},
				{name: "cpu", kind: kNumber, desc: "Override CPU reservation."},
				{name: "memory_mib", kind: kInt, desc: "Override memory limit in MiB."},
				{name: "node", kind: kString, desc: "Operator hardware override: force target node (or empty string to clear; omit for normal scheduling)."},
				{name: "labels", kind: kLabels, desc: "Override node label selector (or empty object to clear)."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"id"},
			run:      data(l.Retry),
		},
		{
			name: "accept_agent",
			desc: "Permanently promote a terminal non-done agent's usable partial output (patch, published files, or answer) " +
				"so downstream from/ref tasks can consume it while preserving the agent's true terminal state.",
			params: []param{
				{name: "id", kind: kString, desc: "Agent id."},
				{name: "run", kind: kString, desc: "Optional run id to disambiguate the agent id."},
				{name: "attempt", kind: kString, desc: "Optional attempt id to accept (defaults to deciding attempt)."},
				{name: "reason", kind: kString, desc: "Why this partial output is accepted."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"id"},
			run:      data(l.Accept),
		},
		{
			name:     "interrupt_agent",
			desc:     "Send SIGINT to active child tool subprocesses of a running agent without killing the worker harness session itself.",
			params:   []param{{name: "id", kind: kString, desc: "Agent id."}, {name: "run", kind: kString, desc: "Optional run id to disambiguate the agent id."}, {name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."}, {name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."}},
			required: []string{"id"},
			run:      data(l.Interrupt),
		},
		{
			name:     "cancel_agent",
			desc:     "Stop an agent and every agent it started. Returns its state.",
			params:   []param{{name: "id", kind: kString, desc: "Agent id."}, {name: "run", kind: kString, desc: "Optional run id to disambiguate the agent id."}, {name: "reason", kind: kString, desc: "Why, for the record."}, {name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."}, {name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."}},
			required: []string{"id"},
			run:      data(l.Cancel),
		},
		{
			name: "apply_patch",
			desc: "Apply an agent's patch to your checkout. This is the only tool that changes your repository, and applying accepts the work. " +
				"A patch whose sha is not expected_sha is refused, and one that conflicts changes nothing. " +
				"An agent started from others carries their merged work: applying it records them applied too (includes, excluding any demoted inputs). " +
				"Returns changed paths, exactness, includes, and any bypassed_checks when force is used.",
			params: []param{
				{name: "id", kind: kString, desc: "Agent id."},
				{name: "run", kind: kString, desc: "Optional run id to disambiguate the agent id."},
				{name: "expected_sha", kind: kString, desc: "The patch sha you reviewed, from wait_agents or inspect_agent."},
				{name: "dry_run", kind: kBool, desc: "Only report what would change and whether it conflicts."},
				{name: "force", kind: kBool, desc: "Bypass pending/failing required checks or apply a reviewed partial patch from a terminal non-done (or accepted) agent; bypassed checks are listed in bypassed_checks."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			required: []string{"id", "expected_sha"},
			run:      data(l.Apply),
		},
		{
			name: "close_run",
			desc: "Close a settled open run once all tasks, gates, and checks are terminal. " +
				"Refuses if anything is still active or held; the next spawn will then start a fresh run.",
			params: []param{
				{name: "run", kind: kString, desc: "Run id to close. Default: active open run (or sole open run)."},
				{name: "reason", kind: kString, desc: "Optional closing note."},
				{name: "dir", kind: kString, desc: "Git checkout or working directory path. Defaults to the MCP server's launch directory."},
				{name: "session", kind: kString, desc: "Session name. Defaults to the MCP server's session."},
			},
			run: data(l.CloseRun),
		},
	}
}

func waitAgents(ctx context.Context, l client.Lead, c *call) (output, error) {
	var r client.WaitRequest
	if err := json.Unmarshal(c.args, &r); err != nil {
		return output{}, err
	}
	var (
		mu       sync.Mutex
		lastMsg  string
		lastEmit time.Time
	)
	r.OnProgress = func(msg string) {
		mu.Lock()
		lastMsg = msg
		lastEmit = time.Now()
		mu.Unlock()
		c.progress(msg)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	if every := waitProgressEvery; every > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-t.C:
					mu.Lock()
					msg := lastMsg
					since := time.Since(lastEmit)
					haveEmit := !lastEmit.IsZero()
					mu.Unlock()
					if haveEmit && since < every/2 {
						continue
					}
					secs := max(1, int(time.Since(start).Round(time.Second)/time.Second))
					if msg != "" {
						c.progress(fmt.Sprintf("%s (%ds)", msg, secs))
					} else {
						c.progress(fmt.Sprintf("waiting for swarm agents (%ds)...", secs))
					}
				}
			}
		}()
	}
	v, err := l.Wait(ctx, r)
	close(done)
	wg.Wait()
	if err != nil {
		return output{}, err
	}
	return output{data: v}, nil
}

// data adapts a Lead method whose result is shown as JSON.
func data[R, T any](f func(context.Context, R) (T, error)) func(context.Context, *call) (output, error) {
	return func(ctx context.Context, c *call) (output, error) {
		var r R
		if err := json.Unmarshal(c.args, &r); err != nil {
			return output{}, err
		}
		v, err := f(ctx, r)
		if err != nil {
			return output{}, err
		}
		return output{data: v}, nil
	}
}

// inspect shows status and the file list as JSON, and every other view as
// the text itself.
func inspect(ctx context.Context, l client.Lead, c *call) (output, error) {
	var r client.InspectRequest
	if err := json.Unmarshal(c.args, &r); err != nil {
		return output{}, err
	}
	in, err := l.Inspect(ctx, r)
	if err != nil {
		return output{}, err
	}
	switch {
	case in == nil:
		return output{}, fmt.Errorf("no %s view of %s", r.View, r.ID)
	case in.Agent != nil:
		attempts := in.Attempts
		if attempts == nil {
			attempts = []client.Attempt{} // say "none", not leave it out
		}
		return output{data: struct {
			Agent    *client.Agent    `json:"agent"`
			Attempts []client.Attempt `json:"attempts"`
		}{in.Agent, attempts}}, nil
	case r.View == client.ViewFiles && r.Path == "":
		files := in.Files
		if files == nil {
			files = []client.File{} // say "none", not {}
		}
		return output{data: struct {
			Files []client.File `json:"files"`
		}{files}}, nil
	}
	if in.Text == "" && !in.Truncated {
		return output{text: "(empty)"}, nil
	}
	return output{text: viewText(in)}, nil
}

// viewText is a text view with one leading line when it was cut.
func viewText(in *client.Inspection) string {
	if !in.Truncated {
		return in.Text
	}
	return fmt.Sprintf("[truncated: showing %d of %d bytes]\n%s", len(in.Text), in.Bytes, in.Text)
}

// LeadToolNames returns the registered Lead MCP tool names.
func LeadToolNames() []string {
	tools := leadTools((*client.Session)(nil))
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.name
	}
	return names
}
