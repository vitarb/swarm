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

We compared four ways to add path values, metrics, dynamic handlers and route priority to the [Chi Go router](docs/benchmarks.md#four-changes-to-one-go-router). **Four local Muse agents and one Neon integrator delivered a patch in 8m 32s**, compared with 12m 36s for direct Codex. Two AI reviewers split first place. Their combined scores were 69/80 for the team and 70/80 for Codex.

[![Router benchmark. The Swarm team used 32% less time and had 23% lower estimated token cost than direct Codex. Direct Neon finished fastest at 7m 49s and scored 46/80.](docs/assets/router-benchmark.svg)](docs/assets/router-benchmark.svg)

*One run per workflow. The team received explicit assignments. All four patches passed the seven original checks and four of six follow-up checks. [See the scores, cost assumptions and limitations](docs/benchmarks.md).*

**How you split the work matters.** On a [Go incident analyzer](docs/benchmarks.md#how-much-work-per-agent), four local workers took 97–99 seconds to build 40 reports as separate jobs. Grouping ten reports per worker cut that to 27 seconds. One local agent finished the whole job in 19–29 seconds. Every build passed 480 hidden checks.

## Quick start

Check the [platform requirements](#platform-support) and sign in to at least one [worker CLI](#supported-harnesses). Cloud workers need no local GPU.

> [!IMPORTANT]
> Use Swarm with trusted projects on machines you control. Workers can access the network, shared package caches and your configured provider accounts. Review the project's `swarm.toml` before starting work. Repository snapshots don't support submodules or nested repositories. See the [trust model](SECURITY.md).

**Upgrading a pre-release installation?** An unversioned event database requires a fresh state directory. Read [upgrades and recovery](docs/operations.md#upgrades-and-recovery) before replacing the binary.

### Install the binary

With Go 1.26+ and your Go binary directory on `PATH`, install Swarm and check your host.

```sh
CGO_ENABLED=0 go install github.com/vitarb/swarm/cmd/swarm@latest
swarm doctor
```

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

To build from a clone with Go 1.26+ and Make, run `make build` at the repository root, then `export PATH="$PWD/bin:$PATH"` for this shell.

For tagged builds, download the Linux archive for your CPU and `SHA256SUMS.txt` from [Releases](https://github.com/vitarb/swarm/releases). In the download directory, run `sha256sum --check --ignore-missing SHA256SUMS.txt`. Confirm your archive is listed as `OK`, then extract it and put the `swarm` executable on `PATH`.

</details>

### Connect your assistant

Swarm includes integrations for Claude Code, Codex, AgY, Pi and OpenCode. The skill guides your assistant through delegation and review. MCP tools let it launch workers and inspect the results. Preview the changes, then install the integration.

```sh
swarm install --dry-run
swarm install
```

By default this configures all detected integrations. To target just one, add `--harness codex` to both commands, replacing `codex` with `claude`, `agy`, `pi` or `opencode` as needed. [Review the files Swarm manages](docs/operations.md#3-harness-integration).

The **worker** is a separate choice. Swarm defaults to Claude Code, even if you direct the run from another assistant. To use Codex workers, set the following in `~/.config/swarm/swarm.toml`.

```toml
[defaults]
harness = "codex"
```

### Ask for a plan

Check that `swarm doctor` shows a ready worker. Restart your assistant in a trusted Git repository and try a preview first.

> Use the Swarm skill to check which workers are available. Preview a plan for adding retry backoff to this project. Show me the assignments, models and concurrency limits. Don't start any workers yet.

Once you're happy with the plan, ask your assistant to start it and bring back the combined patch for review. Workers receive their assignments and declared inputs. Ask your assistant to include any decisions from your conversation that workers will need.

Prefer a terminal or a script? The [standalone CLI walkthrough](docs/cli.md) covers your first patch, parallel work and applying a reviewed change by SHA.

## Supported harnesses

A **lead** is the assistant you talk to. A **worker** is a coding agent Swarm launches in a sandbox. The same harness can fill both roles.

| Harness | Skill + MCP | Worker | Worker setup |
|---|---|---|---|
| Claude Code | Yes | Yes | Default. Sign in with a `claude.ai` subscription. |
| Codex | Yes | Yes | Use file-backed ChatGPT login with `cli_auth_credentials_store = "file"`. |
| AgY (Antigravity CLI) | Yes | Yes | Run `swarm login agy` on each machine. Requires systemd 256+. |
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

You'll need `systemd --user` with cgroup v2, Git 2.40+, `bubblewrap` and `passt` (for `pasta`).
