---
name: swarm
description: Coordinate multi-session repo work and run coding agents (Claude, Codex, AgY, Pi) in isolated sandboxes across long-lived shared runs, built-in DAG flows (plan-review, implement-review, implement-accept, implement-concurrent, compare-judge), and Hydra peer coordination. Use before planning or editing a repo where concurrent sessions may be active, for parallel slices, structured multi-stage graphs, or second opinions; do small isolated edits yourself when no conflicting run is active.
---

Agents on swarm run in private sandboxes under CPU, memory, GPU-exclusivity, and model-concurrency caps. A Swarm **Run** is a long-lived shared workspace per repository (`RepoKey`) across git worktrees, with equal peer co-leads (each carrying an optional informational `status: active | planning`), built-in DAG flows, and checkout-scoped `apply_patch` receipts. Nothing in your checkout changes until you call `apply_patch`.

## Optimal Loop (14 single-verb tools)

1. **Discover before editing (joining is lazy and optional)**:
   - Call `swarm_status()` first to check active `repo_runs`, `members` (with `status`), `peer_updates`, `overlaps`, `roles` (with live 4-axis quality/speed/billing/capacity profiles), `flows`, `alerts`, and live `fleet` capacity (including per-node `aliases`, `priority`, `free_tasks`, GPU exclusivity `parked` annotations, and `ready`/`sleeping`/`offline` local `inference` states). Per-turn delta hooks (AgY `PreInvocation`, Claude Code and Codex `UserPromptSubmit`, Pi `before_agent_start`) refresh the state-delta context at turn boundaries, so it stays fresh without polling.
   - Spawning onto a repo with exactly one open run auto-attaches that run and reports overlap warnings; pass `new_run: true` (or `--new-run`) for a deliberately independent run.
   - To surface plans without spawning workers, join the open run lazily with `join_run(focus: "...", scope: [...], status?: "planning")` — there is no `planner` role or promotion ceremony: every verified joined member can direct the run. `status: "planning"` marks a peer whose held gates, once ready, can wake active members. Small, disjoint edits do not need to join.
2. **Launch**:
   - **Built-in flows (prefer for standard patterns)**: `spawn_flow(flow, task, slices?, roles?, gate?, preview?)` supports `plan-review`, `implement-review`, `implement-accept`, `implement-concurrent`, `compare-judge`, and `[flows.<name>]` presets (such as `fast`, `thorough`, `economy`, `offline`). Use `preview: true` for a side-effect-free dry-run showing resolved models, child defaults, family overlap warnings, GPU switch/conflict warnings, and budget headroom. Prefer `implement-concurrent` when a frontier owner should start at `t=0`, delegate independent slices to workers (or stay solo on small/coupled tasks), pull incrementally, and own final acceptance; prefer `implement-accept` for pre-sliced fan-out with cold acceptance; prefer `implement-review` for read-only review + gated fix.
   - **Custom DAG**: `spawn_agents(tasks: [...], goal?, new_run?, workspace?)` (atomic; set `hold: true` for review gates, `skip_checks: true` on intermediate fan-out slices checked downstream by `integrate`, `isolated: true` to opt out of `peers`, `workspace: "none"` for repo-less scratch runs).
   - **Single agent**: `spawn_agent(task, role?, stage?, track?, hold?, skip_checks?, from?, ref?, diff_base?, ...)`.
   - Each agent sees only `task`, its workspace, and declared inputs — never this conversation. Write self-contained assignments, and instruct workers to run targeted package tests synchronously instead of backgrounded test loops or full-repo race suites inside sandboxes (Swarm checks run automatically).
   - **Model selection & routing**:
     - Prefer configured `roles` (`scout`, `worker`, `fast`, `owner`, `architect`, `reviewer`, `principal`, `deepseek`) and `[flows.*]` presets discovered via `swarm_status()` over hardcoding raw `harness`/`model`.
     - **Do not pin `node` during normal work.** Omit `node` so Swarm schedules across healthy, warm, non-conflicting candidates automatically; reserve `node` strictly for explicit operator hardware overrides.
     - Keep reviews cross-family: built-in flows separate local builders from cloud reviewers and `architect` from `reviewer`; if reviewing your own direct edits, pick the opposite cloud family. Reserve `principal` (apex tier) for high-risk architecture or adversarial review escalation (pass `read_only: true` on standalone reviews).
     - Check role availability and `fleet[].inference` (`ready`/`sleeping`/`offline` and `parked` GPU blockers) in `swarm_status()` before launching local waves so you work with active local models rather than fighting GPU exclusivity.
     - If a local worker fails on reasoning quality (not a bad prompt or timeout), escalate once with `retry_agent(id, role: "architect")` (or `"principal"` for apex audits) instead of looping locally.
3. **Wait & Coordinate**:
   - `wait_agents(ids?, all?, wait_messages?)` blocks until agents settle, a **ready gate** (`gates`, including gates proposed by other members, tagged `proposed_by`) needs release, a live caller-relevant **scope overlap** occurs (routine peer join/leave updates are buffered during explicit-ID or `all: true` waits unless `wait_messages: true`), an agent stalls, or an actionable message arrives. A ready gate held by a `planning` peer wakes active members.
   - Use `wait_messages: true` as a task-less member waiting on peer feedback.
   - Use `message_agent(to, text, reply_to?, run?)` to answer worker questions (`reply_to`), nudge workers, or send async notes to peer leads (`"leads"`, `"lead"`, or `"lead:<name>"`). Inside parallel slices, workers coordinate via `swarm message peers 'note'` and read-only `swarm inspect <peer> result`.
4. **Inspect, Steer & Recover**:
   - `inspect_agent(id, view, path?, attempt?)` shows `status`, stored `prompt`, `diff`, `result`, `files`, `log`, `checks`, or `history`.
   - Release or refine an unstarted gate: `update_agent(id, hold: false, expected_rev?, prompt_append?, ...)`. When releasing a gate proposed or edited by another member, inspect `prompt` first and pass `expected_rev`.
   - Recover terminal non-done agents: `retry_agent(id, ...)` or `accept_agent(id, reason)`. Stop stuck agents with `cancel_agent(id)`.
5. **Apply & Close**:
   - `apply_patch(id, expected_sha)` merges the reviewed patch into your worktree under a per-worktree lock and records a checkout-scoped receipt (ask the user first unless authorized).
   - When all work is finished and peers have left, call `close_run()`.

## Built-In Flows (`spawn_flow`)

| Flow | DAG | Best For |
|---|---|---|
| `plan-review` | `plan` (RO) → `review` (or isolated `slices`) → `[gate] revise` | Author, critique, and refine a plan (`/publish/plan.md`, `/publish/review.md`; works in scratch runs) |
| `implement-review` | `impl` (or parallel `slices` with `peers` → `integrate`) → `review` (RO) → `[gate] fix` | Build + independent read-only diff review; cancel `fix` and apply immediately if clean |
| `implement-accept` | `impl` (or parallel `slices` with `peers` → fused `accept`, or optional `integrate` when configured) | High-leverage local/hybrid build + cold adversarial frontier audit & root-cause fix (`/publish/acceptance_review.md`; ungated by default) |
| `implement-concurrent` | writable `owner` (`t=0`, `max_children=6`, enforced child defaults) → dynamic workers → incremental `swarm pull` + acceptance (optional `finalize`) | Lowest wall-clock latency & automatic solo/parallel sizing across small, coupled, and multi-subsystem tasks (ungated by default) |
| `compare-judge` | parallel `option` slices (`isolated: true`) → `judge` (RO, `reviewer`) | Unbiased A/B design or tradeoff comparisons (`/publish/verdict.md`; works in scratch runs) |

## CLI Parity & Observability

- **CLI**: `swarm status [--json]`, `swarm context [--quiet-if-idle]`, `swarm join [RUN] --focus "..." --scope path/ [--status planning]`, `swarm leave`, `swarm flow <name> "task..." [--slice id@role=task] [--step-resources step=cpu:N,mem:M,timeout:T] [--dry-run]`, `swarm spawn`, `swarm plan`, `swarm wait [--wait-messages]`, `swarm inspect ID prompt|diff|result|files`, `swarm update ID --release --expected-rev N`, `swarm message leads|ID 'note'`, `swarm messages [--run ID]`, `swarm apply ID SHA`, `swarm runs close`, `swarm insights [--days N] [--json]`, `swarm config reload`.
- **Dashboard & TUI**: `swarm ui` (web dashboard) and `swarm top` (live terminal monitor).
- **Trouble**: `swarm doctor` (and `swarm install --skill-only` to refresh drifted skills).
- **Report Swarm tooling friction**: When Swarm itself causes friction during a run (awkward UX, noisy or truncated tool output, stale state/hooks, overlap false positives/negatives, retry/merge rough edges, or avoidable round-trips), call out the concrete issue in your handoff to the user and propose a targeted improvement. Skip when execution was smooth.
