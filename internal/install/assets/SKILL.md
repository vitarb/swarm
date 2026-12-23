---
name: swarm
description: Coordinate multi-session repo work and run coding agents (Claude, Codex, AgY, Pi) in isolated sandboxes across one long-lived Run per repository using composable primitives (tracks, data graphs, Depth-3 org trees, gates, peer messaging) and two built-in delivery recipes (implement-accept, implement-concurrent). Use before planning or editing a repo where concurrent sessions may be active, for parallel slices, structured multi-stage graphs, or second opinions; do small isolated edits yourself when no conflicting run is active.
---

Agents on swarm run in private sandboxes under CPU, memory, GPU-exclusivity, and model-concurrency caps. A Swarm **Run** is a long-lived shared workspace per repository (`RepoKey`) across git worktrees that hosts multiple **Tracks** (waves/workstreams), **Data Graphs** (`from`/`ref`/`from_conflict`), **Depth-3 Org Trees** (`parent`/`max_children`/`child_role`), **Gates** (`hold`), and **Messaging** (`peers`/`swarm message`), with equal peer co-leads (`status: active | planning`) and checkout-scoped `apply_patch` receipts. Nothing in your checkout changes until you call `apply_patch`.

## Optimal Loop (15 single-verb tools)

1. **Discover before editing (keep ONE long-lived Run per active repo)**:
   - Call `swarm_status()` first to check active `repo_runs`, `members` (with `status`), `peer_updates`, `overlaps`, `roles` (with live 4-axis quality/speed/billing/capacity profiles), `flows`, `alerts`, and live `fleet` capacity (including per-node `aliases`, `priority`, `free_tasks`, GPU exclusivity `parked` annotations, and `ready`/`sleeping`/`offline` local `inference` states). Per-turn delta hooks (AgY `PreInvocation`, Claude Code and Codex `UserPromptSubmit`, Pi `before_agent_start`) refresh state deltas at turn boundaries without polling.
   - **Reuse the open repo run across follow-up tracks and waves:** spawning onto a repo with one open run auto-attaches cleanly (checkpoints capture uncommitted edits automatically). Omit `goal` and `new_run` on follow-up spawns instead of closing and creating a new run after every small task. Pass `new_run: true` only when you deliberately want a separate run (or when local run config changed incompatibly).
   - To surface plans without spawning workers, join lazily with `join_run(focus: "...", scope: [...], status?: "planning")`. Every verified joined member can direct the run; `status: "planning"` marks a peer whose ready held gates can wake active members. Small disjoint edits do not need to join.
2. **Launch**:
   - **Built-in delivery recipes (`spawn_flow`)**: `spawn_flow(flow, task, slices?, roles?, gate?, preview?)` provides two code-delivery shorthands — `implement-accept` (pre-sliced parallel build → fused writable cross-family acceptance) and `implement-concurrent` (frontier owner starting at `t=0` with `max_children=6`, dynamic delegation + incremental `swarm pull`) — plus `[flows.<name>]` presets (`fast`, `thorough`, `economy`, `offline`). Use `preview: true` for a side-effect-free dry-run showing resolved models, child defaults, cross-family overlap warnings, local capacity advice, and budget headroom.
   - **Composable graphs (`spawn_agents`)**: declare any custom multi-stage DAG atomically (`from`, `ref`, `hold`, `skip_checks`, `isolated`, `track`, `max_children`, `child_role`, or `workspace: "none"` for repo-less scratch runs). For independent read-only review → discretionary fix:
     - `spawn_agents(tasks: [{id: "impl", role: "worker", task: "..."}, {id: "review", role: "reviewer", read_only: true, ref: ["impl"], task: "Review /inputs/impl/diff.patch"}, {id: "fix", role: "worker", from: ["impl"], ref: ["review"], hold: true, task: "Address review findings"}])` (cancel `fix` and apply `impl` directly if clean).
   - **Single agent (`spawn_agent`)**: `spawn_agent(task, role?, stage?, track?, hold?, skip_checks?, from?, ref?, diff_base?, max_children?, child_role?, ...)`.
   - **Depth-3 organizations inside ONE Run**: default `policy.max_depth = 3` (`max_children` defaults to `0`, `max_tasks = 64`) lets a root manager delegate to cross-harness, sandboxed Depth-2 sub-leads that fan out Depth-3 leaf workers and merge results bottom-up via `swarm pull`. Keep fan-out bounded by `1 + k + k^2 <= max_tasks`; `child_role` sets a default role for children (not a hard authority boundary).
   - Each agent sees only `task`, its workspace, and declared inputs — never this conversation. Write self-contained assignments, and instruct workers to run targeted package tests synchronously instead of backgrounded loops or full-repo race suites inside sandboxes.
   - **Model selection & routing**:
     - Prefer configured `roles` (`scout`, `worker`, `fast`, `owner`, `architect`, `reviewer`, `principal`, `deepseek`) and `[flows.*]` presets from `swarm_status()` over hardcoding raw `harness`/`model`.
     - **Do not pin `node` during normal work.** Omit `node` so Swarm schedules across healthy, warm, non-conflicting candidates automatically.
     - Keep acceptance and reviews cross-family (built-in recipes separate local builders from cloud acceptors; when reviewing your own edits, pick the opposite cloud family). Reserve `principal` for high-risk architecture or adversarial escalation (`read_only: true` for standalone audits).
     - Check `fleet[].inference` (`ready`/`sleeping`/`offline` and `parked` GPU blockers) before launching local waves so you work with active local models rather than fighting GPU exclusivity.
     - If a local worker fails on reasoning quality (not a bad prompt or timeout), escalate once with `retry_agent(id, role: "architect")` (or `"principal"`).
3. **Wait & Coordinate**:
   - `wait_agents(ids?, all?, wait_messages?)` blocks until agents settle, a **ready gate** (`gates`, tagged `proposed_by`) needs release, a caller-relevant **scope overlap** occurs, an agent stalls, or an actionable message arrives.
   - Use `wait_messages: true` as a task-less member waiting on peer feedback.
   - Use `message_agent(to, text, kind?, track?, supersedes?, reply_to?, run?)` to answer worker questions (`reply_to`), post Lead decisions/warnings to the Run Blackboard (`to: "board"`, `kind: "decision"|"warning"|"finding"|"retraction"`), nudge workers (Pi extensions, AgY `PreInvocation` hooks, and Codex `PostToolUse` hooks surface unread inbox notices actively at turn/tool boundaries; Claude workers read `/inbox/messages.md` passively), or message peer leads (`"leads"`, `"lead"`, `"lead:<name>"`). Workers share cross-wave facts via `swarm note 'path: fact; evidence'` (materialized once at startup into `/inputs/_board.md` for downstream/same-track consumers), coordinate with active/queued siblings via `swarm message peers 'note'`, and read-only inspect via `swarm inspect <peer> result`.
4. **Inspect, Steer & Recover**:
   - `inspect_agent(id, view, path?, attempt?)` shows `status`, stored `prompt`, `diff`, `result`, `files`, `log`, `checks`, or `history`.
   - Release or refine an unstarted gate: `update_agent(id, hold: false, expected_rev?, prompt_append?, ...)`. When releasing a gate proposed or edited by another member, inspect `prompt` first and pass `expected_rev`.
   - Recover terminal non-done agents: check `Agent.Why` for captured partial patches, published files, or result text, then call `retry_agent(id, ...)` or `accept_agent(id, reason)`. Stop stuck agents with `cancel_agent(id)`.
5. **Apply & Run Lifecycle**:
   - `apply_patch(id, expected_sha)` merges the reviewed patch into your worktree under a per-worktree lock and records a checkout-scoped receipt (ask the user first unless authorized).
   - Keep the repo run open across related tracks/waves; only call `close_run()` when the full feature/workstream is done and peers have left (inactive runs, including held-gate-only runs, auto-close after `retention_hours`).

## Built-In Delivery Recipes (`spawn_flow`)

| Flow | DAG | Best For |
|---|---|---|
| `implement-accept` | `impl` (or parallel `slices` with `peers`) → fused writable `accept` (`from_conflict: "ref"`) | Pre-sliced local/hybrid fan-out + cold adversarial frontier integration, audit & root-cause fix (`/publish/acceptance_review.md`; ungated by default) |
| `implement-concurrent` | writable `owner` (`t=0`, `max_children=6`, inherited child defaults) → dynamic workers → incremental `swarm pull` + acceptance (optional `finalize`) | Lowest wall-clock latency & automatic solo/parallel sizing across small, coupled, and multi-subsystem tasks (ungated by default) |

## CLI Parity & Observability

- **CLI**: `swarm status [--json]`, `swarm context [--quiet-if-idle]`, `swarm join [RUN] --focus "..." --scope path/ [--status planning]`, `swarm leave`, `swarm flow <name> "task..." [--slice id@role=task] [--step-resources step=cpu:N,mem:M,timeout:T] [--dry-run]`, `swarm spawn` (`--child-role`), `swarm plan`, `swarm wait [--wait-messages]`, `swarm inspect ID prompt|diff|result|files`, `swarm update ID --release --expected-rev N`, `swarm message leads|board|ID 'note'`, `swarm note 'path: fact; evidence' [--warning|--decision|--supersedes ID|--retract ID]`, `swarm messages [--board] [--run ID]`, `swarm apply ID SHA`, `swarm runs --stats [--repo R] [--since 7d]`, `swarm runs close`, `swarm insights [--days N] [--json]`, `swarm config reload`.
- **Dashboard & TUI**: `swarm ui` (web dashboard with open/all & repo filters) and `swarm top` (live terminal monitor; press `o` for open-only and `r` inside Runs to cycle repo filter).
- **Trouble**: `swarm doctor` (and `swarm install --skill-only` to refresh drifted skills).
- **Report Swarm tooling friction**: When Swarm itself causes friction during a run (awkward UX, noisy or truncated tool output, stale state/hooks, overlap false positives/negatives, retry/merge rough edges, or avoidable round-trips), call out the concrete issue in your handoff to the user and propose a targeted improvement. Skip when execution was smooth.
