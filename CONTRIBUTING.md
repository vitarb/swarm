# Contributing to swarm

Thanks for your interest in contributing.

## Prerequisites

- **Go 1.26** or newer (plus a C compiler for `go test -race`)
- **Linux** (`x86_64` or `arm64`) with `systemd --user`, cgroup v2, `git >= 2.40`, `bubblewrap`, and `passt` (for full integration tests)

## Building and testing

```sh
# Fast unit tests (skips real systemd/bwrap/pasta integration tests)
go test -short -race ./...

# Full verification: go vet, gofmt check, full -race tests, static binary build
make check
```

For a focused end-to-end test with a scripted worker and real Linux sandbox, run `go test -v ./internal/client -run ^TestTeamSystemd$ -count=1`. This needs no model login. Check that the test ran on your host.

Update golden files only when output changes are intentional and review the resulting diff.

```sh
go test ./internal/install -update
go test ./internal/mcp -run ^TestToolsList$ -update
```

Keep `internal/model/testdata/preview.jsonl` fixed. It exercises replay of a previously written log. If an event change breaks replay, decide how to handle existing state and document the upgrade path.

## Architecture rules

Package layer boundaries from [docs/architecture.md](docs/architecture.md) are enforced automatically by `internal/arch/arch_test.go` (`TestLayerBoundaries`). Key invariants:

- `internal/model` imports the Go standard library only.
- `internal/harness` and `internal/stream` never import `server`, `node`, `store`, `runtime`, `repo`, or `config`.
- `internal/server` never imports `node` or `runtime`.
- `internal/install` depends only on `internal/config` and the standard library.

## Pull requests

- Target the `master` branch.
- Keep commits focused and run `make check` before opening a PR.
- For adding a new coding-agent CLI, see [docs/adding-a-harness.md](docs/adding-a-harness.md).

## Releases

Pushing a `v*` tag triggers publication. Use a semantic version such as `v0.1.0` or `v0.1.0-rc.1`. A hyphen in the tag marks a GitHub prerelease. The release workflow runs the shared CI checks before building Linux archives for amd64 and arm64 with checksums and third-party notices. Before tagging, run `make check` on a supported host and review the [upgrade notes](docs/operations.md#upgrades-and-recovery).
