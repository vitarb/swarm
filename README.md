# Swarm

**Keep your favorite coding harness. Give it a team.**

Swarm is an orchestration layer for your coding assistant. Install the Swarm skill and MCP tools, then delegate work across harnesses from the conversation you're already in. There's no new harness to learn.

**Use the AI subscriptions you already have.** Codex workers use your ChatGPT subscription and Claude Code workers use your Claude subscription. Each provider's usage limits still apply. You can mix in local models through Pi.

[Quick start](#quick-start) · [Supported harnesses](#supported-harnesses) · [Benchmarks](#benchmarks) · [Live monitoring](#live-monitoring) · [Documentation](#documentation) · [MIT license](LICENSE)

[![Swarm web dashboard with a grouped timeline, live worker output and host capacity](docs/assets/swarm-scale.png)](docs/assets/swarm-scale.png)

*`swarm ui` showing 2,000 simulated agents. The [monitor tests](CONTRIBUTING.md#testing-the-monitors-at-scale) generate this workload locally without calling model providers.*

## Quick start

On [Linux](#platform-support), sign in to one [worker CLI](#supported-harnesses). The same assistant can direct and execute work. You can use a subscription without a local GPU.

```sh
curl -fsSL https://github.com/vitarb/swarm/releases/latest/download/install.sh | sh
```

The installer verifies the release archive, puts `swarm` in `~/.local/bin` and opens guided setup. Choose which assistants to connect and review the changes. Run `swarm setup` to revisit your choices.

**Prefer to delegate setup?** Paste this into your coding assistant.

> Follow https://github.com/vitarb/swarm/blob/master/docs/install.md to install Swarm. Check my environment, connect this assistant and verify the installation. Show me any system changes requiring approval.

[Inspect the installer or install manually](docs/install.md) · [Upgrade an existing installation](docs/operations.md#upgrades-and-recovery)

### Your first task

Restart the assistant in a trusted Git repository. Ask it to call `swarm_status` to see available workers. If both Codex and Claude Code are ready, try a cross-harness task.

> Use Swarm to add retry backoff. Ask Codex to handle persistence and Claude Code to update the HTTP client in parallel. Have a third agent integrate both changes and run the tests. Show me the combined diff and wait for my approval before applying it.

With a single harness, omit the assistant names and let Swarm [choose workers](docs/operations.md#automatic-worker-selection). To preview without launching workers, ask for a plan only. Watch live with `swarm top` or follow the [terminal walkthrough](docs/cli.md).

> [!IMPORTANT]
> Use Swarm with trusted projects on machines you control. Workers can access the network, shared package caches and your configured provider accounts. Review the project's `swarm.toml` before starting work. Repository snapshots don't support submodules or nested repositories. See the [trust model](SECURITY.md).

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
| Install or troubleshoot Swarm | [Installation guide](docs/install.md) · [Upgrades](docs/operations.md#upgrades-and-recovery) |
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

Machines running workers need Git 2.40+, `systemd --user` with cgroup v2, `bubblewrap` and `passt` (which provides `pasta`). See [Linux prerequisites](docs/install.md#linux-prerequisites) for distribution packages, Ubuntu AppArmor and AgY requirements.
