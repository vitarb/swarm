# Swarm

**Keep your favorite coding harness. Give it a team.**

Swarm is an orchestration layer for your coding assistant. Install the Swarm skill and MCP tools, then delegate work across harnesses from the conversation you're already in. There's no new harness to learn.

**Use the AI subscriptions you already have.** Codex workers use your ChatGPT subscription and Claude Code workers use your Claude subscription. Each provider's usage limits still apply. You can mix in local models through Pi.

> Use Swarm to add retry backoff. Ask Codex to handle persistence and Claude Code to update the HTTP client in parallel. Have a third agent integrate both changes and run the tests. Show me the combined diff and wait for my approval before applying it.

[Quick start](#quick-start) · [Supported harnesses](#supported-harnesses) · [Benchmarks](#benchmarks) · [Live monitoring](#live-monitoring) · [Documentation](#documentation) · [MIT license](LICENSE)

[![Swarm web dashboard with a grouped timeline, live worker output and host capacity](docs/assets/swarm-scale.png)](docs/assets/swarm-scale.png)

*`swarm ui` showing 2,000 simulated agents. The [monitor tests](CONTRIBUTING.md#testing-the-monitors-at-scale) generate this workload locally without calling model providers.*

## Why Swarm?

- **Choose a model for each role.** Give builders, reviewers and integrators different [models and resource limits](docs/patterns.md#2-roles-and-model-limits). Run on one machine or across your fleet.
- **Choose who splits the work.** Assign tasks yourself, let an owner delegate or [build a custom workflow](docs/patterns.md#map-the-code-before-parallel-changes) with dependencies, independent reviews and approval gates.
- **Keep working in your checkout.** Each worker starts from a private snapshot that includes your tracked edits and non-ignored untracked files. Inspect the combined patch and checks before applying it. If a single patch conflicts, Swarm leaves your files untouched.
- **Share a run across sessions.** Assistants in different Git worktrees can [coordinate work](docs/operations.md#sharing-a-run), exchange findings and spot overlapping assignments.

## Benchmarks

In two coding benchmarks, Swarm teams using four local workers beat standalone Codex on delivery time and estimated token cost. Both approaches passed every required check. Models tested: **Neon** (Gemini 4 Neon High via AgY), **Helium** (Gemini Helium High via AgY), **Codex** (GPT-6.2 Sol via Codex), and **Muse** (local Muse Glimmer 1.5 via Pi).

Four local Muse agents and one Neon integrator delivered a patch in 8m 32s. That’s **32% less time and 23% lower estimated token cost** than standalone Codex. Two AI reviewers evaluated the patches blind and split first place. Their scores totaled **69/80 for Swarm and 70/80 for Codex**.

[![Four local Muse agents built features and Neon integrated and tested them in 8m 32s. With delegation available, Neon worked alone in Swarm and finished in 8m 15s. With delegation disabled, standalone Codex took 12m 36s and standalone Neon took 7m 49s.](docs/assets/router-benchmark.svg)](docs/assets/router-benchmark.svg)

*One run per workflow in the chart. On the second coding task, a single local agent finished fastest. [Full results and pricing assumptions](docs/benchmarks.md).*

**How fast can a team react on a deadline?** In [Asterwake Festival](docs/benchmarks.md#asterwake-festival), Neon leads had 20 minutes of preparation before a 10-minute 1,000-drone live show (all ten Swarm patches were integrated before takeoff, with zero in-flight Swarm calls). **Swarm Mixed** (2 Muse + 1 Helium) scored **83.60** and **Swarm Lean** (3 Muse) scored **82.91** with **19% faster** mean cue response than **Native Neon** (**77.18**), while **Swarm Isolated** (peer discovery and board disabled) scored **71.54**. Both native and Swarm leads had native subagents available. Each workflow ran once.

## Quick start

Check the [platform requirements](#platform-support) and set up at least one [worker CLI](#supported-harnesses). One signed-in harness can both direct and execute tasks. Cloud workers need no local GPU.

> [!IMPORTANT]
> Use Swarm with trusted projects on machines you control. Workers can access the network, shared package caches and your configured provider accounts. Review the project's `swarm.toml` before starting work. Repository snapshots don't support submodules or nested repositories. See the [trust model](SECURITY.md).

**Already using Swarm?** Read [upgrades and recovery](docs/operations.md#upgrades-and-recovery) before replacing the binary.

### Install the binary

With Go 1.26+ and your Go binary directory on `PATH`, install Swarm and check your host.

```sh
CGO_ENABLED=0 go install github.com/vitarb/swarm/cmd/swarm@latest
swarm doctor
```

For local work, look for `ok` next to your worker under `harnesses`. A stopped server and deferred worker selection are normal on first use. Your assistant's first `swarm_status` call starts the local server.

<details>
<summary>Linux packages, source builds and release archives</summary>

Install the worker sandbox tools for your distribution.

```sh
# Debian or Ubuntu
sudo apt install bubblewrap passt

# Fedora
sudo dnf install bubblewrap passt

# Arch Linux
sudo pacman -S bubblewrap passt
```

From a source checkout, run `CGO_ENABLED=0 go install ./cmd/swarm` at the repository root. Keep the installed binary in a stable location. Assistant integrations store its absolute path.

If a tagged build is available on [Releases](https://github.com/vitarb/swarm/releases), download the Linux archive for your CPU and `SHA256SUMS.txt`. In the download directory, run `sha256sum --check --ignore-missing SHA256SUMS.txt`. Confirm your archive is listed as `OK`, then extract it and put the `swarm` executable on `PATH`.

</details>

### Connect your assistant

Swarm includes integrations for Claude Code, Codex, AgY, Pi and OpenCode. The skill guides your assistant through delegation and review. MCP tools let it launch workers and inspect the results. Preview the changes, then install the integration.

```sh
swarm install --dry-run
swarm install
```

By default all detected assistants get the tools. To connect just one, add `--harness codex` to both commands, replacing `codex` with `claude`, `agy`, `pi` or `opencode` as needed. [Review the files Swarm manages](docs/operations.md#3-harness-integration).

**Swarm selects a worker harness automatically.** It prefers the assistant you're already using when it can run the task. You can [override the choice](docs/operations.md#automatic-worker-selection) per machine, project, role or task.

### Ask for a plan

Restart your assistant in a trusted Git repository and ask for a preview.

> Use the Swarm skill to check which workers are available. Preview a plan for adding retry backoff to this project. Show me the assignments, models and concurrency limits. Explain your worker choices. Don't start any workers yet.

Once you're happy with the plan, ask your assistant to start it and bring back the combined patch for review. Workers receive their assignments and declared inputs. Ask your assistant to include any decisions from your conversation that workers will need.

Prefer a terminal or a script? The [standalone CLI walkthrough](docs/cli.md) covers your first patch, parallel work and applying a reviewed change by SHA.

## Supported harnesses

A **lead** is the assistant you talk to. A **worker** is a coding agent Swarm launches in a sandbox. The same harness can fill both roles.

| Harness | Skill + MCP | Worker | Worker setup |
|---|---|---|---|
| Claude Code | Yes | Yes | Sign in with a `claude.ai` subscription. |
| Codex | Yes | Yes | Use file-backed ChatGPT login with `cli_auth_credentials_store = "file"`. |
| AgY (Antigravity CLI) | Yes | Yes | Run `swarm login agy` on each machine. Requires systemd 256+, `dbus-daemon` and `gnome-keyring-daemon`. |
| Pi | Yes | Yes | Configure Pi with a provider login or a local model server. |
| OpenCode | Yes | No | MCP and skill integration only. |

Other assistants that support local MCP servers can [connect to `swarm mcp`](docs/operations.md#other-assistants). If your harness also loads `SKILL.md` files, you can give it the same Swarm skill. Adding a new worker requires a [worker adapter](docs/adding-a-harness.md).

## Live monitoring

[![Swarm terminal monitor showing nine agents, five running, across two machines](docs/assets/swarm-top.png)](docs/assets/swarm-top.png)

Run [`swarm top`](docs/operations.md#terminal-monitor) in a terminal or [`swarm ui`](docs/operations.md#web-console) in a browser. Follow up to six live tiles, inspect a failed check or press **h** to trace a handoff.

Above 64 agents, both monitors group work by track, manager or state. Press **z** for a flat view. Search with **Ctrl K** in the browser or **/** in the terminal. The default run budget is 64 agent tasks with four concurrent attempts. See [sizing and navigating large runs](docs/operations.md#navigating-large-runs) before raising those limits.

## Documentation

| I want to… | Guide |
|---|---|
| Compare workflows and size a run | [Benchmarks](docs/benchmarks.md) · [Monitor and worker capacity](docs/benchmarks.md#monitor-and-worker-capacity) |
| Configure a project, roles or checks | [Configuration](docs/operations.md#2-configuration-layers) · [Example roles](docs/patterns.md#2-roles-and-model-limits) |
| Delegate from a coding assistant | [Harness integration](docs/operations.md#3-harness-integration) · [Workflows](docs/patterns.md) |
| Run Swarm from the terminal | [CLI walkthrough](docs/cli.md) · [CLI and MCP commands](docs/operations.md#cli-and-mcp-commands) |
| Add another machine | [Transport security](SECURITY.md#remote-nodes-and-transport-security) · [Node setup](docs/operations.md#add-drain-revoke-or-remove-a-remote-machine) |
| Understand where data lives | [Architecture](docs/architecture.md) · [Operations](docs/operations.md) · [Uninstall](docs/operations.md#uninstalling) |
| Run tests or add a worker | [Contributing](CONTRIBUTING.md) · [Adding a harness](docs/adding-a-harness.md) |

Swarm is a pre-release. Protocols, configuration, event formats and CLI or MCP responses can change before 1.0. [Bug reports and feature requests](https://github.com/vitarb/swarm/issues) are welcome.

## Platform support

Swarm currently supports **Linux only** (x86-64 and ARM64). **macOS support is planned** but hasn't been implemented yet.

You'll need `systemd --user` with cgroup v2, Git 2.40+, `bubblewrap` and `passt` (for `pasta`). On Ubuntu 24.04+ hosts where AppArmor restricts unprivileged user namespaces (`kernel.apparmor_restrict_unprivileged_userns=1`), allow `bwrap` via an AppArmor profile or sysctl so worker sandboxes can start. AgY workers additionally require systemd 256+, `dbus-daemon`, and `gnome-keyring-daemon`.
