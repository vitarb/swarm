# Install Swarm on Linux

Swarm v0.2.0 and later include an installer for x86-64 and ARM64. It runs as your normal user. You need a writable home directory, `sh`, `curl`, `tar`, `gzip` and standard utilities including `sha256sum`. You can install Swarm without Go.

[Install with an assistant](#install-with-an-assistant) · [Linux prerequisites](#linux-prerequisites) · [Verify setup](#verify-setup) · [Manual installation](#manual-installation) · [Upgrade](operations.md#upgrades-and-recovery) · [Uninstall](operations.md#uninstalling)

## Guided installation

Check for an existing installation with `command -v swarm`. If you find one, read the [upgrade instructions](operations.md#upgrades-and-recovery). For a fresh install, use the [quick start](../README.md#quick-start) or inspect the script in an empty directory first.

```sh
curl -fsSL https://github.com/vitarb/swarm/releases/latest/download/install.sh -o install.sh
cat install.sh
```

To pin a version, replace `latest/download` in the URL with `download/v0.2.0` or the corresponding path for another release. After reviewing the script, run `sh install.sh`.

The installer downloads the archive for its release and your CPU. Before extracting the executable, it checks the archive against an embedded SHA-256 digest. This catches damaged or mismatched archives. You still need to trust the script and the GitHub release publisher.

- The executable goes in `~/.local/bin/swarm`. Setup can offer to add that directory to `PATH` for Bash, Zsh or Fish. Open a new terminal and check `command -v swarm`. If it points to an older copy, use the absolute path until you fix the order on `PATH`.
- Choose where you want to **direct** runs. At the prompt, enter `?` to review the changes, accept the selections or type names such as `codex,pi`. Each selected assistant gets the Swarm skill, an MCP server and supported context hooks. Use `--no-hooks` to skip hooks. Managed installs remember that choice for each assistant. To enable hooks later, run `swarm install --harness codex`, substituting your assistant’s name. [Review the files Swarm manages](operations.md#3-harness-integration).
- To install only the binary, run `sh install.sh --binary-only`. To revisit a choice or finish an interrupted setup after the binary is installed, run `swarm setup`. Setup uses the controlling terminal for prompts, even with a piped installer.

## Install with an assistant

Give your assistant the [quick-start prompt](../README.md#quick-start). The following steps also work for unattended provisioning.

1. If Swarm is already installed, keep its existing path. Otherwise download and review the script as above, then run `sh install.sh --binary-only`. Use `$HOME/.local/bin/swarm` directly if the directory isn't on `PATH` yet.
2. Preview with `swarm setup --dry-run --json`. Check `integrations`, `doctor`, `path` and any `package_command`. A successful preview can still report missing dependencies or logins.
3. Apply only the requested integrations. For Codex, run `swarm setup --yes --harness codex --json`. Repeat `--harness` to add more leads. Choices are `claude`, `codex`, `agy`, `pi` and `opencode`. Leads can still delegate to any available worker.
4. Check the setup result for `readiness`, `mcp_verified`, `next` and any `error`. Run `swarm doctor --json` to verify worker readiness. Report remaining actions, including restarts and hook approvals. Keep credentials private. Leave sign-ins, package installation and system policy changes to the operator.

`--json` alone previews changes without prompts. `--yes` approves user-level integrations only. It never invokes `sudo` or edits shell profiles. A nonzero setup exit means the assistant should inspect the report and resolve the cause before retrying. Never use `--force` to bypass a conflicting registration during onboarding.

## Linux prerequisites

A machine **running workers** needs Git 2.40+, a running systemd user manager, delegated cgroup v2 controllers, unprivileged user namespaces, `bwrap` and `pasta`. A client that only directs workers through an existing remote server can skip local sandbox setup.

Interactive setup can offer to install missing packages with your approval. To install them yourself, choose the command for your distribution and then rerun `swarm setup`.

| Distribution | Worker packages |
|---|---|
| Debian / Ubuntu | `sudo apt install git bubblewrap passt` |
| Fedora | `sudo dnf install git bubblewrap passt` |
| Arch Linux | `sudo pacman -S --needed git bubblewrap passt` |

- **Missing or stale package indexes.** On Debian and Ubuntu, refresh with `sudo apt update`. If the index is empty, setup offers to do this with separate approval. On Arch, review a full system update with `sudo pacman -Syu` before retrying.
- **Git too old.** Check `git --version`. If the distribution package is older than 2.40, use a newer supported distribution or install a newer Git on the worker's `PATH`.
- **User manager unavailable.** Check `systemctl --user status` in a normal login session on the worker. A container or shell started with `su` may lack a user manager or delegated controllers. Run `swarm doctor` again after fixing the session.
- **Namespace probe denied.** Check the kernel log for denials involving `bwrap`, `pasta` or `pasta.avx2`. On Ubuntu, see [AppArmor](#ubuntu-apparmor).

### Ubuntu AppArmor

[Ubuntu 24.04 restricts unprivileged user namespaces](https://documentation.ubuntu.com/release-notes/24.04/). Check `swarm doctor` and the kernel log before changing policy. Prefer distribution-provided profiles. On a clean Ubuntu 26.04 LTS installation, the packaged profiles passed both sandbox probes. On managed machines, ask the administrator to review any policy change.

If Ubuntu 24.04 logs an AppArmor denial and **no profiles cover these helpers**, an administrator can review and create `/etc/apparmor.d/swarm-helpers` with the following contents. Omit any helper that already has a profile. This permits user namespaces for **all users of the listed programs** and leaves the system-wide restriction in place. The `passt` package may select `pasta.avx2` at runtime.

```text
abi <abi/4.0>,
include <tunables/global>

profile swarm-bwrap /usr/bin/bwrap flags=(unconfined) {
  userns,
}

profile swarm-pasta /usr/bin/pasta{,.avx2} flags=(unconfined) {
  userns,
}
```

Load the reviewed profiles with `sudo apparmor_parser -r /etc/apparmor.d/swarm-helpers`. Then run `swarm doctor` as your regular user. To undo this specific change, unload with `sudo apparmor_parser -R /etc/apparmor.d/swarm-helpers` before removing the file. Swarm never edits AppArmor policy.

### Worker sign-in

One working harness is enough. Choose from the [supported assistants](../README.md#supported-harnesses).

- **Codex.** Use the native Linux CLI with a file-backed ChatGPT sign-in. Set `cli_auth_credentials_store = "file"` at the top level of your Codex configuration before `codex login`. Keyring-only and API-key logins can't supply Swarm workers.
- **Claude Code.** Run `claude` and sign in with a claude.ai subscription. Run it again if your login expires.
- **AgY.** Run `swarm login agy` once on each worker machine. Its isolated keyring needs systemd 256+ with `systemd-creds --user`, `dbus-daemon`, `gnome-keyring-daemon` and `gdbus`.
- **Pi.** Configure a provider login or local model endpoint. Set a default provider and model or explicitly supply the model when [launching tasks](operations.md#automatic-worker-selection).
- **OpenCode.** Use it as a lead with another harness as the worker.

## Verify setup

Run `swarm doctor` to check the host and worker logins. An unused assistant needing sign-in doesn't prevent a ready worker from running. Use `swarm doctor --strict` to require local prerequisites and all installed worker logins, even on a remote client. A stopped local server is normal when automatic startup is enabled.

For automation, `swarm doctor --json` reports `scope` (`local`, `remote` or `node`), `readiness` (`ready`, `action_required`, `blocked` or `unverified`) and a short `summary`. Only `ready` sets `ok` to true and exits successfully.

Restart your connected assistant and review any pending hook prompts (in Codex, use `/hooks`). In a [trusted repository](../SECURITY.md), ask the assistant to call `swarm_status` and report available workers without starting any tasks. This verifies that the assistant actually loaded its tools.

If a registration conflicts with your own configuration, inspect the [managed locations](operations.md#3-harness-integration) and resolve the conflict before running `swarm setup` again. For a real assignment, try the [first task](../README.md#your-first-task) or [terminal walkthrough](cli.md). Workers use your configured provider accounts.

## Manual installation

Manual binaries and source builds stay under your management. Keep the executable at a stable location on `PATH` because integrations store its absolute path. Run `swarm setup` after installing.

**Release archive.** Download the matching Linux `.tar.gz` file and `SHA256SUMS.txt` from the [same release](https://github.com/vitarb/swarm/releases). Run `sha256sum --check --ignore-missing SHA256SUMS.txt` in the download directory and confirm that your archive is listed as `OK`. Extract the archive and put its `swarm` executable on `PATH`.

**Go 1.26 or newer.** With your Go binary directory on `PATH`, install the latest version from the module.

```sh
CGO_ENABLED=0 go install github.com/vitarb/swarm/cmd/swarm@latest
swarm setup
```

From a source checkout, use `CGO_ENABLED=0 go install ./cmd/swarm` instead.
