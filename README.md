# swarm

**Run coding agents in parallel and review their patches before they touch your checkout.** Swarm gives each worker a private copy of your work, including uncommitted edits. Keep working while agents run, inspect the diff and check results, then apply a reviewed patch by its SHA. If your edits conflict, the merge stops with your files intact.

Use the CLI directly or delegate from Claude Code, Codex, AgY, Pi, or OpenCode. A single Linux machine and one supported worker CLI are enough. You can add more machines or local models later.

One static binary · Linux (`x86_64` / `arm64`) · MIT · Pre-release (`< v1.0`)

[![Swarm terminal monitor showing five agents, their dependencies, and two machines](docs/assets/swarm-top.png)](docs/assets/swarm-top.png)

*An example run in `swarm top`. Five workers share two machines and a reviewer can hold the next step until the changes are ready.*

## Why Swarm

- **Keep editing.** Swarm snapshots tracked changes and non-ignored untracked files. A single `swarm apply` merges one patch into your working tree and leaves the index and `HEAD` alone. Submodules and nested repositories are unsupported.
- **Verify the combined change.** Have two workers implement separate pieces, then give a third worker both patches to integrate and review. Project checks can block application of a failing result.
- **Share a run across sessions.** See who is working on what, send messages and pick up results from sibling Git worktrees. Each checkout records which patches you applied.
- **Control resource use.** The local server and worker start on demand. Swarm schedules work under CPU, memory and concurrency limits. Worker processes use `systemd --user`, bubblewrap and pasta for separate workspaces and network namespaces.

> [!IMPORTANT]
> Swarm is for one operator running trusted projects on machines they control. Workers can use the network, shared package caches and your configured provider accounts. Review the repository's `swarm.toml` before launching work. See the [trust model](SECURITY.md).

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

Linux (`x86_64` or `arm64`) with a `systemd --user` manager and cgroup v2, `git` 2.40+, `bubblewrap`, `passt` (for `pasta`), and at least one logged-in worker harness from the table above.

```sh
# Debian / Ubuntu
sudo apt install bubblewrap passt

# Fedora
sudo dnf install bubblewrap passt

# Arch Linux
sudo pacman -S bubblewrap passt
```

### 2. Install the binary

From a source checkout with Go 1.26+ and Make, run the following in the repository root.

```sh
make build
export PATH="$PWD/bin:$PATH"
swarm version --json
swarm doctor
```

You can also run `CGO_ENABLED=0 go install github.com/vitarb/swarm/cmd/swarm@latest` with your Go bin directory on `PATH`. For tagged builds, see [GitHub Releases](https://github.com/vitarb/swarm/releases). Choose the Linux archive for your CPU, verify its checksum against `SHA256SUMS.txt` and put the extracted `swarm` binary on `PATH`.

Check that `swarm doctor` shows a ready worker. The default is Claude Code. To use another harness, set the default in `~/.config/swarm/swarm.toml` before starting a run. For example, a Codex user would set the following.

```toml
[defaults]
harness = "codex"
```

### 3. Try one change in a disposable repository

This example requires Python 3 on the worker. It starts one agent using your configured account. The check runs on the agent's result before you apply it.

```sh
demo=$(mktemp -d)
cd "$demo"
git init -q
printf 'def add(a, b):\n    return a - b\n' > calc.py
cat > swarm.toml <<'TOML'
[checks.sum]
command = """python3 -c 'from calc import add; assert add(3, 2)==5 and add(-1, 1)==0'"""
required = true
TOML
git add calc.py swarm.toml
git -c user.name=Demo -c user.email=demo@example.invalid commit -qm "Add calculator"

swarm spawn --id sum "Fix the add function in calc.py so it returns the sum. Only change calc.py. No commits."
swarm wait --all sum
swarm inspect sum diff
swarm inspect sum checks
git status --short
```

Look for `return a + b`, a passing check and a clean checkout. If `wait` returns early, check `swarm status sum` for questions or failures and repeat the wait as needed. Once you approve the diff, use the patch SHA printed by `wait` or `status`.

```sh
printf 'Reviewed patch SHA: '
read -r sha
swarm apply sum "$sha" --dry-run
swarm apply sum "$sha"
git diff
swarm runs close
```

The patch is now an uncommitted change in the disposable repository. Return to your previous directory with `cd -`.

### 4. Split work between agents

From your own Git checkout, preview a flow with two workers and a third agent that integrates and reviews their changes. A preview creates no run and starts no agents.

```sh
swarm flow implement-accept --dry-run --prefix retry "Add structured retry backoff" \
  --slice "store=Persist retry metadata" \
  --slice "client=Wire exponential backoff into HTTP client"
```

Adapt the task to your project and remove `--dry-run` to launch it. Use `swarm top` or `swarm ui` to watch progress. With one configured model, all three agents can use the same model. See [roles and model limits](docs/patterns.md#2-roles-and-model-limits) to choose separate models.

```sh
swarm wait --all retry-accept
swarm inspect retry-accept files acceptance_review.md
swarm inspect retry-accept diff
swarm inspect retry-accept checks
swarm status retry-accept
```

Read the review before applying the combined patch with `swarm apply retry-accept <sha>`. A `done` task can still report `NEEDS_WORK`. The review is advisory. Required checks block application on failure unless explicitly overridden.

### 5. Optional harness integration

Run `swarm install --dry-run` to preview the MCP, skill and hook changes. Run `swarm install` to write them, then restart open coding sessions. You can now ask your coding assistant to delegate work.

> Use Swarm to add retry backoff. Have one worker handle persistence and another change the HTTP client. Review their combined diff, run the tests and show me the result before applying anything.

For several independent patches, see [batch apply and conflict handling](docs/operations.md#applying-more-than-one-patch).

## Live monitoring

Both `swarm top` ([terminal monitor](docs/operations.md#terminal-monitor)) and `swarm ui` ([web console](docs/operations.md#web-console)) inspect server-wide runs without affecting active workers.

[![Swarm Web UI demo showing side-by-side live agent code panes, dependency timeline, run progress, and host hardware capacity](docs/assets/dashboard.png)](docs/assets/dashboard.png)

*The web console keeps the selected agent’s timeline, live output and host capacity together.*

- **Live tiles and phase timeline:** Watch up to six executing agents side by side alongside a dependency timeline with phase-shaded bars, anomaly badges, and follow mode.
- **Telemetry and fleet views:** Toggle the right Telemetry rail (`t` in `swarm ui`) for token breakdowns, interactive host slot squares, and GPU/RAM/CPU readings, or press `f` in either monitor to inspect active hosts and the full Fleet.
- **Evidence-linked history and optional local insights:** Press `h` for waits and milestones with clickable evidence links. A `✦` marks summaries from an idle local model on a trusted fleet node; recorded telemetry never requires a model, and browser generation is off by default ([Model availability](docs/operations.md#model-availability)).

Above 64 agents, both monitors group work by track, manager or state. Press **z** for a flat view. Find an agent with **Ctrl K** in the browser or **/** in the terminal, then jump to its inputs or dependents. See [navigating large runs](docs/operations.md#navigating-large-runs).

[![Grouped timeline and live agent tiles in the 2,000-agent browser test](docs/assets/swarm-scale.png)](docs/assets/swarm-scale.png)

*The [monitor tests](CONTRIBUTING.md#testing-the-monitors-at-scale) generated these 2,000 agents locally without starting model sessions.*

## How it works

### What an agent gets

| In the sandbox | Purpose |
|---|---|
| `/workspace` | Private copy of the repository (or an empty scratch dir for `--workspace none`) |
| `/inputs/<agent>/` | Upstream reports, published files, and `diff.patch` for `ref` or demoted `from` inputs |
| `/inputs/_diff/` | Immutable `diff.patch` and `changed_files.txt` when declared with `diff_base` |
| `/publish/` | Extra artifacts to return alongside the git patch |
| `/inbox/messages.md` | Message inbox delivered on node polls (active notices in Pi, AgY and Codex, passive in Claude; `swarm ask` blocks when an answer is required) |
| `swarm` | `swarm ask`, `swarm status --json`, and (`max_children > 0`) `spawn`, `wait`, `pull` |

### Control-plane surface

<details>
<summary>MCP tools and matching flat CLI subcommands</summary>

| MCP tool | CLI equivalent | Does |
|---|---|---|
| `swarm_status` | `swarm status [--json]` | Active run, shared repo runs (`repo_runs`), joined peers, overlaps, configured `[roles.*]` / `[flows.*]`, and live fleet capacity/inference states |
| `join_run` | `swarm join` / `swarm leave` | Lazily joins an open shared repo run as an equal peer co-lead (`focus`, `scope`, optional `status: active \| planning`), updates scope, or leaves |
| `spawn_flow` | `swarm flow` | Expands a built-in delivery recipe (`implement-accept`, `implement-concurrent`, or `[flows.*]` preset) atomically, with `preview: true` dry-run support |
| `spawn_agent` | `swarm spawn` | Starts one agent in the active run (auto-attaching a sole open repo run, or `--new-run` / `--workspace none` for scratch runs), with `role`, `stage`, `track`, `hold`, `skip_checks`, `from`, `ref`, `diff_base` |
| `spawn_agents` | `swarm plan` | Declares a multi-agent DAG atomically in one run (intra-batch `from`/`ref`, `hold` gates, `skip_checks`, worker `peers`) |
| `wait_agents` | `swarm wait` | Blocks until agents settle, a held gate becomes ready, a peer update arrives, an agent stalls, or a message arrives (`wait_messages: true` when idle) |
| `message_agent` | `swarm message` | Sends a note to an agent or peer lead (`leads`, `lead`, `lead:<name>`), or answers a worker's question |
| `inspect_agent` | `swarm inspect` | Status (all attempts + spec/demotions), stored `prompt`, diff, result, log, checks, published files, or run history (with optional `attempt` selector) |
| `update_agent` | `swarm update` | Modifies or releases (`hold: false` / `--release`, with `expected_rev` across peers) an unstarted `blocked`/`held` agent in place |
| `retry_agent` | `swarm retry` | Atomically retries a terminal non-done agent with optional overrides (`role`, `model`, `memory_mib`, `timeout_seconds`, `from_conflict`, `prompt_append`) |
| `accept_agent` | `swarm accept` | Promotes usable partial output from a terminal non-done agent so downstream `from`/`ref` tasks unblock while keeping the true failure state |
| `interrupt_agent` | `swarm interrupt` | Sends SIGINT to the active child tool while the worker continues |
| `cancel_agent` | `swarm cancel` | Stops an agent and any children it started |
| `apply_patch` | `swarm apply` | Applies a reviewed patch by SHA to your checkout under a per-worktree lock (`force` returns `bypassed_checks`) |
| `close_run` | `swarm runs close` | Closes a settled open run (`--force` on CLI only) |

</details>

- **Shared repo runs and checkpoints:** Multiple open runs per repository are supported; spawns auto-attach when there is a single matching open run and stay inside one run across `apply_patch` and local edits via per-task checkpoint bases, until you close the run or request a new one. Incompatible configuration changes require an explicit new run.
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
| **Do I need a GPU or local models?** | No. Local inference monitoring is optional; Swarm works out of the box with cloud-backed CLIs on a supported Linux host. |
| **Who pays for model usage, and does code leave my machine?** | Workers execute using your existing harness logins and provider accounts, consuming their quotas or billing. For local inference, route workers to models on your own machines. Network access is enabled for workers, so also review harness and project behavior. |
| **Do workers see uncommitted edits? What if a patch conflicts?** | Yes, snapshots capture tracked edits and non-ignored untracked files. `swarm apply` performs an all-or-nothing 3-way merge into your working tree, refusing conflicting writes without modifying files and never touching the git index or `HEAD`. |
| **Can I try Swarm without editing harness configs?** | Yes. All CLI commands work standalone without running `swarm install`, and `swarm install --dry-run` previews every file change first. |
| **How do I uninstall and clean up?** | Run `swarm uninstall` (plus `swarm uninstall --service` if you installed a user service) and `swarm server stop`, then remove the binary (`~/.local/bin/swarm` or `$GOBIN/swarm`) and optionally `~/.config/swarm` and `~/.local/state/swarm`. |

## Building and testing

Requires Go 1.26+. `make build` writes `bin/swarm`; `make check` runs `gofmt`, `go vet`, `go test -race ./...`, and a `CGO_ENABLED=0` static build. Race tests need a C compiler, and integration tests that exercise real `systemd --user` units or sandboxes skip cleanly where prerequisites are absent (`go test -short ./...` skips them explicitly).

## Status

Pre-release (`< v1.0`). **Start with a fresh state directory if upgrading from an unversioned event database.** Use `swarm version --json` to check the wire protocol and read the [upgrade guide](docs/operations.md#upgrades-and-recovery) before replacing a running version. Single-machine and multi-node execution work today, while wire protocols, event logs, CLI JSON shapes, MCP schemas, and config keys remain subject to breaking changes before `v1.0`. Bug reports and questions are welcome in the issue tracker.

## Documentation

- [docs/patterns.md](docs/patterns.md): multi-agent playbooks, built-in DAG flows, `[roles.*]` / `[node.model.*]` tuning, scratch pipelines, and multi-session co-lead coordination
- [docs/operations.md](docs/operations.md): runtime services, config layers, installed harness files, `swarm top` / `swarm ui`, local model availability, and fleet operations
- [docs/architecture.md](docs/architecture.md): data model, event log, node protocol, scheduler, and shared repository runs
- [docs/adding-a-harness.md](docs/adding-a-harness.md): adding a new Lead or worker harness
- [SECURITY.md](SECURITY.md): trust boundaries, credential handling, and remote-node transport guidance
- [CONTRIBUTING.md](CONTRIBUTING.md): development workflow, package boundaries, and verification
