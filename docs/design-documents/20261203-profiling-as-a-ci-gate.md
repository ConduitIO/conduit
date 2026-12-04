# Profiling as a CI gate

Roadmap: v0.23, "Profiling as a CI gate". This document is design only: no product code. Risk tier of this PR: **Tier
2** (docs). Each implementation PR carries its own tier in _Effort estimate_. Most of them are Tier 1 by the CODEOWNERS
path floor because they change `.github/`; none touches the data path.

## Summary

The existing benchi regression gate (`bench-engine.yml`) answers one question: did records per second on in-process,
fake-connector shapes fall by more than 10% beyond twice the A/A floor? It cannot say _why_, and it is blind to cost
that does not show up as throughput on a shared runner. This document proposes a second gate that watches **where the
cost is**, in three layers that differ in how much noise they can carry:

1. **Allocation per record, gated on every engine PR.** Allocations per record are close to deterministic, so a hosted
   runner can resolve a small change. The benchmark **already measures them** (`b.ReportAllocs()`,
   `pkg/internal/enginetest/engines/bench_test.go:137`) and the comparer **throws them away** (it reads one metric,
   `METRIC = "records/s"`, `.github/scripts/bench_engine_compare.py:55`). Gating them is the cheapest, highest-signal
   step.
2. **CPU, allocation and block profile diffs on every engine PR, advisory.** Same job, same interleaving, a short
   separate profile pass, a top-N table in the PR comment. Advisory because a hosted runner's profile has too few
   samples to resolve a two-point shift (arithmetic below).
3. **Continuous profiles on reference pipelines on the dedicated AWS host, gated by an issue.** Real connectors, 60 s
   windows, five rounds, merged. This is where CPU shares are resolvable. It rides on the scheduled run in
   `20261203-archv2-gate-evidence-scheduled-run-and-migration-shapes.md`
   and costs about 0.5 metal-hour more per run.

It is **not** a replacement for `bench-engine`: that gate stays as the throughput check, and the two are complementary.
Profiles for the gate are never stored as baselines; each comparison profiles base and head in the same job.

Effort: **11.0 agent-days** (range 10.0 to 13.0) for five PRs, about **1.5 instance-hours and $5** of AWS to build it,
about $9 a month once running. An optional sixth PR (a loopback-only pprof listener) adds 2.0 and is not recommended for
v0.23. Prices UNVERIFIED.

## Constraints

- `CLAUDE.md`: "Performance claims require benchi runs, committed configs, reproducible results"; "benchmarks as
  regression gates: >10% throughput/latency regression fails the build unless waived in the PR with justification";
  "Never publish performance claims without reproducible benchi results". A profile is a diagnostic, not a claim. The
  gate checks a delta between two builds in one session, as every other gate here does, and states no absolute number.
- `benchi/METHODOLOGY.md`: ground truth, an A/A control in every session, alternation, "a number without [a floor] is
  not evidence".
- Security model of the existing pair (`bench-engine.yml` and `bench-engine-comment.yml`): PR code runs with `contents:
  read` and no secrets; its output is untrusted data; a separate `workflow_run` workflow, which never checks out PR
  code, parses it with an allowlist and posts the comment. This design keeps that split exactly.
- Solo maintainer, Tier 1 sign-off by DeVaris for `.github/` changes. `CLAUDE.md` accepts self-certification for CI and
  tooling that the path floor raises to Tier 1.
- Disk is tight on the maintainer's machine, and the Docker daemon may be hung: nothing here needs either. The PR layers
  run on GitHub-hosted runners, and the scheduled layer on the AWS host of the sibling document.
- No new dependency in `go.mod`. `go tool pprof` ships with the toolchain.

## Context

### What exists (verified 2026-12-03 on `origin/main` at `2fe12b8c`)

- **Profile flags exist.** `--dev.cpuprofile`, `--dev.memprofile`, `--dev.blockprofile`
  (`pkg/conduit/config.go:462-464`), implemented at `pkg/conduit/runtime.go:1010-1050`: the CPU profile starts at launch
  and stops on shutdown, the heap profile is written at shutdown after a `runtime.GC()`, the block profile sets rate 1
  and is written at shutdown. **They write on graceful shutdown only.** There is no HTTP pprof endpoint (`grep` for
  `net/http/pprof` and `debug/pprof` under `pkg/` and `cmd/` finds nothing). A running process cannot be sampled for a
  window, only for its lifetime.
- **The CDC kit can take profiles**: `PROFILE=1` adds `--dev.cpuprofile /prof/cpu.pprof --dev.memprofile
  /prof/mem.pprof` (`benchi/v021-cdc-parity/run.sh:416-421`), labelled diagnostic and never used for a published rate.
  Profile directories already committed: `results-aws/20261130T030331-profile-defaults-saturated`,
  `...T043920-blockprof-defaults-saturated`, `...T232423-profK-new-items123`, `...T233046-profK-main` and others.
- **Profiling overhead was measured once**: 0.24% for the CPU and heap profile (profiled Kafka arm 91,736/s against an
  unprofiled median 91,954/s) and 0.8% for the block profile at rate 1, on one arm
  (`20261130-cdc-position-encoding-and-the-ack-path.md:114-115`). One arm, arch-v2 on a real pipeline, one session; the
  in-process benchmark runs much faster per record and may differ. P1 re-measures it there.
- **The block profile at rate 1 is not usable as a share of total.** Total recorded delay was 2,866 s over 80.8 s of
  wall, 35 times wall, almost all supervisors parked for the run; "any share of total computed against that denominator
  is meaningless and an earlier revision of this document used one" (same document, lines 120-135). The usable result is
  per-goroutine occupancy. This design gates nothing on a block-profile share.
- **The throughput gate**: `bench-engine.yml` builds base and head test binaries, runs base, head and base again, five
  rounds, rotating order (`bench-engine.yml:149-170`), `BENCH_TIME=3x`, and `bench_engine_compare.py --gate` fails when
  a benchmark is more than 10% slower **and** more than twice the A/A floor (`MIN_DELTA = 0.02`, `FLOOR_FACTOR = 2`,
  `REGRESSION_THRESHOLD = 0.10`, `bench_engine_compare.py:56-60,172-173`). "Cannot resolve" does not fail. It is not a
  required context (path-filtered). Artifacts live 3 days (`bench-engine.yml:206`).
- **The benchmark already emits allocations**: `ReportAllocs` at `bench_test.go:137` and in the funnel benchmarks
  (`pkg/lifecycle-poc/funnel/bench_engine_test.go:109,137`). The ADR's per-pass table (14.0 allocs/record at batch 1,
  5.0 at 1000; `20261006-archv2-graduation-gate.md`) came from there. The comparer parses only `records/s`
  (`bench_engine_compare.py:80`).
- **Evidence that allocation alone does not predict throughput**: #2946 changed arch-v2 2x2 allocation and moved
  throughput +0.9% against an A/A floor of +/-1.2% (`20261009-staged-batch-engine.md`, "Early read"). An allocation gate
  protects GC pressure and tail latency, not throughput, and must not be described as a throughput check.

### What the throughput gate cannot see

| Cost change | Seen by `bench-engine`? | Seen by this design |
| --- | --- | --- |
| Allocations per record rise 10% (GC pressure, memory) | Only if throughput also falls beyond the floor, which #2946 shows it may not | Layer 1, deterministic |
| CPU moves from the engine into the SDK or a connector | No, in-process fake connectors | Layer 3, real connectors |
| A function's CPU share grows but another shrinks, throughput flat | No | Layer 2 (advisory), layer 3 |
| Lock or channel wait grows, throughput flat on a quiet runner | No | Layer 2 per-worker occupancy (advisory), layer 3 |
| A regression that exists only with real I/O or real ack latency | No: fake connectors | Layer 3 |
| Memory per record rises but peak RSS on a short run does not | No | Layer 1 (bytes per record), layer 3 (heap profile over the run) |

## What the gate watches, and how it differs from bench-engine

| | `bench-engine` (today) | Profile gate, layer 1 | Layer 2 | Layer 3 |
| --- | --- | --- | --- | --- |
| Question | Did records/s fall? | Did allocs or bytes per record rise? | Where did the cost move? | Same, with real connectors |
| Where | Hosted runner, every engine PR | Same job | Same job, separate pass | Dedicated AWS host, weekly |
| Metric | records/s | allocs/record, B/record | top-N flat and cum by package | CPU, alloc, block per pipeline |
| Noise | 2x A/A floor, must be under 5% | Expected near zero, to be measured (P1) | High: few samples | Low: 30,000 samples per arm |
| Effect | Fails the job (not a required context) | Fails the job (not a required context) | Comment only | Opens a `perf-regression` issue |
| Baseline | Base in same job | Base in same job | Base in same job | `v2@baseline` SHA in same session |

## Design

### Layer 1: allocations per record, a failing gate

- `go test -bench` already prints `allocs/op` and `B/op` for the engine benchmark. The benchmark's `op` is one full
  pipeline run of `records * sources` records (`bench_test.go:133-165`), so the gate converts to **allocations and bytes
  per record** by dividing by the same count the throughput metric uses.
- The comparer parses the two extra columns with the same hostile-input rules it applies to `records/s` (finite,
  bounded, allowlisted names; `bench_engine_compare.py` header, "THREAT MODEL").
- **Rule, proposed, fixed only after P1 measures the floor.** Fail when allocations per record on any shape rise by more
  than 5% over base **and** by more than three times the A/A range of that shape in the same job, or bytes per record
  rise by more than 10% under the same condition. If P1 shows the allocation A/A range is not near zero on the hosted
  runner, the thresholds move to what the data supports and DeVaris is told; the numbers above are a starting point and
  are not asserted. `MIN_DELTA` stays at 2%.
- **What "gate" means here.** `bench-engine.yml` is path-filtered and **not** in `main`'s required contexts
  (`CLAUDE.md`, Process-maturity row), and layer 1 lives in the same job. A regression turns the PR red; it does not
  stop a merge, because a path-filtered workflow cannot be required (it never reports on other PRs). Making it blocking
  in the merge sense needs the always-report/fail-closed restructure `chaos.yml` uses, which is outside this document
  and is open decision 2. The row in `CLAUDE.md` must say "fails the job, not required" until then.
- **Cannot resolve** (base without allocation columns, a floor above the threshold, a missing benchmark) fails closed in
  the scheduled layer and **reports without failing** in the PR layer, as `bench-engine` does: no comparison is not a
  regression. A crashing benchmark binary fails the job.
- **Waiver.** `CLAUDE.md` allows waiving a regression "in the PR with justification". Proposed mechanism: a
  `perf-waiver` label plus a justification in the PR description, with the label read from the event payload in the
  comment workflow, never interpolated into a shell. A label applied after the run takes effect only if the workflows
  trigger on `labeled` or the job is re-run; the proposal is a `labeled` trigger on the comment workflow that
  re-evaluates the stored result without re-running the benchmark. Solo reality: the maintainer applies it. The comment
  states "waived" and the numbers anyway.

### Layer 2: profile diffs, advisory

- After the throughput gate's rounds, a **separate** pass runs the head and base binaries once per round for three
  rounds with `-test.cpuprofile`, `-test.memprofile` and `-test.blockprofile` and a fixed `-test.cpu`. Separate, because
  profiling perturbs the run it is taken on, by 0.24% on one real arm (measured) and an unmeasured amount on the
  in-process shapes. P1 measures it; if it is under the A/A floor the profile flags can move into the throughput rounds
  and save a pass.
- Profiles are merged across rounds per arm (`go tool pprof` accepts several profiles of one binary) and rendered to
  **text** (`-top`, `-sample_index` as appropriate) **inside the unprivileged job**. Only the text is uploaded and
  parsed by the comment workflow. **A binary profile produced by PR code is never opened in a privileged context.**
- The diff is grouped **by package**, not function: inlining decisions change which function owns a sample, and a
  function-level diff turns every inlining change into a finding. Packages shown are those under
  `pkg/lifecycle`, `pkg/lifecycle-poc`, `pkg/connector`, `pkg/plugin` and the runtime's own packages
  (`runtime`, `sync`), the last two so GC and lock cost are visible.
- A package row is shown only if its share moved by at least 2 points **and** by at least twice its A/A variation across
  the base replicas. Otherwise the comment says "no resolvable movement".
- **Why advisory.** The Go CPU profiler samples at 100 Hz by default. The in-process benchmark spends about 13 s per
  round on all shapes and both engines together (`bench-engine.yml` header: about 3 x 5 x 13 s), so each
  shape-and-engine cell gets roughly 0.6 s, about 60 samples, and about 300 over five rounds. The standard deviation of
  a 10% share over 300 samples is sqrt(0.1 x 0.9 / 300), about 1.7 points (about 3.9 points for one round's 60 samples).
  A two-point shift is within that spread and cannot be called against the A/A variation. This is arithmetic from the
  default rate and the header, not a measurement; P1 counts the real samples and the number may move the layer from
  advisory to gating for shapes that run long enough.
- Block profiles use a sampling rate chosen by P1, not rate 1, and the report is **per-worker occupancy** (time a
  goroutine was blocked divided by wall time), not a share of total blocked time.

### Layer 3: reference pipelines on the dedicated host

- Pipelines: Postgres CDC to Kafka and Postgres CDC to the file sink, arch-v2, from the CDC kit. These two sit at the
  extremes in Pass O (Kafka near its ceiling, file far below), so they exercise different stages. The engine gate's 1x1
  and 2x2 shapes are added because the harness already runs them.
- Capture uses the flags that exist: the process is stopped gracefully after the 60 s window and writes its profiles.
  The profile covers startup, the discarded warmup and the window. Warmup and startup are the same on both arms, so a
  delta is unbiased; the absolute shares are not window shares, and the report says so. A windowed capture needs an HTTP
  endpoint and is the optional PR 6.
- Five rounds, merged, on the `c7i.metal-24xl` host (CPU steal 0 in the committed gate run), arms `v2@main` and
  `v2@baseline` in one session. At 100 Hz, 60 s and five rounds is 30,000 samples per arm per core-second of CPU; the
  standard deviation of a 10% share is about 0.17 points (arithmetic, assuming one sample per 10 ms of one core, which
  understates a multi-core process). A 3-point shift is resolvable by a wide margin.
- **Rule, proposed:** open a `perf-regression` issue when a package's CPU share on either pipeline grows by at least 3
  points and by more than three times the A/A variation, **or** allocated bytes per delivered record (heap profile
  `alloc_space` divided by the ground-truth record count of the same window) rise by at least 10% and by more than three
  times the A/A spread. Heap profiles are written at shutdown, so this is per-run cumulative and is normalised by the
  run's delivered records, not the window's.
- A **canary** runs weekly in the same job: a patch (`.github/perf-canary.patch`) that adds a known allocation per
  record in a test-only path is applied to a copy, and the gate **must** fail on it. If it does not, the job opens a
  `perf-harness` issue. `CLAUDE.md`: "A guard that no test needs is not a guard"; this is the test the gate needs.

### Noise control, in one list

1. Gate on deterministic quantities (allocations, bytes); advise on stochastic ones (CPU share, blocking).
2. Base and head in the same job, interleaved, rotating order; two base replicas for the A/A (the existing pattern).
3. Every threshold is relative to that job's A/A floor and the floor is printed beside the result.
4. Fixed `-test.cpu` and `GOMAXPROCS`; `GOGC` and `GOMEMLIMIT` unset, the shipped configuration (the kit already records
   `conduit_go_env`, `environment.txt`).
5. Group CPU by package to survive inlining churn.
6. Do not take a block profile at rate 1 to compute shares (the finding quoted above).
7. Enough samples or advisory: layer 3 on metal for CPU gating, layer 2 never blocks.
8. Measure profiling overhead before folding it into the throughput pass.

### Storage of profiles

- **The gate never needs a stored baseline.** Base and head are profiled in the same job or session, which is why drift
  between a stored baseline's machine and today's machine is not a problem.
- **Layer 2:** the text summary goes in the PR comment; the raw `.pb.gz` files go in the workflow artifact with a 14-day
  retention (the existing artifact keeps 3 days, `bench-engine.yml:206`), for a human who wants to open one.
- **Layer 3:** profiles and the text reports go to the results bucket from the sibling document with a 90-day lifecycle
  rule, and the summary into the issue. A profile that someone cites is committed with the results directory, the way
  committed results already are (`results-aws/<run>/` holds profile directories today).
- **Not in git:** per-PR profiles, and no baseline `.pb.gz`. The repo is already large in `benchi/` and a binary
  baseline goes stale across hardware the day it is committed. A few hundred KB per profile is a typical order for a Go
  CPU profile of a minute (UNVERIFIED for these pipelines; P4 records the real sizes).
- **Contents.** A pprof profile holds stacks, function names and sizes, not record bytes. That is a property of the
  pprof format, not of anything checked here for this binary; P3 confirms by grepping a sample profile of a run that
  carries a recognisable payload before artifacts are made public.
- Release snapshots (a tarball of the layer-3 profiles per release as a release asset) are an option for trend reading
  and are decision 5.

## Alternatives

### A. Gate CPU profile shape on the hosted runner (rejected)

Gives the "where" on every PR. Lost on samples: about 60 per cell per round (arithmetic above), a standard deviation of
about 3.9 points on a 10% share for one round (1.7 over five), and a hosted runner shared with other tenants. A blocking
gate that cannot resolve what it gates trains people to ignore it, the failure `bench_engine_compare.py` already designs
against ("a bare floor calls identical code a change often enough to train people to ignore the comment").

### B. A continuous-profiling service (Pyroscope, Parca, a hosted product) (rejected for v0.23)

A real fit for long-running production fleets, and the fleet console is a later item. Lost for this item: it needs a new
service or a third-party host to receive profiles, it needs the pprof endpoint (PR 6) first, our benchmark processes
live for minutes on ephemeral instances, and a hosted service would hold profiles of a system whose release process this
project controls tightly. The design here does not preclude it: layer 3's capture is the same pprof.

### C. Allocation gate only, no profiles (accepted as phase 1)

The minimal version: PR 2 alone. It catches the most likely regression class (a new per-record allocation) with
near-zero noise and about 2.5 agent-days. It cannot say where cost moved or see CPU, which is why layers 2 and 3 follow.
If DeVaris wants the smallest step, PRs 1, 2 and 5 are it (about 5.0 days).

### D. Commit baseline profiles and diff against them (rejected)

Cheap to read. Lost because a committed baseline carries the machine it was taken on; the project's own history is a
laptop reading of -25% and a metal reading of +97% on the same shape (`benchi/archv2-gate/results/README.md`).
Same-session base and head remove the problem and need no stored baseline.

### E. Profile-guided optimisation (Go `default.pgo`) as the mechanism (out of scope)

PGO uses a merged CPU profile to optimise the build. It is not a regression gate, it changes the binary's performance,
and it would make a CPU profile of main depend on a committed profile. The layer 3 profiles could feed it later; that is
a separate decision with its own measurement.

### F. Manual profiling per investigation (the status quo)

Produces the best analyses in the repo (the 2026-11-30 profile and block-profile passes). Lost as a gate because it runs
when someone suspects a problem, which is after the problem. It stays as the way to go deeper on a layer-3 finding.

## Failure modes

| Failure | Effect | Mitigation |
| --- | --- | --- |
| Allocation floor on a hosted runner is not near zero | False failures, or a gate too loose to matter | P1 measures 20 interleaved A/A runs and the thresholds are set from the data, with DeVaris told if they differ from the proposal |
| A legitimate change adds allocations (a correctness fix) | Blocked PR | `perf-waiver` label with a justification; the comment states the waiver and the numbers; the waiver is visible in the PR history |
| Inlining or compiler change moves samples between functions | False CPU findings | Group by package; layer 2 advisory |
| A GC change shifts cost into `runtime` | CPU share moves with no code change in the engine | `runtime` is shown as its own row so it is attributable; Go toolchain bumps are `go.mod` PRs and reviewed as such |
| PR code crafts a hostile profile or text | Comment workflow exploited | pprof runs only in the unprivileged job; the comment workflow parses text under an allowlist with size caps and posts only allowlisted names in code spans (the existing model) |
| Profile contains something sensitive | Public artifact leak | Profiles carry stacks and sizes, not record bytes; P3 checks a sample before artifacts become public; scheduled profiles go to the private bucket |
| Profiling perturbs the throughput gate | Throughput gate noise rises | Separate pass until P1 shows overhead below the floor |
| Gate passes a real regression (a missed detection) | False confidence | Canary patch must fail weekly; otherwise `perf-harness` issue |
| Gate becomes noise people skip | Erosion | Two consecutive unresolved weekly runs open an issue; the comment always prints the floor; thresholds are data-driven and revisited at each release |
| Scheduled layer depends on AWS access that is not approved | Layer 3 does not exist | Layers 1 and 2 stand alone; layer 3 is PR 4, last |
| Cost creep | Spend | One extra pass, about 0.5 metal-hour, in the sibling job; hard cap inherited from it |

None of this changes the data path; the seven data-integrity invariants are untouched. The one exposure-class item is
the optional pprof listener (PR 6), which would be Tier 1 and fail-closed on a non-loopback bind.

## Rollback

- Layer 1 and 2: set the repository variable `PROFILE_GATE_MODE=advisory` (the comparer reads it as an input, and the
  workflow passes it), or revert the PR. The throughput gate is unchanged either way.
- Layer 3: `PERF_SCHEDULE_ENABLED=false`, shared with the sibling job; profile arms are a flag on it.
- Storage: the bucket lifecycle expires profiles; nothing else depends on them.
- The optional PR 6 is a flag defaulting to off, so removing it removes nothing in use.

## Observability

- The PR comment: the allocation table (per shape, base, head, delta, floor, verdict), the advisory package table, and
  the waiver state.
- The scheduled run's `verdict.json` gains `profile` entries (package shares, allocation bytes per record, A/A
  variation, verdict); `perf-regression` and `perf-harness` issues as in the sibling document.
- A trend in the runbook (`docs/operations/perf-regression.md`): per release, alloc/record and bytes/record per shape,
  and the top packages by CPU on each reference pipeline. Within-session deltas only; absolute values are never compared
  across sessions.
- Gate health: the canary result and the count of `cannot resolve` outcomes per month.

## Test plan

- **Comparer unit tests** (extending `.github/scripts/test_bench_engine_compare.py`, run by the `comparer-selftest`
  job): a head with allocations up 6% and a zero floor fails; the same with a floor of 3% passes; output without
  allocation columns reports "cannot resolve" and does not fail in the PR layer; NaN, infinity, a huge number, a name
  outside `NAME_RE` and a truncated line are dropped; waiver label parsing from an event payload, including a hostile
  label name.
- **Profile text parser tests**: the allowlist, size caps, and a hostile package name; a golden comment for a fixture
  diff.
- **P1 characterisation**: 20 interleaved A/A runs on `ubuntu-latest`, committed as text under
  `benchi/profile-gate/noise/`, reporting allocation range, byte range, throughput range, profile overhead (with and
  without `-test.cpuprofile`), and real sample counts per cell. Thresholds are set from this and the file is the
  evidence.
- **Standing layer-1 canary**: a fixture pair of benchmark outputs (base, and head with one extra allocation per record)
  in `comparer-selftest`, run on every change to the comparer, so the failing gate has a test that needs it every time
  and not only the weekly layer-3 canary.
- **Gate mutation test**: a draft PR (never merged) that adds one allocation per record in a test-only path must fail
  layer 1; a refactor with the same allocation count must pass. Repeated weekly by the canary patch in layer 3.
- **Layer 3**: a shortened session on the AWS host with a canary applied; then three `shakedown` scheduled runs that
  gate nothing, as in the sibling document.
- **Security**: a test that the comment workflow never reads a binary file from the artifact.
- No performance number is asserted in this document; every figure above is cited from the repo or marked as arithmetic
  or UNVERIFIED.

## Effort estimate

Model: agent-days, one agent-day = 8 h. Per PR, build days (including the PR's own tests and docs) plus review. A review
round is a review-plus-fix round of **0.5 to 2 h** (point 1 h = 0.125 day). **Tier 1 PRs take 4 rounds** (point 0.5 day,
range 0.25 to 1.0) and **Tier 2 PRs take 2 rounds** (point 0.25 day, range 0.125 to 0.5). Human sign-off wait is not
counted, and neither is waiting for CI or AWS. The range column is from the review model only; build uncertainty is in
the drivers.

| # | PR | Tier | Build | Review (point) | Total (point) | Range |
| --- | --- | --- | --- | --- | --- | --- |
| P1 | Noise characterisation: 20 A/A runs, allocation and byte range, profile overhead, sample counts, committed text | 2 | 1.0 | 0.25 | 1.25 | 1.125 - 1.5 |
| P2 | Layer 1: parse allocs/B per record, gate, thresholds from P1, comparer tests, comment rows, waiver label (`.github/`, Tier 1 by path floor) | 1 | 2.0 | 0.5 | 2.5 | 2.25 - 3.0 |
| P3 | Layer 2: separate profile pass, merge, package-grouped text diff, advisory comment, untrusted-data handling (`.github/`) | 1 | 3.0 | 0.5 | 3.5 | 3.25 - 4.0 |
| P4 | Layer 3: profile arms and canary in the scheduled job, bucket lifecycle, `verdict.json` profile entries (`.github/`; needs the sibling document's A1 to A3) | 1 | 2.0 | 0.5 | 2.5 | 2.25 - 3.0 |
| P5 | Runbook, `CLAUDE.md` Process-maturity row, `CONTRIBUTING.md` section, ROADMAP tick | 2 | 1.0 | 0.25 | 1.25 | 1.125 - 1.5 |
| | **Total** | | **9.0** | **2.0** | **11.0** | **10.0 - 13.0** |
| P6 (optional) | `--dev.pprof-addr`: loopback-only listener, default off, refuses a non-loopback bind, tests, docs | 1 | 1.5 | 0.5 | 2.0 | 1.75 - 2.5 |

Arithmetic. Reviews: three Tier 1 at 4 x 0.125 = 0.5 each = 1.5; two Tier 2 at 2 x 0.125 = 0.25 each = 0.5; total 2.0.
Builds 1.0 + 2.0 + 3.0 + 2.0 + 1.0 = 9.0. Point 11.0. Low: three at 4 x 0.0625 = 0.25 each = 0.75 plus two at 2 x 0.0625
= 0.125 each = 0.25, so 1.0, giving 10.0. High: three at 4 x 0.25 = 1.0 each = 3.0 plus two at 2 x 0.25 = 0.5 each =
1.0, so 4.0, giving 13.0. The optional P6 is not in the total: build 1.5, review 4 x 0.125 = 0.5, 2.0 (range 1.75 to
2.5).

Order: P1 first (it sets the thresholds). P2 after P1. P3 beside P2 once P1 has the sample counts. P5 last. P4 needs the
sibling document's harness, bootstrap and workflow (its A1 to A3, 6.75 agent-days on its critical path), so on a single
track it is last, and it can be dropped without invalidating layers 1 and 2. Critical path P1, P2, P3, P5 is
1.25 + 2.5 + 3.5 + 1.25 = 8.5 agent-days. The smallest useful slice, an allocation gate with its
characterisation, is P1, P2 and
P5: 5.0 agent-days.

**AWS instance-hours and cost to build** (prices UNVERIFIED): P1 is GitHub-hosted runner time only (20 runs at about 6
min = 2 h of Actions minutes, free on a public repository, UNVERIFIED for this org) plus one comparison run of the same
20 A/A runs on a `c7i.4xlarge` for 0.5 h at about $0.714, about $0.4, to see whether a quiet host is meaningfully
tighter. P4 validation is two extra sessions of about 0.5 metal-hour at about $4.28, about $4.3. **About 1.5
instance-hours and $5** in total. Steady state: about 0.5 metal-hour more per weekly run, about $2.1, so about **$9 a
month**.

Uncertainty drivers: (1) P1 may show the hosted allocation floor is not near zero (for example from runtime or GC-timing
effects on `B/op`), which would make P2's threshold work larger by about a day; (2) P3's separate pass and merge
interact with the artifact security model, and the first review is likely to ask for another restriction on what the
comment prints; (3) P4 depends on AWS access and on the sibling PRs; (4) heap `alloc_space` normalisation in layer 3 has
an untested edge: a profile written at a graceful shutdown that does not complete in time would be missing, and the
harness would then report `cannot resolve` for that arm.

## Open decisions for DeVaris

1. **Scope for v0.23: layers 1 and 2 now, layer 3 when the scheduled run exists (recommended), or all three, or layer 1
   only.** Layer 1 alone is 5.0 days with its characterisation and catches the likeliest class. Recommend layers 1 and 2
   (8.5 days), with layer 3 landing behind the sibling document's PRs.
2. **Should allocation per record fail the PR job?** Yes (recommended), at thresholds set from P1's data, with the
   `perf-waiver` label. Merge-blocking additionally needs the always-report restructure and branch protection, which is
   a separate decision; recommend not before a green history. The alternative is advisory-only, which is not a gate.
3. **Is the waiver a label plus a justification (recommended) or a line in the PR body?** The label can be read from the
   event payload without trusting PR-controlled text; the body is PR-controlled. Recommend the label.
4. **pprof listener (P6): not for v0.23 (recommended), or yes.** Without it, layer 3 profiles include startup and
   warmup, which is the same on both arms and so unbiased for a delta. The listener adds an exposure surface to the
   engine, which `CLAUDE.md` treats as a Tier 1 concern, for windowed absolute shares nobody has asked for. Recommend
   defer until a continuous-profiling need exists.
5. **Per-release profile snapshots as release assets: no (recommended), or yes.** Same-session baselines make a stored
   baseline unnecessary, and a stored one goes stale. The snapshots would only serve trend reading, which the runbook
   table covers.
6. **Where the thresholds are written**: in `bench_engine_compare.py` beside the throughput threshold (recommended, one
   place), or a separate config file. Recommend one place, and one inequality.
7. **Does a hosted-runner allocation floor above 1% change the plan?** If P1 shows it, the proposal is to keep layer 1
   blocking at the data-supported threshold. If it shows the floor is above 5%, layer 1 becomes advisory and DeVaris
   decides whether to move it to the dedicated host. Please confirm that ordering before P1 runs.

## Related

- `20261203-archv2-gate-evidence-scheduled-run-and-migration-shapes.md`
- `20261203-benchi-results-vs-kafka-connect.md`
- [20261130-cdc-position-encoding-and-the-ack-path](20261130-cdc-position-encoding-and-the-ack-path.md): profiling
  overhead and the block-profile lesson
- [20261006-archv2-graduation-gate](../architecture-decision-records/20261006-archv2-graduation-gate.md)
- `.github/workflows/bench-engine.yml`, `.github/workflows/bench-engine-comment.yml`,
  `.github/scripts/bench_engine_compare.py`
- `pkg/internal/enginetest/engines/bench_test.go`, `pkg/conduit/runtime.go:1010-1050`, `benchi/METHODOLOGY.md`
- ROADMAP v0.23 "Profiling as a CI gate"
