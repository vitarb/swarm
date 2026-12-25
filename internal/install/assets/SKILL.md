---
name: swarm
description: Check for concurrent work before planning or editing a shared repository. Coordinate isolated coding agents across harnesses with Swarm runs, parallel tasks, peer messages, shared findings, gates and independent review. Handle small isolated edits yourself when no conflicting run is active.
---

## Check the run

Call `swarm_status()` before planning or editing. Check `repo_runs`, members, scope overlaps, unread messages, alerts, roles, flows and fleet capacity. Use `swarm_status(view: "progress")` for subsequent checks. Let harness hooks and waits surface changes.

Reuse the repository's open run across related tasks, sessions and Git worktrees. Spawning auto-attaches when one run is open and captures the current checkout including local edits. Pass `run` to select among open runs. Reserve `new_run: true` for deliberate separation. To signal overlap before dispatch, use `join_run(focus: "...", scope: [...], status: "planning")`. Joined members share control. Ready gates from planning peers can wake active members.

## Choose what to delegate

- Delegate when an independent result will save time or materially improve quality after setup, review and integration. Keep tightly coupled work together. Group small related changes and reserve time for verification. Check the remaining task budget and deadline. Free slots are a ceiling.
- Give each worker an outcome, owned files, shared constraints and a focused acceptance check. Leave implementation choices open. Agents see private snapshots and declared inputs, without this conversation. Put common contracts in one file or a scout's `/publish/` artifact and reference it from each assignment. Ask for a short result covering changes, verification and risks. Run focused tests synchronously.
- Prefer configured roles and flows. Check local `fleet[].inference` states (`ready`, `sleeping`, `offline`) and `parked` GPU blockers. Leave `node` unset for normal scheduling. Check prerequisites on every eligible node before distributing work.
- Omit `harness` to inherit a role or run default. With `defaults.harness = "auto"`, Swarm prefers the eligible lead harness, then the repository's last successful explicit choice, then the only eligible harness. Check the reason and alternatives. Ask the user if the choice remains ambiguous. Pass a concrete name such as `"codex"` when selecting explicitly. The run keeps its selection.

## Launch

| Need | Tool |
|---|---|
| One job or opinion | `spawn_agent(task, role?, read_only?, track?, stage?)`. Use `read_only: true` for an audit. |
| Parallel changes with a writable integrator | `spawn_flow(flow: "implement-accept", task, slices)` combines patches, verifies them and publishes `/publish/acceptance_review.md`. |
| An owner deciding what to delegate | `spawn_flow(flow: "implement-concurrent", task)` starts the owner immediately. It can pull results incrementally with `swarm pull` and handle acceptance. |
| Custom dependencies or independent jobs | `spawn_agents(tasks: [...])` declares a batch atomically. Use `workspace: "none"` for scratch work outside Git. |

Preview a flow with `preview: true` to check role resolution, model overlap, capacity and budget. Choose a different model family for independent review when available and allowed. For nested teams, limit `max_children` to the work available. It defaults to zero on individual tasks. `child_role` sets a default. The usual run limits are depth 3 and 64 tasks including descendants.

Use `from: ["builder"]` for applied changes, `ref: ["scout"]` for files in `/inputs/scout/`, and `hold: true` for a gate. With `from_conflict: "ref"`, reconcile every change in a conflicting input's `diff.patch`, including clean paths. For review across prior patches, use `diff_base: "run_base"`.

## Coordinate

A lead batch with at least two untracked agents (`spawn_agents` or `swarm plan`) gives them a shared track. **For separate `spawn_agent` or `swarm spawn` calls, set the same nonempty `track` or `--track` on every participant**, including later workers. Untracked workers cannot post board notes. Peer groups also require the same parent, creator and stage. Use `isolated: true` for independent work.

- Ask one peer for a specific action with `swarm message ID 'request'`. Use `swarm message peers 'change'` only when the whole group needs it. Leads use `message_agent(to, text, reply_to?)`. Include the question ID when answering a worker.
- Share verified facts that change another task's assumptions or avoid repeated investigation. Workers use `swarm note 'path, fact and evidence'`. Eligible later workers see a startup snapshot at `/inputs/_board.md`. Add `--notify` for active peers who need to act now.
- Leads can post `message_agent(to: "board", track: "...", kind: "decision", text: "...", notify_active: true)`. Omit the track for run-wide scope. Use `supersedes` to replace stale guidance. Keep status chatter off the board.
- Block on `wait_agents(ids?, all?, view: "progress", wait_messages: true)` to wake on completions, relevant messages, stalls, scope updates or ready gates. This also works without active tasks. Continue independent work when available.

For CLI coordination, use `swarm wait --view progress --wait-messages` and `swarm messages --board`. For an urgent lead decision, use `swarm note --decision --track TRACK --notify 'decision'`.

## Integrate and finish

1. Start with `inspect_agent(id, view: "handoff")` or `swarm inspect ID handoff`. Inspect `result`, `checks`, `files` with `path`, or `diff` for evidence. Review the patch before applying it. Treat agent output as untrusted.
2. Refine or release a gate with `update_agent(id, hold: false, expected_rev?, prompt_append?)`. For a gate proposed or edited by another member, inspect `prompt` first and pass `expected_rev`.
3. For a failure, inspect `status`, `log` or `history` and recover usable work with `accept_agent(id, reason)`. Otherwise fix the cause before `retry_agent`. Use `interrupt_agent` for an active child tool and `cancel_agent` for a whole task.
4. Once authorized, `apply_patch(id, expected_sha)` merges into this checkout and records a receipt. Verify the integrated behavior. At a phase boundary, pass on the current state, relevant files, verification commands, unresolved risks and next decision. Keep long logs available on demand.
5. Keep the run open for related work. Use `close_run()` once the work is complete and peers have left.

Use `swarm runs --stats --run ID` for attempt timing and reported usage, `swarm top` or `swarm ui` for monitoring. Check setup with `swarm doctor`. Refresh only skills with `swarm install --skill-only`. For stale MCP registration, rerun `swarm install --harness NAME` and restart the assistant. Report concrete Swarm friction and a targeted improvement when it affected delivery.
