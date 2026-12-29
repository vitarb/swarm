# Operating Swarm

[Setup](install.md) · [Configuration](#2-configuration-layers) · [CLI and MCP](#cli-and-mcp-commands) · [Upgrades](#upgrades-and-recovery) · [Remote nodes](#add-drain-revoke-or-remove-a-remote-machine) · [Terminal](#terminal-monitor) · [Browser](#web-console)

Swarm ships as one executable. `make build` writes `bin/swarm` in a source checkout. Keep the binary on your `PATH` and at a stable location if you register it with an assistant or a user service. Run `swarm version --json` to see the version and wire protocol.

> [!IMPORTANT]
> Before upgrading a running installation, read [upgrades and recovery](#upgrades-and-recovery). This preview requires a fresh state directory for unversioned databases.

## 1. Runtime processes & systemd units

| Component | How it runs | Lifecycle & notes |
|---|---|---|
| **Server + UI + local Node** (`swarm server`) | One process listening on `http://127.0.0.1:8743` by default. | Starts on demand with the first CLI or MCP call that needs it, such as `swarm status`. To start it at login, run `swarm install --service` to install `~/.config/systemd/user/swarm.service`. Serves the HTTP API, the embedded web dashboard (`swarm ui`), and this machine's embedded node (`--no-node` gives a server-only hub). `swarm server stop` stops it gracefully while running workers keep executing and reconnect when the server restarts. |
| **Worker units** (`swarm-<tag>-<attempt>.service`) | One transient `systemd --user` unit per attempt. | Enforces cgroup v2 `MemoryMax` (hard cap, no swap), `CPUQuota`, and `TasksMax`, running `pasta` (isolated network namespace) + `bwrap` (isolated filesystem). Surviving units re-attach across server restarts. Check [Linux prerequisites](install.md#linux-prerequisites) if AppArmor blocks namespace creation. |
| **MCP bridge** (`swarm mcp`) | The coding assistant starts the bridge over stdio. | Provides the [Lead tools](#cli-and-mcp-commands) for directing runs. |
| **AgY auth sidecar** (`swarm-agy-auth.service`) | Transient `systemd --user` unit running `swarm _agy-serve`. | Hosts a private `dbus-daemon` + `gnome-keyring-daemon` under `$XDG_RUNTIME_DIR/swarm-agy/` so AgY workers get isolated credentials (requires systemd 256+ and both host packages). Enrolled per machine via `swarm login agy`. Claude, Codex, and Pi do not use a sidecar; their tokens are projected per attempt. |
| **Remote node** (`swarm node`) | Persistent user service `swarm-node.service` on extra machines. | Installed by `swarm nodes add <ssh-host>` or `swarm node join` (from the short-lived ticket command printed by `swarm nodes add`), removed by `swarm node leave`. Automatically fetches the server binary when its SHA-256 changes (idle-safe soft drain, `[node] auto_update = true`) or on a protocol mismatch. |

> [!WARNING]
> `swarm server` serves **plaintext HTTP without built-in TLS**.
> Listen only on loopback for local use. For multiple machines, bind to a
> WireGuard or Tailscale address, place an HTTPS reverse proxy in front of
> loopback (`--url https://...`), or use an `ssh -R` tunnel with
> `[server] require_auth = true`. See [SECURITY.md](../SECURITY.md).

---

## 2. Configuration layers

Layers merge per key (later wins); arrays and label tables replace whole; `[checks.<name>]` and `[roles.<name>]` merge key by key. Run `swarm config show --origin` to see every effective value and which layer set it.

1. **Built-in defaults** — [internal/config/swarm.default.toml](../internal/config/swarm.default.toml) embedded in the binary (`harness = "auto"`, `memory_mib = 4096`, `cpu = 1.0`, `pids = 256`, `timeout_seconds = 1800`, `policy.max_tasks = 64`, `node.max_tasks = 4`, `retention_hours = 168`).
2. **Machine config** — `$SWARM_CONFIG`, else `$XDG_CONFIG_HOME/swarm/swarm.toml`, else `~/.config/swarm/swarm.toml`.
   - The **only** file that accepts `[client]`, `[server]`, and `[node]` (server URL, listen address, token file, node `max_tasks`/`cpu`/`memory_mib`/`labels`, per-harness `max_concurrent`, per-model `[node.model."<selector>"] max_concurrent`, extra CLI args).
   - Also sets machine-wide `[defaults]`, `[defaults.<harness>]` (`model`, `effort`), and `[roles.<name>]`.
3. **Project config** — `swarm.toml` at a repository root.
   - Sets repo-scoped `[defaults]`, `[roles.<name>]`, `[checks.<name>]`, `[workspace]` (`deps`, `bind_dirs`, `allow_binaries`, `git_baseline`, `[workspace.setup]`), `[policy]`, and `[placement]`.
4. **Call overrides** — CLI flags (`--role`, `--stage`, `--hold`, `--harness`, `--model`, `--memory`, `--read-only`, `--max-children`, `--timeout`, `--node`, `--label`, `--diff-base`, `--workspace`) or MCP tool arguments. Precedence: `explicit call > role > harness default > run default`.

### Automatic worker selection

A task's explicit harness wins, followed by its role's harness, then the run default. A project can set the default for new runs, overriding the machine setting. With the built-in `defaults.harness = "auto"`, Swarm chooses the first applicable option when a run needs a default.

1. **Current assistant.** Prefer the lead's harness if it can run the work. OpenCode can direct a run but cannot execute a worker task.
2. **Repository history.** Prefer the most recent successful explicit choice among eligible harnesses for this repository, including other worktrees. Only top-level tasks without a role count. Swarm ignores inherited choices, failures, scratch runs and older records that do not distinguish explicit choices. The history expires with the runs.
3. **Only eligible harness.** Use it automatically. If several remain, choose one from the list. If none qualify, check `swarm doctor` and `swarm nodes` for setup or placement problems.

Eligibility depends on worker logins, models and placement rules across the fleet. A busy worker can still qualify. A sleeping model can wake on demand. A confirmed offline model is ineligible. For Pi, supply a model on the task, role or `[defaults.pi]`, or configure `defaultProvider` and `defaultModel` in Pi's `settings.json`.

For a first run, check `swarm doctor` for host and login problems. It leaves a stopped server alone. Run `swarm status` or ask your assistant to call `swarm_status()` to start the local server and see the selection and its reason. A plain terminal can list several choices while a managed assistant selects its own harness.

Preview a flow with `swarm flow implement-accept --dry-run "Add retry backoff"` before starting workers. The run keeps its chosen default across sessions and restarts, even if another assistant joins or a provider goes offline. Use a task override to choose a different worker intentionally. A role or task that already names a harness needs no automatic choice.

To pin Codex for new runs, add this to your project or machine configuration.

```toml
[defaults]
harness = "codex"
```

Use `swarm spawn --harness codex "…"` or `spawn_agent(task: "…", harness: "codex")` for one task. Only `defaults.harness` accepts `"auto"`. Omit the harness on a role or task to inherit the default. `swarm config show --origin` shows the configured policy.

---

## 3. Harness integration

Keep using your usual coding assistant as the lead. The Swarm skill supplies the instructions for coordinating workers. The MCP server exposes the tools that actually run tasks, check results and apply patches. Where supported, hooks bring run updates back into the conversation.

Use [guided setup](install.md) to choose assistants and verify the result. For direct control over registration, preview with `swarm install --dry-run`, run `swarm install` and restart open sessions. Swarm registers MCP, a skill and supported hooks for each detected harness. With `--harness codex`, only Codex gets the tools. You can still delegate to Claude Code workers. When the binary directory is absent from `PATH` and `~/.local/bin` is present, the installer can link the executable there.

Managed MCP registrations pass `--lead-harness` so Swarm knows which assistant is directing the run. If `swarm doctor` flags an outdated executable path or lead hint, refresh just the affected assistant. For example, preview `swarm install --harness codex --dry-run`, then repeat without `--dry-run` and restart Codex. Include `--no-hooks` if you originally skipped hooks. The `--skill-only` option leaves MCP settings unchanged.

Swarm checks its marked Codex block. For JSON configurations, it checks only entries that match the installer’s layout alongside a managed skill. Review [manual registrations](#other-assistants) yourself before upgrading.

| Harness | Config root (env override) | MCP config | Skill file | Delta hook |
|---|---|---|---|---|
| **Claude Code** | `~/.claude` (`$CLAUDE_CONFIG_DIR`) | `~/.claude.json` or `$CLAUDE_CONFIG_DIR/.claude.json` (via `claude mcp add`) | `<root>/skills/swarm/SKILL.md` | `<root>/settings.json` (`UserPromptSubmit`) |
| **Codex** | `~/.codex` (`$CODEX_HOME`) | `<root>/config.toml` | `<root>/skills/swarm/SKILL.md` | `<root>/hooks.json` (`UserPromptSubmit`) |
| **AgY** | `~/.gemini/config` | `<root>/mcp_config.json` | `<root>/skills/swarm/SKILL.md` | `<root>/hooks.json` (`PreInvocation`) |
| **Pi** | `~/.pi/agent` (`$PI_CODING_AGENT_DIR`) | `<root>/mcp.json` | `<root>/skills/swarm/SKILL.md` | `<root>/extensions/swarm-context.js` (`before_agent_start`) |
| **OpenCode** *(Lead only)* | `~/.config/opencode` (`$OPENCODE_CONFIG_DIR`, `$XDG_CONFIG_HOME/opencode`) | `<root>/opencode.json` (`mcp.servers.swarm`) | `<root>/skills/swarm/SKILL.md` | — |

- `swarm install --no-hooks` skips installing or removing discovery hooks.
- `swarm install --service` additionally installs and enables `~/.config/systemd/user/swarm.service`.

### Other assistants

Any harness that can start a local stdio MCP server can try directing Swarm. Configure a server named `swarm` with the following settings in your client's own format.

| Setting | Value |
|---|---|
| Transport | Standard input and output (stdio) |
| Command | Absolute path to the installed `swarm` executable |
| Arguments | `["mcp"]` if the client starts in the checkout, otherwise `["mcp", "--dir", "/absolute/path/to/repo"]` |

If you configure a supported lead manually, you can identify it with arguments such as `["mcp", "--lead-harness", "codex"]`. Use the lead's own name (`claude`, `codex`, `agy`, `pi` or `opencode`). For other clients, omit the hint. Without a hint, Swarm can recognize Claude Code, Codex or AgY from an unambiguous session environment, including in CLI calls.

If the harness supports skills, copy the [Swarm skill](https://github.com/vitarb/swarm/blob/master/internal/install/assets/SKILL.md) at `internal/install/assets/SKILL.md` from the source checkout for your version into its skill directory as `swarm/SKILL.md`. Refresh manual copies when upgrading. The skill expects the MCP tools to be available. A client without skill support can still call the tools directly.

Restart the client and ask it to call `swarm_status` and list the available workers without starting a task. If your client only supports shell commands, use the [CLI walkthrough](cli.md). To run the harness itself as a worker, see [adding a harness](adding-a-harness.md).

### CLI and MCP commands

The CLI and the Lead tools operate on the same runs. Use `swarm status` to find a run and `swarm inspect ID diff` to check a result. When multiple runs reuse an agent ID, qualify the ID as `RUN/ID`.

| CLI | MCP tool | Purpose |
|---|---|---|
| `swarm status` | `swarm_status` | Show active work, peer sessions, available roles, flows and node capacity. |
| `swarm join` / `swarm leave` | `join_run` | Join a shared run, update your focus or leave it. |
| `swarm flow` | `spawn_flow` | Expand a [built-in recipe](patterns.md#3-built-in-recipes) or preset. Preview with `--dry-run` or `preview: true`. |
| `swarm spawn` | `spawn_agent` | Start one task. Choose a role, stage, track and inputs. |
| `swarm plan` | `spawn_agents` | Declare a batch of tasks with dependencies and optional approval gates. |
| `swarm wait` | `wait_agents` | Wait for results, ready gates, stalls, peer updates or messages. |
| `swarm message` | `message_agent` | Send a note or answer a worker's question. |
| `swarm inspect` | `inspect_agent` | Read status, prompt, diff, result, log, checks, published files or history. |
| `swarm update` | `update_agent` | Revise an unstarted task or release a held task. |
| `swarm retry` | `retry_agent` | Start another attempt with optional overrides. |
| `swarm accept` | `accept_agent` | Let downstream tasks use reviewed partial output from an unsuccessful attempt. |
| `swarm interrupt` | `interrupt_agent` | Interrupt the current tool while the worker continues. |
| `swarm cancel` | `cancel_agent` | Stop an agent and its children. |
| `swarm apply` | `apply_patch` | Merge a reviewed patch into this checkout by SHA. Batch application is CLI-only. |
| `swarm runs close` | `close_run` | Close a settled run. Only the CLI supports forced closure. |

Additional CLI-only operator and workflow commands:

- **Installation:** `swarm setup`, `swarm install`, `swarm upgrade`, `swarm uninstall`
- **Diagnostics & configuration:** `swarm doctor`, `swarm runs --stats`, `swarm insights`, `swarm alerts ack`, `swarm config show`, `swarm config reload`, `swarm events [--receipts --follow]`
- **Monitors & host management:** `swarm top`, `swarm ui`, `swarm nodes`, `swarm node join` / `leave`, `swarm lease`, `swarm login agy`, `swarm server` / `swarm server stop`
- **Messages & worker helpers:** `swarm messages`, `swarm note`, `swarm inspect ID handoff`, `swarm pull`, `swarm ask` (inside sandboxes)

### Sharing a run

A new task joins the sole compatible open run for its repository automatically. Select a run explicitly when there are several, or use `--new-run` to start independently. Swarm takes a new snapshot when the checkout changes. Each worktree records its own patch receipts. See [how sessions share a run](patterns.md#4-share-a-repository-run-across-sessions).

Pass `from` to build on another worker's patch or `ref` to make the result available for inspection. Set `hold` to require release after dependencies settle. To release another member's gate, inspect the prompt and supply its current revision as `expected_rev`. See [workflow examples](patterns.md).

For [scratch work](patterns.md#scratch-work-outside-git) use `swarm spawn --workspace none` or a plan with `"workspace": "none"`. Built-in flows require a repository.

### Uninstalling

Finish outstanding work and close clients that could restart the server. For installations created by the official script, preview removal with `swarm uninstall --all --dry-run`, then run `swarm uninstall --all`. This removes the managed integrations, executable and any unchanged PATH block added by setup. Your configuration, provider logins and run history remain on disk.

To keep the executable or remove a manually installed copy, stop the on-demand server with `swarm server stop`. Then run `swarm uninstall` while the binary is still available. This removes managed integrations and stops and removes the managed user service if present. To disconnect just one assistant, use `swarm uninstall --harness codex` with the appropriate harness name. Preview integration changes with `--dry-run`. Remove a manual executable through its original installation method.

For enrolled worker machines, use [node removal](#add-drain-revoke-or-remove-a-remote-machine).

---

## 4. On-disk state & caches

### State directory
`$SWARM_STATE_DIR`, else `$XDG_STATE_HOME/swarm`, else `~/.local/state/swarm`:

| Path | Role | Safe to delete? |
|---|---|---|
| `install.json` | Installation receipt for the official installer, including executable identity and integration choices. | Keep for managed upgrades and removal. |
| `server/events.db` | bbolt event log of all runs and attempts, plus known node registrations and their drain flags. | Only if wiping all run history (stop server first). |
| `server/node_tokens.json` (`0600`) | SHA-256 hashes of per-node bearer tokens (`swn_...`) issued via join tickets (kept separate from `events.db` for safe binary rollbacks). | Deleting revokes every ticket-enrolled worker until re-joined. |
| `server/binaries/` | Optional cached cross-platform executables (`swarm-<os>-<arch>` with optional `.version` sidecar) verified by Go buildinfo before serving. | Safe to delete; repopulate for non-native worker architectures. |
| `server/artifacts/` | Content-addressed patches, answers, published files, diff inputs, check logs. | Pruned automatically after `retention_hours` once runs close (inflight uploads are refcount-pinned). |
| `server/logs/` | Stream, stderr, output, and cgroup sample logs per attempt. | Pruned automatically with closed runs. |
| `objects.git/` | Shared bare Git store for base snapshots and result commits. | Only with `server/events.db`. |
| `node/attempts/` | Active worker sandbox/spool directories (`/workspace`, `/worker`, `/publish`, `/inputs`, `/inbox`). | Cleaned automatically when each attempt finishes. |
| `node/epoch`, `node/agent.lock` | Node incarnation counter and single-instance lock. | Managed by the node. |
| `sessions/` | Per-Lead-instance cursors (`active_run`, `reported`, `reported_gates`, `seen`, `spawned`, serialized with `flock`). | Safe to clear if resetting `wait_agents` / active-run cursors. |
| `auth/agy/` | Enrolled AgY keyring data. | **Preserve** — deleting requires re-running `swarm login agy`. |
| `token` (`0600`) | Cluster operator bearer token authenticating CLI, MCP, dashboard, and legacy shared-token nodes. | Rotating invalidates remote operator clients and legacy shared-token nodes (ticket-enrolled `swn_...` nodes are unaffected; revoke those individually with `swarm nodes revoke <node>`). |
| `node-token` (`0600`) | Scoped per-node worker token (`swn_...`) written by `swarm node join --ticket` so joining never overwrites a local server's operator `token`. | Managed by `node join` / `node leave`. |
| `server.log` | Structured log for `swarm server` and its embedded node. | Safe to truncate or rotate. |

### Upgrades and recovery

#### Routine upgrades

Keep the [state directory](#state-directory) when the database format matches. A wire protocol change alone requires no database reset.

**Official installer (v0.2.0 onward).** Check for a release with `swarm upgrade --check`. Finish active work across the fleet and close running assistants. Then run `swarm upgrade` to install the latest stable release. The command verifies the archive checksum and the installed executable's ownership, refreshes managed integrations and restarts the local server if it was running. Restart your assistants to load the new tools.

To request a particular compatible release, use `swarm upgrade --version v0.2.0`, substituting the desired tag. This doesn't migrate the database. Enrolled worker nodes use their [existing update mechanism](#1-runtime-processes--systemd-units).

**Manual, Go and pre-v0.2.0 installations.** Use the method that installed the binary.

1. Finish active work and close assistant sessions. For an on-demand server, run `swarm server stop` before replacing the binary.
2. Install the new binary at the same path. If you use the managed service, run `systemctl --user restart swarm.service`.
3. Refresh [managed integrations](#3-harness-integration) with your original `swarm install` options, including any `--harness` and `--no-hooks` choices. Preview with `--dry-run` first. Update manual registrations by hand, then restart your assistant.
4. Run `swarm nodes` to confirm workers reconnected. The protocol shown by `swarm version --json` must match across the fleet.

#### Unsupported event store format

Swarm writes format `1` to new databases. If the server reports a missing or different marker on a populated database, use the matching binary to access the old data. There is no migration. To start fresh, follow these steps.

1. Finish active work and save any patches or results you still need. Quit CLI and MCP clients that might restart the server. Stop the old service with `systemctl --user stop swarm.service`, or use the old binary's `swarm server stop` for an on-demand server.
2. Move the whole state directory aside privately while stopped, or point the server **and** its clients at a fresh directory with `SWARM_STATE_DIR`. A shell export only affects processes started from that shell. Configure the same path for the user service if you use one. Keep the previous binary and state together if you need to roll back.
3. Install the matching build. Start the service if applicable and check `swarm nodes` and `swarm insights --json`. A fresh server starts with no runs, registrations or enrollment tokens. Reconnect remote clients, enroll workers again, and repeat `swarm login agy` if you used that login in the old state directory. Refresh integrations as in step 3 of [routine upgrades](#routine-upgrades).

For databases with the current marker, check `replay_coverage` in `swarm insights --json` and look for run IDs and replay errors in `server.log` or `journalctl --user -u swarm.service`. To roll back, stop the server and restore the matching binary and whole state directory. Recheck worker access because an older copy predates any later enrollment and revocation changes.

Skipped runs stay on disk outside automatic retention. They are absent from the run list and statistics. If the server can decode the events but cannot replay them, it protects the artifacts and commits they reference while expiring other runs. If even one event log cannot be read or decoded, the server suspends deletion of closed runs until it starts with readable logs. Monitor disk use while resolving the error.

### Cache directory
`$XDG_CACHE_HOME/swarm/snapshots`, else `~/.cache/swarm/snapshots`:
- Per-checkout bare Git snapshot caches (and `_empty.git` for `workspace: "none"` scratch runs) used to build base trees quickly without touching your `.git`. Safe to delete anytime; rebuilt automatically on next spawn.

---

## 5. Host prerequisites & local model servers

- **Host stack:** Linux (`x86_64` or `arm64`), `systemd --user` with cgroup v2 (`memory` and `pids` controllers delegated; `cpu` recommended), `git` >= 2.40, `bubblewrap` (`bwrap`), `passt` (`pasta`), and at least one logged-in harness CLI.
- **Whole-host telemetry:** Each online node reads `/proc/stat`, `/proc/meminfo`, and `/proc/loadavg` on every poll so `swarm nodes`, `swarm top`, and the dashboard's Cluster card / Nodes view show total physical CPU and RAM utilization alongside swarm reservations and live cgroup memory. Scheduling remains strictly reservation-based and never overcommits memory.
- **Local Pi providers (e.g. local `llama-server` / `vLLM` / `SGLang` / `Ollama`):** Workers run inside a `pasta` network namespace where host loopback is closed by default (`-T none`). For Pi workers whose selected provider `baseUrl` in `models.json` points to loopback (`127.0.0.1` / `localhost`), swarm forwards that TCP port outbound via `pasta -T <port>`. The machine setting `[node] loopback_ports` can expose additional host services to workers. Review it alongside `ro_mounts` and the shared package caches.
- **Node-owned model aliases (`[node.harness.<h>.aliases]`):** Map logical single-segment model names (e.g. `fast = "local/fast-coder-fp8"` on a primary workstation, `fast = "local/fast-coder-q4"` on a secondary GPU, or `fast = "vllm/org/model-name"` on a cloud GPU) in each machine's `~/.config/swarm/swarm.toml`. Project roles and `spawn_flow` stay machine-agnostic (`model = "fast"`), while the server resolves and records each attempt's concrete model on `attempt.placed` for accurate concurrency caps, inference slot matching, and `swarm runs --stats`.
- **Node scheduling priority (`[node] priority`):** Set an integer preference weight in `~/.config/swarm/swarm.toml` (or via `swarm nodes add <host> --priority N` / `swarm node join --priority N`; default `0`). Within the same inference residency tier, higher priority packs faster/free primary GPUs first before overflowing to secondary or cloud burst nodes; equal priorities preserve even load spreading.
- **Per-model concurrency limits (`[node.model."..."]`):** Set `[node.model."<exact-selector>"] max_concurrent = N` (or key by a configured alias name) in `~/.config/swarm/swarm.toml` to cap how many active attempts of a heavy model run simultaneously on a node (e.g. `1` for DDR5-spilled experts, `4` for GPU-resident models). Waiting managers release model slots just like node and harness slots. `swarm doctor` warns if an alias target or `node.model` cap does not match any advertised local model.
- **Pi model routing & offline gating:** Pi reports `HarnessStatus.Models` only when `models.json` defines providers. Each provider advertises `provider/model` for its listed IDs or `provider/*` if it lists none. Each usable login in `auth.json` also adds `provider/*`. A request matches an advertised `[node.harness.<h>.aliases]` entry first, then an exact `provider/model`, provider wildcard, or `/model` suffix. An empty inventory imposes no model filter. When a node's probed local status reports a resolved Pi model `offline` (`ECONNREFUSED` or unloaded), the scheduler skips that node (holding pending rather than failing on a closed port) and wakes automatically if the model starts.
- **Pre-join host checks:** `swarm node join` (and `swarm nodes add <host>`) validates Linux, `git >= 2.40`, `systemd --user`, delegated cgroup-v2 controllers, `bwrap`, and `pasta` before redeeming the join ticket or writing config/systemd units.
- **Harness limits:** Set `[node.harness.<h>] max_concurrent` on a node to cap that harness there, and `[server.harness.<h>] max_concurrent` on the server to cap it across all nodes. Both default to `0` (unlimited).

---

## 6. Routine operations

```sh
# Check host prerequisites, cgroup delegation and harness logins
swarm doctor             # In a checkout, also shows effective deps and eligible nodes for the default harness.
swarm doctor --strict    # Also fail on installed workers that are unavailable.
swarm doctor --json      # Machine-readable report for automation.

# Inspect effective configuration and where each key came from
swarm config show --origin

# Inspect active run, open runs, roles, and fleet capacity
swarm status
swarm status --json

# View all registered hosts, live CPU/RAM utilization, reservations, model limits, and ready harnesses
swarm nodes
swarm nodes --json

# Review cross-run attempt-attributed reliability, duration, and token telemetry
swarm runs --stats
swarm runs --stats --repo myrepo --since 7d --json

# Close a settled run (or force-close an abandoned one)
swarm runs close
swarm runs close <run-id> --force --reason "superseded"

# Open the web dashboard or live terminal TUI
swarm ui
swarm top

```

### Applying more than one patch

Review the diff, checks and SHA of each result. Use `swarm apply ID SHA` for one patch. For a batch, supply `ID:SHA` pairs in the order you want them merged.

```sh
swarm apply --dry-run "parser:$parser_sha" "tests:$tests_sha"
swarm apply --json "parser:$parser_sha" "tests:$tests_sha"
```

A dry run merges each patch into the previous preview tree without writing the checkout or recording receipts. It uses the initial checkout's file visibility. Edits between commands or changes to ignore rules can change the real result. With `--skip-conflicts`, a conflicting patch leaves the tree unchanged and the batch continues.

A real batch keeps successful writes if a later patch fails. On failure, the command exits nonzero. The JSON result lists `applied`, any `skipped` conflicts and the `failed` target with its SHA, reason and relevant paths. If `failed.written` is present, the files landed but recording the receipt failed. Resolve that error and retry that target with the same SHA.

`swarm apply --all-settled` selects eligible patches and their hashes automatically, omitting ancestors included in a downstream result. This bypasses the manual hash selection step. To verify a combined tree as a unit, give an integration task the upstream IDs in `from`, wait for its checks, then review and apply its single patch.

### Add, drain, revoke, or remove a remote machine

Use a private network or an HTTPS proxy. The server uses plaintext HTTP by default. Review [transport security](../SECURITY.md#remote-nodes-and-transport-security) before changing the listen address. If a project uses local bind directories such as `node_modules` or `.venv`, tasks stay on that machine. Set `workspace.deps` to `"none"` or use `"setup"` with `[workspace.setup]` for work that can run remotely.

```sh
swarm nodes add <user@host>                      # one-command SSH push (streams server-matched binary + single-use ticket over stdin)
swarm nodes add --listen <vpn-ip>:8743           # pull mode (prints a short-lived ticket command for NAT/cloud-init/no-SSH)
swarm nodes add --url https://swarm.example.com  # pull mode behind Caddy / Tailscale Serve / Nginx HTTPS proxy
swarm nodes add --replace <user@host>            # explicitly replace an existing node id's credentials
swarm drain <node>                               # pause new placements while existing attempts finish
swarm nodes revoke <node>                        # revoke a ticket-enrolled node's scoped token and forget it
swarm node leave                                 # on the idle extra host, remove swarm-node.service and revoke its token
```

Join tickets (`swj_...`) live in server memory only and are invalidated when `swarm server` restarts. Existing node IDs cannot be silently overwritten during enrollment unless `--replace` is set on the ticket; `swarm nodes revoke <node>` revokes per-node scoped tokens (`swn_...`) and refuses shared-token or embedded nodes rather than reporting misleading success.

For heterogeneous fleets (e.g., an `arm64` worker joining an `amd64` server), place cross-built binaries at `$XDG_STATE_HOME/swarm/server/binaries/swarm-<os>-<arch>` on the server (Go buildinfo `cmd/swarm` package/OS/arch/VCS metadata is verified before serving; when VCS metadata is absent, accompany it with a SHA-bound `.version` sidecar containing `<version> <sha256>`). `GET /v1/binary?os=&arch=` serves them automatically for both onboarding and self-updates. Set `[node] auto_update = false` on any node that should stay pinned: it never self-updates (even across protocol changes), shows as `outdated` in `swarm nodes` and Fleet while online on the same protocol, and logs manual upgrade guidance (appearing offline) if the server advances to a newer protocol.

A join timeout exits nonzero. The installed service keeps trying, so check
`swarm nodes` and `journalctl --user -u swarm-node.service`. Known nodes and
drain flags survive a server restart in `events.db`. A restored node stays
offline until it registers again. Clear its drain flag with
`swarm drain <node> --off`. The server removes the record on
`swarm node leave` or when offline retention expires. Leave refuses active
attempts and pending uploads. When the server is unreachable, only local work
can be checked. Use
`swarm node leave --force` only if losing results is acceptable.

### Consume completions as they arrive

```sh
swarm events "$run" --receipts --follow
swarm events "$run" --receipts --follow --after "$last_saved_seq"
```

The CLI emits one JSON line per finished attempt, including retries, failures
and checks. Each line carries `run`, `seq`, `task`, `kind`, `winner` and the
canonical `attempt` object from `swarm inspect ID --json`. Consumers can start
validating a returned patch while another task is still running. A winning
attempt may still have outstanding checks. Confirm current status and the
patch digest before applying. Unstarted tasks without a finish event have no
receipt.

Save `(run, seq)` after durably handling each line and tolerate redelivery
after a crash. The client replays the retained event prefix to recover model,
revision and timing fields, then emits only newer receipts. Following ends
when the run closes. Query the same cursor again for any late reports after
forced closure. The feed is read-only and leaves `swarm wait` cursors alone.
Use plain `swarm events` for non-completion events, including cancellations
and task updates.

### Model availability

Live local inference monitoring is **optional** and degrades gracefully: when no local inference profiles are configured, Pi workers still run normally using `models.json`—Swarm simply skips live residency/slot probes and background title/observation generation without errors or scheduling failures.

`swarm nodes --models` distinguishes configured selectors from live
readings. `swarm nodes --json` includes the same readings in `inference`.
Press `f` in `swarm top` to see a model on the selected host when space
permits. Swarm favors a ready model and shows the configured summary model
when idle.

To opt in, place one TOML profile per direct local `llama.cpp` (or optional `basalt`) server under `$XDG_CONFIG_HOME/local-model/profiles/<name>.toml` (default `~/.config/local-model/profiles/<name>.toml`) matching the Pi `provider` and `baseUrl` in `models.json`:

```toml
backend = "llama.cpp"          # "llama.cpp" or "basalt"
provider = "local"             # must match the provider key in Pi's models.json
host = "127.0.0.1"
port = 8080
model = "coder-32b.gguf"       # verified by basename against /props model_path
api_aliases = ["coder-32b"]    # single model ID advertised as "<provider>/<alias>"

[server]
sleep-idle-seconds = 300       # optional: defers llama.cpp /slots probes so idle sleep still triggers
```

Requiring an explicit local profile prevents Swarm from blindly probing arbitrary loopback proxies (which could trigger unintended model loads or forward metadata externally). A sleeping model, an unreachable endpoint and an unknown reading have
separate states. `2 slots, usage unknown` means the worker can verify
capacity alone. Polling llama.cpp's slots can prevent idle sleep, so Swarm
defers that probe on sleep-enabled servers.

Use an exact Pi `provider/model` for placement to favor an already loaded
model with a free request slot. Normal node limits, pins and retry rules
still apply. These request slots are separate from the agent slots in Fleet.

By default a node can generate titles and observations using its machine file’s exact
`[defaults.pi] model` (including via a configured `[node.harness.pi.aliases]` target) if it resolves to a verified local engine. A project
setting, bare name or cloud login cannot select a background model. In
`~/.config/swarm/swarm.toml`, set `[node] summary_model` to a specific
local `provider/model` (or Pi alias to one) to override this, or to `""` to disable generation
on the node. The default is `"auto"`. Restart that node to pick up changes.

Swarm skips sleeping, loading and busy models. It never asks the model
manager to load or switch weights and never calls a cloud API for display
text. The worker checks occupancy immediately before submission. A model's
state can still change between those calls. Titles and observations share
one spare slot per node. Agent assignments take priority. The server
discards titles after 750 ms and observations after four seconds.

A pause on a run can request a short title when its goal came from the
first agent. The title request uses up to eight distinct task titles of
120 characters each. A task title can come from the first line of a prompt.

Opening a run in `swarm top` can also request a one-sentence observation
when agents return results or send messages. In the browser, both requests
are off by default. Enable **Generate titles and insights** in **Display**
to request them for the visible run. The server can send any
eligible node in your trusted fleet the six most recent sources, each with
an agent ID, task title, event and up to 1,200 characters of agent-written
text, plus the previous observation. Excerpts can include private project
details. The server skips fenced code and redacted lines. It does not
attach task prompts, check logs or repository files. It offers at most one
observation per run every 20 seconds. Browsing Runs and inspecting history
do not request observations.

### Navigating large runs

A run allows **64 agent tasks** by default, including delegated work. Checks do not count toward that budget. To support a larger team, set the budget in the project’s `swarm.toml` before starting a new run. For example, this configuration allows 200 agents over the life of a run while retaining the default concurrency.

```toml
[policy]
max_tasks = 200
max_parallel = 4
```

`policy.max_parallel` limits concurrent attempts for one run. The machine setting `node.max_tasks` defaults to four slots across runs, including checks. CPU, memory and any harness or model limits also affect placement. Increasing the task budget alone does not add parallel capacity. Use `swarm config check` to validate settings and `swarm nodes` to check available capacity.

Above 64 agents, the timeline groups work by track and manager. Independent agents without either appear under their current state. Group totals include nested teams. Press **z** to switch between grouped and flat views. Search and state filters work across the run, including collapsed groups. The selection follows the agent ID through updates. A retry has a new attempt and a separate log.

| Action | Web console | Terminal inside a run |
|---|---|---|
| Find an agent, model or node | **Ctrl K** or **⌘ K** | **/** |
| Filter by state | Agent state menu | **s** cycles states |
| Expand or collapse a group | Click the heading | **Space** or **Enter** on a heading |
| Jump to parent, input or dependent | **u**, **,** or **.** | **u**, **,** or **.** |

Use **a** to reach work that needs attention. A jump can reveal an agent outside your filter. The monitors identify this case so you can return to the filtered results.

### Terminal monitor

`swarm top` monitors the same server-wide runs as the web dashboard.
**Enter** opens a run or an agent. **Esc** goes back one level, from any
agent view to the run, then to **Runs**. Monitoring leaves the run and
its tasks unchanged.

A single active run opens directly. If nothing is running, a single
queued run opens directly too. Otherwise, choose from Runs, ordered by
activity and then newest first. Use `swarm top --run ID` to open a run
directly. Esc still returns to Runs. Use `--session NAME` or `SWARM_SESSION`
to filter Runs, `--dir .` for the session detected in this checkout or
`--all` to clear those filters.

Runs shows the purpose, outstanding Lead actions, agent count, tokens
and time since the last recorded event. Live progress can change the
token count without resetting that clock. Press **s** to sort by tokens,
then agents, then activity again. The highlighted run stays selected.
**0** follows executing agents first, then checks, waits and queued work.
Highlight a run for details about current work, results and blockers.

The two monitors count agents including children, with checks counted
separately. Run tokens sum normalized **total processed tokens** (uncached
input + cache read + cache write + output) across all agent attempts,
including retries; per-bucket breakdowns and **cached input %** appear in
agent views and tooltips. An agent row shows its deciding attempt.
`0` is reported zero, `—` means usage is unavailable and `*` marks a
partial total (including usage recovered from progress after an abrupt exit).
**Unblocks 2** means this agent is the last missing input for two direct
dependents. When an upstream task fails, its root failure surfaces once in
attention while blocked downstream chains remain retryable and appear in waits.

**Run Progress** shows current waits and recent milestones beside live
agents. Waiting for an input, a reply or node capacity is explicit. A
quiet agent alone does not count as blocked. Press **h** to hold the
current waits and up to 128 recent entries while the run continues.
The heading reports new events or changed waits. Press **Home** to
refresh. Select an entry with ↑ ↓, switch cited sources with ← → or Tab,
and press **Enter** to inspect the selected evidence. Esc returns to the
same position.

A ✦ marks a generated title or observation. Open history to see which
model and node produced a finding and to check the original sources.
Swarm checks references and numbers, but a model can still misinterpret
the evidence. Recorded events determine statuses, actions and check
results. A server restart rebuilds milestones and clears generated text.
`--scrub` hides generated content and skips both kinds of generation.

Use `swarm inspect ID history` or `inspect_agent(id, "history")` for the
run containing an agent. These views include current waits, outstanding
Lead actions and recent events. Inside an agent, history is limited to
visible sources and excludes generated observations.

Both timelines use the same clock for agent durations and bars. Branches
beside names show delegation. Solid lines carry patches from `--from`
inputs. Dashed lines trace read-only `--ref` inputs. In the terminal,
phase-shaded bars distinguish preparation, thinking, tool calls, writing,
and waiting, dotted segments show startup, a dot marks a live endpoint,
× marks a lost attempt, and compact badges mark questions (`?N`), tool
errors (`!N`), and retries (`↺N`). The hardware panel renders compact
slot pips (`▪`/`▫`) beside active hosts. The timeline scrolls with the
selection. The selected agent’s details appear below it.

Up to six executing agents tile automatically beside the timeline. Two
columns fit from 110 columns wide. At 80×24 the tiles stack. Press `g`
to hide the sidebar and fit two columns. Below 78 columns or in a short
terminal, the timeline sits above the selected agent. A waiting parent
frees its tile. When work stops, the selected agent’s output fills the
available space. New activity restores the tiles. If you haven't picked
an agent, both monitors prioritize live work, actions and unfinished
agents. For a settled run they prefer a top-level report that brings
multiple inputs together.

| Keys | Action |
| --- | --- |
| Enter, Esc | Open the selection or go back one level. |
| ↑ ↓ or `k` `j` | Select a run or agent. Inside an agent, scroll one line. |
| ← → | Move between live tiles or pages. Inside an agent, switch agents while keeping the chosen view. |
| `h` | Open run history. Home refreshes the snapshot. Enter opens evidence and ← → switches sources. |
| `g` | Hide or show the sidebar while agents work. |
| `s` | In Runs, cycle Activity, Tokens and Agents. |
| `f` | From Runs, open Fleet. From a live run or agent, inspect that run’s hosts. Use ↑ ↓ to switch machines and Esc or `f` to return. |
| `1`–`9` | Open the numbered agent. |
| `a` | Jump to the next question, failure, failed check or patch for review. |
| `l` `c` `d` `v` `p` | Open the log, checks, diff, final answer or published files. Tab and Shift+Tab cycle available views. |
| `[` `]` | Switch attempts in Log, checks in Checks or published files in Files. |
| PgUp PgDn, Home End | Move by page or jump to the start or end. |
| `r`, `0` | Go straight to Runs or resume following live work. |
| `?` `q` | Show keyboard help or quit. |

For embedding, `swarm top --panes-only` follows live tiles without the
sidebar or footer. It skips node polling, so Fleet is unavailable.
Waiting and finished agents share a single line. The timeline returns
when the last worker stops.

**Fleet and run hosts.** In Runs, `[f] Fleet 3/6` means three of the
fleet’s six slots are occupied. Press `f` to compare all machines. Fleet
starts on the local machine when it is registered.

Inside a run, the hardware panel shows the machines executing its agents
or checks. Press `f` for details, starting on the selected agent’s host
when available. Slot use and meters cover all work on those machines.
The live tiles below the meters belong to the selected run.

Thinking counts as active work, even when no output arrives. The panel
keeps a host for up to three seconds during a handoff. Settling or
closing the run hides live readings immediately. Idle and completed runs
keep agent timings, placements and results. Return to Runs to see
current fleet capacity.

Slot totals follow `swarm nodes`. Waiting agents keep memory and release
their slots. Offline nodes drop out of the totals. Work on draining or
unhealthy nodes still counts, and only ready nodes contribute free slots.
`∞` means at least one ready node has no slot limit. Placement also depends
on memory, CPU, harness limits and run policy.

Where a node reports inference capacity, **req** shows occupied model
requests and total request slots. These slots are shared with other
clients of the model. A queue means requests are waiting. Agent slots
and GPU utilization measure different resources.

CPU and RAM readings include other workloads on the host. Fleet sums
physical readings separately from Swarm reservations. GPU load and VRAM
are per device. A `+1` beside a GPU means one more device is on that host.
GPU readings come from `nvidia-smi` or AMD DRM and hwmon where available.
AMD temperature uses `temp2_input` (junction on cards that report it)
and falls back to `temp1_input`. Active GPU nodes normally report every
two seconds. Idle machines refresh on their normal heartbeat, so changes
to background workloads can take about 20 seconds to appear.
The server and reporting node both need a build with GPU support. Older
nodes still show CPU and memory. Remote hosts report over the existing
Swarm connection.

Agent messages, questions and answers render common Markdown, including
headings, lists, tables, quotes, inline code and fenced code blocks. Diffs show
syntax and changed lines together. Commands and check logs stay literal.

The log shows up to 120 recent events, newest first. Large streams start
with the newest 256 KiB. Tiles show code excerpts when an agent reports
edits. `--interval` controls log polling and defaults to one second. Check
output previews the last 256 KiB (tail) on demand, while diffs, published
files and final answers preview the first 256 KiB. Use
`swarm inspect` for full output. For screen sharing, `--scrub` masks node
names, the local hostname and common private path prefixes. Review the
contents of code and logs before sharing.

### Web console

Run `swarm ui` to open the console. **Live** puts the timeline, progress
(waits, insights, milestones, and selected-agent context) and active hosts
beside up to six executing agents. Single-clicking a row in Live selects it
without unmounting tiles; double-clicking, clicking an attempt bar, pressing
**Enter**, or clicking **Open →** opens the overlay Drawer while keeping
Live tiles, scroll positions, and active streams mounted. The host panel
follows current agent and check placements and disappears when the run
settles. The separate Fleet view stays available. Focus one tile with
**g** and use **← →** to move between agents or pages. When execution
stops, Live previews the selected answer, question or check (including live
streaming output while checks run). **Timeline** expands the dependency graph with phase-segmented bars
(`Prep`, `Think`, `Tool`, `Write`, `Wait`, `Fail`), clickable inline
anomaly badges (`!`, `↺`, `?`, `✗`) that jump directly to the relevant
Drawer tab, trailing window zoom (`1m`, `5m`, `15m`, `Full`) with live
pause (`||`), and a collapsible time-aligned **Nodes & GPUs** correlation
strip. **List** compares agents and their outputs (`1`–`9` follow the
visible row order). Press **v** to cycle views.

- **t** toggles the right **Telemetry rail** (auto-docked on wide screens,
  overlay on narrower viewports, hidden in Fleet view), showing run token
  breakdowns, worker counts, interactive host slot squares that highlight
  and select active agents, and per-host CPU/RAM/GPU/model readings. When
  docked or open as an overlay, it replaces the inline host box in Live.

- **r** focuses Runs. Use **/** to filter by purpose, repository, session or
  run ID. **s** cycles the sort order. **Enter** pins a run and **0** resumes
  Follow. On smaller screens Runs opens over the current view.
- Select a row with **↑ ↓** and press **Enter** to open the agent. **a** goes
  to the next action. Use **l**, **c**, **d**, **o**, **p** or **m** for Log,
  Checks, Diff, Result, Files or Messages (or **← →** while focus is in the
  Drawer tab bar; normal **Tab** moves focus through controls). **[** and **]**
  switch attempts, checks or files (when more than one exists; otherwise **[**
  toggles the Runs rail). **w** widens the drawer. **Esc** steps back.
- **h** opens a snapshot of History. Move between milestones with **↑ ↓**
  and cited sources with **← →**. **Enter** opens the selected evidence.
  **Home** refreshes the snapshot.
- **f** opens the run’s active hosts, or Fleet when no hosts are active.
  In **This run**, select a machine with **↑ ↓** to see the agents working
  there. **Fleet** compares capacity across all machines. **Esc** returns
  to the run.
- **Display** controls theme, presentation mode and optional generation.
  Presentation mode masks known host names and common private path
  prefixes, hides generated text and pauses requests. Review content
  before sharing. Run text, code and logs can contain other private details.

Press **?** for keyboard help. Reading recorded data requires no model.
