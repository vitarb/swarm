# swarm

**A self-hosted control plane for coding agents.** Stay in your favorite coding harness (Claude Code, Codex, AgY, Pi, or OpenCode) and let Swarm coordinate parallel execution in the background: isolated workspaces, cgroup v2 resource limits, verification checks, retries, multi-stage flows, and optional multi-machine scheduling across Linux hosts you own. Workers run in private copies of your repository and return patches, reports, or artifacts; nothing in your checkout changes until you apply a patch by SHA.

One static binary · Linux (`x86_64` / `arm64`) · MIT · Pre-release (`< v1.0`)

![Swarm TUI running a two-machine implement-review flow with five parallel tiles, a dependency timeline, peer notes, and NVIDIA/AMD GPU telemetry](docs/assets/swarm-top.png)

*`swarm top` streaming five parallel agents across two Linux machines (NVIDIA + AMD GPUs, configured above the default parallelism of 4) with live dependency tracking, peer notes, and a held fix gate. One Linux machine with a cloud-backed coding CLI is all you need; local GPUs are optional.*

## Why Swarm

Swarm replaces the manual work of juggling git worktrees, tmux panes, background terminals, and copy-pasting diffs between coding sessions:

- **Your checkout stays untouched.** Workers run in private git-object snapshots that include your uncommitted edits and non-ignored untracked files (submodules and nested repos are refused). `swarm apply <id> <sha>` runs an all-or-nothing 3-way merge into your working tree without touching the git index or `HEAD`.
- **Resource isolation without container overhead.** Transient `systemd --user` units (`MemoryMax`, `TasksMax`, and `CPUQuota` where delegated) inside `bubblewrap` and `pasta` isolate workspaces and localhost ports while mounting host toolchains read-only and sharing package caches.
- **Built-in flows and composable graphs.** Launch `implement-review`, `scout-build`, `plan-review`, or `compare-judge` atomically, or wire custom dependency chains with `from` (patch inputs), `ref` (read-only reports/diffs), `hold` gates, and direct worker-to-worker notes.
- **Multi-session repo coordination.** Coding sessions across sibling git worktrees can share an open run per repository as equal peers, kept in sync automatically on each turn once installed.
- **One machine or a fleet you own.** Zero daemon setup: the first call auto-starts the local server and embedded worker. Enroll extra Linux hosts in one command (`swarm nodes add <user@host>`) with scoped per-node tokens and auto-updating binaries.

```text
Your coding harness (MCP / skill) or CLI
                   │
             Swarm server  (auto-starts)
             ├── Local worker node (embedded)
             └── Remote Linux workers (optional)
                   │
             Patches + reports + checks
                   │
             Review → Apply by SHA
```

> [!NOTE]
> Swarm is not a security sandbox. Isolation keeps concurrent agents from trampling your checkout, colliding on ports, or starving host memory. See [SECURITY.md](SECURITY.md) for the trust model.

## Supported harnesses

| Harness | Directs Swarm (Lead) | Runs as worker | Worker authentication & notes |
|---|---|---|---|
| **Claude Code** | Yes (MCP, skill, hook) | Yes | Requires `claude.ai` subscription login (API-key-only unsupported). Built-in default worker harness. |
| **Codex** | Yes (MCP, skill, hook) | Yes | Requires file-backed ChatGPT login (`cli_auth_credentials_store = "file"`); keyring-only and API-key logins unsupported. |
| **AgY** (Antigravity CLI) | Yes (MCP, skill, hook) | Yes | One sign-in per machine via `swarm login agy` (requires `systemd` 256+ user credentials). |
| **Pi** | Yes (MCP, skill, hook) | Yes | Node-based Pi CLI with configured provider/login; supports local `llama.cpp` and OpenAI-compatible models. |
| **OpenCode** | Yes (MCP, skill) | No | Lead-only integration (no turn hook). |

## Quick start

### 1. Prerequisites

Linux (`x86_64` or `arm64`) with a `systemd --user` manager and cgroup v2, `git` 2.40+, `bubblewrap`, `passt` (for `pasta`), and at least one logged-in worker harness from the table above. macOS Lead client support against a remote Linux host or VM is the planned path for Mac users.

```sh
# Debian / Ubuntu
sudo apt install bubblewrap passt

# Fedora
sudo dnf install bubblewrap passt

# Arch Linux
sudo pacman -S bubblewrap passt
```

### 2. Install and connect your harnesses

Install with Go 1.26+, build from source, or grab a tagged static binary from [GitHub Releases](https://github.com/vitarb/swarm/releases) (`linux/amd64`, `linux/arm64`):

```sh
# Option A: Go 1.26+ (installs to $GOBIN / ~/go/bin)
go install github.com/vitarb/swarm/cmd/swarm@latest
swarm doctor
swarm install          # add --dry-run first to preview config edits

# Option B: From a source checkout (links ~/.local/bin/swarm if on PATH)
make build
./bin/swarm doctor
./bin/swarm install
```

Restart any already-open coding sessions after `swarm install` so they load the registered MCP tools and hooks.

> [!TIP]
> The built-in default worker harness is `claude`. If you run Codex, Pi, or AgY instead, pass `--harness codex` on `swarm spawn` or set `[defaults] harness = "codex"` in `~/.config/swarm/swarm.toml` (or repo `swarm.toml`) before running flows.

### 3. Delegate from your coding harness

Once installed, stay in your normal coding session and ask it to delegate:

> *"Use Swarm to add structured retry backoff. Have one worker handle retry metadata persistence and another wire exponential backoff into the HTTP client. Integrate their changes, run the tests, and have an independent reviewer check the diff before applying anything."*

Your harness uses Swarm's MCP tools and skill to expand the flow, wait for completion, inspect the review and diff, and apply the verified patch only after you approve.

### 4. Or drive the same flow from the CLI

You can also run Swarm directly from any standard git checkout without modifying harness configs:

```sh
# Fan out parallel slices, integrate, review, and pause at a held fix gate
swarm flow implement-review --prefix retry "Add structured retry backoff" \
  --slice "store=Persist retry metadata" \
  --slice "client=Wire exponential backoff into HTTP client"

swarm top                                   # watch live tiles, timeline, and host metrics
swarm wait --all retry-integrate retry-review
swarm inspect retry-review files review.md  # read severity-ranked review verdict
swarm inspect retry-integrate diff          # inspect the combined patch
swarm status retry-integrate                # displays the patch SHA to apply

# On approval: cancel the unused held fix, apply the patch, and close the run
swarm cancel retry-fix
swarm apply retry-integrate <sha>           # merges into your working tree without committing
swarm runs close

# If the review requests changes instead: release the fix gate, wait, inspect, and apply it
# swarm update retry-fix --release
```

Note that `swarm wait` may return early on worker questions or timeouts; re-run it until the target tasks settle. For a single task, use `swarm spawn "make the flaky queue test deterministic"` (add `--harness <name>` as needed). Run `swarm ui` for the browser console, or `swarm nodes` / `swarm status --json` for full fleet capacity. Idle runs close and old runs prune automatically.

## Live monitoring

Both `swarm top` ([terminal monitor](docs/operations.md#terminal-monitor)) and `swarm ui` ([web console](docs/operations.md#web-console)) inspect server-wide runs without affecting active workers.

![Swarm Web UI demo showing side-by-side live agent code panes, dependency timeline, run progress, and host hardware capacity](docs/assets/dashboard.png)

*Demo run in `swarm ui` (the latest build also adds a toggleable right Telemetry rail with `t`, multi-phase timeline segments, and a time-aligned host/GPU correlation strip).*

- **Live tiles and phase timeline:** Watch up to six executing agents side by side alongside a dependency timeline with phase-shaded bars, anomaly badges, and follow mode.
- **Telemetry and fleet views:** Toggle the right Telemetry rail (`t` in `swarm ui`) for token breakdowns, interactive host slot squares, and GPU/RAM/CPU readings, or press `f` in either monitor to inspect active hosts and the full Fleet.
- **Evidence-linked history and optional local insights:** Press `h` for waits and milestones with clickable evidence links. A `✦` marks summaries from an idle local model on a trusted fleet node; recorded telemetry never requires a model, and browser generation is off by default ([Model availability](docs/operations.md#model-availability)).

## How it works

### What an agent gets

| In the sandbox | Purpose |
|---|---|
| `/workspace` | Private copy of the repository (or an empty scratch dir for `--workspace none`) |
| `/inputs/<agent>/` | Upstream reports, published files, and `diff.patch` for `ref` or demoted `from` inputs |
| `/inputs/_diff/` | Immutable `diff.patch` and `changed_files.txt` when declared with `diff_base` |
| `/publish/` | Extra artifacts to return alongside the git patch |
| `/inbox/messages.md` | Passive message inbox delivered on node polls (`swarm ask` blocks when an answer is required) |
| `swarm` | `swarm ask`, `swarm status --json`, and (`max_children > 0`) `spawn`, `wait`, `pull` |

### Control-plane surface

<details>
<summary>All 14 MCP tools and matching flat CLI subcommands</summary>

| MCP tool | CLI equivalent | Does |
|---|---|---|
| `swarm_status` | `swarm status [--json]` | Active run, shared repo runs (`repo_runs`), joined peers, overlaps, configured `[roles.*]` / `[flows.*]`, and live fleet capacity/inference states |
| `join_run` | `swarm join` / `swarm leave` | Lazily joins an open shared repo run as an equal peer co-lead (`focus`, `scope`, optional `status: active \| planning`), updates scope, or leaves |
| `spawn_flow` | `swarm flow` | Expands a built-in DAG flow (`plan-review`, `implement-review`, `scout-build`, `compare-judge`, or `[flows.*]` preset) atomically, with `preview: true` dry-run support |
| `spawn_agent` | `swarm spawn` | Starts one agent in the active run (auto-attaching a sole open repo run, or `--new-run` / `--workspace none` for scratch runs), with `role`, `stage`, `track`, `hold`, `skip_checks`, `from`, `ref`, `diff_base` |
| `spawn_agents` | `swarm plan` | Declares a multi-agent DAG atomically in one run (intra-batch `from`/`ref`, `hold` gates, `skip_checks`, worker `peers`) |
| `wait_agents` | `swarm wait` | Blocks until agents settle, a held gate becomes ready, a peer update arrives, an agent stalls, or a message arrives (`wait_messages: true` when idle) |
| `message_agent` | `swarm message` | Sends a note to an agent or peer lead (`leads`, `lead`, `lead:<name>`), or answers a worker's question |
| `inspect_agent` | `swarm inspect` | Status (all attempts + spec/demotions), stored `prompt`, diff, result, log, checks, published files, or run history (with optional `attempt` selector) |
| `update_agent` | `swarm update` | Modifies or releases (`hold: false` / `--release`, with `expected_rev` across peers) an unstarted `blocked`/`held` agent in place |
| `retry_agent` | `swarm retry` | Atomically retries a terminal non-done agent with optional overrides (`role`, `model`, `memory_mib`, `timeout_seconds`, `from_conflict`, `prompt_append`) |
| `accept_agent` | `swarm accept` | Promotes usable partial output from a terminal non-done agent so downstream `from`/`ref` tasks unblock while keeping the true failure state |
| `cancel_agent` | `swarm cancel` | Stops an agent and any children it started |
| `apply_patch` | `swarm apply` | Applies a reviewed patch by SHA to your checkout under a per-worktree lock (`force` returns `bypassed_checks`) |
| `close_run` | `swarm runs close` | Closes a settled open run (`--force` on CLI only) |

</details>

- **Shared repo runs and checkpoints:** Multiple open runs per repository are supported; spawns auto-attach when there is a single matching open run and stay inside one run across `apply_patch` and local edits via per-task checkpoint bases, rotating only on `--new-run`, `close_run`, or incompatible workspace/config changes.
- **Graphs and gates:** `from` builds on one or more upstream patches (`from_conflict: "ref"` demotes conflicting patches to `/inputs/<id>/diff.patch` for manual reconciliation), `ref` mounts upstream outputs read-only, and `hold: true` pauses execution once inputs are ready until you inspect and release the gate.
- **Scratch runs:** Pass `--workspace none` (`workspace: "none"`) to run multi-model research, synthesis, or judging flows outside any git repository.

## Configuration

None is required beyond choosing your preferred default harness if you do not use `claude`. Place a `swarm.toml` at the repository root to define project defaults, reusable roles, and verification checks:

```toml
[defaults]
harness = "codex"
timeout_seconds = 3600

[roles.scout]
description = "Fast read-only mapper"
harness = "pi"
model = "local/fast-coder"
read_only = true

[checks.test]
command = "go test ./..."
required = true        # blocks applying on failure; runs on code-producing repo agents (skipped on read-only, scratch, and skip_checks tasks)
```

Run `swarm config show --origin` to inspect every effective setting and its source. Machine settings (capacity, labels, per-model concurrency `[node.model."..."]`, and server address) live in `~/.config/swarm/swarm.toml`. Use `swarm runs --stats [--repo R] [--since 7d]` for reliability, duration, and token telemetry across runs.

## Multi-machine fleets

> [!WARNING]
> `swarm server` serves **plaintext HTTP without built-in TLS**.
> Listen only on loopback for local use. For multiple machines, bind to a
> WireGuard or Tailscale address, place an HTTPS reverse proxy in front of
> loopback (`--url https://...`), or use an `ssh -R` tunnel with
> `[server] require_auth = true`. See [SECURITY.md](SECURITY.md).

Enroll another Linux host over SSH in one command with `swarm nodes add <user@host>` (after binding `--listen <vpn-ip>` or passing `--url https://...`), or run `swarm nodes add` without a host to print a short-lived join-ticket pull command for NAT or cloud-init machines. Each worker exchanges its ticket for a scoped per-node token (`swn_...`), installs a `systemd --user` service, and soft-drains to self-update when the server binary changes (`[node] auto_update = true`; mixed-architecture fleets provision cross-built binaries on the server as documented in [docs/operations.md](docs/operations.md#add-drain-revoke-or-remove-a-remote-machine)).

Use `swarm nodes` to list hosts, `swarm nodes --models` for harness inventory and optional live local inference capacity, `swarm nodes revoke <node>` to revoke a worker from the server, or `swarm node leave` on an idle host to detach it. Runs schedule across any eligible node unless a local bind directory (`node_modules` or `.venv`) pins the run locally; configure `[workspace] deps = "none"` or `deps = "setup"` with `[workspace.setup]` to run those repositories remotely.

## Common questions

| Question | Answer |
|---|---|
| **Do I need a GPU or local models?** | No. Local inference monitoring is optional; Swarm works out of the box with cloud-backed CLIs on any Linux machine. |
| **Who pays for model usage, and does code leave my machine?** | Workers execute using your existing harness logins and provider accounts, consuming their quotas or billing. Code stays strictly local only when you route workers to local models on hosts you control. |
| **Do workers see uncommitted edits? What if a patch conflicts?** | Yes, snapshots capture tracked edits and non-ignored untracked files. `swarm apply` performs an all-or-nothing 3-way merge into your working tree, refusing conflicting writes without modifying files and never touching the git index or `HEAD`. |
| **Can I try Swarm without editing harness configs?** | Yes. All CLI commands work standalone without running `swarm install`, and `swarm install --dry-run` previews every file change first. |
| **How do I uninstall and clean up?** | Run `swarm uninstall` (plus `swarm uninstall --service` if you installed a user service) and `swarm server stop`, then remove the binary (`~/.local/bin/swarm` or `$GOBIN/swarm`) and optionally `~/.config/swarm` and `~/.local/state/swarm`. |

## Building and testing

Requires Go 1.26+. `make build` writes `bin/swarm`; `make check` runs `gofmt`, `go vet`, `go test -race ./...`, and a `CGO_ENABLED=0` static build. Race tests need a C compiler, and integration tests that exercise real `systemd --user` units or sandboxes skip cleanly where prerequisites are absent (`go test -short ./...` skips them explicitly).

## Status

Pre-release WIP (`< v1.0`, Protocol v5). Single-machine and multi-node execution work today, while wire protocols, event logs, CLI JSON shapes, MCP schemas, and config keys remain subject to breaking changes before `v1.0`. Bug reports and questions are welcome in the issue tracker.

## Documentation

- [docs/patterns.md](docs/patterns.md): multi-agent playbooks, built-in DAG flows, `[roles.*]` / `[node.model.*]` tuning, scratch pipelines, and multi-session co-lead coordination
- [docs/operations.md](docs/operations.md): runtime services, config layers, installed harness files, `swarm top` / `swarm ui`, local model availability, and fleet operations
- [docs/architecture.md](docs/architecture.md): data model, event log, node protocol, scheduler, and Protocol v5 peer co-lead design
- [docs/adding-a-harness.md](docs/adding-a-harness.md): adding a new Lead or worker harness
- [SECURITY.md](SECURITY.md): trust boundaries, credential handling, and remote-node transport guidance
- [CONTRIBUTING.md](CONTRIBUTING.md): development workflow, package boundaries, and verification
