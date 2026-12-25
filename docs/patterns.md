# Multi-agent workflows

Start with a [built-in recipe](#3-built-in-recipes) for implementation and review. For custom workflows, use the same dependencies and gates directly with `swarm plan` or `spawn_agents`.

The first three workflows use the [sample roles](#2-roles-and-model-limits). Configure them before creating the run. Each run keeps the roles it started with. To try the scratch example you only need a working default harness.

---

## 1. Five workflows

### Decide what to delegate

Name the result each worker can deliver while you make progress elsewhere. Estimate whether startup, tool access, review and merging will fit the deadline. One owner can often complete a tightly coupled change faster than a team. Check the actual tools and dependencies on all eligible machines before distributing time-sensitive work.

For a parallel task, give each worker ownership, constraints and one acceptance check. Keep shared requirements in a source file or publish a single artifact that every consumer can read with `ref`. Let workers decide how to implement their part. For example, a useful assignment is “Own the limiter package. Enforce the rate contract in /inputs/scout/map.md. Test concurrent requests at the threshold. Report affected callers, focused test results and remaining risks.”

### Map the code before parallel changes

A read-only scout maps the code. Two builders use the report, then an architect combines their patches. Only the architect's patch needs to reach your checkout.

```text
scout ──┬── ref ──→ limiter ── from ──┐
        ├── ref ──→ wire ───── from ──┼──→ integrate
        └────────────── ref ──────────┘
```

Use `ref` for a report or diff and `from` to start with changes applied. Declare dependencies before their consumers. A plan can branch and join at any stage, as long as the dependencies have no cycles. Use `hold` to pause an assignment for approval.

```json
{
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
      "task": "Read /inputs/scout/map.md and implement rate-limiter config parsing and error metrics."
    },
    {
      "id": "integrate",
      "role": "architect",
      "from": ["limiter", "wire"],
      "ref": ["scout"],
      "task": "Use /inputs/scout/map.md to connect the limiter to the HTTP middleware. Verify the configuration and metrics, add a request-level test and run the relevant test suite."
    }
  ]
}
```

1. Save the JSON as `plan.json` and run `swarm plan --file plan.json`, or pass it to `spawn_agents`.
2. Run `swarm wait scout` and confirm that the scout succeeded. Read its report with `swarm inspect scout files map.md`.
3. Refine the assignments if needed, then run `swarm update limiter --release` and `swarm update wire --release`. Release each gate separately.
4. Run `swarm wait integrate`. Both builders must finish before integration starts. If their inputs conflict, see [resolve conflicts](#resolve-conflicts-and-reuse-partial-results).
5. Review `swarm inspect integrate diff` and `swarm inspect integrate checks`. If satisfied, [apply the combined patch by SHA](cli.md#review-your-first-patch).

---

### Approve a design before implementation

Ask the architect for a design and hold both workers until you approve it. Override the architect’s write access on this task.

1. In `spawn_agents`, assign `architect` the role `architect`, set `read_only: true` and request `/publish/design.md`. Give `w1` and `w2` the role `worker`, `ref: ["architect"]` and `hold: true`.
2. Use `wait_agents(all: true)` to watch for the two ready gates.
3. Read the design with `inspect_agent(id: "architect", view: "files", path: "design.md")`.
4. Release each worker with `update_agent(id: "w1", hold: false)`, changing the ID for the second call. You can include `prompt_append` to pass on design constraints.

---

### Review changes across several patches

A reviewer started after you apply patches sees a snapshot of your current checkout. Its own `git diff HEAD` starts empty. To review all changes since the run began, use `--diff-base run_base` in that run. To compare against a Git revision instead, pass a ref such as `HEAD~1`.

```sh
swarm spawn --id review --role reviewer --stage review --diff-base run_base \
  "Review /inputs/_diff/diff.patch and /inputs/_diff/changed_files.txt against the current /workspace. Write findings to /publish/review.md."
```

Swarm computes a byte-preserving diff against that immutable tree and mounts `/inputs/_diff/diff.patch` and `/inputs/_diff/changed_files.txt` inside the reviewer's sandbox.

---

### Resolve conflicts and reuse partial results

- **Merge overlapping changes.** Give an integrator `from: ["w1", "w2", "w3"]` and `from_conflict: "ref"`. Non-conflicting inputs merge into `/workspace`. The integrator must review the entire `/inputs/<id>/diff.patch` for each conflicting input, including any files that merged cleanly on their own.
- **Retry a task in place.** Use `retry_agent` to change resources, model or instructions. The new attempt starts clean. Look for the previous attempt’s partial patch in `/inputs/_prev/diff.patch`, its report in `/inputs/_prev/result.md`, and its published files under `/inputs/_prev/published/`. Follow the worker brief before applying a partial diff.
- **Accept usable partial output.** Inspect the artifact first. For example, `accept_agent(id: "review", reason: "The report was complete before timeout")` allows downstream `ref` tasks to use the report. A valid patch can also satisfy a `from` dependency. The original outcome stays in the run statistics.

---

### Scratch work outside Git

Compare two independent designs outside Git. The judge can read both proposals through the explicit references.

```sh
swarm spawn --workspace none --id draft-a --isolated --read-only "Design a queue with bounded retries. Write /publish/a.md."
swarm spawn --workspace none --id draft-b --isolated --read-only "Design a queue that quarantines failed jobs. Write /publish/b.md."
swarm spawn --workspace none --id judge --ref draft-a,draft-b --read-only "Compare /inputs/draft-a/a.md and /inputs/draft-b/b.md on recovery and overload. Write /publish/verdict.md."
swarm wait --all judge
swarm inspect judge files verdict.md
swarm runs close
```

Run these commands in the same session. If `wait` returns early, repeat it until the judge settles. Inspect the report after the judge succeeds, then close the scratch run. Scratch runs start from an empty tree, skip project checks and workspace setup, and refuse `apply_patch`. They work outside Git.

---

## 2. Roles and model limits

Add these roles to your project’s `swarm.toml` or to `~/.config/swarm/swarm.toml`. They inherit the run's [default harness](operations.md#automatic-worker-selection) and model. Run `swarm config check` to validate the file.

```toml
[roles.scout]
description = "Map the repository"
read_only = true
timeout_seconds = 600

[roles.worker]
description = "Implement a change"
timeout_seconds = 1800
# Optional Pi routing. Replace these selectors with models from swarm nodes --models.
# harness = "pi"
# models = ["local/fast-coder", "local/fallback-coder"]

[roles.architect]
description = "Design and integrate changes"
read_only = false
timeout_seconds = 2400

[roles.reviewer]
description = "Review a diff"
read_only = true
```

Both built-in recipes look for a writable `worker` and `architect`. For `implement-concurrent`, a writable `owner` takes precedence over `architect`. Missing roles fall back to run defaults. An explicitly selected role must exist. Use `--read-only` for individual design tasks that should produce a report only.

For local inference, set per-model limits in the machine file only. Match the selectors to your own models.

```toml
[node.model."local/large-moe"]
max_concurrent = 1   # RAM-spilled experts: keep solo

[node.model."local/fast-coder"]
max_concurrent = 4   # Use the concurrency your model server supports
```

Explicit task settings override role defaults, including `--read-only=false` and `--max-children 0`. In a role, use either `model` for one selector or `models` for a list of candidates. Passing `--model` replaces the list for that task.

### Reviewing run statistics

Use the same lookback period when comparing a repository with fleet-wide activity. Replace `myrepo` with a repository name or key.

```sh
swarm runs --stats --since 7d
swarm runs --stats --since 7d --repo myrepo --json
```

Swarm groups attempts across worktrees by repository key. Each attempt uses the role, harness and model recorded for that attempt, even when a retry changes models. `TIER` indicates model locality. `1ST%` is the share of first attempts that finished with `done`. Check results and patch applications are separate evidence.

---

## 3. Built-in recipes

Choose a recipe based on who splits the work. The [router benchmark](benchmarks.md#four-changes-to-one-go-router) compares the two approaches. Both use `spawn_flow` or `swarm flow` and share the same run and task model as custom plans.

- **`implement-accept`** lets you define the slices. The builders run in parallel, then a writable acceptance agent integrates their patches, resolves conflicts, and writes `/publish/acceptance_review.md`. Without slices, one builder handles the task.
- **`implement-concurrent`** lets the owner decide which work to delegate. The owner can pull completed changes with `swarm pull` and handles acceptance. Use `roles.impl` and `step_resources.impl` to set child defaults. The owner can start up to six children by default, subject to the run budget. Set `roles.finalize` for a separate final pass.

Preview the expanded tasks, roles, budget, and placement advice with `swarm flow implement-accept "Add retry backoff" --dry-run` or `preview: true` over MCP. With one default model you may see a warning that implementation and review share a model family. To use independent models, configure different families for `worker` and `architect`.

Built-in recipes require a Git checkout. Use [scratch tasks](#scratch-work-outside-git) for work outside a repository.

For custom delegation, use `swarm spawn --max-children 2 --child-role worker "Implement retries and update the docs"`. The child role is a default that children may override. The default `policy.max_depth = 3` allows a worker to delegate to a second level that can itself start leaf workers. All levels count toward `policy.max_tasks`.

The following preset uses the sample roles above. Add it to the same file and run `swarm flow thorough "Add retry backoff" --dry-run` to see the held acceptance task.

```toml
[flows.thorough]
flow = "implement-accept"
description = "Hold integration and review until the lead releases the gate"
gate = true

[flows.thorough.roles]
impl = "worker"
accept = "architect"
```

---

## 4. Share a repository run across sessions

Sessions in sibling Git worktrees can coordinate in one shared run.

1. Run `swarm context` to see active repository runs, member scopes, and busy local models without starting a daemon. `swarm install` registers hooks that keep the context current in AgY, Claude Code, Codex and Pi.
2. To share your plans before starting workers, use `swarm join --focus "Update API" --scope internal/api/ --status planning`. Any joined member can direct the run. Planning status lets a ready gate wake an active peer.
3. Before releasing another member’s gate, inspect the worker prompt and pass the current `spec_rev` as `expected_rev`. Each checkout records its own apply receipts, so sibling worktrees can apply the same reviewed patch independently.
4. When one compatible run is open for the repository, new tasks attach to it automatically. Omit `goal` and `new_run` for follow-up work. Close the run once the shared work is complete. Inactive runs, including runs with only held gates, close automatically after `retention_hours`.

---

## 5. Peer coordination and worker notifications

**Use one track for workers who need a shared board.** When a lead declares at least two agents without tracks in one `swarm plan` or `spawn_agents` batch, those agents receive a shared track automatically. Separate `swarm spawn` calls need the same explicit `--track` on each task. For a later batch that should share the same board, reuse that track. A child inherits its parent’s track by default.

```sh
swarm spawn --track limits --stage build --id limiter "Implement the limiter. Own the limiter package and test threshold behavior."
swarm spawn --track limits --stage build --id wire "Wire the limiter into HTTP middleware. Own configuration, metrics and request tests."
swarm wait --view progress --wait-messages --all limiter wire
```

An untracked worker can still message eligible peers. It cannot post to the board. If board access matters, set the track before launching. Waits can return early for a message, stall or gate. Handle the event and repeat the wait while work remains.

### Choose the audience

- **One collaborator.** Use `swarm message wire 'Please verify the timeout fallback in the HTTP test'` when only the wiring agent needs to act.
- **Shared finding.** A tracked worker can post `swarm note 'config.go rejects zero limits. TestZero confirms this. Omit the field to disable limiting.' --notify` when the discovery changes work already in progress. For useful background that can wait until the next task starts, omit `--notify`.
- **Decision.** A lead can issue `swarm message board --kind decision --track limits --notify 'Omitted limit disables limiting. Reject an explicit zero.'` and later replace the decision with `--supersedes ID`. Keep logs and longer evidence in `/publish/` and refer to the relevant file.

### Delivery and scope

Sibling tasks with the same parent, creator, track and stage can see each other in `swarm status --json`. They can send `swarm message peers 'note'` to active and queued siblings, or inspect a sibling’s result, diff or files. Set `isolated: true` for independent proposals or reviews.

Non-isolated workers in a track can share findings with `swarm note 'The timeout is set in client.go' --notify`. Each attempt can post up to three notes of 512 bytes each. Use `--warning` for a risk. Leads can also post decisions, supersede entries or retract them.

Eligible peers and downstream workers receive a snapshot of the run board in `/inputs/_board.md` at startup, capped at 4 KiB. The `--notify` flag also sends a notice to eligible active attempts. Isolated tasks do not receive board entries.

Pi injects unread notes at tool boundaries. AgY and Codex surface fixed notices at `PreInvocation` and `PostToolUse`, respectively. Claude workers read `/inbox/messages.md` directly.

### Integrate from short handoffs

Use `swarm inspect limiter handoff` or `inspect_agent(id: "limiter", view: "handoff")` for an overview. Check the outcome, changed paths, published files, check counts and worker’s summary. Read the relevant files and diff before accepting changes. Resolve shared-interface conflicts and run the combined verification once.

When development shifts to operating or maintaining a system, pass on the deployed state, current decisions, unresolved risks and verification commands. The next owner can load the evidence it needs. Include the run ID for inspection and use explicit inputs for shared code and artifacts.
