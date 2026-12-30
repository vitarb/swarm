# When does collaboration improve a coding decision?

Swarm can give workers a shared board, direct messages and access to peer
artifacts. The research question is whether those opportunities help a team
deliver more correct changes for the time and inference it spends. A useful
result might be a reason to keep some stages independent.

## Work and dependencies

| Item | Starting point | Evidence needed to finish |
|---|---|---|
| 1. Value of peer feedback | Build the shared evaluator below, then branch from a frozen first attempt | Paired recovery and regression rates, with uncertainty and review cost |
| 2. Collaboration protocols | Reuse the evaluator and pilot tasks from item 1 | Compare timing of communication at fixed team composition, then test the best candidate on unseen tasks |
| 3. Message delivery cost | [Measured](#3-how-much-does-delivery-cost) | Recheck delivery and indexing costs together when changing routing |
| 4. Workflow selection | Conditional on items 1 and 2 | Adopt a recommendation only where a repeated, held-out comparison justifies it |

Keep experiment orchestration in the benchmark suite. Pin one Swarm revision
per comparison so item 3 cannot move the baseline halfway through a trial.
Start with the existing benchmark runner, replay, grader and telemetry tools
before adding new infrastructure. Keep private inputs and raw transcripts out
of this repository.

## What the earlier experiments tell us

- In [Asterwake](../benchmarks.md#asterwake-festival), the communicating teams
  outscored the isolated team. Leads also chose different assignments and
  team sizes. One trial per workflow cannot separate those effects.
- In the [router benchmark](../benchmarks.md#what-the-tests-missed), every
  submission passed the original checks. Additional edge cases exposed both
  behavioral differences and ambiguity in the brief. Settle the contract
  before grading. Blind review is useful for maintainability.
- Tetherfall's scripted pilots sometimes completed passes in response to
  messages from an unrelated match. The scripts showed no consistent win
  advantage over silence. Count outcomes separately from apparent coordination.
- Siegefall's request-withholding experiment selects cases before observing
  the response, reconstructs the same state and removes one message. Both
  continuations restart. The same approach can test a review comment without
  assuming a model session can be rewound.
- [Spool's solo control](https://github.com/matt-quant-heads-io/spool/blob/7ca885a56ba408444b84cdc7463a742425912a55/docs/research.md#reproduce-a-run-with-a-solo-review)
  gives an agent a second look at its own estimate with or without peer input.
  A changed answer alone says nothing about accuracy. Use executable checks
  to determine which revision was better.

Swarm already has [turns and channels](../cli.md#exchange-decisions-at-a-turn-boundary)
for external experiments and [task graphs](../patterns.md) for coding work.
Spool's separate router and Python host would duplicate ownership of message
delivery and logs. No new runtime dependency is needed for these trials.

## Shared evaluator

Start with reproducible bugs, changes that touch a shared interface and
reviews of patches with known defects. Include clean cases to expose false
positives. Reserve distinct tasks for confirmation before tuning prompts.
Check the grader against known good and bad patches. Require a failing
reproduction for a confirmed defect. Keep subjective ratings separate.

Record each task's snapshot, initial patch, role assignments, exact visible
inputs, message IDs and contents, model and harness versions, sampling
settings where supported, budgets, run order, retries, timeouts, usage,
elapsed time, final diff and independent test results. Save enough to
reconstruct the input to each continuation. Distinguish messages offered,
delivered and read. A board read cannot identify which finding mattered.

Use fresh sessions with the same committed context. Verify the inputs differ
only as specified by the treatment. Separate runs prevent unintended direct
messages between arms. The isolated flag disables peer discovery and board
access but does not block every explicitly addressed message. Randomize
order within task and repeat identical conditions to measure model variance.

## 1. Does a review help beyond another attempt?

Grade the initial patch privately. Freeze it and collect the independent
review once. Give the same reviser the same time and token allowance in
each continuation. Withhold grader output. Compare these inputs.

| Input added to the revision request | Question |
|---|---|
| None | How much does a second pass fix on its own? |
| Actual peer review | What does ordinary feedback add? |
| Verified correct hint | Can the reviser use a useful finding? |
| Plausible incorrect hint | Can advice break a correct solution? |
| Unrelated feedback of similar length | Does relevant content matter? |

Keep synthetic hints in offline fixtures. The primary comparison is actual
review versus no review. Report the paired difference in pass rates, recovery
among initially failing patches and regression among initially passing ones.
Report the denominators, including timeouts. If a group is empty, its rate
is unknown. Separately compare complete workflows at equal total cost,
charging for generating the review and all retries.

## 2. When should agents exchange evidence?

Compare independent work followed by integration, open communication from
the start, and an independent first assessment followed by evidence exchange
and revision. Keep task split, workers, model mix, integrator, available
tools and budgets fixed. Save first assessments before disclosing peer work.
Use the existing graph with read-only stages and explicit artifact references.
Try structured challenges only if the pilot identifies a failure they
could address. A solo run at the same total budget provides an economic
baseline. It changes team size and cannot isolate communication.

Measure verified completion, time, cost, new defects and integration
failures. Trace correct findings lost after discussion. For a targeted
follow-up, withhold one warning while preserving all other context, including
duplicate evidence on the board. Select warnings before observing outcomes.

## 3. How much does delivery cost?

The server indexes direct messages by task and board notices by attempt.
It reads board status from the fold. Acknowledgments belong to individual inboxes. A worker that
never received a message can still be at sequence zero after thousands of
unrelated posts. Searching the entire log from that sequence would still
scan the full history on each idle poll.

Use the same benchmark file on both revisions. For the full-scan baseline,
copy `internal/server/delivery_bench_test.go` into a worktree at `4c42556`.
Use an idle host and pin both runs to the same CPU.

```sh
go test ./internal/server -run '^$' -bench '^BenchmarkDelivery$' -cpu=1 -benchtime=200ms -count=5
```

These are medians of five measurements on a Threadripper 9980X with
Go 1.27.5. One simulated node holds 128 workers. Half received the 10,000
prior direct messages in rotation. The other half received none. The
baseline used a full scan for each worker.

| Operation | Full scan | Indexed delivery |
|---|---:|---:|
| Idle poll response | 5.60 ms | 19 µs |
| One new direct message | 5.63 ms | 20 µs |
| Broadcast to all workers | 5.76 ms | 38 µs |
| One board decision notifying all workers | 11.77 ms | 51 µs |
| Redeliver the full backlog | 8.77 ms | 0.65 ms |
| Index the 10,000 prior posts once | 0.73 ms | 1.08 ms |

Poll rows measure response construction under the engine lock. They exclude
encoding, transport, waiting and inference. The index row measures replay
indexing alone, excluding the event fold and storage. It allocated an extra
266 KiB in total during construction. Each indexed recipient adds an
eight-byte sequence plus slice capacity and map overhead. The same post
can appear in many inboxes. The benchmark also covers 8, 32 and 1,000
workers. Repeat at the intended scale before estimating capacity.

## 4. When does a result justify a workflow change?

Pilot on roughly 15–25 distinct tasks. Use paired variation and task
difficulty to size confirmation. Repeats on one task do not create new
independent tasks. Before confirmation, freeze the primary comparison,
failure handling, stopping rule and acceptable quality and cost margins.
Report paired intervals clustered by task, separately by workload, including
negative and inconclusive results.

Possible product thresholds are a five percentage point correctness gain
at comparable cost, 15% faster delivery or 20% lower cost at equivalent
quality. These are candidates for planning. Choose and justify a threshold
and equivalence margins before opening the held-out results. Check the
winning procedure against a different model mix before generalizing.

If evidence supports a change, first document a reproducible recipe and
its limits. Add a built-in workflow only if the existing primitives prove
cumbersome in repeated use. Leave defaults alone when evidence is mixed.
