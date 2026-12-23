# Multi-Agent Playbooks & Role Tuning

> [!NOTE]
> **WIP / Pre-Release (`< v1.0`):** Swarm is under active pre-release iteration. Wire protocols, event schemas, CLI JSON, MCP tool schemas, and config keys may change freely prior to `v1.0`.

Swarm intentionally has no workflow DSL in the server. Every multi-agent architecture compiles to the same small set of primitives: **long-lived shared runs per repository (`RepoKey`)**, equal peer co-leads with optional `status: active | planning`, **four built-in client DAG flows** (`spawn_flow` / `swarm flow`), atomic custom DAGs (`spawn_agents` / `swarm plan`), **held gates** (`hold: true` + `update_agent`), **semantic roles** (`[roles.<name>]`), **per-model placement caps** (`[node.model."..."]`), **Hydra peer coordination** (`peers` + Pi tool-boundary inbox injection), and **dynamic recovery** (`retry_agent` overrides, `accept_agent`, `from_conflict: "ref"`).

---

## 1. Five Proven Playbooks

### Playbook 1: Scout → Gate → Parallel Build

Use a fast, cheap, read-only local model to map the codebase first, pause at a gate before committing expensive build slots, refine worker prompts from what the scout discovered, then release parallel workers.

```json
{
  "goal": "Add rate limiter to HTTP proxy",
  "tasks": [
    {
      "id": "scout",
      "role": "scout",
      "stage": "scout",
      "task": "Map all middleware hooks, config structs, and existing HTTP tests. Write /publish/map.md with exact file paths, signatures, and invariants."
    },
    {
      "id": "limiter",
      "role": "worker",
      "stage": "build",
      "ref": ["scout"],
      "hold": true,
      "task": "Read /inputs/scout/map.md and implement the token-bucket limiter package + unit tests."
    },
    {
      "id": "wire",
      "role": "worker",
      "stage": "build",
      "ref": ["scout"],
      "hold": true,
      "task": "Read /inputs/scout/map.md and wire rate-limiter config parsing and error metrics."
    }
  ]
}
```

**Loop:**
1. Declare the batch with `spawn_agents` (or `swarm plan --file plan.json`).
2. `wait_agents()` settles `scout` and wakes immediately with `gates: [limiter, wire]`.
3. Inspect `/publish/map.md`, refine either worker's prompt with `update_agent(id, prompt_append: "...", hold: false)`, and both workers start in parallel.
4. Apply patches cleanly, then run a final review wave in the **same run**.

---

### Playbook 2: Gated Architect Review Before Implementation

Place a read-only heavy-reasoning architect ahead of parallel workers and gate the workers until you approve the design.

1. `spawn_agents`: `architect` (`role: "architect"`, writes `/publish/design.md`) → `w1`, `w2` (`role: "worker"`, `ref: ["architect"]`, `hold: true`).
2. `wait_agents(all: true)` wakes as soon as `architect` settles and `w1`/`w2` become ready gates.
3. Read `inspect_agent("architect", "files", path: "design.md")`.
4. Either release `w1`/`w2` (optionally appending constraints via `update_agent`), rewire dependencies (`update_agent(..., from: [...], ref: [...])`), or cancel and re-plan without spinning up another run.

---

### Playbook 3: Independent Diff Review Across Waves (`diff_base`)

Because unified runs keep multiple apply/edit waves in one Run using per-task checkpoint bases, a checkout-based reviewer spawned after applying patches starts on a fresh synthetic commit where `git diff HEAD` inside the sandbox is empty.

Pass `diff_base: "run_base"` (or any git ref such as `"master"` or `"HEAD~1"`):

```sh
swarm spawn --id review --role reviewer --stage review --diff-base run_base \
  "Review /inputs/_diff/diff.patch and /inputs/_diff/changed_files.txt against the current /workspace. Write findings to /publish/review.md."
```

Swarm computes a byte-preserving diff against that immutable tree and mounts `/inputs/_diff/diff.patch` and `/inputs/_diff/changed_files.txt` inside the reviewer's sandbox.

---

### Playbook 4: Conflict-Resilient Fan-In & Partial Salvage

When parallel workers touch overlapping files or an expensive agent times out after writing a complete report or partial patch:

- **Resilient merge (`from_conflict: "ref"`):** Spawn an integrator with `from: ["w1", "w2", "w3"]` and `from_conflict: "ref"`. Non-conflicting inputs merge directly into `/workspace`; any conflicting input is demoted into `/inputs/<id>/diff.patch` (recorded in `AttemptStarted.Demoted`). Applying the integrator never falsely marks demoted inputs as applied.
- **Surgical retry (`retry_agent`):** If a worker hits OOM, timeout, or merge conflict, retry it in place with overrides (`memory_mib`, `timeout_seconds`, `model`, `from_conflict: "ref"`, `prompt_append`) instead of abandoning downstream edges. The retry starts on a clean workspace, but the most recent prior attempt's partial outputs are mounted read-only under `/inputs/_prev/` (the captured `diff.patch` and `result.md` keep their names; published files go under `/inputs/_prev/published/` so no published path can collide with them) so the agent can salvage or `git apply` them instead of starting from scratch.
- **Partial output promotion (`accept_agent`):** If a long read-only review timed out after writing `/publish/review.md`, or a worker produced a usable partial patch before failing, call `accept_agent(id, reason: "...")`. Its true terminal state (`timed_out` / `failed`) is preserved for honest telemetry, while downstream `ref` (and `from`, when a valid patch exists) tasks immediately unblock.

---

### Playbook 5: Non-Repo Scratch Pipelines (`workspace: "none"`)

For research synthesis, architecture comparisons, prompt/spec drafting, or multi-model judging outside any git repository:

```sh
swarm spawn --workspace none --id draft-a --role architect --read-only "Draft proposal A in /publish/a.md"
swarm spawn --workspace none --id draft-b --role reviewer --read-only "Draft proposal B in /publish/b.md"
swarm spawn --workspace none --id judge --ref draft-a,draft-b --read-only "Compare /inputs/draft-a/a.md and /inputs/draft-b/b.md; write /publish/verdict.md"
swarm wait --all
swarm inspect judge files verdict.md
swarm runs close
```

Scratch runs run against git's canonical empty tree, skip `[checks.*]` and workspace setup automatically, work from any directory without `git init`, and refuse `apply_patch`.

---

## 2. Role Profiles & Hardware Concurrency Tuning

Define reusable semantic roles in project `swarm.toml` (or machine `~/.config/swarm/swarm.toml`) and pin hardware concurrency limits per model in machine config (`~/.config/swarm/swarm.toml`):

```toml
# Project or machine swarm.toml
[roles.scout]
description = "Fast read-only repository mapper"
harness = "pi"
model = "local/fast-coder"
effort = "high"
read_only = true
timeout_seconds = 600

[roles.worker]
description = "Parallel implementation worker (warm-first fallback across local models)"
harness = "pi"
models = ["local/fast-coder", "local/fallback-coder"]
effort = "high"
memory_mib = 8192
timeout_seconds = 1800

[roles.architect]
description = "Deep design and integration lead"
harness = "codex"
model = "gpt-5"
effort = "high"
read_only = true
memory_mib = 8192
timeout_seconds = 2400
```

```toml
# Machine ~/.config/swarm/swarm.toml (machine layer only)
[node.model."local/large-moe"]
max_concurrent = 1   # RAM-spilled experts: keep solo

[node.model."local/fast-coder"]
max_concurrent = 4   # GPU-resident: safe 4-way fan-out
```

Per-call flags override role defaults cleanly, including explicit `--read-only=false`, `--max-children 0`, or `--model` (which replaces a role's `models` fallback list). When a role defines `models = [...]` (mutually exclusive with `model`), the scheduler evaluates every `(node, candidate)` pair and picks the best available match by residency (`ready` with free slot > `loading`/cloud > `sleeping`), then `models` order, then node priority—preventing single-GPU swap starvation and spilling overflow slices onto secondary nodes automatically.

### Empirical Feedback Loop (`swarm runs --stats`)

Use attempt-attributed stats to tune roles, timeouts, memory caps, and model choices from real evidence rather than guesswork:

```sh
swarm runs --stats --since 7d
swarm runs --stats --repo myrepo --json
```

Every attempt is attributed to the exact `SpecRev` (`role`, `harness`, `model`) that executed it—retried model switches never contaminate earlier failure buckets—grouped by canonical `RepoKey` across worktrees (with collision-safe short display labels and `--repo` worktree-alias resolution), alongside cost `TIER` (`local` vs `cloud`), first-attempt pass rate (`1ST%`), and run-level rollups tracking average agents per run, retries/retry wins, gates, accepted partials, and `from_conflict="ref"` demotions.

---

## 3. Composable Primitives & Built-In Delivery Recipes (`spawn_flow` / `swarm flow`)

Swarm runs on one generalizable model—a single long-lived **Run** per repository (`RepoKey`) hosting multiple **Tracks** (waves/workstreams), **Data Graphs** (`from`/`ref`/`from_conflict`), **Depth-3 Org Trees** (`parent`/`max_children`/`child_role`), **Gates** (`hold`), and **Messaging** (`peers`/`swarm message`).

Use `spawn_flow` (or `swarm flow`) for the two high-frequency code-delivery recipes (compiled deterministically to standard atomic `DeclareRequest` batches in `internal/client/flows.go`):

- **`implement-accept`**: `<p>-impl` (or parallel `slices` with Hydra `peers`) → fused writable `<p>-accept` using `from_conflict: "ref"` (`/publish/acceptance_review.md`; ungated by default).
- **`implement-concurrent`**: writable `<p>-owner` (`t=0`, `max_children=6`, inheriting `roles.impl` / `step_resources.impl` child defaults) → dynamic child workers + incremental `swarm pull` + acceptance (optional downstream `<p>-finalize` when `roles.finalize` is set).

For specialized graphs—such as standalone read-only review → discretionary fix, multi-option scratch comparisons (`workspace: "none"`, `isolated: true`), or Depth-3 org trees (root → cross-harness Depth-2 sub-leads → Depth-3 leaf workers bounded by `1 + k + k^2 <= max_tasks` under default `policy.max_depth = 3`)—declare tasks directly with `spawn_agents` (`swarm plan`) or `spawn_agent` (`swarm spawn --max-children N --child-role worker`). Note that `child_role` sets a default role for children rather than a hard authority boundary.

Use `preview: true` / `--dry-run` for side-effect-free expansion, cross-family overlap checks, local capacity advice, and budget validation before starting a run. Configure reusable role/gate presets as flat tables in `swarm.toml`:

```toml
[flows.thorough]
flow = "implement-accept"
description = "Gated local build + principal writable acceptance"
gate = true

[flows.thorough.roles]
impl = "worker"
accept = "principal"
```

---

## 4. Multi-Session Repo Coordination: Peer Co-Leads

Multiple sessions (for example, a primary implementation lead in the main checkout and a human planning thread in a sibling git worktree) coordinate inside **one shared long-lived Run** instead of spawning competing mini-swarms:

1. **Automatic local discovery (`SessionStart` + per-turn delta hooks):** `swarm install` registers lightweight read-only hooks across AgY (`PreInvocation`), Claude Code (`UserPromptSubmit`), and Pi (`before_agent_start`), plus `swarm context` for manual use. Fresh sessions immediately see active repo runs, joined members with their `status`/scopes, and busy local models without starting a daemon; the per-turn delta hooks keep that state-delta context fresh as the run evolves.
2. **Lazy optional joining (`join_run` as an equal peer):** Call `join_run(focus: "...", scope: ["internal/api/"], status?: "planning")` right during exploration — even with zero Swarm workers spawned. There is no `planner` role or promotion ceremony: every verified joined member can direct the run. `status: "planning"` is informational and marks a peer whose held gates, once ready, can wake active members. Small, disjoint edits do not need to join at all.
3. **Proposed gates without an authz wall:** Any member can stage writable tasks; held gates bubble up into every member's `wait_agents.gates` tagged with the declaring actor's `proposed_by` (when it differs from the primary). Releasing a gate proposed by another member requires explicit `expected_rev` after inspecting its prompt; cross-member releases are revision-checked via the task's last author. Checkout-scoped apply receipts (`applied_in`) let sibling worktrees apply the same reviewed patch independently.
4. **Natural single-run `RepoKey` auto-attach & lifecycle:** Spawning onto a repo whose `RepoKey` matches one open run auto-attaches that run (uploading a checkpoint when the tree diverges, with overlap warnings) — omit `goal`/`new_run` on follow-up tracks to stay inside the same run, and note that incompatible local config changes fail loudly rather than silently fragmenting into a second run. Only close runs when the full workstream is complete (inactive runs, including held-gate-only runs, auto-close after `retention_hours`).

---

## 5. Hydra Peer Coordination, Run Blackboard & Worker Active Inbox Hooks

- **Symmetric `peers`:** Parallel siblings sharing `(Parent, By, Track, Stage)` without `isolated: true` automatically see each other in `Assignment.Peers`, `swarm status --json`, and a 1-line brief hint. Workers can share discoveries via `swarm message peers 'note'` (delivered to active and queued siblings) and inspect siblings read-only via `swarm inspect <peer> result|diff|files`. Independent A/B options or reviewers set `isolated: true` to avoid cross-contamination.
- **Provenance-aware Run Blackboard (`swarm note` -> `/inputs/_board.md`):** Non-isolated workers in a tracked wave share concise verified cross-task facts with `swarm note 'path: fact; evidence' [--warning] [--notify-peers]` (capped at 512 bytes, 3 posts per attempt; Leads may post authoritative `--decision`s or `--supersedes`/`--retract` entries). Eligible entries materialize once at startup into `/inputs/_board.md` (<= 4 KiB) for same-track siblings and downstream `from`/`ref` consumers—zero mid-turn KV-cache busting, automatic invalidation on failed/cancelled/superseded attempts, and server-enforced read redaction for isolated tasks.
- **Pi active inbox & compaction re-anchoring:** Every Pi worker loads an embedded extension (`--no-extensions --extension /worker/.pi/swarm-worker.mjs`) that injects unread `/inbox/messages.jsonl` notes into finalized tool results at tool boundaries (UTF-8 byte-bounded, emitted-prefix cursoring, deduplicated by `seq`) and re-anchors the startup-captured `<original-task>` after context compaction.
- **AgY & Codex active deadline and fixed-notice inbox hooks:** AgY workers stage a `PreInvocation` hook (`swarm _worker-hook agy pre-invocation`) and Codex workers stage an isolated `CODEX_HOME/hooks.json` `PostToolUse` hook (`swarm _worker-hook codex post-tool`) that read the node's atomic `/inbox/seq` marker under a bounded non-blocking flock and emit fixed-text notices (distinguishing coordinator Lead updates from peer notes without ever placing raw message text into hook output) alongside one-shot `/inbox/deadline.json` warnings.
