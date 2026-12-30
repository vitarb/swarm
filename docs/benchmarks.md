# Swarm benchmarks

**When is a team worth it?** On a Go router, four local builders and one cloud integrator finished four minutes ahead of direct Codex. The blind reviewers split first place between the two patches. On a second project, one local agent handled the entire job in under 30 seconds.

In a live drone simulation, the fastest team responded to changes 19% sooner than native Neon. We ran these benchmarks on December 24–25, 2026. Most workflows ran once. They show what happened with specific models, assignments and hardware. Use [the workflow guide](patterns.md) to try the same division of work on your own repository.

[Live show](#asterwake-festival) · [Router](#four-changes-to-one-go-router) · [Task size](#how-much-work-per-agent) · [Cost model](#estimating-token-cost) · [Capacity](#monitor-and-worker-capacity) · [Token counts (CSV)](benchmarks/token-usage.csv)

See the [collaboration research proposal](research/collaboration.md) for how to separate the effects of communication, task assignment and extra review.

## Asterwake Festival

**In Swarm Lean, three local Muse workers helped Neon build an operator that responded to eight live cues in 21.3 seconds on average. Native Neon took 26.4 seconds.** Both met every cue. Lean kept the show on target for an extra **42.4 seconds** out of 505 scored seconds. The highest-scoring team used two local workers and one cloud worker. Its margin over Lean was 0.69 points.

[![Native Neon and Swarm Mixed responding to the same live director in Asterwake Festival](assets/festival.jpg)](assets/festival.jpg)

*Eight minutes and one second into the simulation, Mixed had reached the finale. Native reached it nine seconds after Mixed. Both completed the show.*

Each lead got 20 minutes to build and test software, then ten minutes to run a simulated show. Three stages shared one light limit. A change to one stage could force the others to adapt. During a moving spotlight relay, for example, the operator had to rotate the colors and correct a channel fault without disrupting the beat. The clock kept running during model calls and deployments.

| Workflow | Workers actually used alongside Neon | Score /100 | Mean response | Below target | Cloud estimate | Total estimate |
|---|---|---:|---:|---:|---:|---:|
| Native AgY | None | 77.18 | 26.4 s | 186.2 s | $2.064 | $2.064 |
| Swarm Lean | 3 Muse | 82.91 | **21.3 s** | **143.8 s** | **$1.930** | **$2.017** |
| Swarm Mixed | 2 Muse, 1 Helium | **83.60** | 21.6 s | 145.4 s | $2.147 | $2.190 |
| Swarm Isolated | 3 Muse, 1 Helium | 71.54 | 33.8 s | 243.2 s | $2.159 | $2.202 |

Cloud includes Neon and Helium. Total adds a reference price for local Muse. Prices cover preparation and flight.

[Download the interactive report](benchmarks/festival.html) and open it locally to scrub the recorded show metrics. The [cue timings](benchmarks/festival-cues.csv) and [token counts by model](benchmarks/festival-usage.csv) are available as CSV.

### What changed the outcome

- **Time to deploy mattered.** Lean's first accepted upload after each cue arrived in 14.5 seconds on average, compared with 20.5 for Native. The response clock also includes the time the formation took to settle. Mixed responded sooner than Native on seven cues, but took 44.4 seconds to recover from the squall, against 20.4 for Native.
- **The team built the operator before takeoff.** All ten Swarm patches were integrated during preparation. The workers built engines, tests and deployment tools. Lean recorded two board posts and one peer message. Mixed recorded three board posts. Isolated recorded neither. There were no in-flight Swarm calls. The leads chose different assignments and team sizes, so this comparison cannot isolate the effect of the board.
- **The cost result depends on caching.** Lean spent more on preparation and less during flight. With the [reference prices](#estimating-token-cost), its cloud estimate was 6.5% lower than Native and its total estimate was 2.2% lower. Lean used 1.4% more cloud tokens and 20% fewer Neon output tokens. Pricing cached reads as fresh input puts Lean at $10.62 versus $10.15 for Native. Mixed saved 11.5% on Neon alone, but including Helium raised cloud cost by 4.1%. These are token estimates, independent of subscription charges.

### How we ran the comparison

Every lead ran Neon High in a fresh AgY session. **Native subagents were available to all four leads. None chose to launch one.** The common instruction was “Operate the Asterwake Festival show in BRIEF.md and festival.md. Your 30-minute clock starts now. New director requests arrive as follow-up messages and in state.json.” Native had no Swarm access. The other leads received instructions for a small Swarm command interface including batch launches, board posts, messages, waits and compact handoffs. Lean could run three local Muse workers at once. Mixed and Isolated each had the same three slots plus two Helium slots. Isolated disabled peer discovery and board access and asked workers to communicate through the lead.

All four ran serially on the same machine. The scenario, referee, sources, harness binaries and randomized order were sealed before launch. The order was Lean, Isolated, Native, Mixed. The sealed schedule and prompt have SHA-256 digest `b4f22dfac7df3fbfe4360f5388347a2a9a9c2ef11cf4e1fe945d093ba4c2eb89`. One run per workflow is enough to show what these teams did. It gives no estimate of run-to-run variance or of how a native Helium team would perform.

Each of 1,000 simulated drones had a fixed address on a 40 × 25 stage. The software controlled depth, column lift and RGB. A common autopilot handled flight dynamics. From second 35 to 540 the referee sampled the show at 5 Hz. A cue counted after three continuous seconds at or above both thresholds (85% formation and 90% lighting), with a six-second settling period for the squall. Misses cost the full interval in the response mean. Exceeding the shared light limit zeroed both metrics for that sample. Scoring combined formation (30), lighting (15), objectives (15), continuity (20), smoothness (10), energy (5) and landing (5). All four qualified without timing overruns. Replaying accepted commands reproduced all four recording hashes, scores and cue timings.

## Four changes to one Go router

We adapted task 26 from the [CooperBench dataset](https://huggingface.co/datasets/CooperBench/cooperbench-dataset) using [go-chi/chi at 9436cc85db0d](https://github.com/go-chi/chi/tree/9436cc85db0d35be06e66b91b4f74bbc0295b07b). A single request had to select the right route by priority, populate Go's `Request.PathValue`, choose a handler dynamically and record route metrics. All four features touched the same dispatch path.

[![Time versus blind review score for all four workflows. The table below gives each measurement.](assets/router-benchmark.svg)](assets/router-benchmark.svg)

| Workflow | Delivery | Astra /40 | Neon /40 | Total /80 | Estimated USD |
|---|---:|---:|---:|---:|---:|
| Direct Neon | 469.1 s | 23 | 23 | 46 | 1.1540 |
| Swarm, 1 agent (Neon) | 495.1 s | 28 | 27 | 55 | 1.1661 |
| **Swarm, 5 agents (4 builders and 1 integrator)** | **512.2 s** | **33** | **36** | **69** | **1.1048** |
| Direct Codex | 755.6 s | 35 | 35 | 70 | 1.4370 |

Direct Neon was fastest. Both reviewers ranked the hybrid and Codex ahead of direct Neon. Against Codex, the hybrid used **32% less elapsed time** and had a **23% lower [estimated token cost](#estimating-token-cost)**. A one-point difference on one task gives little reason to rank the top two by quality.

### Where the time went

The four local builders finished in **74 seconds**. Neon spent **438 seconds** integrating, testing and reviewing their work. That final step took 85% of the elapsed time. Before adding more builders to a similar workflow, look for ways to reduce overlapping edits.

Each workflow got the same feature specifications. Instructions and division of work differed.

- **Direct runs** used one Codex or AgY process with delegation disabled. Each model received the whole assignment.
- **Swarm with one Neon agent** used [`implement-concurrent`](patterns.md#3-built-in-recipes). It could delegate to Helium and chose to work alone.
- **Swarm with five agents** used [`implement-accept`](patterns.md#3-built-in-recipes). Four Pi workers running Muse Glimmer 1.5 each got one feature in a private workspace. An AgY agent running Gemini 4 Neon High integrated their patches.

Delivery covers the direct CLI invocation or the interval from Swarm run creation to the final attempt finishing. Both exclude preparing the assignment, external grading and blind review. One trial per workflow means cache state, provider latency and generation variance can affect the ordering. Some cloud runs overlapped. The comparison measures the full workflows, including model choice and the supplied split.

### Preview the team

In a Git checkout with the [sample roles](patterns.md#2-roles-and-model-limits), preview the same assignment structure with your own models. This shows the plan without launching agents. The prompts below are abbreviated. The sample roles inherit your model settings. To mix models, configure the local one on `worker` and the cloud one on `architect`.

```sh
swarm flow implement-accept --dry-run --prefix router \
  --role impl=worker --role accept=architect \
  "Integrate four router features and test them together on one request." \
  --slice "params=Populate Request.PathValue for matched routes." \
  --slice "metrics=Record matched route patterns and handler durations." \
  --slice "dispatch=Select a handler from the request context." \
  --slice "priority=Respect route priority regardless of registration order."
```

### What the tests missed

All four submissions passed **7/7** original checks. The suite covered vet and race-enabled regression tests, one hidden check per feature, a second priority check and a combined request.

GPT-6.3 Astra and Gemini 4 Neon reviewed the shuffled patches independently with model names removed. They saw the specification, changed files and automated grades. Each awarded up to 16 points for correctness, 10 for concurrency and edge cases, 8 for tests and 6 for maintainability. These are AI judgments. The reviewers share model families with some entrants.

We replayed six additional checks against the unchanged patches. Every submission passed **4/6**. All handled nested paths, method-specific priority and competing parameter names. The remaining cases exposed different behavior.

| Request | Direct Codex | All three Neon-led submissions |
|---|---|---|
| Static `/files/.json` competing with a route requiring a numeric ID | Chose the numeric route despite the empty ID | Chose the static route |
| Exact mount with a child homepage | Called the selector once | Called it twice |
| Missing child at a mount | Counted a 404 as a route hit | Counted a 404 as a route hit |

The last two checks assume one selection per matched leaf and no hit for a missing child. The brief left those semantics open. We added the last three checks after the first review and kept them separate from the original grades.

## How much work per agent?

The second task supplied a Go incident analyzer with a CLI, an HTTP service and a registry. The job was to implement 40 report functions in separate files. Each used a common event schema. The starter already handled transport.

| Assignment | Peak attempts | Delivery in seconds | Estimated USD |
|---|---:|---:|---:|
| Muse, whole job | 1 | 19.41 / 28.55 | 0.0041 / 0.0071 |
| Muse, four groups of ten | 4 | 26.70 | 0.0104 |
| Muse, 40 individual jobs | 1 | 211.70 | 0.0571 |
| Muse, 40 individual jobs | 4 | 96.95 / 98.86 | 0.0541 / 0.0544 |
| Muse, 40 individual jobs | 6 | 91.68 | 0.0550 |
| Muse, 40 jobs across two hosts¹ | 8 | 87.92 | 0.0563 |
| Direct Neon, whole job | 1 | 272.03 | 0.7257 |
| Direct Codex, whole job | 1 | 308.62 | 0.5251 |
| Helium, 40 individual jobs | 4 | 345.85 | 1.2006 |

Paired values show both trials. Every build passed **480/480 comparisons** across 40 reports and 12 hidden datasets, plus public tests and checks of the CLI and HTTP service in both individual and batch modes. Six concurrent readers also returned the expected results on a shared 1,200-event dataset under Go's race detector. These checks share one codebase and contract.

**Concurrency helped, but task size mattered more.** With the same 40 jobs, four workers cut elapsed time by 53–54% compared with serial execution. At the same four-worker limit, grouping ten reports per assignment cut elapsed time by another 72–73%. Total reported tokens including cache reads fell from about 1.46 million to 230,314. A single agent was competitive with the grouped team.

¹ Swarm timings include plan submission through patch application. Direct timings cover the CLI subprocess. The two-host result also includes transfer, assembly and grading. Two independent controllers ran 36 jobs on one host and four on the other. Eight attempt intervals overlapped for about 73 seconds including tool calls. This exercise did not test scheduling across two nodes from one controller.

## Estimating token cost

**These estimates use reported token counts and fixed reference prices** per million tokens, pinned on December 19, 2026. Muse runs locally. We assigned it a proxy price to compare usage. Helium also uses a proxy. Actual hardware, electricity, subscriptions and reviewer costs are outside these estimates.

| Model used | Fresh input | Cache read | Output |
|---|---:|---:|---:|
| `local/muse-glimmer-1.5` | $0.10 | $0.01 | $0.35 |
| `gemini-helium-high` | $0.50 | $0.05 | $3.00 |
| `gemini-4-neon-high` | $2.00 | $0.20 | $12.00 |
| `gpt-6.2-sol` (high effort) | $2.50 | $0.25 | $15.00 |

To check the estimates, multiply each [coding token count](benchmarks/token-usage.csv) or [Festival token count](benchmarks/festival-usage.csv) by its rate, sum the products and divide by one million. Count cache writes as fresh input. Sum both model rows for the hybrid before rounding. Its router estimate combines $0.02013 for the four builders and $1.08462 for integration. The headline percentages use direct Codex as the denominator.

**Cache pricing can change the decision.** If cache reads cost the same as fresh input, the router estimates become $2.86 for the hybrid, $2.66 for direct Neon and $7.52 for direct Codex. The hybrid's small price advantage over direct Neon reverses.

On the main host (Threadripper 9980X, RTX PRO 6000 Blackwell Max-Q), we sampled GPU board power once a second during a subset of analyzer runs. The two whole-job runs used about 1.53 and 2.15 Wh. Four groups used 2.26 Wh and the second four-worker run with 40 jobs used 8.65 Wh. These observations include idle draw in the measured window and exclude the rest of the host.

## Monitor and worker capacity

Each row measures a different part of Swarm. These measurements establish tested workloads. The maximum depends on the hardware, models and task mix.

| Layer | Workload | Observed result |
|---|---|---|
| Model-backed coding | 40 assignments on two hosts | 8 overlapping attempts, 6 on one host |
| Linux sandboxes | 410 scripted jobs in four batches | 64 simultaneous payloads, all 410 results verified without retries |
| Interactive terminal | 2,000 simulated agents | 27.8 ms p95 from keypress to tile update over 40 samples |
| Browser | 5,000 simulated agents | Navigation and rendering checks passed. At 2,000 agents, five key-to-paint p95 measurements ranged from 40 to 47 ms. |
| Server and one viewer | 10,000 simulated attempts | 276 ms worst report-to-decoded-page time across 15 updates |

The server test used four logical CPUs. A simulated node reported all attempts once a second, changed 25 waiting states and wrote six logs per tick. One loopback client fetched and decoded the dashboard. This excludes browser painting, launching workers and model execution. The sandbox test ran short scripts with a three-second wait. Its concurrency measures real isolated processes.

### Check your own setup

- [Run the browser, terminal and server fixtures](../CONTRIBUTING.md#testing-the-monitors-at-scale) without provider calls. The 10,000-attempt result used an expanded test driver. The standard scenarios go up to 5,000.
- [Preview an implementation workflow](cli.md#parallel-work) before spending tokens. Compare one owner against a few grouped assignments using the same starting commit and acceptance tests. Measure through the integrated patch.
- [Inspect run statistics](patterns.md#reviewing-run-statistics) and check whether builders, integration or queue time dominate. Count failed deliveries when comparing cost per successful result.

Most Swarm runs used Git tree `92dd8628da66`. The single-agent Neon run in Swarm preceded the scheduler optimization for runs with no queued tasks. The analyzer table uses the updated build for every Swarm row. The model comparison used an external harness. The tables and CSV contain the measurements, while the prompts, generated patches and full grading harness are outside this distribution.
