# Processor batch API and the `stateless` declaration

> Drift status (2026-12-03): drift found — see "Drift check (2026-12-03)" at the end.

## Summary

Add an opt-in batch surface to the processor contract and a `stateless`
declaration. A processor that implements the batch surface processes many
records in one call and reports one outcome per input record, in input order. A
processor that declares `stateless` tells the engine it keeps no state between
calls, which lets the single engine run its stage concurrently. Existing
single-record processors — built-in, standalone, and WASM — run unchanged.

## Context

The single engine (#3015) can run independent pipeline stages concurrently, but
only when it knows a stage does not carry state, and it can batch only when the
processor has a batch entry point. Today the processor contract is one record
at a time (`Process(ctx, record)`), so the engine cannot batch across records
and cannot safely parallelise a stage.

Ordering invariants constrain the design: results must stay in input order
(invariant 4), and an error on one record must not hide or reorder the outcomes
of the others (invariant 3).

## Alternatives

### A. Opt-in batch method (chosen)

Add a batch method the processor _may_ implement:

```go
ProcessBatch(ctx, []Record) ([]ProcessedRecord, error)
```

The result slice is the same length as the input and maps 1:1 by index. An
`ErrorRecord` at index `i` reports the failure of input record `i`; the other
indexes are unaffected.

The engine calls `ProcessBatch` when the processor implements it, otherwise it
falls back to calling `Process` per record — so every existing processor is
unchanged.

### B. Engine-side batch wrapper

The engine already has a batch of records; wrap them and call the single-record
`Process` in a loop.

Rejected: it gives no batching benefit to the processor (a processor that wants
to amortise setup, e.g. one schema fetch per batch, still cannot), and it gives
no concurrency signal. It is the status quo dressed up as an API.

## Decision

Ship alternative A. The batch surface is an optional interface in the Go SDK and
an optional exported function in the WASM ABI. The per-record `Process` path
remains the compatibility floor.

### `stateless` declaration

A processor declares `stateless` (SDK struct tag / WASM manifest field) to
assert it keeps no state between calls. The engine may then run that stage's
instances concurrently and reorder which instance handles which record.

A `stateless` processor that does keep state is a bug the conformance kit must
catch: a kit scenario feeds the processor a sequence whose correct output
depends on per-record state and asserts the stateless contract is honoured
across interleaved calls.

A processor that does _not_ declare `stateless` is treated as stateful: the
engine runs it serially, exactly as today.

## Failure modes

- **An outcome slice of the wrong length.** The engine rejects it: the batch is
  not committed, the error is surfaced, and the records are retried under the
  existing error-recovery path (invariant 3 — nothing is dropped, nothing is
  half-applied).
- **A `stateless` processor that keeps state.** The conformance kit fails it.
  In production the engine treats the declaration as an assertion it relies on;
  a violating processor can reorder within its own stage, which is the same
  trust boundary the declaration already draws.
- **An error at one index.** The other outcomes stand; the errored record
  follows the DLQ/halt policy. No reordering (invariant 4).

## Upgrade / rollback

The batch method and `stateless` are additive. A processor built against the
new SDK that uses `ProcessBatch` requires a runtime that knows the surface; the
SDK version gate handles this (an older engine sees a processor it cannot run
and refuses it cleanly rather than mis-running it). Processors that only
implement `Process` run on any engine version.

## Related

- #3016 (the lane), #3015 (engine behaviour), #2968 (schema middleware failed-record index).
- SDK parity (#3020, #2948): the batch API is the first protocol change the
  conformance matrix tracks; Go is the first consumer, Python second.

## Drift check (2026-12-03)

Status: drift found

Checked against `ConduitIO/conduit` origin/main `160fdf6f944c82dda54e9ecebacc1ebf66aec5a6` and
`ConduitIO/conduit-processor-sdk` origin/main `5c22b13b67692011bffb78389c4a01654cb2d8a7`
(both fetched today). Code citations are at those SHAs. Re-checked against `7823a228`
(conduit origin/main after #3521 merged, 2026-12-03 22:08 UTC); the citations below that moved
are updated to it. PR and issue states come from
`gh pr view` / `gh issue view` run today; only titles and states were read, not the diffs.

### 1. The SDK half already shipped, and the engine half did not

- **What changed.** `ProcessBatch`, `BatchProcessor`, `ProcessBatchOrProcess` and
  `Specification.Stateless` landed in processor-sdk #183 (commit 46d2e0b, 2026-10-16) and
  are in v0.10.0 and v0.10.1 (`git tag --contains`). See `batch.go:36`, `processor.go:83`,
  `processor.go:117`, `proto/processor/v1/processor.proto:54` (`stateless = 7`). Conduit
  pins v0.10.1 (`go.mod:22`).
- **The engine consumes none of it.** `grep -rn "ProcessBatchOrProcess\|\.Stateless\|BatchProcessor" pkg cmd`
  returns nothing. `funnel.ProcessorTask.Do` calls `t.processor.Process(ctx, recsIn)`
  (`pkg/lifecycle-poc/funnel/processor.go:153`). No built-in implements `BatchProcessor`. #3184
  (engine wiring) is OPEN; #3016 (lane) is OPEN; #3178 (this design) is MERGED; #3020 and
  #2968 are closed.
- **Verdict: holds, with the Context amended.** The decision was implemented in the SDK as written.
  The remaining scope is the engine side only.

### 2. The Context premise is wrong: the contract is already batched

- **What changed.** The Context says the contract is "one record at a time (`Process(ctx, record)`)".
  It never was. `Processor.Process(context.Context, []opencdc.Record) []ProcessedRecord`
  (SDK `processor.go:53`), `RunnableProcessor.Process(ctx, records []opencdc.Record)`
  (`pkg/processor/runnable_processor.go:84`) and `funnel.Processor.Process`
  (`funnel/processor.go:52`) all take a slice. The wire format also carries `repeated` records
  (`proto/processor/v1/processor.proto`, `message Process.Request`). The engine already hands a
  whole batch to the processor. What is missing is the stricter 1:1 result contract, the
  whole-batch error, and the concurrency signal.
- **Impact.** Alternative B ("engine-side wrapper looping over `Process`") is a straw man as written,
  because the engine does not loop. The real status quo is `Process(batch)` with a lenient result
  contract (see item 3). The chosen design still stands on its own merits, because `Process`
  tolerates short results and has no whole-batch error.
- **Amendment.** Replace the Context paragraph with: "Today `Process` takes a slice, so a processor
  can already amortise setup per batch. It has no way to say 'this batch failed as a whole', its
  result length is not enforced (short results are retried, long results are unchecked), and the
  engine cannot tell whether a stage may run concurrently." Alternative B should be restated as
  "keep `Process` and tighten the engine's checks": it loses because it gives no opt-in for
  authors who want the strict contract and no `stateless` signal.
- **Verdict: needs amendment.**

### 3. Wrong-length handling does not match the doc, in the engine

- **What changed.** (Line numbers in this item are at `7823a228`.) The failure mode says a wrong-length slice means "the batch is not committed,
  the error is surfaced, and the records are retried". The engine's `ProcessorTask.Do` does this
  for a **short** result only: missing entries become nil and are classified as retry
  (`funnel/processor.go:173-176`, `funnel/worker.go:548-550`, with a no-progress bound).
  For a **long** result there is no length check in `Do` (`processor.go:~133-200`; `to := len(recsOut)`
  at `:187`), and `markBatchRecords` is driven by `len(recsOut)`.
  **Verified by the review of this PR (read at `7823a228`):** the unconditional path in
  `pkg/processor/runnable_processor.go:103-105` (`outRecs = p.proc.Process(ctx, records)`) has no length
  check; only the conditional path at `:134-138` rejects "more records than input". So a long result
  from a processor with no condition reaches the engine unchecked. What `Batch.SetRecords`/`Nack` then
  do with it is still UNVERIFIED (read, not run): a possible index fault or a silently mis-marked
  record, which is an invariant 3 and 6 concern.
- **Impact.** With `ProcessBatch`, the SDK guest enforces length and returns an error
  (`batch.go:44-50`, called from the guest at `run.go:224`), but a built-in or an out-of-tree Go
  caller of `ProcessBatch` is not covered. The engine must enforce it itself, fail closed.
- **Amendment.** In the engine, a `ProcessBatch` result of the wrong length, in either direction,
  or a non-nil error, is a whole-batch failure. No record is marked processed. The batch goes
  through the existing retry path with a coded error (stable code, processor id, expected and
  actual length, suggestion). Repeated batch failure is bounded by the no-progress tracker (#3521,
  merged, see item 6), but only once `pipelines.error-recovery.max-same-record-retries` is set to
  K >= 1. The default is -1 (off), so by default the batch-failure retry loop is still unbounded.
  PR 1 must therefore not rely on the tracker. A wrong-length result is deterministic (a processor
  bug, not a transient fault), so PR 1 classifies the coded length-violation error as engine-fatal and
  degrades at the first occurrence via the closed engine-fatal list (#3486, `funnel/processor.go:141`
  uses the same pattern for `CodeProcessorPanic`). A non-nil `ProcessBatch` error is the
  processor's own whole-batch failure and may be transient: it takes the retry path, covered by the
  tracker only when K is set. Leaving that path unbounded by default is a fail-open default; whether
  PR 1 accepts it, or ships its own bound on this error, is a decision for DeVaris, not something this
  doc settles. Records are never silently dropped and never DLQ'd for a
  batch-level fault the records did not cause. The same length check applies to plain `Process`
  results as a hardening change (long results fail closed), which is a behaviour change for
  existing processors and needs a release note.
- **Verdict: needs amendment.** The doc's failure-mode text is right in intent and wrong about
  what the engine does today.

### 4. The doc leaves the whole-batch error semantics and the `stateless` runtime undefined

- **Whole-batch error.** The interface returns `([]ProcessedRecord, error)`, but the doc only
  covers the wrong-length case and per-index `ErrorRecord`. Amendment: see item 3. This must
  also say what happens to a `MultiRecord`/`FilterRecord` mix at index i (1:1 by index holds for
  input records, not output records; `MultiRecord` expands one input into many outputs).
- **Concurrency.** "Run that stage's instances concurrently and reorder which instance handles
  which record" is the part that touches ack order, position monotonicity (invariant 2) and
  per-partition ordering (invariant 4). The doc has no design for it: how many instances,
  who reassembles output in input order, how acks stay in order when batch N+1 finishes before
  batch N, what a stage failure in one instance does to the others, and how `Close`/teardown
  works across instances (#3483). Today the worker runs processor tasks in sequence
  (`funnel/worker.go`; `ProcessorTask` is built once per stage by `buildProcessorTasks`,
  `pkg/lifecycle-poc/service.go:1744`). Invariant 4 also says changes that could reorder within a
  partition key need a design doc and explicit sign-off. This section of the doc does not meet
  that bar. **Verdict: must be redesigned for the `stateless` concurrency half** (a new design doc
  or an amendment doc with the failure-mode table, before any code). The batch-surface half does
  not need redesign.
- **Out-of-order caveat.** The doc says a `stateless` stage may "reorder which instance handles
  which record". It must say the output order is still the input order, per partition. If it
  means output may be reordered, that is an invariant 4 violation and must not ship.

### 5. WASM and protocol: the doc describes an ABI surface that was not built

- **What changed.** The Decision says "an optional exported function in the WASM ABI". The SDK
  did not add one. The wire stays `Process` with a repeated record list; batching is a guest-side
  choice made inside the SDK run loop via `ProcessBatchOrProcess` (SDK `run.go:224`).
  `stateless` is carried in the existing `Specify` response (field 7).
- **Impact.** This is better than the doc: no new ABI, no ABI version bump, standalone
  processors need no host change to benefit from batching. The host in
  `pkg/plugin/processor/standalone/processor.go` only needs to read `Specify.Stateless`; it does
  not read it today (no `Stateless` reference in `pkg/plugin/processor/standalone/`, `pkg/processor/`).
  The "SDK version gate" in Upgrade / rollback is also not how it works: an old engine ignores
  an unknown `Specify` field and an old host runs `Process` as before, so old engines run a
  batch-capable guest unchanged and treat it as stateful (serial). That is the safe default.
- **Amendment.** Replace "optional exported function in the WASM ABI" with "no new export; the
  guest SDK dispatches to `ProcessBatch` inside its `Process` command handler". Replace the SDK
  version gate sentence with the behaviour above.
- **Verdict: needs amendment, simpler than written.**
- **Protocol v2 deprecation (#3505, merged).** It concerns the standalone **connector**
  protocol negotiation, not the processor protocol (`processor/v1` in processor-sdk). The batch
  API does not touch `conduit-connector-protocol`. Holds. Read at title level only.

### 6. Other changes checked

| Change | Effect on this doc | Verdict |
| --- | --- | --- |
| Arch-v2 shared DLQ (#3508, merged) | Per-index `ErrorRecord` still goes to the pipeline DLQ via `Nack`. A concurrent stateless stage must nack in input order against the shared DLQ. Diff not read. | holds; interaction UNVERIFIED |
| Durable state commits, commons v0.14.0 (#3485) | State is source/connector-side; processors are stateless by contract (`standalone/processor.go:405`). No effect. | holds |
| Source ack byte cap (#3471) | A larger processor batch does not change the source backlog bound. Concurrent batches in flight add to unacked bytes; the stage concurrency design must count them under the cap. | holds, add to concurrency design |
| Bounded processor teardown (#3483) | `ProcessorTask.Close` is bounded and marks the processor abandoned (`funnel/processor.go:98-105`, guards `funnel-processor-teardown-bounded`). Multiple instances multiply this. | holds, add to concurrency design |
| Engine-fatal closed list (#3486, merged) | A new coded error for batch contract violations must be classified fatal or recoverable explicitly. | needs amendment (item 3) |
| `processor.timeout` (#3487, OPEN) | Not merged. A large `ProcessBatch` under a per-call WASM timeout needs a size/timeout story. | UNVERIFIED, depends on #3487 |
| Recovery bound (#3521 MERGED, `7823a228`; #2997 is an issue) | Always-on per-source tracker, `pkg/lifecycle/recoverytrack/tracker.go`, shared by both engines. Key `pipelines.error-recovery.max-same-record-retries` (`pkg/conduit/config.go:387-392`), default -1 = off (to become 10 in a future release, two minor versions after introduction at the earliest); 0 and < -1 refused at startup (`config.go:799-800`). With K >= 1 the (K+1)-th counted recovery degrades the pipeline with `pipeline.record_recovery_exhausted`, without acking or dropping. At -1 behaviour is unchanged except reporting (Recovering status, metric `conduit_pipeline_recoveries_total`, cause `nack_no_progress\|nack\|other`). It is the backstop for repeated batch failure only once K is set; by default the batch failure loop stays unbounded (item 3). | holds, with the default-off caveat; read, not run |
| `debezium.encode` (#3183), kcmigrate `--accept-gaps` (#3506) | No overlap. | holds |
| Classic engine: announce v0.23, flip v0.24, delete v1 v0.25 (`ROADMAP.md:472-477`) | Only arch-v2 (`pkg/lifecycle-poc`) needs the work. Do not touch `pkg/lifecycle/stream`. | holds; scope narrowed |
| Superseded ADRs, renamed packages | The processor path moved: `pkg/lifecycle-poc/funnel` is the engine. No ADR supersedes this one found. | holds |

### Overall verdict

The batch surface is **done in the SDK** and **amend** applies to the doc (Context premise,
wrong-length behaviour, WASM ABI description, upgrade gate). The `stateless` concurrency half
**must be redesigned** with a real design doc before engine work: the current text does not meet
the Tier 1 design bar (no ack-order, position, teardown or failure-mode analysis for concurrent
instances). Nothing in the doc is invalidated by classic-engine deprecation or the protocol v2
deprecation.

UNVERIFIED items:
- Behaviour of `Batch.SetRecords`/`Nack` on a `Process` result longer than the input (read, not run).
  The absence of a length check on the unconditional path is verified (item 3).
- Interaction with the shared DLQ (#3508) and engine-fatal list (#3486) beyond titles and the
  `funnel/processor.go` guards I read.
- #3487 is unmerged; its final shape is unknown. #3521 merged; read at `7823a228`, not run.
- What the tracker does when the failing record is a batch that `ProcessBatch` rejects as a whole
  (the tracker keys on source position; not read for the multi-record case).
- Whether any out-of-tree processor relies on short-result retry.
- No external system is involved; no server command was needed or run.

## Effort estimate (2026-12-03)

Model: X days of build per PR plus 0.5 day per review round; 2-4 rounds for Tier 1, 1-2 for Tier 2/3.
The point estimate uses 3 rounds for Tier 1 and 1 round for Tier 2/3; the range uses 2 and 4 (Tier 1)
and 1 and 2 (Tier 2/3). Human sign-off wait is not counted. Build days include the PR's own tests,
chaos cases, guard marks and docs; each gate item is counted once, in the PR that owns it.

| PR | Scope | Tier | Build days | Rounds (low/point/high) | Review days (point) | Total point | Range |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 0 | Amend this doc (items 2-5) and write the concurrency design doc: failure modes, ack order, teardown, alternatives (2+) | 1 (design) | 0.75 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 0.75 + 1.5 = 2.25 | 1.75 - 2.75 |
| 1 | Engine consumes `BatchProcessor` via `ProcessBatchOrProcess`; strict length and whole-batch error, coded errors, fail closed (length violation engine-fatal); tighten `Process` long-result check; property test, SIGKILL mid-batch chaos case, guard marks, release note | 1 | 1.0 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 1.0 + 1.5 = 2.5 | 2.0 - 3.0 |
| 2 | Stateless stage concurrency in the arch-v2 worker: ordered reassembly, in-order acks (invariant 4), teardown across instances, byte-cap accounting; chaos with instances in flight, order properties, arch doc | 1 | 2.75 | 2 / 3 / 4 | 3 x 0.5 = 1.5 | 2.75 + 1.5 = 4.25 | 3.75 - 4.75 |
| 3 | Host reads `Specify.Stateless`; surface in processor info and `--json`; docs, llms.txt | 2 | 0.3 | 1 / 1 / 2 | 1 x 0.5 = 0.5 | 0.3 + 0.5 = 0.8 | 0.8 - 1.3 |
| 4 | Conformance scenario for a stateless processor that keeps state | 2 | 0.3 | 1 / 1 / 2 | 1 x 0.5 = 0.5 | 0.3 + 0.5 = 0.8 | 0.8 - 1.3 |
| 5 | Audit built-ins: declare `stateless`, implement `ProcessBatch` where it pays (cohere embed first), benchi evidence | 2 | 0.75 | 1 / 1 / 2 | 1 x 0.5 = 0.5 | 0.75 + 0.5 = 1.25 | 1.25 - 1.75 |
| | | | **5.85** | | **6.0** | **11.85** | **10.35 - 14.85** |

Arithmetic: point 2.25 + 2.5 + 4.25 + 0.8 + 0.8 + 1.25 = 11.85. Low 1.75 + 2.0 + 3.75 + 0.8 + 0.8 +
1.25 = 10.35. High 2.75 + 3.0 + 4.75 + 1.3 + 1.3 + 1.75 = 14.85. Batch-only scope (PR 1, 3, 4, 5, plus
about 0.75 for the amendment half of PR 0: 0.25 build + one 0.5 round): 2.5 + 0.8 + 0.8 + 1.25 + 0.75 =
6.1 agent-days. Build days are small because observed throughput is high (#3471 Tier 1 open-to-merge
18 h; #3521 3 h; #3183 +2.9k lines 6 h).

### Reconciliation with the review figure

The reviewer's all-in figure is 6 agent-days (batch-only 2.5), built from: concurrency design 0.75,
engine `ProcessBatchOrProcess` plus strict length check 1, stateless concurrency 2.5-3, host/API
0.3, conformance 0.3, built-in audit plus benchi 0.75. My figure is 11.85 (range 10.35 - 14.85;
batch-only 6.1).

- **Build days are the same.** My build column sums to 5.85 (0.75 + 1.0 + 2.75 + 0.3 + 0.3 + 0.75),
  the reviewer's 6 within rounding; stateless concurrency at 2.75 is inside their 2.5-3.
- **The whole difference is review rounds.** The 0.5 day per round model adds 6.0 days (3 + 3 + 3
  rounds for the three Tier 1 PRs, 1 each for the three Tier 2 PRs, at 0.5). The reviewer's figures did
  not include them. I do not disagree with any line item on substance.
- **Batch-only:** the reviewer's 2.5 is build for PR 1, 3, 4, 5 (2.35). Mine adds 3.0 of review rounds
  for those PRs and 0.75 for amending this doc, giving 6.1.

Uncertainty drivers:
- **Concurrency design (PR 2) dominates.** How instances are scheduled and how acks and positions stay
  monotonic when batches finish out of order is not settled. It may need a decision from DeVaris, and a
  4-round Tier 1 review could become 5-6 (+0.5 to +1.0 each).
- **#3487 (processor.timeout) is still open.** A per-call timeout against a large `ProcessBatch` changes
  PR 1 failure handling and batch sizing. #3521 merged, but its bound is off by default, so PR 1 must
  bound the length-violation failure itself (engine-fatal) and DeVaris must decide about the
  processor-error retry path (item 3); that decision could add a bounded-retry change to PR 1.
- **Whether Python SDK parity (#3020 closed) needs a follow-up PR.** Not counted; the Python SDK is
  outside the checked repos.
- **Benchmark benefit is unmeasured.** No benchi evidence that `stateless` concurrency or batching helps
  a real processor; PR 5 and the case for PR 2 depend on it (performance claims need benchi).
- **Scope the doc leaves undefined:** whole-batch error semantics, `MultiRecord` interaction with 1:1
  indexing, instance count and configuration, and the exact meaning of "reorder" for output. These are
  resolved in PR 0 and each could add review rounds.
