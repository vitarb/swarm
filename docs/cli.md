# Run Swarm from the terminal

Use the CLI on its own or inspect a run that your assistant started. [Install the binary and configure a worker](../README.md#quick-start) first. You can skip `swarm install` for terminal-only use.

[Review a first patch](#review-your-first-patch) · [Preview parallel work](#parallel-work) · [CLI and MCP command reference](operations.md#cli-and-mcp-commands)

## Review your first patch

This example starts one worker using your configured account. If Swarm lists several eligible harnesses and needs a choice, add `--harness codex` (or another listed harness) to `swarm spawn`. See [automatic worker selection](operations.md#automatic-worker-selection).

The worker needs Python 3. Start in a disposable Git repository with a broken addition function and a required check.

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
swarm wait --all --view progress sum
swarm inspect sum handoff
swarm inspect sum diff
swarm inspect sum checks
git status --short
```

For a quick review, `handoff` reads one short worker report alongside the recorded outcome, patch SHA and stats, check counts and file names. Only the first few paths are shown. Use `inspect ID result` for the complete worker answer, `inspect ID files PATH` for a published artifact and `inspect ID diff --stat` for all changed paths. The MCP equivalent is `inspect_agent` with `view: "handoff"`.

Look for `return a + b`, a passing check and **no output from Git**. If the wait ends early, run `swarm status sum` to check for questions or failures, then wait again as needed.

[![Reviewing the one-line change to calc.py alongside the required check in Swarm](assets/patch-review.png)](assets/patch-review.png)

*Example review in the current dashboard. The fixture uses a real Git diff and passing Python assertions.*

Copy the patch SHA from `swarm wait` or `swarm status sum` into the first line. Preview the merge, then apply it.

```sh
sha=PASTE_REVIEWED_SHA_HERE
swarm apply sum "$sha" --dry-run &&
  swarm apply sum "$sha"
git diff
```

The fix is now an uncommitted edit. A single apply leaves the index and `HEAD` unchanged. If the patch conflicts, Swarm leaves your files untouched. [Batch applies](operations.md#applying-more-than-one-patch) keep earlier successes if a later patch fails.

Run `swarm runs close` to close the run and `cd -` to return to your previous directory.

## Parallel work

In your own Git repository, preview a three-agent workflow. This command shows the assignments without creating a run or starting workers.

```sh
swarm flow implement-accept --dry-run --prefix retry "Add retry backoff" \
  --slice "store=Persist retry metadata" \
  --slice "client=Use exponential backoff in the HTTP client"
```

If Swarm asks which worker to use, add `--harness codex` or choose another available worker. Explicit roles and per-slice choices still take precedence.

Adapt the task to your project and remove `--dry-run` to launch it. The two builders can run in parallel. The acceptance agent integrates their changes and publishes a review.

```sh
swarm wait --all retry-accept
swarm inspect retry-accept files acceptance_review.md
swarm inspect retry-accept diff
swarm inspect retry-accept checks
swarm status retry-accept
```

Read the verdict. A completed review can still say `NEEDS_WORK`. If you approve the combined change, apply `retry-accept` by its patch SHA. The [workflow guide](patterns.md) covers independent reviewers, approval gates, retries and scratch runs outside Git.

## Drive a worker one turn at a time

For an external coordinator with its own clock and memory, keep a local
`swarm turns` process open per participant. It reads and writes one JSON object
per line. It accepts Pi or AgY. Supply a concrete model, including the provider
for Pi. AgY needs the existing Swarm login service.

```sh
printf '%s\n' '{"window":0,"prompt":"Reply with one word.","timeout_ms":10000}' |
  swarm turns --id player1 --harness agy --model gemini-helium-high
```

Every request starts a fresh harness with an empty workspace and private home.
Include only committed memory and messages in the next prompt. Swarm rejects
observed tool activity and multiple model responses. The caller controls the
window numbers, dispatch, admission and release of answers. Run this command
on the intended inference host with a trusted harness. It uses the host
network, including loopback, and creates no server run or scheduler reservation.

The reply carries `id`, `window`, `status`, `text`, `calls` (observed model
responses), `usage` and `partial`. Only `ok` carries answer text. A request
can also be `late`, `invalid` or `error`. A partial usage report gives a
measured subtotal. It may omit spend on a cancelled request. The process
handles requests sequentially. The timeout covers setup and inference, from
1 to 3,600,000 milliseconds. Keep input lines under 1 MiB.

## Exchange decisions at a turn boundary

Keep one `swarm channel` subprocess per team. A trusted coordinator collects
all on-time responses for the window, submits a single JSON line, then uses
the reply to construct the next prompts.

```sh
swarm channel --members east,west <<'END'
{"window":0,"posts":[{"from":"east","to":"west","text":"Ready?"},{"from":"west","text":"At the gate"}]}
{"window":1,"posts":[{"from":"west","to":"east","text":"Yes"}]}
{"window":2,"posts":[{"from":"west","text":"-"}]}
END
```

The process creates a private scratch run with an in-memory Swarm server.
Each name becomes a run member. Direct messages use Swarm's recipient routing.
Omit `to` to replace the sender's board finding, or send `-` with no
recipient to retract it. Findings persist until replaced, retracted or the
process exits.

Each reply includes `run`, `window`, newly delivered `messages` and the
active `board`. Deliveries include a message ID and the original publication
window. Give each member only its addressed messages and the shared board.
The coordinator owns the member identities and can see all traffic. Keep
this interface private and save the replies if you need an audit trail.

Use strictly increasing integer windows, including negative values for
practice. Keep input lines under 1 MiB. A rejected batch ends the channel
with a nonzero exit and no reply for that window. The channel never contacts
the installed Swarm service.
