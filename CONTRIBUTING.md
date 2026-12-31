# Contributing to Swarm

You can build Swarm and run the tests without a model account or an existing Swarm installation. For a first change, work on a branch from `master`, test the affected package and run `make check` before opening a pull request.

## Prerequisites

- **Go 1.26** or newer (plus a C compiler for `go test -race`)
- **Linux** (`x86_64` or `arm64`) with `systemd --user`, cgroup v2, `git >= 2.40`, `bubblewrap`, and `passt` (for full integration tests)
- **Installer tests** need Python 3.10+, OpenSSL, curl, Bash, tar, gzip and standard Linux utilities.

## Building and testing

```sh
# Fast unit tests (skips real systemd/bwrap/pasta integration tests)
go test -short -race ./...

# Full verification: go vet, gofmt check, full -race tests, static build and installer smoke test
make check
```

GitHub Actions runs one Linux job for public pull requests and pushes to `master`. It checks formatting and vet, runs the short race suite, builds the CLI, tests the installer, then exercises the real sandbox and checks the CLI diagnostics. On a private repository, use **Actions → CI → Run workflow** to verify a specific branch after local checks pass. Release tags always run verification before packaging.

To check installation alone, run `make check-installer`. The test serves release fixtures over local HTTPS, rejects corrupt or incomplete downloads and checks the built binary in a temporary home. It never contacts GitHub or changes your profiles.

For a focused end-to-end test with a scripted worker and real Linux sandbox, run `go test -v ./internal/client -run ^TestTeamSystemd$ -count=1`. This needs no model login. Check the verbose output for a pass or a skip on your host.

Update golden files only for intentional output changes. Run the command for the affected package and review the diff.

```sh
go test ./internal/install -update
go test ./internal/mcp -run ^TestToolsList$ -update
go test ./internal/ui -run ^TestProjectGolden$ -update
```

Keep `internal/model/testdata/preview.jsonl` fixed. It exercises replay of a previously written log. For incompatible event semantics or layouts, bump `formatVersion` in `internal/store/bolt.go`, replace the fixture deliberately and update the [upgrade notes](docs/operations.md#upgrades-and-recovery).

### Verifying a maintainer push

Before a direct fast-forward to `master`, run `make check` and verify the
candidate on the GitHub runner. Push your worktree branch and dispatch the
same CI workflow that runs on `master`.

```sh
branch=$(git branch --show-current)
git push origin "HEAD:refs/heads/$branch"
gh workflow run ci.yml --ref "$branch"
gh run list --workflow ci.yml --commit "$(git rev-parse HEAD)"
```

Wait for that run with `gh run watch RUN_ID --exit-status`. Verify the
`check` job passed on the commit you intend to publish. A rebase or merge
changes the commit and requires a new check. After pushing, verify the
`master` run too. Keep the candidate branch until the push succeeds.

## Testing the monitors at scale

The fixtures use generated work and loopback HTTP. They require no harness login or provider calls. The browser tests need Chromium or Google Chrome on `PATH` and Playwright in Python 3. Check verbose output for skips.

```sh
go test -count=1 -v ./internal/ui -run '^TestWeb(Browser|Scale)$'
go test -count=5 -v ./internal/tui -run '^TestScalePTY$'
go test ./internal/ui -run '^$' -bench '^BenchmarkProject$' -benchmem
GOMAXPROCS=4 go test ./internal/server -run '^$' -bench '^BenchmarkPublish$' -benchtime=100x -count=5
go test -v -count=1 -timeout=15m ./internal/server/httpapi -run '^TestMonitorLoad$/^1x2000$' -args -scale-soak=10m
```

To capture the grouped dashboard shown in the README, set `UI_BROWSER_SHOTS_DIR` to an empty temporary directory and run `go test -count=1 ./internal/ui -run '^TestWebScale$/^1x2000$'`. Review `swarm-scale.png` before replacing the checked-in image.

The projection benchmark covers 20, 200, 2,000 and 5,000 agents. Publication measures time under the engine lock, excluding first-reader JSON encoding. The Linux PTY test measures key input through terminal output. The headless browser checks navigation and the number of mounted rows. Repeat timing runs without the race detector on an idle host.

The soak starts a temporary server and prints its loopback URL. Open it during the test to inspect the dashboard. A simulated node reports running attempts, changes 25 waiting states per second and appends six logs. The test checks the changed worker in the decoded dashboard, validates run totals and samples heap, goroutines and file descriptors. Use `50x40` for many runs and `1x5000` for a larger stress test. These workloads measure monitoring and control-plane behavior. Worker startup, model inference and fleet capacity require separate measurements.

## Architecture rules

Package layer boundaries from [docs/architecture.md](docs/architecture.md) are enforced automatically by `internal/arch/arch_test.go` (`TestLayerBoundaries`). Key invariants:

- `internal/model` imports the Go standard library only.
- `internal/harness` and `internal/stream` never import `server`, `node`, `store`, `runtime`, `repo`, or `config`.
- `internal/server` never imports `node` or `runtime`.
- `internal/install` uses `internal/config` and the TOML parser. It stays independent of the server, workers and client.

## Pull requests

- Target the `master` branch.
- Keep commits focused and run `make check` before opening a PR.
- For adding a new coding-agent CLI, see [docs/adding-a-harness.md](docs/adding-a-harness.md).

## Releases

Pushing a `v*` tag triggers publication. Only tag a release when the maintainer explicitly requests it. Use a semantic version such as `v0.1.0` or `v0.1.0-rc.1`. A hyphen in the tag marks a GitHub prerelease. The release workflow runs the shared CI checks before building Linux archives for amd64 and arm64 with checksums and third-party notices. It generates `install.sh` from the two archive digests and verifies the finished assets before publishing them together. Before tagging, run `make check` on a supported host and review the [upgrade notes](docs/operations.md#upgrades-and-recovery).
