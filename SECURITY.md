# Security Policy

## Trust model and isolation boundary

`swarm` is designed for a **single operator on machines they own**. Its isolation layer (`systemd --user` cgroup v2 + `bubblewrap` + `pasta`) is built to protect your working tree and host resources from accidental damage, runaway builds, or concurrent agent collisions — **not** to contain hostile, untrusted multi-tenant workloads.

Specifically:

- **Workspace isolation:** Every worker gets a private copy of your repository. Your checkout is modified only when you (or your Lead) explicitly run `swarm apply <id> <sha>` or `apply_patch`. The CLI also supports [batch application](docs/operations.md#applying-more-than-one-patch), including automatic patch selection with `--all-settled`. Workers spawned with `read_only: true` mount `/workspace` read-only (`--ro-bind`).
- **Resource caps:** Transient `systemd --user` units enforce `MemoryMax`, `CPUQuota`, `TasksMax`, and wall-clock timeouts.
- **Network namespace:** Workers run inside `pasta` with inbound/outbound host loopback closed (`-T none`) by default, forwarding local model ports detected for Pi and any ports the operator adds to `[node] loopback_ports`. Workers normally have outbound network access.
- **Credential handling:** Claude, Codex, and Pi login copies are written `0600` inside each attempt's private home with OAuth refresh tokens stripped so parallel workers cannot race host token rotation. AgY uses an isolated per-machine `gnome-keyring-daemon` + `dbus-daemon` sidecar (`swarm-agy-auth.service`, enrolled via `swarm login agy`) rather than static file copies, keeping worker credentials isolated from your desktop keyring. Secret values and known token patterns are scrubbed from worker logs and outbound agent messages by `internal/scrub`.

**Trust the checkout before launching work.** Project configuration can run setup and check commands. Workers see tracked edits, non-ignored untracked files and any machine-configured read-only mounts. Package caches are shared and writable by default. Treat snapshots, diffs, published artifacts and state backups as private project data. Log scrubbing does not sanitize those files.

## Remote nodes and transport security

> [!WARNING]
> **There is no built-in TLS termination on `swarm server`.**

When connecting remote nodes (`swarm nodes add`):

- **Private overlay VPN (recommended for LAN/home/office/cloud):** Bind `--listen` to a WireGuard or Tailscale interface IP (`swarm nodes add` detects active VPN interfaces automatically). Never bind `--listen 0.0.0.0` on an untrusted or public network.
- **HTTPS reverse proxy (recommended for cloud GPU VMs or cross-network workers):** Keep `[server] listen = "127.0.0.1:8743"` behind Tailscale Serve, Caddy, Nginx, or Cloudflare Tunnel, set `[server] require_auth = true` in `~/.config/swarm/swarm.toml`, and run `swarm nodes add --url https://swarm.example.com`. Even without `require_auth`, requests carrying `Forwarded` or any `X-Forwarded-*` header require valid bearer/cookie auth on loopback, and dashboard cookies are marked `Secure` over HTTPS. Setting `require_auth = true` guarantees authentication even if an intermediary strips forwarding headers. Note that `GET /v1/health` remains an unauthenticated liveness/version probe (exposing only server version, protocol, PID, platform, and binary SHA-256).
- **Reverse SSH tunnel (`ssh -R`):** Because an ordinary SSH TCP tunnel terminates on `127.0.0.1` without HTTP forwarding headers, **set `[server] require_auth = true`** in `~/.config/swarm/swarm.toml` before forwarding a remote host to the hub (`ssh -R 18743:127.0.0.1:8743 gpu-vm`, then `swarm node join http://127.0.0.1:18743 --ticket ...`). With `require_auth = true`, every request — including loopback connections — must present a valid bearer token or session cookie (local CLI, MCP, and `swarm server stop` automatically present `$XDG_STATE_HOME/swarm/token`). Presented tokens are always evaluated strictly: a scoped worker token arriving over loopback never escalates to operator privileges.
- **Dashboard authentication & CSRF protection:** `swarm ui` mints a short-lived single-use ticket (`swu_...`, 60s TTL via `POST /v1/ui-tickets`) and opens `/?ticket=...` rather than passing the cluster operator token in URLs or shell history. Redeeming the ticket sets a revocable `HttpOnly`, `SameSite=Lax` (`Secure` over HTTPS) `swarm_ui` session cookie (`sws_...`) strictly scoped to dashboard read routes, artifacts, attempt logs, and display title/summary requests (never agent mutations or admin routes). Cookie-authenticated requests enforce strict `Origin`/`Sec-Fetch-Site` checks, and JSON mutation routes require an `application/json` content type.
- **Least-privilege enrollment, bounded uploads & per-node tokens:** `swarm nodes add` mints an in-memory short-lived join ticket (`swj_...`, 2m TTL for automated SSH enrollment or 10m TTL for manual commands, single-use by default; cleared on server restart) instead of exposing the cluster operator token in CLI arguments or shell history. `POST /v1/join` exchanges the ticket for a per-node bearer token (`swn_...`, stored SHA-256 hashed in `server/node_tokens.json` with mode `0600` on the server and saved to `$XDG_STATE_HOME/swarm/node-token` on the worker) scoped strictly to that node's own node/attempt routes. Git bundle uploads (`POST /v1/git/bundle`) are capped at 2 GiB. Existing node IDs are protected against silent takeover unless `--replace` is passed. Revoke any single machine with `swarm nodes revoke <node>` (and `swarm node leave` revokes automatically) without rotating credentials for the rest of the fleet. Keep `$XDG_STATE_HOME/swarm/token` (`0600`) private.

## Reporting a vulnerability

If you find a security issue (for example, an auth bypass, credential leak in `internal/scrub`, or unintended host write outside `/workspace` / caches), please report it privately via GitHub Security Advisories on `github.com/vitarb/swarm` rather than opening a public issue.
