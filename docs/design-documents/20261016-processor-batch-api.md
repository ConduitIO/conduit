# Processor batch API and the `stateless` declaration

> Drift status (2026-12): items 1, 2, 3 and 5 of the drift check at the end are
> resolved by this revision and its implementation (#3184). Item 4, the
> concurrency half of `stateless`, is not resolved and is not part of this
> change: it needs its own design before any engine work (see "`stateless`").
> The engine does not read the declaration in this change either: reading it
> (`RunnableProcessor.Stateless()`, the host side of `Specify.Response.stateless`)
> arrives with the concurrency design.

Revised 2026-12 for the wiring PR (#3184). The original text (#3178) was written
against the v0.21 plan; this revision states what the engine on `main` does and
what the wiring changes. Design docs are not immutable (ADRs are), and this one
is revised in place so the decision and its implementation cannot drift apart.
The drift check and effort estimate of 2026-12-03 are kept below, unedited.

## Summary

Add an opt-in batch surface to the processor contract and a `stateless`
declaration. A processor that implements the batch surface processes many
records in one call and reports one outcome per input record, in input order. A
processor that declares `stateless` tells the engine it keeps no state between
calls, which is the precondition for running its stage concurrently later.
Existing single-record processors, built-in, standalone and WASM, run unchanged.

The SDK half shipped in `conduit-processor-sdk` v0.10.1 (`sdk.BatchProcessor`,
`sdk.ErrNotBatchProcessor`, `Specification.Stateless`). The engine requires
`conduit-processor-sdk` v0.10.2 or later, which makes the schema-decode
middleware answer an undecodable record with an error in its own slot of
`ProcessBatch` instead of failing the batch. This document covers the
engine half: dispatch, the result contract the engine enforces, what happens to
a batch that breaks it, and what `stateless` means for this change (nothing).

Tier 1: it changes how a processor's results map to acks and nacks.

## Context

State of the engine on `main` (checked 2026-12):

- Both engines call a processor through one function,
  `processor.RunnableProcessor.Process` (`pkg/processor/runnable_processor.go`).
  It deep-copies the input (#3190), evaluates the optional condition, invokes the
  plugin and returns one `sdk.ProcessedRecord` per input record.
- Classic engine (`pkg/lifecycle/stream.ProcessorNode`) is the default in v0.23;
  arch-v2 becomes the default in v0.24 (`conduit.classic_engine_deprecated`). The
  classic node always passes a slice of exactly one record. Arch-v2
  (`pkg/lifecycle-poc/funnel.ProcessorTask`) passes the active records of a
  batch, which is where batching a processor call pays off.
- `sdk.Processor.Process` has been batch-shaped since SDK v0.x
  (`Process(ctx, []Record) []ProcessedRecord`), so "per-record fallback" in the
  v0.21 text is stale: the fallback is the existing `Process` call on the same
  slice. What the batch surface adds is a stricter result contract and an error
  return (below), not a first batch call.
- A processor reports an outcome by index, with one of `SingleRecord` (continues),
  `FilterRecord` (an explicit drop, acked upstream without delivery),
  `ErrorRecord` (nacked, the DLQ policy decides) or `MultiRecord` (fan-out,
  arch-v2 only; classic stops with `pipeline.fanout_requires_arch_v2`).
- Result length was not enforced. Classic treats a length mismatch as a fatal
  error. Arch-v2 treats a short result as "retry the records past it"
  (`ProcessorTask.Do`, relied on by the SDK schema-decode middleware and by the
  WASM host, which returns one `ErrorRecord` when a whole guest call fails). A
  result longer than the input is not handled at all: verified on `main` with a
  processor that returns two extra entries, `ProcessorTask.Do` panics with
  `index out of range` after `markBatchRecords` runs past the batch, outside the
  panic recovery, so the process ends. Real processors reach `Do` only through
  `RunnableProcessor`, whose unconditional path had no length check either (the
  conditional path did, and answered with one error record for N inputs).
- A standalone (WASM) guest already runs `sdk.ProcessBatchOrProcess` inside the
  guest (`sdk.Run`), so a guest built on SDK v0.10.1 that implements
  `ProcessBatch` is batched with no host change: the host sends the whole batch
  through the existing `Process` command. The host's `wasmProcessor` does not
  implement `sdk.BatchProcessor`.
- Built-in processors are wrapped, outermost first, by the engine's
  `processorWithID` and the SDK's schema decode and encode middleware. Those
  wrappers implement `ProcessBatch` themselves and answer
  `sdk.ErrNotBatchProcessor` when the wrapped processor has no batch surface.
- Nothing in `pkg/` implements `sdk.BatchProcessor` today.

## Constraints

- Invariant 1: a record is never acked upstream before it is durably handled
  downstream. A processor outcome never acks; it only decides which records
  continue.
- Invariant 3: at-least-once is the floor. A batch outcome that cannot be mapped
  one to one onto the input records must not drop, duplicate or half-apply any
  record, including on the error, panic and shutdown paths.
- Invariant 4: ordering is per source partition. Batching must not reorder records
  of one partition, inside the batch or across batches.
- Existing processors must keep their exact behavior (N+1 compatibility).
- No change to the connector protocol and no new WASM ABI function.
- No engine feature that exists only for a processor that does not exist yet
  (no speculative generality).

## Alternatives

### A. Opt-in batch method (chosen)

```go
ProcessBatch(ctx, []Record) ([]ProcessedRecord, error)
```

The result has the same length as the input and maps one to one by index. An
`ErrorRecord` at index `i` is the failure of input record `i`; other indexes are
unaffected. A non-nil error is a failure of the whole batch.

### B. Engine-side batch wrapper

Wrap the batch the engine holds and call the single-record method in a loop.
Rejected: it gives the processor no way to amortise work (one schema fetch or one
HTTP call per batch) and no concurrency signal. It is the status quo with a new
name.

### C. Return a parallel `[]error` next to the records

`ProcessBatch(ctx, in) (out []Record, errs []error)`. Rejected: it cannot
express a filter or a fan-out without a second convention, and two slices can
disagree with each other as well as with the input. `ProcessedRecord` already
carries the three outcomes in one slice, so one length check is enough.

### D. On a whole-batch error, retry the batch through `Process` record by record

Isolates a poison record without nacking its neighbours. Rejected: the processor
is called twice for the same records, so a processor with side effects (an HTTP
call, a lookup that bills) repeats them, and a deterministic bug would hide
behind the retry. A whole-batch error is reported as what it is: every record of
the batch is nacked with it.

## Decision

Ship alternative A. The per-record `Process` path remains the compatibility
floor.

### Which engines

Both engines, through `RunnableProcessor`. The wiring is one dispatch point that
both already call, so there is no engine-specific code. The classic engine
passes a batch of one and gains no throughput; the contract checks apply to it
unchanged. The batching benefit is an arch-v2 feature and is measured on arch-v2
only (`make bench-engine`).

### Dispatch and fallback

`RunnableProcessor` calls `ProcessBatch` when the processor implements
`sdk.BatchProcessor`, otherwise `Process`. A processor, or a wrapper, that
returns `sdk.ErrNotBatchProcessor` falls back to `Process` on the same slice.

A wrapper must not claim a batch surface the processor underneath lacks. For
built-ins the registry checks the processor before the SDK middleware is applied
and builds the engine's outer wrapper with `ProcessBatch` only when the processor
implements it. Otherwise every built-in would take the batch path, find the
innermost processor has none, and fall back after the schema-decode middleware
already decoded the records in place.

A condition (`p.cond`) selects the records that reach the processor. The selected
records are one batch for `ProcessBatch`; unselected records pass through in
their original position, as today.

### Result contract

For a batch processor the result must have exactly `len(input)` entries. Each
entry is one of the four outcome types, so the record count invariant is:

> every input record leaves the processor stage as exactly one of: continues
> (`SingleRecord`, or `MultiRecord` with one or more records), filtered
> (`FilterRecord`, or an empty `MultiRecord`), or nacked (`ErrorRecord`).

A record leaves the pipeline only through an explicit filter. No other path drops
a record.

A result whose length differs from the input breaks the contract. It is a
processor bug, deterministic for the same input, and the processor's state is
unknown. The engine:

1. returns one `ErrorRecord` per input record, each carrying the coded error
   `processor.batch_contract_violation` (gRPC `Internal`). It carries the
   processor ID, the input and result counts and a suggestion; nothing from the
   processor's partial result is used, so nothing is half-applied or duplicated.
   With a condition, the passthrough records are rejected too: the call is one
   unit;
2. treats the code as `panicguard.Unusable`: both engines nack the batch and then
   stop calling the processor, exactly as for `processor.panic` and
   `processor.timeout`;
3. lists the code in `pkg/lifecycle/enginefatal` (argument written there), so the
   default DLQ (threshold 0) degrades the pipeline once instead of looping it in
   `Recovering` on a batch that fails the same way on every replay. With a DLQ
   that accepts the nack, the records are routed to it by the configured policy,
   as for a panic; they are not dropped.

A result longer than the input is rejected the same way for every processor,
batch or not: no processor legitimately returns more entries than records
(fan-out is one `MultiRecord` entry), and arch-v2 has no safe reading of the
surplus. This is a behavior change for processors without the batch surface, and
it replaces a process crash on arch-v2 and an uncoded fatal error on classic.
A result shorter than the input from a processor without the batch surface keeps
today's behavior (classic: fatal; arch-v2: the missing records are retried),
because the SDK middleware and the standalone host rely on it. Under a condition
such a short result no longer indexes out of range while the answers are merged
back (the old merge carried a TODO for it): each answer is placed at the index
of the record it answers and an unanswered record is a nil entry, which arch-v2
retries.

### Error semantics

- An `ErrorRecord` at index `i` of a valid result nacks input record `i` only.
  The other outcomes stand. Whether that nack goes to the DLQ or halts is the
  existing DLQ policy; nothing about it is specific to batches.
- A non-nil error from `ProcessBatch` is a failure of the whole batch, and says
  nothing about any record in it. The engine does not nack the records toward the
  DLQ for it. `RunnableProcessor` answers every record with an error record
  carrying `processor.batch_failed` (gRPC `Unavailable`, the cause wrapped). On
  arch-v2 `ProcessorTask.Do` recognises it (`panicguard.BatchFailure`) and returns
  the error: the batch is neither acked nor nacked, so the source replays it under
  the pipeline's error recovery, whose no-progress bound
  (`pipelines.error-recovery.max-same-record-retries`) applies: the worker names
  the source and the first position of the batch on the error, as it does for a
  nack the DLQ refused, so the recovery tracker counts a replay in which nothing
  was acked (without the origin the run would be an `other` recovery, which is
  never counted). The error is not fatal by itself, because the processor's own failure may be
  transient, and the processor is not marked unusable. On classic the batch is the
  record, and the error record is a nack of that record like any other processor
  error.
  The replay is bounded, always. A deterministic whole-batch failure is replayed
  at most `recoverytrack.BatchReplayLimit` (3) times; the next recovery degrades
  the pipeline with the fatal, coded `processor.batch_replay_exhausted`, which
  names the processor and the last error. The bound applies with
  `pipelines.error-recovery.max-same-record-retries` off (`-1`); a configured value
  of 1 or more replaces 3, lower or higher, and no value makes it unbounded.
  Nothing is acked or dropped, so the batch is read again when the pipeline is
  started. A replay in which any record was acked starts the count over, as for
  every counted recovery (DeVaris, 2026-12-07).
- The SDK's schema-decode middleware answers a record it cannot decode with an
  error record in that record's own slot (`conduit-processor-sdk` v0.10.2), so a
  poison record goes to the DLQ like any per-record error and the rest of the batch
  proceeds. With v0.10.1 it failed the whole batch from `ProcessBatch`, so one
  undecodable record replayed (and now, after three replays, stopped) the pipeline;
  that is why this change requires v0.10.2.

### Ordering

Results map to inputs by index, so a batch cannot reorder records. A fan-out
(`MultiRecord`) expands in place: its records keep the position of the input that
produced them. The stage runs serially per worker on both engines, so batches of
one partition reach the processor in source order, and a partition's records are
never split across concurrent calls. `stateless` does not change this.

### `stateless`

A processor can declare `stateless` in its specification to assert that it keeps
no state between calls (SDK v0.10.1, `Specify.Response.stateless`, proto field 7).
**This change does nothing with it.** The engine does not read the declaration,
the WASM host does not carry it, and `RunnableProcessor` has no `Stateless()`
accessor: with no caller, reading it would be an interface without a use. It
arrives with the concurrency design (drift item 4): running a stage's instances
concurrently touches ack order, position monotonicity (invariant 2) and
per-partition ordering (invariant 4), and needs a design with the failure-mode
analysis, instance scheduling, ordered reassembly, ack order when batch N+1
finishes before batch N, teardown across instances (#3483) and byte-cap accounting
(#3471) before any engine code. Whatever it decides, the output order of a stage
must remain the input order per partition: "reorder which instance handles which
record" means scheduling, never output order. Every stage runs serially.

A processor that declares `stateless` and keeps state is a bug the SDK
conformance kit (`stateless_conformance_test.go`) catches.

## Failure modes

| Failure | What happens | Why nothing is lost |
| --- | --- | --- |
| `ProcessBatch` returns fewer or more results than inputs | Whole batch nacked with `processor.batch_contract_violation`; processor marked unusable; pipeline degrades on the next batch (default DLQ: at once) | No result of the bad slice is used; every input record is nacked or left unacked |
| `ProcessBatch` returns a nil slice with a nil error for a non-empty batch | Same: length 0 differs from the input | Same |
| A plain `Process` returns more entries than records | Same rejection (arch-v2 used to panic out of range) | Same |
| Under a condition, any of the above | The whole input is rejected, passthrough records included | The call is one unit |
| `ProcessBatch` returns an error | Every record answered with `processor.batch_failed`; arch-v2 returns the error from `Do`, the batch is replayed at most 3 times (or the configured bound), then the pipeline degrades with `processor.batch_replay_exhausted`; classic nacks the one record | No record continues, is acked or is nacked toward the DLQ |
| `ErrorRecord` at one index | That record nacked, the rest continue | Per-record nack; index mapping is the length check's job |
| Index mismatch (an outcome at the wrong index with a correct length) | Not detectable by the engine: the result is positional. The SDK conformance kit and the property tests cover the SDK and built-ins | Out of the engine's reach; stated as a trust boundary, not a guard |
| Panic inside `ProcessBatch` | Recovered by `panicguard.Call` at the node, whole call nacked with `processor.panic`, processor unusable | Existing guard, covered by a batch-processor test |
| Context cancelled mid-batch | The processor's context error is a whole-batch failure: none continues, the batch is replayed | Invariants 1 and 7: nothing is acked by the processor stage |
| Shutdown (SIGTERM) mid-batch | Arch-v2 holds the worker's stop lock while a batch is processed, so the batch completes and is delivered or nacked before teardown | Existing drain; unchanged |
| `kill -9` mid-batch | Nothing acked for the batch; the source replays it | At-least-once; covered by `TestSIGKILL_BatchProcessor_CrashMidBatch` in `tests/chaos` |
| `ProcessBatch` called twice for the same records (replay) | Allowed by the contract: `ProcessBatch` must be idempotent | Same rule as `Process` |
| Wrapper claims batch surface the processor lacks | Answers `sdk.ErrNotBatchProcessor`, the engine falls back to `Process` | Registry builds the batch-capable wrapper only for processors that have it |
| A `stateless` processor that keeps state | Conformance kit failure; no runtime effect | The declaration is not read |

## Upgrade and rollback

The batch method is additive. A processor built on SDK v0.10.1 or later
that implements `ProcessBatch` runs on an engine that does not know the surface
through its `Process` method (the SDK requires both), so an older engine runs it
as before. A processor that implements only `Process` runs on any engine.

Rollback is a revert of the wiring PR: no state, position or configuration format
changes, so there is nothing to migrate. The only new public surface is the error
code `processor.batch_contract_violation`, which exists only on a path that
previously either crashed the pipeline (classic) or was not handled (arch-v2,
longer result).

Behavior that changes for existing processors: a result longer than its input is
now rejected with a coded error and degrades the pipeline, on both engines. On
classic that was already a fatal error without a code; on arch-v2 it was
unhandled. No built-in or standalone processor in this repository returns one.

## Observability

- `processor.batch_contract_violation` appears on the nacked records, in the DLQ
  record's nack metadata, in the pipeline error and in the logs.
  `processor.batch_failed` appears in the pipeline's `Recovering` error and the
  logs; `processor.batch_replay_exhausted` in the `Degraded` error. Runbook: `docs/operations/processor-batch-contract.md`.
- A rise in processor-error nacks or DLQ depth for one pipeline after a processor
  upgrade is the first signal. The pipeline status `Degraded` with the code is the
  hard one.
- No new metric. The `Recovering` status and `conduit_pipeline_recoveries_total`
  (#3521) show a replaying batch; the processor stage's existing timer and record
  counters count batch calls and records.

## Resolution of the drift check (2026-12)

| Item | Resolved by |
| --- | --- |
| 1. SDK shipped, engine did not consume it | #3184: `RunnableProcessor` dispatches to `sdk.BatchProcessor`; the registry gives a built-in the batch surface only when the processor has it |
| 2. Context premise wrong, contract already batched | Context and Alternatives above restate the status quo and what the surface adds |
| 3. Wrong-length handling | "Result contract" and "Error semantics": coded, engine-fatal violation; whole-batch failure replays; long `Process` results rejected; verified crash on `main` fixed |
| 4. Whole-batch error and `stateless` runtime undefined | Whole-batch error: defined above, with a bounded replay. `stateless` concurrency, and reading the declaration at all: **not resolved**, deliberately out of scope |
| 5. WASM ABI described but not built | "Which engines" and Context: no new export, the guest SDK dispatches inside its `Process` command; the old-engine behavior is "ignored field, serial" |

## Related

- #3016 (the lane), #3015 (the single engine that will consume `stateless`),
  #2968 (schema middleware failed-record index).
- `20261202-processor-panic-recovery.md` and `20261202-wasm-process-timeout.md`:
  the `panicguard.Unusable` path this change reuses.
- `20261015-processor-input-isolation-for-dlq.md`: why the engine hands the
  processor a copy.
- SDK parity (#3020, #2948): the batch API is the first protocol change the
  conformance matrix tracks; Go is the first consumer, Python second.

## Drift check (2026-12-03)

Status: drift found

Checked against `ConduitIO/conduit` origin/main `160fdf6f944c82dda54e9ecebacc1ebf66aec5a6` and
`ConduitIO/conduit-processor-sdk` origin/main `5c22b13b67692011bffb78389c4a01654cb2d8a7`
(both fetched today). Code citations are at those SHAs. Re-checked against `7823a228`
(`conduit` origin/main after #3521 merged, 2026-12-03 22:08 UTC); the citations below that moved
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

- **What changed.** (Line numbers in this item are at `7823a228`.) The failure mode says a wrong-length slice means "the
  batch is not committed, the error is surfaced, and the records are retried". The engine's `ProcessorTask.Do` does this
  for a **short** result only: missing entries become nil and are classified as retry (`funnel/processor.go:173-176`,
  `funnel/worker.go:548-550`, with a no-progress bound). For a **long** result there is no length check in `Do`
  (`processor.go:~133-200`; `to := len(recsOut)` at `:187`), and `markBatchRecords` is driven by `len(recsOut)`.
  **Verified by the review of this PR (read at `7823a228`):** the unconditional path in
  `pkg/processor/runnable_processor.go:103-105` (`outRecs = p.proc.Process(ctx, records)`) has no length check; only the
  conditional path at `:134-138` rejects "more records than input". So a long result from a processor with no condition
  reaches the engine unchecked. What `Batch.SetRecords`/`Nack` then do with it is still UNVERIFIED (read, not run): a
  possible index fault or a silently mis-marked record, which is an invariant 3 and 6 concern.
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

Model: build days per PR plus review rounds at 0.25 day per round (a review-plus-fix round measured
0.5 to 2 h of agent time on 2026-12-03; #3521 took 5 verdicts in about 2.7 h). Tier 1 PRs: 4 rounds
(point), range 2 to 4. Tier 2/3 PRs: 1 round (point), range 1 to 2. Human sign-off wait is not counted.
Build days include the PR's own tests, chaos cases, guard marks and docs; each gate item is counted once,
in the PR that owns it.

| PR | Scope | Tier | Build days | Rounds (low/point/high) | Review days (point) | Total point | Range |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 0 | Amend this doc (items 2-5) and write the concurrency design doc: failure modes, ack order, teardown, alternatives (2+) | 1 (design) | 0.75 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 0.75 + 1.0 = 1.75 | 1.25 - 1.75 |
| 1 | Engine consumes `BatchProcessor` via `ProcessBatchOrProcess`; strict length and whole-batch error, coded errors, fail closed (length violation engine-fatal); tighten `Process` long-result check; property test, SIGKILL mid-batch chaos case, guard marks, release note | 1 | 1.0 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 1.0 + 1.0 = 2.0 | 1.5 - 2.0 |
| 2 | Stateless stage concurrency in the arch-v2 worker: ordered reassembly, in-order acks (invariant 4), teardown across instances, byte-cap accounting; chaos with instances in flight, order properties, arch doc | 1 | 2.75 | 2 / 4 / 4 | 4 x 0.25 = 1.0 | 2.75 + 1.0 = 3.75 | 3.25 - 3.75 |
| 3 | Host reads `Specify.Stateless`; surface in processor info and `--json`; docs, llms.txt | 2 | 0.3 | 1 / 1 / 2 | 1 x 0.25 = 0.25 | 0.3 + 0.25 = 0.55 | 0.55 - 0.8 |
| 4 | Conformance scenario for a stateless processor that keeps state | 2 | 0.3 | 1 / 1 / 2 | 1 x 0.25 = 0.25 | 0.3 + 0.25 = 0.55 | 0.55 - 0.8 |
| 5 | Audit built-ins: declare `stateless`, implement `ProcessBatch` where it pays (cohere embed first), benchi evidence | 2 | 0.75 | 1 / 1 / 2 | 1 x 0.25 = 0.25 | 0.75 + 0.25 = 1.0 | 1.0 - 1.25 |
| | | | **5.85** | | **3.75** | **9.6** | **8.1 - 10.35** |

Arithmetic: review days 3 Tier 1 x 4 rounds x 0.25 = 3.0, plus 3 Tier 2 x 1 round x 0.25 = 0.75, total
3.75. Point 5.85 + 3.75 = 9.6 (1.75 + 2.0 + 3.75 + 0.55 + 0.55 + 1.0). Low: Tier 1 at 2 rounds (0.5 each)
and Tier 2 at 1 round gives 1.25 + 1.5 + 3.25 + 0.55 + 0.55 + 1.0 = 8.1. High: Tier 1 at 4 rounds and
Tier 2 at 2 rounds (0.5 each) gives 1.75 + 2.0 + 3.75 + 0.8 + 0.8 + 1.25 = 10.35. Batch-only scope (PR 1,
3, 4, 5, plus about 0.5 for the amendment half of PR 0: 0.25 build + one 0.25 round): 2.0 + 0.55 + 0.55 +
1.0 + 0.5 = 4.6 agent-days. Build days are small because observed throughput is high (#3471 Tier 1
open-to-merge 18 h; #3521 3 h; #3183 +2.9k lines 6 h).

### Reconciliation with the review figure

The reviewer's final figure for this doc is 9.6 (3 Tier 1 PRs, 3 Tier 2/3 PRs, build 5.85). Mine is 9.6,
the same: same build days, same tier split, same round model (4 rounds at 0.25 for Tier 1, 1 round for
Tier 2/3). No residual difference to explain. The batch-only subset is 4.6 here against 2.5 in the first
round, which counted build only for PR 1, 3, 4, 5 (2.35) and no review rounds.

Uncertainty drivers:

- **Concurrency design (PR 2) dominates.** How instances are scheduled and how acks and positions stay
  monotonic when batches finish out of order is not settled. It may need a decision from DeVaris, and a
  4-round Tier 1 review could become 5-6 (+0.25 to +0.5 each).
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
