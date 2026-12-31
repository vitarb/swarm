# Swarm Repository Agent Instructions

## External Contributors

- **Work in a feature branch or dedicated git worktree:** Branch from `master`, e.g.:
  ```bash
  git worktree add -b docs/quick-start ../swarm-wt-quick-start master
  ```
- **Submit changes via PR:** Keep your feature branch rebased on `master` and open a pull request against `master` as described in [CONTRIBUTING.md](CONTRIBUTING.md).

## Maintainers (Local Integration & Multi-Session Coordination)

- **Keep the main checkout clean:** Do not edit code directly in the main `swarm` checkout. Multiple agents and sessions may inspect or integrate against `master` concurrently.
- **Coordinate active Swarm runs:** When working on a shared machine with Swarm installed, check active runs before planning or editing repo code (`swarm status` / `swarm context` or MCP `swarm_status`). Peers are equal co-leads with an optional informational `status: active | planning`: join lazily with `swarm join --focus "..." --scope ... [--status planning]` (or MCP `join_run`), or let `swarm flow` / `swarm spawn` auto-attach to the repo's active run (pass `--new-run` only when you deliberately want an independent run). Use `status: planning` to signal that your held gates should wake active peers; small disjoint edits do not need to join.
- **Integrating locally:** Once `make check` passes and changes are verified on your worktree branch, rebase onto `master`, integrate (fast-forward/merge) back into the main checkout **only if the main checkout is clean** (otherwise commit on your worktree branch and report it ready so concurrent uncommitted work is never overwritten), then remove the temporary worktree with `git worktree remove` and delete the merged local branch.
- **Publishing to master:** When a push is authorized, run the existing GitHub CI workflow on the candidate branch first. Verify the successful run matches the exact commit you will push, then fast-forward and check the [hosted result](CONTRIBUTING.md#verifying-a-maintainer-push). Repeat verification after any rebase or merge that changes the commit.

## Development & Verification

- **Pre-release WIP:** Swarm is an active pre-release project (`< v1.0`). Aim for the clean target architecture without adding backward-compatibility shims or legacy fallbacks.
- **Respect strict package boundaries:** `internal/arch` enforces import direction (`model` is stdlib-only; `server` never imports `node`/`runtime`; `node`/`repo` never import `server`/`store`; `ui`/`tui` never import `server`/`node`/`mcp`).
- **Verify before handoff:** Run `make check` (`gofmt`, `go vet`, `go test -race ./...`, `CGO_ENABLED=0` static build) in your worktree. For live server/node dogfooding, use isolated temporary state and config directories instead of mutating `~/.local/state/swarm`.
