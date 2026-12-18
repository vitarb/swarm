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

Update golden files only when output changes are intentional:

```sh
go test ./internal/install -update
```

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
