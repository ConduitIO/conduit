# Funnel flush-on-idle, and the ack floor it must not cross

## Summary

On arch-v2, when a destination's flush threshold is larger than one source read, throughput
collapses to `readSize / sdk.batch.delay`. Measured in-process, with a source reading 1000 and a
write+ack costing 1 ms:

| shape | flush threshold | v1 | v2 |
| --- | --- | --- | --- |
| `1x1-parity-nobatch` | none (synchronous task) | 205,665/s | **664,722/s** |
| `1x1-parity-sizematched` | 1000, equal to the read size | 242,256/s | **659,291/s** |
| `1x1-parity-enginebatch` | 3000, above the read size, 100 ms delay | 203,564/s | **171,474/s** |

arch-v2 loses **3.9x** in the third row, and in that regime it is slower than the engine it is
meant to replace. The v0.21 CDC-parity suite runs exactly that configuration
(`sdk.batch.delay=100ms`, the funnel's 3000-row default, a Postgres source whose CDC reads are
smaller than 3000), so it is the configuration the published numbers are measured with.

The cause is not the ack cost, not the read-ahead credit, and not the engine's per-record work:

- A 10x cheaper ack (100 µs instead of 1 ms) leaves the collapsed rate unchanged (9,773 vs 9,686
  in an earlier variant), so the delay governs, not the ack.
- Raising `maxInFlightFlushes` from 2 to 16 changes nothing, so the credit is not the limit.
- A block profile of the collapsed shape attributes 100% of 55.75 s of delay to channel receive
  and `WaitGroup.Wait` under `DestinationTask.Do` → `writeChunk` → `Destination.Ack`.
- The engine reaches 2.1–2.4 M records/s on shapes that flush on size, so the machinery is
  capable of far more than it delivers here.

**Proposal: flush when the flusher is idle and records are pending, instead of waiting out
`sdk.batch.delay`.** Treat the delay as the _upper bound on how long a record may wait_, which is
what it means in the connector SDK, rather than as the interval at which batches are emitted.

This document exists because every candidate fix is in invariant 1's blast radius, so the floor
has to be written down before the optimisation is written. The decision below changes _when a
batch is handed to the destination_. It does not change when the source is acked, and the
section "The ack floor" states what may never move.

## Context and problem

`funnel/destination_batch.go` buffers records and flushes on one of three triggers
(`FlushTriggerSize`, `FlushTriggerBytes`, `FlushTriggerDeadlineArrival`), plus the one-shot timer
added by `20261103-archv2-destination-batch-timing.md` so an idle source cannot strand the tail.
`effectiveBatchSize()` returns the configured `sdk.batch.size` when it is above 1, and otherwise
`defaultMaxBatchSize` = 3000, chosen in #3231's follow-up so a Conduit Postgres destination
flushes the same number of rows per round trip as the JDBC sink it is benchmarked against.

That default interacts badly with a source that reads in smaller batches. With reads of 1000 and
a threshold of 3000, no single read reaches the size trigger. Records accumulate, and the batch
leaves only when the delay expires. Throughput becomes `1000 / 100 ms` = 10,000/s regardless of
how fast the destination is, and the measurement above shows 9,686/s.

Three records of this already exist and none of them closes it:

- **#2979**, "arch-v2: destination SDK batching stalls (delay=0) or slows >99% (delay>0)", closed
  2026-10-12. The stall is fixed and the slowdown is smaller — 74% now, not 99% — but it is still
  there, and nothing re-measured it after the close.
- **#2990**, open: non-SDK destinations that buffer can still stall, and SIGTERM hangs on a
  stalled v2 pipeline.
- The `partial-batch` case of `TestInvariant1_WithSDKBatching_AckOnlyAfterDestinationAck` is
  skipped on v2 with the reason "arch-v2 stalls behind a destination holding a partial batch:
  #2979, #2990".

The reason it survived a closed issue and a blocking benchmark gate is that the gate could not
see it. `pkg/internal/enginetest/engines/v2.go` called `funnel.NewDestinationTask`
unconditionally, never `NewBatchingDestinationTask`, so every `BenchmarkEngine` number and every
invariant test in that package ran the synchronous task and `destination_batch.go` was
unreachable from the harness. That is fixed separately (see the `1x1-parity-*` shapes above),
and fixing it is what produced this measurement.

## The ack floor

Everything in this document is an optimisation of _flush timing_. The floor it may not cross,
restated from the invariants so a reviewer can check the diff against it directly:

1. **A source record is acked only after the destination has confirmed a durable write of that
   record** (invariant 1). In the funnel that means the source ack is issued from `flushPending`,
   strictly after `Write` returned and `Ack` accounted for every record in the batch. No flush
   trigger, timer or idle check may ack from anywhere else. `doBuffered` returning `errBuffered`
   means "buffered, not acked" and must keep meaning that.
2. **Acks preserve per-source-partition order** (invariant 4). A batch that is buffered or in
   flight pins the source position behind it; an ack that runs while an earlier batch is still
   queued would persist a position past records that are not durable. The existing
   `deferOrdered` path exists for this and must keep gating.
3. **The position written at a checkpoint never moves ahead of the acked set** (invariants 2 and
   5). Flushing earlier makes positions advance _sooner_, never further, which is safe; any
   change that advances a position for records not yet confirmed is not.
4. **A crash at any instant replays rather than loses.** Flushing earlier shrinks the unflushed
   window, so the set of records at risk on `kill -9` only gets smaller. A change that grows it
   needs its own argument.
5. **Shutdown drains what is buffered** (invariant 7). The timer work in
   `20261103-archv2-destination-batch-timing.md` is what makes this true today for a partial
   batch; an idle flush must not bypass `Drain`.

The reason flush-on-idle is the cheap option is that it touches none of these: it changes which
_trigger_ hands a batch to the flusher, and the flusher's write-then-ack-then-source-ack sequence
is untouched. The dangerous options are the ones that would ack earlier to hide latency, and this
document does not propose any of them.

## Constraints

- `sdk.batch.delay` must keep its SDK meaning: an upper bound on how long a record waits, not a
  minimum. A user who sets 100 ms is asking for "no record waits longer than 100 ms", not "emit
  a batch every 100 ms".
- Buffered-but-unacked memory stays bounded by `(maxInFlightFlushes + 2) × effectiveBatchSize`
  records. Flushing earlier reduces occupancy, so the bound holds unchanged.
- The classic engine is not touched.
- No new configuration surface. A fix that needs the user to tune a new knob has not fixed the
  default, and the default is what the benchmark and every new user get.
- Fan-out (several destinations behind one source) uses the synchronous path, where a flush runs
  inside a worker pass. An idle check there must not introduce a flush that overlaps a pass.

## Alternatives considered

### A. Do nothing; document that `sdk.batch.size` should match the source's read size

Rejected. It makes the default wrong and pushes a non-obvious coupling onto users: nothing tells
a developer that their destination's batch size must relate to their _source's_ internal read
batch. It also leaves the published parity numbers measuring a pathological configuration, and
leaves arch-v2 slower than the engine it replaces on the shape we benchmark.

### B. Lower `defaultMaxBatchSize`, or default `sdk.batch.delay` to 0

Rejected. Lowering the threshold trades one arbitrary coupling for another — it would have to
track whatever the source happens to read — and a smaller default batch costs round trips on the
destinations that do reach it. Defaulting the delay to 0 reintroduces #2979's stall: with no
delay and a partial batch, nothing flushes until more records arrive.

### C. Flush when the flusher is idle and records are pending (chosen)

Add a trigger: if the flusher has credit (nothing in flight, or in-flight below
`maxInFlightFlushes`) and the pending buffer is non-empty, flush now rather than waiting for the
deadline. The delay keeps bounding the _worst_ case for a record that arrives while the flusher
is busy; it stops governing the common case where the destination is ready and we are waiting for
no reason.

Why this is the right shape: waiting is only useful if more records would arrive to make a bigger
batch _and_ the destination is busy anyway. When the destination is idle, waiting buys nothing —
the batch would have been written and acked by the time the deadline expires. The
`1x1-parity-sizematched` row is the evidence that the machinery already runs at 659,291/s when
the trigger fires promptly; the fix is to make it fire promptly in the other case too.

### D. Adaptive threshold: track observed read size and set the trigger from it

Deferred, not rejected. It would also work, and it composes with C. But it adds state and a
feedback loop whose behaviour under a changing workload needs its own design, and C alone is
predicted to recover most of the gap. Revisit if C leaves a measurable gap.

## Decision

Implement **C**. Specifically:

- A new `FlushTriggerIdle`, evaluated where the existing triggers are, under the same lock, so
  exactly one trigger claims a given buffer.
- The condition is "the flusher could start this batch now": outstanding flushes below
  `maxInFlightFlushes`, and `len(pending) > 0`. It is deliberately not "the destination is fast"
  — the engine does not get to estimate that.
- On the synchronous (fan-out) path the trigger is not added. There, a flush runs inside a worker
  pass while holding every feeding worker's processing lock, and an idle flush would have to take
  those locks outside a pass. Fan-out keeps today's behaviour; the gap there is tracked by #2990
  and is a separate change.
- `sdk.batch.delay`'s timer stays exactly as it is. It is now the bound it claims to be rather
  than the governor.

## Failure modes

| failure | effect | what shows it |
| --- | --- | --- |
| Idle trigger fires on every record, defeating batching entirely | more, smaller `Write` calls; round-trip-bound destinations get slower, not faster | `1x1-parity-enginebatch` and the `destbatch100` shapes in `bench-engine`; a regression there fails the gate |
| **Smaller flushes multiply a destination's output objects** | an S3/Iceberg destination writes one object per `Write`, so object count rises with no throughput change: more cost, and the small-file problem for every downstream reader | **nothing today.** `bench-engine` measures records/s and would pass a change that doubled object count at constant throughput. See the acceptance criterion below |
| Idle trigger races the deadline timer and both flush the same buffer | double write, or a batch acked twice | both run under the same lock and the same generation counter, as the timer already does; `destination_collision_test.go` covers the shape |
| Flushing earlier advances a position for records not yet durable | invariant 2/5 violation, silent data loss on crash | source ack still issued only from `flushPending`; `TestInvariant1_*` under `ENGINETEST_DEST_BATCH_DELAY` |
| A slow destination plus the idle trigger grows in-flight work | unbounded memory | the credit is the trigger's own precondition, so occupancy cannot exceed today's bound |
| Fan-out pipelines regress | ack ordering across destinations | the trigger is not added on the synchronous path; `TestMemoryBound_*` and the fan-out invariant tests |

## There is no absorbing layer below the engine

The review asked whether a destination connector's own batch buffer would absorb a small engine
flush. **It does not, by design**, and this section records the mechanism because the answer
inverts the risk.

`resolveDestinationBatching` (`pkg/lifecycle-poc/destination_batching.go:91`) resolves
`sdk.batch.size`/`sdk.batch.delay` from the pipeline settings first and then **from the connector
spec's own default**. For every key it takes over it calls
`destConn.SetPluginBatchingOverrides(...)`, configuring the plugin with `"0"` so the connector's
batcher is off. The reason is at `pkg/lifecycle-poc/service.go:1620-1628`: a connector that
batches by default "withholds every ack behind its own batcher and the stop-and-wait loop runs at
one record per delay".

So for a destination that batches by default, the engine **is** the batcher, and
**one engine flush is one `Write`, which for S3 is one `PutObject`**.
`conduit-connector-s3@v0.13.0` measures a batch of 1 at **~360x slower than a batch of 1000**
(`destination/destination.go:32-38`, ~1.5 ms/record against a local MinIO). Flush-on-idle's
smaller batches therefore land directly on object count and cost.

This does not sink option C. The idle trigger is gated on flusher credit, so while a flush is in
flight records accumulate and the batch size self-regulates to roughly
`arrival rate × round-trip time` — the batch shrinks only when the destination is fast enough that
it does not matter, or when the source is trickling, where today's deadline already flushes a
partial batch. What it does mean is that **throughput is not a sufficient gate for this change**,
which the acceptance criteria below now reflect.

Also corrected by the same reading: an earlier claim on this PR that no AWS arm ran
`destination_batch.go` at all. The file (1000/100 ms) and s3 (1000/1 s) arms did, from their
connector specs' defaults; only the postgres and kafka destinations, which declare no batch
defaults, ran the synchronous task. The cliff is absent from the published numbers for the
narrower reason that **no arm ran a threshold above its source's read size** — the batching arms
ran 1000 against reads of about the same size, which is the `1x1-parity-sizematched` row above.

## Acceptance criteria

1. On `1x1-parity-enginebatch` (threshold 3000, delay 100 ms, reads of 1000), arch-v2 recovers to
   within 10% of `1x1-parity-sizematched`'s rate, and `bench-engine` shows no regression beyond
   its measured A/A floor on any other shape.
2. **Object count does not rise at constant throughput.** A `conduit-s3` arm against real MinIO,
   before and after, at the same offered load and the same delivered rate: the number of objects
   in the bucket must not increase by more than 10%. This is the criterion the throughput gate
   cannot express, and it is the one that catches the failure mode above. It needs a real store,
   per CLAUDE.md's rule on verifying premises about external systems.
3. `flushMetrics` reports a non-trivial share of flushes under triggers other than `Idle` on a
   saturated size-batching shape. 100% `Idle` with a mean batch size near one is failure mode 1,
   and must be visible without a profiler.
4. `TestInvariant1_*` pass under `ENGINETEST_DEST_BATCH_DELAY`, including the `partial-batch` case
   currently skipped on v2.
5. A `kill -9` mid-flush replays rather than loses, and the unflushed window is no larger than
   before the change.
6. The synchronous fan-out path is byte-for-byte unchanged, and the fan-out invariant tests prove
   it.

## Observability

`FlushTrigger` is already reported through `flushMetrics`. Adding `FlushTriggerIdle` to it means
the share of flushes caused by each trigger is visible, which is the direct signal for both the
"never batches" and "always waits" failures above. A pipeline whose flushes are 100% `Idle` with
a mean batch size of one is the first failure mode, visible without a profiler.

## Upgrade, rollback and compatibility

No serialized format changes, no config changes, no protocol changes, so there is no migration.
The change is behavioural within one engine that is still behind `--preview.pipeline-arch-v2`.
Rollback is reverting the trigger; the delay timer and every ack path are untouched, so a revert
restores today's behaviour exactly.

## What this does not establish

- **The in-process measurement is not the AWS measurement.** These numbers come from
  `pkg/internal/enginetest` fakes with no gRPC boundary, no Postgres and no network. The AWS file
  arm runs at 54,963/s, far below even the collapsed 171,474/s here, so something else dominates
  there and this fix alone will not explain or close that gap. Which regime each AWS arm is in has
  not been localised; that needs a block profile of a real arm on the box.
- **The 3.9x is not a predicted end-to-end gain.** It is the size of one mechanism in isolation.
- The fan-out path is untouched and still has #2990's gap.
- Whether `defaultMaxBatchSize` = 3000 is the right default at all is not revisited here.

## Related

- `docs/design-documents/20261017-funnel-destination-batching.md`
- `docs/design-documents/20261019-funnel-read-ahead-pipelining.md`
- `docs/design-documents/20261103-archv2-destination-batch-timing.md`
- #2979 (closed), #2990 (open)
- `benchi/v021-cdc-parity/results-arch-v2-capacity.md`
