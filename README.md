# Swarm

**Run coding agents in parallel and review the combined patch before it reaches your checkout.**

Give one agent the storage change and another the HTTP client. A third can merge both patches, run your checks and write a review. You can keep editing while they work. When you're satisfied, apply the patch you reviewed by its SHA.

Swarm runs on one Linux machine or across your own fleet. Use the CLI directly or delegate from Claude Code, Codex, AgY, Pi or OpenCode.

[Quick start](#quick-start) · [Parallel work](#parallel-work) · [Live monitoring](#live-monitoring) · [Documentation](#documentation) · [MIT license](LICENSE)

[![Swarm web dashboard with a grouped timeline, live worker output and host capacity](docs/assets/swarm-scale.png)](docs/assets/swarm-scale.png)

*`swarm ui` showing 2,000 simulated agents. The [monitor tests](CONTRIBUTING.md#testing-the-monitors-at-scale) generate this workload locally without calling model providers.*

## How it works

- **Each worker gets a private workspace.** Swarm snapshots tracked edits and non-ignored untracked files. Workers can share patches and reports through explicit [dependencies](docs/patterns.md). Submodules and nested repositories are unsupported.
- **Review the result in context.** Inspect a worker's diff, check output and published files. Required checks block a normal apply if they fail. Multiple sessions can [share a run](docs/operations.md#sharing-a-run) across Git worktrees.
- **Keep your local edits.** A single `swarm apply` merges the reviewed patch into your working tree. A merge conflict leaves your files untouched. Your index and `HEAD` stay where they were. [Batch applies](docs/operations.md#applying-more-than-one-patch) keep earlier successes if a later patch fails.

> [!IMPORTANT]
> Use Swarm with trusted projects on machines you control. Workers can access the network, shared package caches and your configured provider accounts. Review the project's `swarm.toml` before starting work. See the [trust model](SECURITY.md).

## Quick start

You'll need Linux on x86-64 or ARM64, `systemd --user` with cgroup v2, Git 2.40+, `bubblewrap`, `passt` (for `pasta`) and one signed-in [worker CLI](#supported-harnesses). Cloud-backed workers need no local GPU.

**Upgrading a pre-release installation?** An unversioned event database requires a fresh state directory. Read [upgrades and recovery](docs/operations.md#upgrades-and-recovery) before replacing the binary.

### Install

With Go 1.26+ and your Go binary directory on `PATH`, install Swarm and check the host.

```sh
CGO_ENABLED=0 go install github.com/vitarb/swarm/cmd/swarm@latest
swarm version --json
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

Check that `swarm doctor` shows a ready worker. Swarm defaults to Claude Code. To use Codex instead, set the following in `~/.config/swarm/swarm.toml`.

```toml
[defaults]
harness = "codex"
```

### Review your first patch

This example starts one worker using your configured account. The worker needs Python 3. Start in a disposable Git repository with a broken addition function and a required check.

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
```

Ask a worker to fix the function. Swarm starts its local server on demand.

```sh
swarm spawn --id sum "Fix the add function in calc.py so it returns the sum. Only change calc.py. No commits."
swarm wait --all sum
swarm inspect sum diff
swarm inspect sum checks
git status --short
```

Look for `return a + b`, a passing check and **no output from Git**. If the wait ends early, run `swarm status sum` to check for questions or failures, then wait again as needed.

[![Reviewing the one-line change to calc.py alongside the required check in Swarm](docs/assets/patch-review.png)](docs/assets/patch-review.png)

*Example review in the current dashboard. The fixture uses a real Git diff and passing Python assertions.*

Copy the patch SHA from `swarm wait` or `swarm status sum` into the first line. Preview the merge, then apply it.

```sh
sha=PASTE_REVIEWED_SHA_HERE
swarm apply sum "$sha" --dry-run &&
  swarm apply sum "$sha"
git diff
```

The fix is now an uncommitted edit. Run `swarm runs close` to close the run and `cd -` to return to your previous directory.

## Parallel work

In your own Git repository, preview a three-agent workflow. This command shows the assignments without creating a run or starting workers.

```sh
swarm flow implement-accept --dry-run --prefix retry "Add retry backoff" \
  --slice "store=Persist retry metadata" \
  --slice "client=Use exponential backoff in the HTTP client"
```

Adapt the task to your project and remove `--dry-run` to launch it. The two builders can run in parallel. The acceptance agent integrates their changes and publishes a review.

```sh
swarm wait --all retry-accept
swarm inspect retry-accept files acceptance_review.md
swarm inspect retry-accept diff
swarm inspect retry-accept checks
swarm status retry-accept
```

Read the verdict. A completed review can still say `NEEDS_WORK`. If you approve the combined change, apply `retry-accept` by its patch SHA. The [workflow guide](docs/patterns.md) covers independent reviewers, approval gates, retries and scratch runs outside Git.

## Live monitoring

[![Swarm terminal monitor showing nine agents, five running, across two machines](docs/assets/swarm-top.png)](docs/assets/swarm-top.png)

Run [`swarm top`](docs/operations.md#terminal-monitor) in a terminal or [`swarm ui`](docs/operations.md#web-console) in a browser. Follow up to six live tiles, inspect a failed check or press **h** to trace a handoff.

Above 64 agents, both monitors group work by track, manager or state. Press **z** for a flat view. Search with **Ctrl K** in the browser or **/** in the terminal. The default run budget is 64 agent tasks with four concurrent attempts. See [sizing and navigating large runs](docs/operations.md#navigating-large-runs) before raising those limits.

## Supported harnesses

A **Lead** directs a run through MCP. A **worker** executes a task. The standalone Swarm CLI can direct any supported worker.

| CLI | Lead | Worker | Worker setup |
|---|---|---|---|
| Claude Code | Yes | Yes | Default. Sign in with a `claude.ai` subscription. |
| Codex | Yes | Yes | Use file-backed ChatGPT login with `cli_auth_credentials_store = "file"`. |
| AgY (Antigravity CLI) | Yes | Yes | Run `swarm login agy` on each machine. Requires systemd 256+. |
| Pi | Yes | Yes | Configure Pi with a provider login or a local model server. |
| OpenCode | Yes | No | MCP and skill integration only. |

To delegate from a Lead, preview the [integration changes](docs/operations.md#3-harness-integration) with `swarm install --dry-run`. Run `swarm install` to write them and restart your coding sessions. Try asking your assistant to do the following.

> Use Swarm to add retry backoff. Have one worker handle persistence and another change the HTTP client. Review their combined diff, run the tests and show me the result before applying anything.

## Documentation

| I want to… | Guide |
|---|---|
| Configure a project, roles or checks | [Configuration](docs/operations.md#2-configuration-layers) · [Example roles](docs/patterns.md#2-roles-and-model-limits) |
| Delegate from a coding assistant | [CLI and MCP commands](docs/operations.md#cli-and-mcp-commands) · [Workflows](docs/patterns.md) |
| Add another machine | [Transport security](SECURITY.md#remote-nodes-and-transport-security) · [Node setup](docs/operations.md#add-drain-revoke-or-remove-a-remote-machine) |
| Understand where data lives | [Architecture](docs/architecture.md) · [Operations](docs/operations.md) · [Uninstall](docs/operations.md#uninstalling) |
| Run tests or add a worker | [Contributing](CONTRIBUTING.md) · [Adding a harness](docs/adding-a-harness.md) |

Swarm is a pre-release. Protocols, configuration, event formats and CLI or MCP responses can change before 1.0. [Bug reports and feature requests](https://github.com/vitarb/swarm/issues) are welcome.
