# Swarm architecture

The CLI and coding assistants direct runs through a local server. The server assigns work to nodes, records progress in an event log and makes results available for inspection. Each worker gets a private workspace. The Lead applies a reviewed patch to a checkout by SHA.

[Concepts](#the-six-concepts) · [Components](#architecture) · [API](#api) · [Monitoring](#live-monitors) · [Scheduling](#scheduler-and-reconciler) · [Storage](#server-internals)

## Overview

Swarm assumes one operator running trusted projects on Linux. See the [trust model](../SECURITY.md) and [upgrade notes](operations.md#upgrades-and-recovery) for the boundaries of this preview.

## Foundations

A single static Go binary (`CGO_ENABLED=0`) provides the CLI, server, node, MCP bridge and worker helper. It uses `net/http` for the API, `github.com/BurntSushi/toml` for configuration and `go.etcd.io/bbolt` for storage. The terminal monitor uses `golang.org/x/sys/unix` for terminal control and `github.com/clipperhouse/displaywidth` for Unicode cell widths.

The first local request that needs the server starts it on demand. The server normally runs a local node. Additional machines run `swarm node`. Each attempt runs in a transient user service. The server closes inactive runs and prunes old results according to its retention policy.

## The six concepts

| Concept | Definition |
|---|---|
| **Node** | A machine that runs work: identity, labels, discovered capabilities, capacity, lease |
| **Run** | Work against one repository base: an immutable resolved spec, budgets, status |
| **Task** | Declared work. `kind = agent \| check`; `parent` (who declared it); `from` and `ref` inputs; resources; placement |
| **Attempt** | One execution of a task on one node. Retry is a new attempt |
| **Artifact** | Immutable bytes addressed by sha256: patch, result, logs, published files |
| **Event** | Typed record in the run's append-only log. Run state is a pure fold |

Two separate relations between tasks: the **org tree** (`parent`: ownership, budgets, cancellation) and the **data graph** (`from`, `ref`: which patches form the workspace, which published files are visible). They are never inferred from each other.

## Architecture

One binary, one API, four layers, and by default one machine: the Lead's workstation runs the Lead session, the repository, and a single service that is both control plane and node. Further machines are optional and run only a node.

| Layer | Packages (`internal/`) | Boundary rule |
|---|---|---|
| Harness integration | `harness`, `stream` | Knows nothing of server, node, HTTP or scheduling. A vendor format change stays in one file |
| Node execution | `node`, `inference`, `runtime`, `repo`, `scrub` | Never imports `server` or `store` |
| Control plane | `model`, `config`, `store`, `server` | `model` is pure. `server` never imports `node`, `inference` or `runtime` |
| Interfaces | `api`, `client`, `mcp`, `ui`, `tui`, `install` | Everything goes through `api`; `install` touches only the harnesses' own configuration |

A test over `go list -deps` enforces the rules. `cmd/swarm` wires the roles as subcommands.

- **Server (`swarm server`)** — the only writer. Event log, artifact and object stores, node registry, reconciler, scheduler, message routing, API, dashboard. By default it also runs this machine's node in the same process, so a workstation has one service to install, start and diagnose. The two halves still talk over loopback HTTP with the protocol a remote node uses, and the packages never import each other. `--no-node` gives a server-only hub.
- **Node (`swarm node`)** — for every further machine. `swarm nodes add` on a machine that already uses the server prints one line (the first time with `--listen ADDR`, which opens the server to other machines); pasted on the new machine, it fetches the server's own binary (so the versions match), points the machine at the server (`swarm node join`: token, `[client] server`, a user service) and reports which harnesses are usable there. `swarm node leave` undoes it. Discovery, lease, assignment pull, local git and artifact cache, spool shipping, and a thin `Runtime` interface (launch a unit, stop it, ask whether it is active) with two implementations: systemd + bubblewrap + pasta, and a fake for tests.
- **Lead session** — CLI and stdio MCP server, on the machine with the repository (or outside git for `workspace: "none"` scratch runs). It snapshots working trees under a canonical per-worktree lock (`<git-dir>/swarm-checkout.lock`), discovers and joins shared repo runs (`RepoKey`) as equal peer members (optional informational `status: active | planning`), auto-attaches a spawn to the sole open run matching the repo key, expands built-in DAG flows (`spawn_flow`), computes immutable `diff_base` diffs, and applies approved patches with checkout-scoped receipts. Fast read-only hooks (`swarm hook <harness>` / `swarm context`) surface active repo runs without starting a daemon; per-turn delta hooks keep that context fresh. The dashboard and `swarm top` TUI project the same run views.

**Connectivity.** Nodes and clients long-poll the server over HTTP+JSON (or HTTPS through an operator-managed reverse proxy such as Tailscale Serve, Caddy, or Nginx; `HTTP_PROXY`/`HTTPS_PROXY` are honored for non-loopback remotes). The server never connects to a node. The default listener is `127.0.0.1:8743`. For remote nodes, `swarm nodes add --listen ADDR` binds a private VPN/LAN address, `swarm nodes add --url https://...` advertises a reverse proxy, and `[server] require_auth = true` enforces authentication on loopback listeners behind `ssh -R` tunnels or header-stripping proxies (see [SECURITY.md](../SECURITY.md)).

**Storage.** The server uses bbolt through a small `Store` interface with an in-memory twin. Each run has an event log in `events.db`. A separate `_nodes` bucket preserves registrations, epochs and drain flags. After a restart, a known node can still be named in a declaration but cannot take work until it registers again. SHA-256 hashes of per-node bearer tokens are persisted separately in `server/node_tokens.json` (`0600`) so binary rollbacks never collide with `events.db` buckets. Artifacts and per-attempt logs are files.

### What an agent gets

| In the sandbox | Purpose |
|---|---|
| `/workspace` | Private copy of the repository (or an empty scratch dir for `--workspace none`) |
| `/inputs/<agent>/` | Upstream reports, published files, and `diff.patch` for `ref` or demoted `from` inputs |
| `/inputs/_diff/` | Immutable `diff.patch` and `changed_files.txt` when declared with `diff_base` |
| `/publish/` | Extra artifacts to return alongside the git patch |
| `/inbox/messages.md` | Message inbox delivered on node polls (active notices in Pi, AgY and Codex, passive in Claude; `swarm ask` blocks when an answer is required) |
| `swarm` | `swarm ask`, `swarm status --json`, and (`max_children > 0`) `spawn`, `wait`, `pull` |

### Three classes of data

| Class | Examples | Where |
|---|---|---|
| Events (15 types) | lifecycle, members, spec revisions, partial accepts, messages, applied | run log; drives the fold |
| Live progress | phase (including `waiting`), last action, counters, usage, memory, CPU | node poll payload, memory only |
| Bulk logs | stream log, stderr, resource samples | per-attempt chunk files, shipped by byte offset |

Events: `run.created{spec, base, primary}`, `run.closed`, `member.joined{id, client_id, status, focus, scope, checkout, primary}`, `member.left{id, reason}`, `task.declared{spec}` (initializes `SpecRev = seq`; carries optional `track`, `isolated`), `task.updated{task, spec}` (replaces spec, appends previous revision to `PriorSpecs`, updates `SpecRev = seq`), `task.accepted{task, attempt, reason}` (immutably promotes a terminal non-done agent's usable output), `task.cancelled`, `attempt.created{task, attempt, spec_rev, cause, from, ref}`, `attempt.placed{node, epoch}`, `attempt.started{start_tree, demoted}`, `attempt.lost`, `attempt.finished{outcome, exit, error, metrics, usage, result, patch, check, published, pulled}`, `message.posted{id, from, to, recipients, kind, reply_to, body, artifacts}`, `integration.applied{attempt, tasks, patch, checkout, head}`.

Task state: `blocked → pending → placed → running → done | failed | timed_out | oom | stopped | input_conflict | cancelled`. `lost` is a non-terminal mark; the first `done` attempt matching the task's current `SpecRev` wins. A task with `hold: true` stays `blocked` until released; once its upstream inputs are satisfied, `ReadyGate(t)` is true with deterministic `GateReadySeq`. A task that cannot be placed is `failed` with error code `unschedulable`; there is no separate state. A test iterates every event type and task state so an unhandled one fails the suite.

### Fold rules

`run.Apply(event)` either applies an event or returns an error and leaves the run unchanged. The server calls it before appending; replay calls it on load.

**Envelope.** `{seq, t, type, actor, key, body}`. `seq` is per run and gapless from 1. `actor` is `lead`, `system`, `node:<id>` or `task:<id>`. `key` is an optional idempotency key.

**Run.** `run.created` is event 1 and appears once. After `run.closed`, `task.declared`, `attempt.created` and a second `run.closed` are rejected; everything else is still accepted so late results are not lost.

**Declaring & updating a task.** Specs arrive fully resolved (`explicit > role > harness default > run default`) and may carry `role`, `stage`, `hold`, `diff_base`/`diff_inputs`, and (for Lead tasks without `from`) a per-task checkpoint `base`. All `from` predecessors of a task must share one `EffectiveBase` commit (inherited onto the task and its checks when different from `run.Base`). Declaration and `task.updated` reject cycles (`HasCycle`), live-ancestor dependencies (`DependsOnLiveAncestor`), read-only `from` inputs, and budget overflows. Standalone `task.updated` is permitted only while `len(t.Attempts) == 0`; once a task has run, spec overrides occur only atomically with retry (`[task.updated, attempt.created]` in one batch). Previous specs are preserved in `Task.PriorSpecs` so `Run.Refs()` (GC), active-attempt draining, and `/v1/stats` remain exact.

**Partial acceptance (`task.accepted`).** Legal on an open run for a terminal, non-`done`, non-`cancelled`, non-accepted `KindAgent` task whose deciding attempt produced usable output (`HasPatch()` with valid commit, `len(Published) > 0`, or `Result != ""`). Preserves the true terminal state (`timed_out`, `failed`, `oom`, `stopped`) while permanently pinning `AcceptedAttempt` so `UsableInput` / `FromReady` unblock downstream `ref`/`from` tasks. Once accepted, further updates, retries, cancels, and late `done` wins are rejected by the fold.

**Attempts.**

| Event | Legal when | Effect |
|---|---|---|
| `attempt.created` | run open; task not `done`, not cancelled, not accepted, not applied, not `hold`, not under a settled ancestor; `spec_rev == t.SpecRev`; every `from`/`ref` task is usable (`done` or accepted) and `inputs` pins their winning/accepted attempts | phase `created` |
| `attempt.placed` | phase `created` | phase `placed`, records node and epoch |
| `attempt.started` | phase `placed` (lost or not) | phase `running`, records start tree and any `demoted` `from` inputs (`from_conflict = "ref"`) |
| `attempt.lost` | phase `placed` or `running`, not already lost | sets the lost mark; phase unchanged |
| `attempt.finished` | any phase but `finished` (lost or not) | phase `finished`, records payload (`Patch.Paths` sorted, capped at 64); wins only if `OutcomeDone && SpecRev == t.SpecRev && Accepted == nil && Cancelled == nil` |

An attempt is placed once. If it does not start in time the server marks it lost and creates a new attempt rather than moving it.

**Task state** is derived in a single O(N) pass, never stored by an event:

1. cancelled → `cancelled`;
2. any attempt finished `done` at the current `SpecRev` (before acceptance/cancel) → `done`; the first such attempt is the winner and never changes;
3. otherwise the newest attempt decides: `created` → `pending`, `placed` → `placed`, `running` → `running`, `finished` → its outcome (or `stopped` if `OutcomeDone` came from a superseded `SpecRev`);
4. no attempts → `blocked` while any `from`/`ref` task is not usable (`UsableInput` / `FromReady`) or `t.Spec.Hold` is true (setting deterministic `GateReadySeq` once `len(BlockedOn) == 0`), else `pending`.

`task.cancelled` is rejected for a task that is already `done`, `accepted`, or `cancelled`. `integration.applied` accepts `done` tasks, accepted tasks with patches (as cumulative ancestors), or a direct partial-patch salvage matching `b.Patch`.

### API

An **L** marks a long-polling endpoint.

| Group | Routes |
|---|---|
| Nodes | `POST /v1/nodes/{id}/register`, `…/poll` (L), `…/drain`, `…/leave`, `…/revoke`, `GET /v1/nodes` |
| Attempts | `POST /v1/attempts/{aid}/records`, `POST /v1/attempts/{aid}/live-diff`, `PUT`/`GET /v1/attempts/{aid}/logs/{name}?offset=` (GET is L) |
| Artifacts, git objects | `PUT`/`GET`/`HEAD /v1/artifacts/{sha}`, `POST /v1/git/have`, `GET /v1/git/ancestry`, `POST`/`GET /v1/git/bundle` |
| Runs & diagnostics | `POST /v1/worker/resolve`, `POST /v1/runs`, `GET /v1/runs`, `GET /v1/runs/{r}` (L), `…/events?after=` (L), `POST /v1/runs/{r}/members`, `POST /v1/runs/{r}/members/{m}/leave`, `POST /v1/runs/{r}/title`, `POST /v1/runs/{r}/summary`, `POST /v1/runs/{r}/close`, `GET /v1/stats`, `GET /v1/economics`, `GET /v1/insights`, `POST /v1/insights/ack`, `POST /v1/config/reload` |
| Tasks | `POST /v1/runs/{r}/tasks`, `…/tasks/{t}/update`, `…/tasks/{t}/accept`, `…/tasks/{t}/cancel`, `…/tasks/{t}/interrupt`, `GET …/tasks/{t}/live-diff`, `…/tasks/{t}/retry` |
| Actions | `POST …/messages`, `…/applied` |
| Leases | `POST /v1/leases`, `GET /v1/leases`, `POST /v1/leases/{l}/renew`, `POST /v1/leases/{l}/bind`, `DELETE /v1/leases/{l}` |
| Server & auth | `GET /v1/health`, `POST /v1/shutdown` (only from the server's own machine: `swarm server stop`, and a newer client replacing a stale local server), `GET /v1/binary?os=&arch=` (the server's executable or cached cross-platform build, for joining and idle-safe self-updates; never served to an agent), `POST /v1/join-tickets` (admin/local: mint short-lived enrollment ticket), `POST /v1/join` (redeem ticket for scoped per-node bearer token), `POST /v1/ui-tickets` (admin/local: mint single-use 60s browser dashboard ticket) |

Transfers stream to a temporary file, verify sha256, then rename.

### Trees travel as git objects

The tree hash is the identity of everything a task starts from or produces. Bases and results move between machines as git objects; the patch is the artifact a person reviews and approves.

- **Base.** A snapshot commit of the working tree's raw bytes (tracked plus untracked, ignore rules respected, no filters), with a fixed author and date; its parent is the previous snapshot. Workers need no history.
- **Result.** When an attempt ends, the node snapshots the workspace the same way into a result commit whose parent is the attempt's start commit. `attempt.finished.patch` records the commit, its tree, and the digest of `git diff --binary --full-index` from the run's base tree to the final tree. The diff, stats and digest cover the same cumulative change, even if an agent simply accepts a merge of several inputs. Sockets and other special files are left out and reported, never an error. Untracked files are judged by the ignore rules the workspace has when the attempt ends, so what an agent chose to ignore stays out of its result.
- **Start tree.** With no `from`, the base. With one `from`, that result's tree exactly. With several, the results merged in order, 3-way against the run base (`git merge-tree`); a conflict ends the attempt as `input_conflict`. `swarm pull` uses the same merge.
- **Transfer.** Every machine keeps one bare repository as an object store (the client's is `~/.cache/swarm/snapshots/<repo>-<hash of its path>.git`). The sender lists the wanted commit's nearest ancestors, the receiver says which it holds, and an incremental git bundle carries the rest, in either direction; git verifies what arrives. A node that runs inside the server shares the server's store and transfers nothing. A separate node's store is only a cache: the node empties it about once a day when idle, and the next transfer is simply a full one. The client's store grows only with real changes to the working tree and can be deleted at any time.
- **Apply.** Applying is the same merge into the Lead's checkout: 3-way against the run base, so edits made since the snapshot and results applied earlier are kept. A conflict refuses the apply and writes nothing; a file the snapshot did not see is never overwritten; the index and HEAD are not touched. Before merging, the client verifies the approved digest against the run base and the result. `exact` means the merged tree matches the result tree. Recording the same target and digest again in that run returns the original event sequence.
- **Evidence.** A check records the tree it ran on (`attempt.started.start_tree`), so "check passed" always names an exact tree.

### Node protocol invariants

1. The server appends `attempt.placed` before offering it and re-offers until acknowledged; the node dedupes by attempt id.
2. `attempt.created` pins exact inputs: attempt id and patch sha for each `from` and `ref` task.
3. The in-unit supervisor never uses the network and never holds the server token. It writes a node-local spool; the finalizer writes only `final.json`; the agent alone emits `attempt.finished`. The unit name is `swarm-<tag>-<attempt>.service`.
4. All scrubbing of output happens inside the unit, before the spool. Outgoing agent messages are scrubbed by the node before forwarding.
5. Records ship in order and advance only on the acknowledged seq.
6. The agent captures the result after the unit exits, uploads the patch and the result bundle, then reports `attempt.finished`.
7. Stops and messages are desired state on the server, repeated in poll responses until confirmed.
8. On agent start: bump the node epoch, resume or finalize every spool, stop any of its own units that has no spool.
9. The server stamps all times; protocol version must match exactly. A separate node that is refused for its protocol fetches the server's binary, replaces its own and restarts in place, so upgrading the server upgrades its nodes.
10. Timings: poll 20 s, lease 60 s, an assignment not acknowledged within 3 min is re-placed, an attempt on a node that stays offline is marked lost after 10 min. Preparing a workspace may take as long as it needs: an acknowledged attempt is covered by the node's lease.

### One execution primitive, one worker contract

Materialize the start tree (see above; its hash is recorded), run a command in the sandbox under caps, stream into the spool, collect outputs. Agent tasks add a harness adapter and stream driver; check tasks run the configured shell command with bounded output scrubbing.

| Inside the sandbox | Meaning |
|---|---|
| `/workspace` | The private tree; its diff is the task's deliverable |
| `/inputs/<task>/` | Read-only: the final answer (`result.md`) and published files of each finished `from` and `ref` task |
| `/publish/` | Files published as artifacts at finish |
| `/inbox/messages.md`, `messages.jsonl` | Messages addressed to this task |
| `/run/swarm/agent.sock` | Attempt-scoped API. Each attempt has its own host directory (`sock/` in its attempt directory) mounted at `/run/swarm`, so attempts never see each other's sockets and the socket survives an agent restart |
| `swarm` | The same binary and the same CLI, pointed at the socket |

The node puts a short **brief** in front of the task text, built from the assignment: who the agent is, that `/workspace` is its deliverable, which inputs it builds on and where their answers are, `/publish`, the inbox, how to ask (`swarm ask`), and, only when it may delegate, `swarm spawn`, `wait` and `pull`. A few sentences; the task is the prompt.

### Node internals

**Process tree of one attempt.**

```
systemd --user
└─ swarm-<tag>-<attempt>.service        resource caps; launched by the node agent with systemd-run
   ├─ swarm _supervise <attempt dir>     reads the worker's output, writes the spool
   │  └─ pasta … -- bwrap … -- <CLI>      private network and mount namespaces
   └─ ExecStopPost: swarm _finish <dir>  records systemd's verdict
```

`<tag>` is derived from the node's state directory, so a node only ever lists and stops its own units. Unit properties: `CPUQuota`, `MemoryMax`, `MemorySwapMax=0`, `TasksMax`, `RuntimeMaxSec`, `KillMode=control-group`, `TimeoutStopSec=10s`.

**Lifecycle.** The node agent, outside the unit: fetch missing commits and files → build the start commit and check it out → let the harness adapter prepare → launch the unit → watch for the finalizer's verdict → capture the result → upload → report → delete the attempt directory and release the start commit if it was a merge. Inside the unit, the supervisor only runs the prepared plan and records what it sees; it needs neither network nor the server token.

**Attempt directory** (`<state>/node/attempts/<attempt>/`): `assignment.json` and `state.json` (the node's own record), `job.json` (the prepared plan), `prompt`, `work/`, `home/`, `inputs/`, `publish/`, `inbox/`, `sock/`, and `spool/` holding the logs `stream`, `stderr`, `output` and `samples`, plus `progress.json`, `answer.md` and `result.json` (written by the supervisor) and `final.json` (written by the finalizer).

**Inside the sandbox.** The host's `/usr` and a fixed set of `/etc` files read-only; fresh `/proc`, `/dev`, `/tmp`, `/run`; the node's toolchains read-only and its package caches (cargo, Go modules and build cache, uv, pip, npm) read-write, so installs and builds are as fast as on the host and one agent's downloads serve the next; then:

| Mount | Source | |
|---|---|---|
| `/workspace` | `work/` | read-write, the working directory |
| `/worker` | `home/` | read-write, `$HOME` |
| `/inputs` | `inputs/` | read-only |
| `/publish` | `publish/` | read-write |
| `/inbox` | `inbox/` | read-only |
| `/run/swarm` | `sock/` | the attempt's socket |
| `/opt/swarm/bin/swarm` | the node's own binary | on `PATH` |

Networking is pasta with the host's routes, no port forwarding in either direction and no path to host loopback, so parallel workers never collide on ports. A check marked offline gets an empty network namespace instead (its `setup` command, if the run has one, still runs online). Parallelism hints (`GOMAXPROCS`, `CARGO_BUILD_JOBS`, `MAKEFLAGS` and the like) are set from the CPU cap, so no wrapper command is needed to run builds sensibly.

**Harness logins.** An adapter writes a copy of the login into the attempt's private home as an ordinary `0600` file, with the refresh token removed: a worker that refreshed would rotate the host's token and race every other worker. Because the copy cannot refresh, the adapter checks the token's remaining lifetime, refuses when it is too short and otherwise clamps the attempt's timeout to it. Claude's token is refreshed on the host first when it is about to expire, under a lock. AgY keeps its login in a private keyring service that the node starts on demand and whose socket is bound into the sandbox; `swarm login agy` signs it in once per machine, running the vendor's own sign-in in a sandbox with a throwaway home (on the host's network, so the browser step can reach it) and then checking from a second fresh home that the account lists its models. Login state lives under `$XDG_STATE_HOME/swarm/auth` and is not tied to a version of swarm.

**Pi model routing.** Pi reports `HarnessStatus.Models` only when `models.json` defines providers. Each provider advertises `provider/model` for its listed IDs or `provider/*` if it lists none. Each usable login in `auth.json` also adds `provider/*`. A qualified request matches its exact name or its provider's wildcard. A bare `model` matches an exact name or a `/model` suffix. An empty inventory imposes no model filter.

**Outcome.** The supervisor's `result.json` and the finalizer's `final.json` are combined by the node agent: a stop swarm asked for gives `stopped`; otherwise systemd's `timeout` and `oom-kill` win over the supervisor's own result; a unit that died without a result is `failed` with an `infra` error and may be retried. When an attempt terminates without `result.json`, the node recovers last-known usage, turns, tool counts, and fallback CPU/memory from `progress.json` before removing the spool and marks those recovered records `partial` so incomplete measurements are never confused with authoritative final totals. A worker that is quiet for a long time is shown as such and left alone.

**Waiting.** A long-poll made through an attempt's socket is what marks the attempt as waiting; nothing has to be declared.

**Testing without systemd.** A fake runtime runs the supervisor as a plain child process with no sandbox, and a fake harness (`swarm _fake-harness`) follows directives in its prompt (write a file, sleep, fail, exceed memory). Everything above the runtime is tested that way; the real launcher has its own tests that run where systemd, bubblewrap and pasta are present.

### Agent organizations and messaging

One mechanism: **the same API, scoped to the calling attempt.** The node agent serves a Unix socket per attempt, attaches the attempt's identity and forwards over its own connection; the server authorizes. Inside the sandbox the ordinary CLI works with reduced rights.

- **Delegation.** Inside an attempt the Lead's verbs work on the caller's own subtree: `swarm spawn` declares a child (`parent` = the caller), `swarm wait` waits for children, `swarm inspect` reads a descendant's diff, result or log, `swarm cancel` stops one.
- **Assembling work.** `swarm pull <child>` merges the child's result tree into the caller's workspace, 3-way against the run base, so the outcome is right whatever `from` chain the child was built on. Conflicts are reported. The pull is recorded in `attempt.finished.pulled`. A manager's deliverable is its own workspace diff.
- **Budgets, not permissions.** A task may delegate only if its declarer allowed it, and never more than its parent. The run sets `max_depth` and `max_tasks`; a task may set `max_children`. These bound cost and load.
- **Cancellation.** Cancelling a task cancels its non-terminal descendants, and so does a parent becoming terminal. A finished child is never overwritten. Checks the reconciler schedules are run-owned (`parent` empty, linked by `from`), so a task finishing never cancels its own checks.
- **No deadlock on waits.** An attempt blocked in `swarm wait` or `swarm ask` reports that it is waiting; the scheduler releases its execution slot and harness-concurrency slot and keeps its memory reservation. A pending task that nothing could take for `policy.pending_timeout_seconds` without a break fails with error code `unschedulable`, so a waiting parent always gets an answer.
- **Messages & Run Blackboard.** The run log records addressed notes, questions, answers, and provenance-aware Run Blackboard publications (`to: "board"`, `kind: finding | warning | decision | retraction`, `attempt`, `track`, `supersedes`) as `message.posted` events. Addressed messages target `lead`, `parent`, `children`, `peers` (active and queued same-stage siblings), or a task in the same run; the node writes `/inbox/messages.jsonl`, `/inbox/messages.md`, and an atomic `/inbox/seq` marker (surfaced actively via Pi extension, AgY `PreInvocation` hook, and Codex `PostToolUse` hook). Board publications are never broadcast mid-turn: eligible, non-invalidated entries materialize once at startup into `/inputs/_board.md` (<= 4 KiB, recording a `BoardExposure` receipt on `attempt.started`), and attempt-scoped `GET /v1/runs/{r}` / `/events` strip board entries at the server boundary to enforce `isolated: true`. For synchronous escalation, `swarm ask` blocks while it long-polls for an answer. A message to the Lead wakes `wait_agents`.
- **Never delegated:** applying, creating a run, uploading a base, node routes. Only the Lead's client changes the user's repository.

Work moves as patches and published files; messages are for coordination.

### The Lead session

Using swarm from a Lead should cost no more than using a native subagent: no setup call, no cleanup call, one call to start an agent and one to learn everything needed to decide.

- **No daemon management.** When the configured server is local and not running, the client starts it. Nothing has to be installed as a service. A local server left over from an older binary is restarted by the next call (agents keep running in their units and are picked up again); `swarm server stop` stops it. A wait that outlives a stop starts the local server again and carries on; a server that stays unreachable is reported, not waited out.
- **Unified runs & scratch runs.** Spawns stay inside the instance's active open run across `apply_patch` and local edits by attaching a per-task checkpoint `TaskSpec.Base` whenever the working tree diverges from `run.Base.Tree`, rotating only on `new_run: true`, `close_run`, or incompatible config/workspace changes. Per-instance cursor files (`active_run`, `reported`, `reported_state`, `reported_gates`, `seen`, `spawned`) are serialized via `flock`, and long-lived sessions (`swarm mcp`) reload machine+project `swarm.toml` automatically. Explicit `workspace: "none"` creates a repo-less scratch run backed by git's canonical empty tree (`4b825dc642cb6eb9a060e54bf8d69288fbee4904`) that disables checks and refuses `apply_patch`.
- **No cleanup.** Workspaces are deleted on the node once their result is captured. The server closes a run that has been idle for the retention period and prunes it (with inflight refcount pinning + `FilterUnreferenced` recheck preventing upload-vs-prune races).
- **[CLI and MCP commands](operations.md#cli-and-mcp-commands).** `wait_agents` surfaces ready gates (including upstream gates and member-proposed gates with `proposed_by`), peer updates (`peer_updates`), and peer messages (even when idle via `wait_messages: true`), wakes once per `GateReadySeq`, and re-arms reported blocked tasks if their failed upstream is retried or accepted.
- **Exact provenance.** `builtOn()` (`Includes`) and `LeadAttention` walk actual `From` pins excluding `AttemptStarted.Demoted`, so inputs demoted by `from_conflict: "ref"` are never falsely marked applied. `Patch.Paths` surfaces changed paths directly on status/wait views. `AppliedIn` records checkout-scoped apply receipts (`applied_here` vs `applied` elsewhere), serialized per repository via `<gitDir>/swarm-checkout.lock`. `StatusResult.OpenRuns`, `RepoRuns`, and `Cluster` surface open runs in the current session, shared repo runs across worktrees/hosts, and cluster activity.

- **Progress heartbeats.** `wait_agents` emits periodic MCP `notifications/progress` messages while blocked so clients with idle tool-call timeouts stay alive.
- **Ids.** Agent ids are unique within a run (allowing shared repo runs and parallel flows to use clean prefixed IDs without cross-run collisions); `run/id` or `--run` disambiguates if multiple open runs share an id.
- **Sessions & shared repo runs.** The default session is derived from the node id and checkout path (`SWARM_SESSION` overrides), while `RepoKey` links sibling git worktrees and clones of the same repository so sessions can discover, join (`join_run`), or naturally auto-attach (spawning onto the sole matching open run) to a shared repo run as equal peer members. Per-instance cursors and member bindings are keyed by harness instance (`SWARM_INSTANCE`, `CLAUDE_CODE_SESSION_ID`, `CODEX_THREAD_ID`, `AGY_CONVERSATION_ID`, or per-process ID in `swarm mcp`). `swarm context` and `swarm hook <agy|claude|codex>` (plus the Pi `swarm-context.js` extension) inject compact active-run context at session start and turn boundaries without blocking or starting a server.

### Live monitors

Both monitors long-poll `GET /ui/runs/{run}` with the last version they displayed. The handler shares one upstream request and one current frame per watched run. It refreshes at most four times per second, compresses on demand and drops idle frames. Each response is a complete snapshot. Rows carry attempt timing, checks and artifact references. Log text, output, files and diffs load separately as needed.

The server computes group membership and nested totals from the same ordered rows. The browser windows the list and timeline. The terminal draws the visible slice and subscribes to logs for visible panes. Both use agent IDs for navigation and attempt IDs for log lifetimes. Grouping never changes the task graph or scheduling.

### Terminal monitor

`swarm top` uses the same run projection as the web dashboard. The default
scope covers the server, with explicit run, session and checkout filters.
Interactive navigation has three levels. Runs opens a run, and a run
opens an agent. Agent views share one level. A unique active run opens
directly. The timeline draws delegation beside agent names, solid `from`
links for patches and dashed `ref` links for read-only inputs.
Rendering, paging and artifact requests
share one viewport calculation. The monitor follows live work until the
operator selects an agent or run. Bounded log reads run independently of
the long poll. Switching runs cancels old reads, and each preview belongs
to a specific attempt or digest.

The server publishes one compact summary per run. It carries the latest
event time, agent counts, usage, live placement counts and Lead actions.
The web run list uses one list request. The terminal picker borrows its
single run watch for a highlighted preview after a short pause. Browsing
runs never reads their logs or artifacts. Follow uses the same activity
order in both monitors regardless of the operator’s chosen size sort.

Each agent attempt contributes reported total processed tokens once, normalized per harness at projection time while preserving raw provider usage in persisted events (`codex` inclusive `input_tokens` vs. `claude`/`pi`/`agy` exclusive `input_tokens`). Total processed tokens sum uncached input, cache read, cache write, and output tokens; per-bucket breakdowns and **cached input %** (`cache_read / (uncached_input + cache_read + cache_write)`) are exposed on demand, keeping monetary cost separate. Final usage replaces progress reports, and recovered interrupted-attempt usage remains marked `partial`. Checks contribute to CPU time, peak memory, and final run duration (so active checks keep the run clock ticking and check completion never jumps duration backwards), while token totals cover agent attempts, including retries. The shared page projection distinguishes a dependency wait from a queue, propagates failed dependencies transitively (surfacing each actionable root failure once in Lead attention without cancelling retryable downstream tasks), counts direct dependents with one missing input, and exposes check placement and live check output separately from the agent that produced the patch.

The browser tiles executing agents in Live and on the selected run host.
At most two short log or artifact reads are in flight across the tiles.
Removing a tile cancels its reads. Single-clicking a timeline row in Live selects
the agent without unmounting tiles, and opening or closing the overlay Drawer
preserves mounted Live tiles, scroll positions, and ongoing streams. A settled
run previews the selected agent’s result. The timeline and list share the same
selection. Both monitors use the same default agent. Executing agents come first,
then actions and unfinished work. For settled runs, the last declared
top-level agent with a result and multiple inputs takes priority.

The server projects the event log to newest-first milestones when the
event sequence changes. It groups bursts of work, links handoffs to
pinned input attempts, and retains the most recent 128 entries. Current
waits come from the same folded tasks, open questions, placement reasons
and live reports as the rest of the run view. They disappear when their
cause clears. The TUI and web console hold a snapshot during inspection.
Result and check links use immutable digests so retries cannot substitute
a different attempt. Lead inspection reads the same view.

Two bodyless Lead requests can improve display wording. In the browser,
generation requires an explicit display preference and a visible run.
Presentation mode suppresses requests and generated text. The title uses up
to eight distinct agent titles. The observation uses up to six recent
agent results and messages, chosen before grouping. The server reads
bounded excerpts outside the engine lock, then rechecks the evidence and
node availability. One trusted node receives the offer on its normal poll,
verifies the exact local model and spare slots, and yields to agent work.
The server budgets 750 ms for titles and four seconds for observations.
The worker declines the batch if the model returns no finding or its
answer fails validation. A busy or interrupted worker leaves the batch
eligible after the 20-second cooldown.

Both sides validate observations against the numbered inputs. The server
maps citations to the original sources, dates the finding to its newest
citation and rejects superseded batches. Display updates advance the
watch version. The event sequence, run state and retention clock stay
unchanged. Generated text lives only in the server’s memory.

Runs shows fleet capacity. The run view joins current agent and check
placements to the node snapshot by ID. A short per-host grace period
keeps the hardware panel steady across handoffs and brief disconnects.
Settling or changing runs clears those placements immediately. In the terminal,
node polling pauses when the run is idle or settled and resumes on activity
or a return to Runs. The browser keeps the separate Fleet overview current
while the page is visible. The machine cursor stays independent of the
run and agent cursors.
Host slot counts use the CLI’s calculation across all workloads. Tiles
reuse the selected run’s streams, filtered by placement.

Nodes include whole-host CPU and memory readings in their normal polls.
A separate worker samples optional NVIDIA and AMD GPU readings. Active
GPU nodes shorten the long poll to two seconds so the server can finish
each response. They take a final reading as work drains. Hardware readings
are for observation only. Scheduling still uses reservations.

### Scheduler and reconciler

- **Filter.** The node must be live, healthy and accepting placements. Check pins, harness readiness, model availability (resolving per-node `[node.harness.<h>.aliases]` against advertised inventory), labels and resource requests.
- **Offline model gating.** Nodes whose probed local inference status reports the resolved Pi model `offline` (`ECONNREFUSED` or unloaded) are skipped during placement rather than burning attempts on a closed port; pending work resumes automatically if the local model comes online, or times out as starved if offline everywhere.
- **Capacity.** Each run defaults to 64 agent tasks over its lifetime (`policy.max_tasks`) and four concurrent attempts (`policy.max_parallel`). Each node defaults to four slots across runs (`node.max_tasks`). Optional `max_concurrent` limits apply to server-wide harnesses, node harnesses and resolved models on each node. These optional limits default to zero, meaning unlimited. Waiting attempts retain memory while releasing node, harness and model slots. Active attempts are charged against `t.SpecAt(a.SpecRev)` and `a.ResolvedModel(spec)`.
- **Retries go elsewhere.** A retry is not placed on a node where the task was already lost or failed for the node's own reasons while another node could take it; it waits for that node, even a busy one. Only when every such node has failed it may it go back.
- **Rank:** prefer inference residency tier (`ready` with free slot > resident/loading/unprobed > `sleeping`), then `[node] priority` (higher first, default `0`), then `from` locality, lowest load, and node ID.
- **Fairness:** Older declarations take priority. Among tasks declared at the same time, those with more unfinished downstream dependents go first. The scheduler respects per-run limits and backfills spare capacity. A task that fits nowhere shows its reason, and a declaration that no registered machine could take even when idle (harness not ready anywhere, a label nobody has, more CPU or memory than the largest machine) is refused at once with the reason and what would work. A machine that is offline for the moment still counts, and while no machine is online at all the task is accepted and waits.
- **Reconciler rules:** start tasks whose dependencies are done; run configured checks after successful writable repository tasks unless `skip_checks` is set (`required` only decides whether a failure blocks applying); retry automatically only on `lost` or infrastructure failure, within a budget; a harness that cannot be prepared on a node (an expired login, say) is retried only when another node could take the task, so on one machine it fails once with the reason; cancel sibling attempts when one finishes `done`.
- **Several results.** Results stack: each apply is a 3-way merge against the run base, so they are applied one after another. An agent started `from` others carries their work in its tree, so applying it lands theirs too and records them as applied; its checks ran on exactly that combined tree. That is how a combination is verified and approved with one hash, with no further mechanism.

### Internal authorization checks

The shipped CLI and server leave these checks disabled. A trusted Go caller can supply an `internal/authz.Policy` to the server and, separately, to the client that owns a checkout. There is no external policy protocol or configuration setting. These checks supplement existing caller permissions.

- **Dispatch.** Declaring a task can succeed even when execution is denied. The server checks each resolved assignment before first delivery, including nested workers, generated checks, retries and replacements. A changed assignment needs a fresh allow. Repeated polls can retrieve the same authorized assignment until acknowledgement. A node can resume work it already holds after a restart. This check does not intercept tools inside a worker.
- **Mutations.** The server checks task edits, gate releases, manual retries and result acceptance before committing their events. It releases the engine lock during the check and rejects a stale decision if the caller loses access, the run advances or the scheduler policy changes. Cancellation and interruption remain available.
- **Patch writes.** A configured client checks each real apply after previewing it. It releases the checkout lock during the decision, then verifies the task, membership, patch and both checkout trees before writing. A server policy alone cannot control local checkout writes. Dry runs skip the check.

Only an explicit allow permits execution. A refusal, pending review, error or invalid decision stops the operation. A failed dispatch ends the attempt without an infrastructure retry. Callbacks must honor cancellation and the ten-second deadline. Swarm sends the callback action metadata and a digest of the private inputs, keeping prompts, commands and file contents out of the request.

### Server internals

**Write path.** One lock guards folded state. The engine deduplicates keys and checks events before writing. For declarations, lifecycle records and each reconciler decision, it validates the batch on a copy of the run and appends all new events in one transaction. Only then does it apply and index them in memory. Once reconciliation settles, it publishes a versioned snapshot and wakes waiters. Node lease expiry and reconnection also refresh affected run snapshots, clearing stale ephemeral presence (`reconnecting`, excluded from live execution and reserving capacity conservatively until a fresh poll arrives) while retaining last-known cumulative metrics (and persisting them as `partial` on synthetic lost-exhaustion failures). A snapshot freezes the folded state when the event sequence changes and reuses it for progress updates. The first reader encodes each requested view outside the engine lock. Concurrent readers share those bytes. Attempt callers receive a separate view with board data removed.

**Reconciler.** A pure function `Decide(run, cluster, now) → events`, applied in this order:

1. *Close.* In a closed run, cancel every non-terminal task.
2. *Cascade.* For every terminal task, cancel its non-terminal descendants. For every cancelled task, cancel the non-terminal tasks that name it in `from` or `ref`: they could never start. A task whose dependency merely failed stays blocked, because the dependency can be retried.
3. *Checks.* For each eligible `done` agent task and each check of the run, declare a run-owned check task (`from = [task]`, no parent) unless it exists. Ids are `check.<name>.<task>`, shortened with a hash when too long.
4. *Lost.* Mark an attempt lost when its node has not acknowledged the assignment within 3 min, when its node's lease has been expired for 10 min, or when its node no longer reports it (after acknowledging it, or after coming back with a new epoch). A lost attempt holds capacity only while a live node reports it. Only the current, uncancelled attempt can direct children or send messages. A lost attempt that cannot be replaced, because the task has used `policy.max_attempts`, is finished as `failed` with error code `lost`, so whoever waits for the task gets an answer.
5. *Not needed.* Finish as `stopped` ("never started") a `created` attempt whose task is no longer pending: it was cancelled while waiting, or another attempt won. Otherwise the run could never close.
6. *Unschedulable.* Finish a `created` attempt as `failed`/`unschedulable` when it has been starved for `policy.pending_timeout_seconds` without a break: no attempt that is actually running (not waiting) holds capacity on any node that could take it. A busy cluster never times a task out, and neither does a node that drops out for a moment; a cluster where nothing can ever free up does. The clock is kept in memory and starts again after a server restart.
7. *Attempts.* For every task that is ready (not cancelled, run open, dependencies done) and has no live attempt: create the first attempt; or a replacement for a lost one; or a retry after a failure marked `infra` — replacements and retries only while the task has fewer than `policy.max_attempts` attempts.
8. *Placement.* Offer `created` attempts to the scheduler and emit `attempt.placed` (including the resolved concrete `model` when an alias matched) for each assignment.

The server derives **desired state** on every poll. A worker must stop when its task is cancelled, another attempt wins, the task specification changes or the run closes. On write and replay, the engine indexes direct messages by task and board notices by attempt. A poll skips acknowledged sequences in both indexes and merges the remaining events in order. Direct messages follow the task across retries. Board notices expire with the original attempt and must pass the [board delivery rules](#agent-organizations-and-messaging). The server rebuilds both indexes from the event log on restart.

**Scheduler.** A pure function over pending attempts (oldest declaration first) and node views. A node's load is the sum of the resources of the attempts placed on it; an attempt reported as waiting counts for memory only, and holds neither a node slot nor a harness-concurrency slot.

For an exact Pi `provider/model`, prefer a ready local model with a free
request slot among eligible machines before considering input locality
and load. The scheduler counts the larger of observed requests and active
Swarm reservations for that selector, then accounts for new placements
in the same pass. Unknown occupancy, a provider wildcard or missing
telemetry gives no preference. Inventory still determines eligibility.

**Ids.** Runs: `r-<yymmdd>-<hhmmss>-<4 random>`. Attempts: `<run>-<n>`, n counting per run, so a unit name built from it is unique on any node and shows its run.

**Calls scoped to an attempt** (`Swarm-Attempt` header) act as the attempt's task:

| Allowed | Refused |
|---|---|
| read the run, its events, artifacts, logs and git objects | create a run, request a display title or observation, record an applied integration |
| declare tasks (parent forced to the caller; budgets apply) | node routes |
| cancel and retry its own descendants | cancel or retry anything else |
| post messages to `lead`, `parent`, `children` or a task of the run | upload git bundles |

**Retention.** An open run with no live attempt and no event for `server.retention_hours` is closed; a closed run is pruned after the same period, together with the logs, artifacts and commits no other run refers to. A node that stays offline that long is forgotten; one that leaves with `swarm node leave` is forgotten at once.

**Faults.** If the reconciler ever disagrees with the fold, that run is marked faulted and left alone until its next event; the server keeps serving every other run.

**Access.** Direct loopback calls from the same machine need no token by default (`[server] require_auth = false`), guarded against cross-site browser requests and bypassed whenever `Forwarded`/`X-Forwarded-*` proxy headers are present or a credential is explicitly presented. Any presented bearer token or cookie is evaluated strictly with no loopback fallback. Remote operator clients and dashboards present the server's operator token (`<state>/token`). Remote workers enroll via short-lived in-memory join tickets (`swj_...`) exchanged at `POST /v1/join` for per-node scoped tokens (`swn_...`, stored in `<state>/node-token` on the worker and hashed in `server/node_tokens.json` on the server) restricted strictly to that node's own node and attempt routes. Attempt-scoped calls (`Swarm-Attempt`) are centrally denied on operator-only routes and dashboard endpoints regardless of the underlying credential. Set `[server] require_auth = true` when exposing loopback over `ssh -R` tunnels or header-stripping proxies.

**Restart.** The server first checks the event store format marker. An incompatible store stops startup before replay. For a matching store the server folds every run; a run that no longer folds is logged and skipped, its events left in place, so one bad run never keeps the server down. Nodes re-register and report what they hold. For skipped runs the server preserves node spools and asks uploads to retry. Retention protects shared objects named by decoded events. Unreadable logs suspend closed-run deletion until a clean restart. See [upgrades and recovery](operations.md#upgrades-and-recovery). Missing reports for loaded runs follow the lost rule.

## Configuration

| Layer | Where | Holds |
|---|---|---|
| Built-in defaults | embedded `swarm.default.toml` | Every key, documented |
| Machine | `~/.config/swarm/swarm.toml` | `[client]` server URL, `[server]` listener, local node, retention and global harness limits, `[node]` name, labels, capacity, toolchains, caches, harness limits, binaries and extra args |
| Project | `swarm.toml` in the repo, checked in | `[defaults]`; `[checks.<name>]`; `[workspace]`; `[policy]` including budgets; `[placement]` |
| Call | CLI flags, MCP arguments | Per-run and per-task overrides |

- Every layer is optional. With no file anywhere, one machine works: the server listens on loopback, runs the local node, and a Lead session finds it.
- The effective spec is resolved once and stored in `run.created` and `task.declared`. The spec records task requirements. Node configuration controls local capacity and how model names resolve.
- Strict schema: unknown keys and wrong types are errors; each file's problems are reported together, with a suggestion for a key that is close. `swarm config show --origin`, `swarm config check`.
- Configuration is what an operator has a reason to change; implementation limits stay constants, one file per package.
- Dependencies, `[workspace] deps`: the built-in default resolves to `none` when all `bind_dirs` are absent. Explicit `bind` always pins the run to its origin node and mounts dependency directories read-only. `none` uses only the base tree. `setup` makes the run portable with a command (`[workspace.setup] command`) that runs in the workspace before every agent and check, inside the same unit and under the same limits, and always online, even before an offline check. There is no cache of its own to key, fill or evict: the shared package caches make it fast, and its output lands in ignored directories, so it never enters a patch. A failing setup ends the attempt as `failed` with code `setup`.
- Lifecycle hooks are event subscriptions: `swarm events <run> --follow [--exec CMD]`. The server runs no user commands.

## Reference data

Where behaviour is a pure function of inputs (stream drivers, scrubber vectors, tree hashes and patch bytes over a corpus of small repositories, apply and drift-guard cases), the tests compare against frozen golden files in `internal/{stream,scrub,repo}/testdata`. A deliberate change to that behaviour updates the golden by hand, with the reason next to it.

## Verification

- `go vet` and `go test -race ./...` across all packages; release binaries build with `CGO_ENABLED=0`.
- **Pure:** transition and reconciler tables, scheduler filter and rank, budget and authorization tables, config resolution.
- **Protocol without systemd:** real agent code against a real server with the fake runtime.
- **Two nodes on one machine:** two agents with different names, labels and spool directories.
- **Failure injection:** server restart, agent restart, partition shorter and longer than the lease, duplicate shipping, interrupted upload, corrupted bundle.
- **End to end:** real harness runs, multi-level orgs, and single-binary installation.

## Explicit non-goals

- TLS and per-user auth, more than one server, a second node daemon, microVM or container runtimes, an external database or message broker, a plugin API, a workflow DSL, server-side hook execution, SSH dispatch.
- Message channels and per-task read or message scopes: budgets cover the real risk, which is cost.
- An in-sandbox MCP mode: the CLI over the socket works in every harness today; MCP can point at the same socket later.
- Children building on a parent's unfinished workspace, run-wide live `/share`, `copy` dependency mode.
- Atomic transactions over several independent patches. [Batch apply](operations.md#applying-more-than-one-patch) processes them sequentially.

## Known caveats

- **Organizations multiply spend.** Delegation is off unless a spawn grants it (`max_children`); the default `max_depth = 3` supports root → sub-lead → leaf organizations inside one Run bounded by `1 + k + k^2 <= max_tasks` (`max_tasks = 64` by default). Depth-3 leaves see `effective_child_allowance = 0` and receive no delegation instructions.
- **Harness logins are per node.** AgY needs systemd ≥ 256 on each node; whether subscription logins may be used on several machines is a vendor-terms question for the operator.

## Peer leads on shared repository runs

Multiple interactive sessions can coordinate work in one shared run across worktrees of the same repository.

1. **Peer authority.** Every verified joined member (`actor = "lead:<name>"`) can direct the run: declare and update tasks, release gates, message, and apply patches. `Member.Status` is informational only — `active` (default) or `planning`, the latter identifying peers whose ready held gates can wake active members. Attempt-token authorization, member identity binding, revision checks (`expected_rev`, cross-member releases via `Task.UpdatedBy`), and checkout-scoped patch receipts remain enforced; members do not need a separate planner role.
2. **Proposed gates.** A ready gate carries `proposed_by` naming its declaring actor when that differs from the primary, so releases attribute authorship; inspecting `prompt` and passing `expected_rev` still guard cross-member releases.
3. **Per-turn delta hooks.** `swarm install` registers state-delta hooks at turn boundaries — AgY `PreInvocation`, Claude Code and Codex `UserPromptSubmit`, Pi `before_agent_start` — so active-run context (open runs, members with status/scope, overlaps, peer updates) stays fresh without a daemon or manual polling.
4. **Natural `RepoKey` auto-attach.** Joining is lazy and optional: a spawn whose `RepoKey` matches exactly one open run attaches to it (uploading a checkpoint when the tree diverges) and returns overlap warnings; multiple open matches require an explicit run or `new_run: true` for an independent run. Explicit `join_run(focus, scope, status?)` / `swarm join` remains for surfacing plans with zero workers spawned.
