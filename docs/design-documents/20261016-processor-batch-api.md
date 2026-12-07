# Processor batch API and the `stateless` declaration

Revised 2026-12 for the wiring PR (#3184). The original text (#3178) was written
against the v0.21 plan; this revision states what the engine on `main` does and
what the wiring changes. Design docs are not immutable (ADRs are), and this one
is revised in place so the decision and its implementation cannot drift apart.

## Summary

Add an opt-in batch surface to the processor contract and a `stateless`
declaration. A processor that implements the batch surface processes many
records in one call and reports one outcome per input record, in input order. A
processor that declares `stateless` tells the engine it keeps no state between
calls, which is the precondition for running its stage concurrently later.
Existing single-record processors, built-in, standalone and WASM, run unchanged.

The SDK half shipped in `conduit-processor-sdk` v0.10.1 (`sdk.BatchProcessor`,
`sdk.ErrNotBatchProcessor`, `Specification.Stateless`). This document covers the
engine half: dispatch, the result contract the engine enforces, what happens to
a batch that breaks it, and what `stateless` does and does not permit in v0.23.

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
- Result length is not enforced today. Classic treats a length mismatch as a
  fatal error. Arch-v2 treats a short result as "retry the records past it"
  (`ProcessorTask.Do`, relied on by the SDK schema-decode middleware and by the
  WASM host, which returns one `ErrorRecord` when a whole guest call fails) and
  has no handling of a result longer than its input.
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
   processor's partial result is used, so nothing is half-applied or duplicated;
2. treats the code as `panicguard.Unusable`: both engines nack the batch and then
   stop calling the processor, exactly as for `processor.panic` and
   `processor.timeout`;
3. lists the code in `pkg/lifecycle/enginefatal`, so the default DLQ (threshold 0)
   degrades the pipeline once instead of looping it in `Recovering` on a batch
   that fails the same way on every replay. With a DLQ that accepts the nack, the
   records are routed to it by the configured policy; they are not dropped.

A result longer than the input is rejected the same way for every processor,
batch or not: no processor legitimately returns more entries than records
(fan-out is one `MultiRecord` entry), and arch-v2 has no safe interpretation of
the surplus. A result shorter than the input from a processor without the batch
surface keeps today's behavior (classic: fatal; arch-v2: the missing records are
retried), because the SDK middleware and the WASM host rely on it.

### Error semantics

- An `ErrorRecord` at index `i` of a valid result nacks input record `i` only.
  The other outcomes stand. Which of the DLQ or a halt the nack leads to is the
  existing DLQ policy; nothing about it is specific to batches.
- A non-nil error from `ProcessBatch` is a failure of the whole batch. Every
  record of the batch is nacked with that error (wrapped with the processor ID);
  none continues, none is acked, so the source replays them under halt policy and
  they go to the DLQ under a DLQ policy. This is deliberate: the processor said it
  could not process the batch, and the engine does not guess which records would
  have succeeded (alternative D).
- The SDK's schema-decode middleware reports a record it cannot decode as a
  whole-batch error from `ProcessBatch` (unlike `Process`, which processes the
  records before it and fails at its index). On a batch processor a single
  undecodable record therefore nacks every record of the batch. No processor in
  this repository implements `ProcessBatch` today, so this affects third-party
  processors only. It is not data loss (every record is nacked, none dropped or
  acked) but it over-nacks; the fix belongs in the SDK middleware and is tracked
  as a follow-up against `conduit-processor-sdk`.

### Ordering

Results map to inputs by index, so a batch cannot reorder records. A fan-out
(`MultiRecord`) expands in place: its records keep the position of the input that
produced them. The stage runs serially per worker on both engines, so batches of
one partition reach the processor in source order, and a partition's records are
never split across concurrent calls. `stateless` does not change this in v0.23.

### `stateless`

A processor declares `stateless` in its specification to assert that it keeps no
state between calls. The assertion is about the processor, not the engine.

What it permits, in v0.23: nothing is changed. The engine reads the declaration,
carries it across the WASM boundary (`Specify.Response.stateless`, proto field 7,
additive) and exposes it as `RunnableProcessor.Stateless()`. A processor that
does not declare it, or whose specification cannot be read, is stateful. Every
stage still runs serially.

What it will permit later (the single engine, #3015): running the stage's
instances concurrently and reordering which instance handles which record. Any
such change is a separate design that has to keep invariant 4 for partitioned
records, and is not part of this change.

A processor that declares `stateless` and keeps state is a bug the SDK
conformance kit (`stateless_conformance_test.go`) catches. The engine does not
verify the declaration at runtime, which is the same trust boundary the
declaration already draws; because v0.23 does not act on it, a wrong declaration
has no effect yet.

## Failure modes

| Failure | What happens | Why nothing is lost |
| --- | --- | --- |
| `ProcessBatch` returns fewer or more results than inputs | Whole batch nacked with `processor.batch_contract_violation`; processor marked unusable; pipeline degrades on the next batch (default DLQ: at once) | No result of the bad slice is used; every input record is nacked or left unacked |
| `ProcessBatch` returns a nil slice with a nil error for a non-empty batch | Same: length 0 differs from the input | Same |
| `ProcessBatch` returns an error | Every record nacked with that error | No record continues or is acked |
| `ErrorRecord` at one index | That record nacked, the rest continue | Per-record nack; index mapping is the length check's job |
| Index mismatch (an outcome at the wrong index with a correct length) | Not detectable by the engine: the result is positional. The SDK conformance kit and the property tests cover the SDK and built-ins | Out of the engine's reach; stated as a trust boundary, not a guard |
| Panic inside `ProcessBatch` | Recovered by `panicguard.Call` at the node, whole call nacked with `processor.panic`, processor unusable | Existing guard, covered by a batch-processor test |
| Context cancelled mid-batch | The processor's context error nacks every record of the batch, none continues. A DLQ write that fails is fatal and leaves the records unacked, so they replay (`DLQ.Nack`) | Invariants 1 and 7: nothing is acked by the processor stage |
| Shutdown (SIGTERM) mid-batch | Arch-v2 holds the worker's stop lock while a batch is processed, so the batch completes and is delivered or nacked before teardown | Existing drain; unchanged |
| `kill -9` mid-batch | Nothing acked for the batch; the source replays it | At-least-once; covered by the `tests/chaos` batch scenario |
| `ProcessBatch` called twice for the same records (replay) | Allowed by the contract: `ProcessBatch` must be idempotent | Same rule as `Process` |
| Wrapper claims batch surface the processor lacks | Answers `sdk.ErrNotBatchProcessor`, the engine falls back to `Process` | Registry builds the batch-capable wrapper only for processors that have it |
| A `stateless` processor that keeps state | Conformance kit failure; no runtime effect in v0.23 | Declaration is not acted on |

## Upgrade and rollback

The batch method and `stateless` are additive. A processor built on SDK v0.10.1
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

- The error code `processor.batch_contract_violation` appears on the nacked
  records, in the DLQ record's nack metadata, in the pipeline error and in the
  logs. Runbook: `docs/operations/processor-batch-contract.md`.
- A rise in processor-error nacks or DLQ depth for one pipeline after a processor
  upgrade is the first signal. The pipeline status `Degraded` with the code is the
  hard one.
- No new metric: the processor stage's existing timer and record counters already
  count batch calls and records.

## Related

- #3016 (the lane), #3015 (the single engine that will consume `stateless`),
  #2968 (schema middleware failed-record index).
- `20261202-processor-panic-recovery.md` and `20261202-wasm-process-timeout.md`:
  the `panicguard.Unusable` path this change reuses.
- `20261015-processor-input-isolation-for-dlq.md`: why the engine hands the
  processor a copy.
- SDK parity (#3020, #2948): the batch API is the first protocol change the
  conformance matrix tracks; Go is the first consumer, Python second.
