# Adding a Harness

`swarm` distinguishes between two integration levels for a coding-agent CLI:

1. **Lead integration (`swarm install`):** Registers `swarm mcp` and installs `SKILL.md` so the CLI can orchestrate `swarm` workers. (Example: `opencode`, `claude`, `codex`, `agy`, `pi`.)
2. **Worker harness (`internal/harness` + `internal/stream`):** Lets `swarm` spawn and supervise the CLI inside a sandboxed attempt unit and parse its streaming output. (Currently: `claude`, `codex`, `agy`, `pi`.)

---

## Option A: Lead-only integration (`swarm install`)

All Lead-registration logic lives in `internal/install` (which depends only on `internal/config` and the standard library):

1. Add the harness name to `Harnesses` and `harnessDir` in `internal/install/install.go`.
2. Wire MCP registration in `internal/install/install.go` (`run`) using either:
   - `j.jsonMCPPath`, `jsonMCPEntry`, and `j.jsonMCPAt` (`internal/install/jsonmcp.go`) for byte-preserving in-place JSON editing (e.g. `mcpServers` or nested `mcp.servers`),
   - a managed TOML block (see `internal/install/codex.go`), or
   - the vendor CLI (see `internal/install/claude.go`).
   - **Important:** `wait_agents` blocks for long stretches by design. Configure a long tool execution timeout (e.g. 1 hour) if the harness enforces a short MCP request timeout.
3. Register `swarm mcp --lead-harness <name>` so automatic worker selection can identify the lead. Update `--harness` help text in `cmd/swarm/install.go`.
4. Add unit and golden-file coverage in `internal/install/install_test.go`, `internal/install/rig_test.go`, and `cmd/swarm/install_test.go`.

---

## Option B: Full worker harness

Keep configuration, adapter and driver names aligned. `go test ./internal/arch -run TestWorkerHarnesses` checks the registrations across these package boundaries.

1. **Stream driver (`internal/stream/`):**
   - Implement `stream.Driver` (`Name()`, `Parse(line []byte) []Event`, `NewTracker(maxLineBytes int) *Tracker`) in `internal/stream/<name>.go`.
   - Register it in `Harnesses` and `NewDriver` in `internal/stream/driver.go`.
   - Add golden stream fixtures under `internal/stream/testdata/` and verify with `go test ./internal/stream`.
2. **Harness adapter (`internal/harness/`):**
   - Implement `harness.Adapter` (`Name()`, `Probe(ctx, ProbeOptions) Status`, `Prepare(ctx, Request) (*Plan, error)`, `Driver() stream.Driver`) in `internal/harness/<name>.go`.
   - Register it in `Names` and `Get` in `internal/harness/harness.go`.
   - **Credential safety:** Copy credentials into `r.Home` (`0600`) with any OAuth refresh token stripped so parallel workers cannot race host token rotation. Add any sensitive env/token strings to `Plan.Secrets` for log scrubbing.
   - **Local model servers:** If the harness targets loopback URLs, populate `Plan.LoopbackPorts` so `pasta` forwards only those ports (see `internal/harness/pi.go`).
   - Add unit tests in `internal/harness/<name>_test.go`.
3. **Configuration (`internal/config/`):**
   - Add the field to `ByHarness[T]` and `All()` in `internal/config/config.go` and defaults in `internal/config/swarm.default.toml`.
4. **CLI & MCP help/schemas:**
   - Update harness enum/help text in `internal/mcp/lead.go` (and `internal/mcp/testdata/tools_lead.json`) and `cmd/swarm/` flags.
5. **Lead registration (`internal/install/`):**
   - Follow Option A above so `swarm install` also sets up the harness as a Lead.

Verify everything with `make check` (including `internal/arch/arch_test.go`).
