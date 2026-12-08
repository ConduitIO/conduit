# Pipeline engine guarantees

This page states, for an operator, what the pipeline engines promise about a record's journey
through Conduit, and for each promise it names what is tested and what is deliberately not
promised. It is the contract you can plan a pipeline against; [Life of a record](life-of-a-record.md)
is the walk-through of how a record actually moves.

Conduit runs one of two engines today:

- **v1** (`pkg/lifecycle`, `pkg/lifecycle/stream`) — the default. A graph of nodes, one message
  per record, goroutines connected by channels.
- **v2** (`pkg/lifecycle-poc`, `pkg/lifecycle-poc/funnel`) — "arch-v2", behind the preview flag
  `--preview.pipeline-arch-v2`. One worker per source; a single-destination pipeline writes ahead
  of its destination's acks, up to a bound (see [Memory and in-flight bounds](#memory-and-in-flight-bounds)).

Both engines sit on the same connector layer (`pkg/connector`) and the same plugin boundary
(`pkg/plugin`), so most of what this page promises holds for either engine; where the two differ,
the guarantee says so. A single engine is planned to replace both
(ADR [`20261009-single-pipeline-engine`](../architecture-decision-records/20261009-single-pipeline-engine.md),
currently **proposed, held**); the default flip is v0.24, the classic engine is removed in v0.25 and
`--preview.pipeline-arch-v2` in v0.26 (`pkg/conduit/config.go`, `PipelineArchV2` usage;
[classic engine deprecation](../operations/classic-engine-deprecated.md)).

Each guarantee names the data-integrity invariants it upholds, from the list in
[`CLAUDE.md`](../../CLAUDE.md) (invariants 1 to 7). Where code upholds one, it carries a comment at
the enforcement site, e.g. `// Invariant 1: ack only after destination confirms durable write`.

How to read "how it is tested". These are the checks that back each claim, at different depths:

- **Engine tests** run both engines in-process with fake connectors
  ([`pkg/internal/enginetest/engines`](../../pkg/internal/enginetest/engines/invariants_test.go)).
- **Chaos tests** SIGKILL a real child process against a real position store
  ([`tests/chaos`](../../tests/chaos)).
- **Value-correctness** runs several pipelines in one process and checks the exact bytes and
  decoded values (`tests/valuecorrectness`).
- **Acceptance suite v2** (`DST-*`/`SRC-*` cases) is the connector certification contract, run in
  the SDK repo; its crash-and-replay cases are the strongest connector-side evidence
  ([`20261013-acceptance-suite-v2`](../design-documents/20261013-acceptance-suite-v2.md)).
- **The benchi gate** (`make bench-engine`, `.github/workflows/bench-engine.yml`) fails a PR that
  makes the engine more than 10% slower than base beyond the measured noise floor. It guards
  throughput, not correctness; the correctness claims below do not depend on it.

Where a guarantee does not hold, or is not yet enforced by a test, this page says so rather than
reword the promise. The [known gaps](#known-gaps) at the end collect the cases that are not
guarantees today.

## Guarantee 1 — at-least-once delivery

> A record is acknowledged to its source only after every destination has durably handled it, or the
> dead-letter queue (DLQ) has taken it. After a crash or a restart, processing resumes from the last
> durable position. Records may be delivered again; they are never skipped.

Invariants 1, 2 and 3.

**What it means.** The ack travels the whole way back: a destination ack/nack, through the
engine's vote-counting, back to `connector.Source.Ack`, which records the new position and hands it
to the persister (`pkg/connector/persister.go`). The source plugin is told about the ack only after
that position write has flushed durably (`Source.onPersistFlushed`), so a plugin that frees
upstream data on ack (a Postgres replication slot advancing its LSN) can never get ahead of
Conduit's own checkpoint. A record that fails is either written to the DLQ and then acked, or —
with the default DLQ (window 1, threshold 0), which takes nothing — refused, left unacked, and the
run ends. What follows depends on the cause. A code on the closed list of engine-owned errors
(`pkg/lifecycle/enginefatal`: `processor.panic`, `processor.timeout`, the SMT and Debezium codes)
degrades the pipeline at once (`DLQHandlerNode.Nack` in `pkg/lifecycle/stream/dlq.go`, `DLQ.Nack` in
`pkg/lifecycle-poc/funnel/dlq.go`). Any other cause sends the pipeline to `Recovering`: it restarts from the last
durable position and reads the same record again. That loop is unbounded by default. Setting
`pipelines.error-recovery.max-same-record-retries` to 1 or more degrades the pipeline with
`pipeline.record_recovery_exhausted` once that many restarts for the same source have ended with no new record acked
(`recoverytrack.Tracker`, `pkg/lifecycle/recoverytrack`; the default is `-1`, off, and is planned to become 10; see
[Pipeline cycling in Recovering](../operations/pipeline-recovering.md)). The bound only ends the loop: the record
stays unacked and the position does not move. Nothing is silently dropped.

**What it does not promise.** Exactly-once. A duplicate after a crash or redelivery is allowed and
not deduplicated. The replay window after a crash is bounded in practice — the persister flushes at
1 s or 10,000 positions (`DefaultPersisterDelayThreshold` / `DefaultPersisterBundleCountThreshold`),
counting positions rather than ack calls and triggering on `>=`, so with default source batching the
window is about 10,000 positions plus one in-flight batch (plus whatever destination batching holds) —
and the bound is asserted: the persister's count trigger is unit-tested, and `tests/chaos` kills a batched
pipeline on both engines and checks the replay stays within the window
(`TestSIGKILL_BatchedSource_AfterWriteBeforePersist`). The engine tests drive fake connectors with no process
boundary,
so the no-gap and persist-before-ack claims are carried by `pkg/connector` and `tests/chaos`, not by
the engine tests alone.

The "flushed durably" in the first paragraph means durable against a power loss only under the conditions in
[Durability conditions](#durability-conditions-for-the-position-store); against a process crash (`kill -9`) it
holds with any store setting.

**How it is tested.**

- Engine: `TestInvariant1_NoSourceAckBeforeDestinationAck`, `TestInvariant1_FailedWriteIsNeverAcked`,
  `TestInvariant3_DestinationCrashFailsTheRunWithoutLoss`, `TestInvariant3_NackedRecordsReachTheDLQ`,
  `TestInvariant3_NackWithoutDLQHaltsAndIsNotAcked`.
- Chaos (SIGKILL, no gap): `TestSIGKILL_DurableUpstream_NoGap`, `TestSIGKILL_PruningUpstream_NoGap`,
  `TestSIGKILL_RecoveryLoop_CrashDuringBackoff` in [`tests/chaos`](../../tests/chaos).
- Persist-before-ack at the connector layer: `TestSource_Ack_DeferredUntilDurablyFlushed` in
  `pkg/connector`.
- Acceptance v2: `DST-04` (`crash_replay_at_least_once`) and `SRC-03` (`crash_resume_no_gap`, seven
  kills) — the connector-side crash-and-replay proof.

## Guarantee 2 — per-source ordering

> Each destination sees the records of one source in the order that source produced them, and acks
> reach the source in that same order. There is no ordering between records of different sources.

Invariant 4.

**What it means.** The unit of ordering is the source (the thing the position store tracks), not the
pipeline. Within one source, records are read, delivered and acked in source order; a processor with
`workers > 1` reassembles its output in dispatch order (v1's `ParallelNode`), and v2 releases
positions only as an in-order prefix (`multiAckNacker.releaseLocked`). Acks are delivered to the
plugin in `Source.Ack` call order, across persister flushes, by a per-source sequence counter rather
than by comparing opaque position bytes.

**What it does not promise.** Ordering across sources: records from different sources interleave at
the fan-in. Ordering by partition key inside one source is implied by source order but is not
separately tested with keyed records across a reordering step. There is no global order.

**How it is tested.**

- Engine: `TestInvariant2_AcksReachEachSourceInOrder` (five destination ack shapes, two sources, two
  destinations); `TestWorker_Ack_DeliversPositionsFIFOToV1Plugin`, `TestSourceAckerNode_AckOrder`,
  `TestMultiAckNacker_OutOfOrderCompletion_ReleasesInSourceOrder`.
- Chaos: `TestPerPartitionOrdering_AckFIFO` in [`tests/chaos/ordering_test.go`](../../tests/chaos/ordering_test.go)
  (ack delivery in `Source.Ack` order via a real per-key ledger).
- Acceptance v2: `SRC-04` and `DST-06` (`ordering_per_key`), which run only when a connector claims
  `OrdersByKey`.

## Guarantee 3 — atomic position and state writes

> A source's position and connector state are written as one transaction. A crash at any instant
> leaves either the previous complete state or the new complete state, never a torn write.

Invariant 5.

**What it means.** The persister writes a batch of connector state (which includes each source's
position) in a single transaction — `persister.writeAttempt` opens one `database.DB` transaction and
commits it (`pkg/connector/persister.go`). A failed write for one connector is retried in a fresh
transaction with the rest, so one connector's failure never half-commits a batch; a connector that
was not committed keeps its previous position. Whole-file documents (the connector registry's
install manifest) go through `pkg/foundation/atomicfile`, which writes durably and renames, so a
reader or a crash never sees a half-written file.

**What it does not promise.** This guarantee is about the position/checkpoint store and connector
state. The partition-scoped state layer (dedup, windows, keyed upserts) is a later phase and is not
shipped yet; when it lands, its writes will commit atomically with the pipeline checkpoint under the
same invariant, and every state feature must ship a kill-mid-write recovery test. A write that fails
after teardown has begun is surfaced, not swallowed (`Source.reportPersistError`).

### Durability conditions for the position store

"Either the previous state or the new state" is a statement about a crash of the Conduit process. The
persister releases the upstream ack after the store's commit returns (`Source.onPersistFlushed`), so a power
loss can only be survived if that commit was on stable storage. Conduit checks this at startup, before any
pipeline runs and before any position is written, so a refusal here loses nothing
(`pkg/conduit/store_durability.go`; runbook
[Durable state commits](../operations/durable-state-commits.md)):

- **Default, Badger and SQLite.** With `conduit-commons` v0.14.0 both stores commit durably unless told otherwise
  (`badgerStoreOptions`, `sqliteStoreOptions`; guard `runtime-store-durable-by-default`).
- **`store.durability_unsupported`** (`conduiterr.CodeStoreDurabilityUnsupported`): Badger on a volume that cannot
  `F_FULLFSYNC` (a macOS volume that does not support it). Conduit does not start. Power-loss durability cannot be
  provided on that volume, so the fix is a local volume for `db.badger.path`.
- **`store.not_durable`** (`conduiterr.CodeStoreNotDurable`): Postgres as the state store with `fsync=off`,
  `synchronous_commit=off`, or a `synchronous_commit` value Conduit does not know (`checkPostgresDurable`). Conduit does
  not start. The fix is on the Postgres server; `db.allowUnsyncedCommits` has no effect with `db.type: postgres`.
- **`db.allowUnsyncedCommits: true`** (`Config.DB.AllowUnsyncedCommits`, `pkg/conduit/config.go`; Badger and SQLite
  only; off by default). This is the only opt-out, and it voids the power-loss half of invariants 1 to 3. A commit then
  survives a process crash but not a power loss, kernel panic or hypervisor reset. After one, Conduit can restart from a
  position older than the one it already acknowledged upstream, and a source that cannot replay below its acknowledged
  point (Postgres logical replication, Kafka past retention) loses the records in between. Conduit logs a warning at
  every start while it is set (`logStoreDurability`). Do not use it for data you cannot re-read.
- **Not detectable.** A disk, hypervisor or network block device that acknowledges a flush it did not perform defeats
  every setting above, and Conduit cannot tell.

**How it is tested.**

- Chaos (SIGKILL mid-write): the property-2 tests in [`tests/chaos`](../../tests/chaos)
  (`TestSIGKILL_Property2_PruningUpstream`, `TestSIGKILL_Property2_DurableUpstream`) and the no-gap
  recovery tests under Guarantee 1.
- Persister transaction/isolation: `persister_generation_test.go`, `persister_isolation_test.go`,
  `persister_store_error_test.go` in `pkg/connector`.
- `pkg/foundation/atomicfile` documents and tests the write-then-rename contract.

## Guarantee 4 — graceful shutdown

> SIGTERM drains in-flight records and persists the final position before exit. `kill -9` at any
> instant is recoverable without loss.

Invariant 7.

**What it means.** On SIGTERM the runtime stops the pipelines and waits for in-flight records to be
acked or nacked end to end, then tears connectors down
(`pkg/conduit/runtime.go`). Before a source plugin is torn down, `Source.Teardown` forces the
persister's debounce batch to flush and waits for the final deferred ack to actually be sent, so the
last position is durable and the plugin learns about it while the stream is still open. If a crash
(`kill -9`) happens instead, the last flushed position is the resume point, so nothing is skipped.

The stop is bounded, and the bound differs by engine. The budget is `shutdown.timeout` (default 30 s, minimum 1 s;
flag `--shutdown.timeout`, env `CONDUIT_SHUTDOWN_TIMEOUT`). One deadline, started when the shutdown starts, is shared by
the drain and the close of the gRPC and HTTP APIs, so none of them gets a timeout of its own
(`pkg/conduit/shutdown_budget.go`, #3492). The figures below are for the default.

- **v2.** `Service.Shutdown` (`pkg/lifecycle-poc/shutdown.go`) arms the forced stop before it asks for the graceful
  one, because a graceful stop parks behind a destination that never acks (`Worker.Stop` waits for the
  processing lock the write holds). It divides the budget into six steps and forces the stop at the start of the
  last (five sixths of the budget, 25 s at the default) after the signal, then joins everything it started and returns
  by the end of the budget whatever a destination does (the position flush and database close run after it, outside the
  budget)
  ([#2990](https://github.com/ConduitIO/conduit/issues/2990), #3482, #3628). A clean drain exits 0. A drain that was
  forced, or that left something running at the end of the budget, returns `lifecycle_v2.shutdown_forced`
  (`CodeShutdownForced`) and `conduit run` exits 1 (#3492; runbook
  [Forced stop at shutdown](../operations/shutdown-forced.md)). A forced stop acks nothing: whatever the
  destination had not acknowledged stays unacked upstream and is delivered again on the next start, as after
  `kill -9`.
- **v1.** `registerCleanupV1` runs `StopAll` and then `Service.Wait` inside the same budget (`stopWithinBudget`), so
  the process stops waiting at the end of it, even if `StopAll` is parked. Nothing forces the run to end earlier, and a
  healthy drain longer than the budget is cut off by the process exit rather than by a forced stop. The exit status for
  this case was not changed by the v2 work.
- **Processors.** A processor's `Teardown` is given 10 s (less if the stop deadline is nearer) and then abandoned,
  so a panic that left a lock held cannot hang the stop (`processor.teardown_timeout`, #3479; runbook
  [Processor panic](../operations/processor-panic.md)).

A processor that panics does not end the process. The panic is recovered at the processor node boundary on both
engines (`panicguard.Call`, #3478): the records of the call are nacked with `processor.panic`, so the DLQ policy
decides, and then the pipeline degrades, because the processor's state is unknown and it is never called again.
Under the default DLQ the code is on the engine-fatal list, so the pipeline degrades at once instead of cycling
through `Recovering`.

**What it does not promise.** A drain longer than the budget. On v2 a healthy pipeline whose drain takes more than five
sixths of `shutdown.timeout` (25 s at the default) is cut short and replays what was unacked, and `conduit run` exits
1; raise `shutdown.timeout` for such a drain and size supervisors' stop timeouts a few seconds above it. On v1 a
destination that never acks is not drained at all; the process exits at the budget and the records replay. A
deterministically failing record with the default DLQ keeps the pipeline in `Recovering` until
`pipelines.error-recovery.max-same-record-retries` is set; it is off by default
([#2997](https://github.com/ConduitIO/conduit/issues/2997) is open for the default).

**How it is tested.**

- Bounded stop on v2: `TestService_Shutdown_WedgedDestination_IsBoundedAndForced`,
  `TestService_Shutdown_HealthyDrain_IsNotForced`, `TestService_Shutdown_JoinIsBoundedByBudget`
  (`pkg/lifecycle-poc/shutdown_test.go`), and the chaos case `TestSIGTERM_DestinationWithholdingAcks_ExitsWithinBound`
  (`tests/chaos/sigterm_withheld_acks_test.go`).
- Engine: `TestInvariant7_StopDrainsInFlightRecords`, `TestInvariant7_StopWhileSourceReadIsStalled`,
  `TestInvariant7_ForceStopReleasesAPipelineWedgedOnAcks`,
  `TestServiceLifecycle_StopAndWait_DrainsAndPersists`. `WaitPipeline` (and so `StopAndWait`)
  returns only once every goroutine of the run it found has returned, also after that run has removed
  itself from the running set, and also once a recovery restart's predecessor, still unwinding when
  the restart was published, has returned. It does not wait for successors: called during a recovery
  backoff, it waits for the failed run and can return while the restart is live (`Service.Wait`
  covers every run): `TestServiceLifecycle_WaitPipeline_WaitsForNodeGoroutineTail` (v1),
  `TestServiceLifecycle_WaitPipeline_WaitsForCleanupTail` and
  `TestServiceLifecycle_WaitPipeline_WaitsForRecoveryPredecessor` (both engines;
  [#3087](https://github.com/ConduitIO/conduit/issues/3087)). An OnFailure handler must not call
  `WaitPipeline` or `StopAndWait` for its own pipeline: it runs on the run's cleanup goroutine.
- Chaos: `TestSIGTERM_GracefulTeardown_DrainsDeferredAck`, and the SIGKILL recovery tests under
  Guarantee 1 for the crash half of the guarantee.

## Guarantee 5 — schema handling never silently mangles data

> Unknown fields, type mismatches and schema drift follow the configured policy (halt, DLQ, or
> evolve). They are never silently coerced or truncated.

Invariant 6.

**What it means.** A record that does not match its schema does not pass through altered. An
over-limit Avro payload is an error, never a truncated decode
(`pkg/plugin/processor/builtin/impl/avro/decode.go`). A schema lookup is answered only by the
registry of the runtime that owns it, so two pipelines with same-named-but-different schemas do not
share codecs. What the operator configured is what happens: halt, route to the DLQ, or evolve. A
record that fails, such as a type mismatch in a processor, is nacked and follows the pipeline's
dead-letter-queue policy. The Postgres source's schema drift policy (`logrepl.schemaDrift.policy`)
is narrower: it accepts only `halt` (the default) or `evolve`, which passes additive changes and still
halts on a narrowing one, and refuses `dlq` at validation (`source/logrepl/drift_policy.go`,
`ParseSchemaDriftPolicy`, in `conduit-connector-postgres` v0.25.1).

**What it does not promise.** Automatic evolution unless the operator chose it. The multi-pipeline
value-correctness suite covers Avro only; Protobuf and JSON Schema are not exercised by it yet.

**How it is tested.**

- Value-correctness: [`tests/valuecorrectness`](../../tests/valuecorrectness) — several pipelines in
  one process with overlapping schema type names; every record's wire header, bytes and decoded value
  are compared against an isolated codec.
- Chaos: `TestSchemaDrift_TransportHalf_DLQRouting` and `TestSchemaDrift_TransportHalf_Halt_PositionNeverAdvances`
  in [`tests/chaos/property4_test.go`](../../tests/chaos/property4_test.go).
- Acceptance v2: `DST-07` and `SRC-05` (`schema_evolution`), run when a connector claims a schema
  policy.

## Guarantee 6 — the plugin boundary never silently mangles values

> Structured data crosses plugin boundaries exactly: 64-bit and unsigned integers, byte strings and
> decimals keep their type and value. Nothing is silently rounded or retyped, and a peer that cannot
> carry a value exactly is refused loudly, never silently coerced.

Invariant 6 at the protocol boundary.

**What it means.** v0.21 adds protocol v3 — connector protocol v3 carrying the typed `opencdc.v2` record, and a
WASM-processor capability — so `int64`, `uint64`, `[]byte` and decimal values cross a standalone plugin boundary
exactly, as the same Go types built-in plugins see in-process today. No integer outside ±(2^53−1) is rounded, `[]byte`
is no longer base64-encoded and decoded back to a string, and NaN/±Inf are no longer stringified. The version is
negotiated per peer (go-plugin's `VersionedPlugins` for connectors, a capability flag in `Specify.Response` for WASM
processors). A peer that negotiates only protocol v2 keeps `opencdc.v1`, where an integer outside the safe range
±(2^53−1) is refused instead of being rounded. The refusal is made by `opencdc.Record.ToProto` in `conduit-commons`
(`opencdc/proto_numbers.go`, `structWalker.integer`), which returns an `*opencdc.IntegerNotRepresentableError`
(matches `opencdc.ErrIntegerNotRepresentable` with `errors.Is`): `field "<path>" (int64) is outside the safe integer
range ±(2^53-1) of a protobuf number; it would be rounded`. It carries the field path and Go type, never the value.
Conduit does not call `ToProto` itself: the protocol client does, when it builds the destination request
(`conduit-connector-protocol` `pconnector/v2/client/destination.go`, `toproto.DestinationRunRequest`; v1 likewise), so
the error comes back from `connector.Destination.Write` before anything is sent. Conduit maps it to the stable code
`plugin.integer_not_representable` (`pkg/connector/destination.go`, code registered in `pkg/plugin/codes.go`), with
the field path from the record root in the error's config path and a suggested fix. Both engines then treat the
refusal per record, the same way: the refused record is nacked, so the DLQ policy decides (classic:
`pkg/lifecycle/stream/destination.go`; arch v2: `pkg/lifecycle-poc/funnel/destination*.go`, where the first refusal
re-plans the write so each refused record is nacked on its own, like an oversize record). A DLQ that accepts takes the
record, which is acknowledged at the source, and the other records of the batch are delivered in order. With the
default DLQ, or one whose threshold is exceeded, the pipeline degrades with the code in its status and the refused
record is not acknowledged, so it is read again on restart. The code is on the engine-fatal list, so the default DLQ
does not loop the pipeline in recovery on the same record. A refusal that cannot be attributed to a record fails the
write as a fatal error with the same code. Runbook: [Integer not
representable](../operations/integer-not-representable.md). On a source the same refusal is made by the plugin's own
server (`pconnector/v2/server/source.go`, `toproto.SourceRunResponse`) in the plugin process, so it surfaces to the
engine as a plugin stream error and carries no Conduit code. This is the loud half of invariant 6, and it never drops
or changes the value.

**What it does not promise.** The exact crossing requires both sides to negotiate v3; a peer still
on v2 refuses wide integers rather than preserving them. Built-in connectors and processors run
in-process and pass `opencdc.Record` values through, so they are unaffected either way.

**How it is tested.**

- commons codec round-trips for every `opencdc.v2` value kind in both directions, and the `ToProto`
  safe-range refusal for the v2 fallback, plus a fuzz target over the range (see the testing plan in
  [`20261015-structured-data-integer-precision`](../design-documents/20261015-structured-data-integer-precision.md)).
- The upgrade matrix — every combination of {old, new} Conduit and {old, new} plugin — asserts a
  wide value either crosses exactly (v3 on both sides) or is refused loudly, never rounded and never
  dropped (ADR [`20261015-lossless-structured-values-protocol-v3`](../architecture-decision-records/20261015-lossless-structured-values-protocol-v3.md)).
- Acceptance v2 checks integer fields on a rebuilt connector exactly.

## Known gaps

These are properties an operator might expect, that are not guarantees today. They are stated here so
the rest of the page is not read as promising them.

- **Records in flight on v1.** v1 has no engine bound on open messages and relies on the plugin boundary (channels
  for built-ins, gRPC flow control for standalone connectors) for backpressure
  ([#211](https://github.com/ConduitIO/conduit/issues/211)). Only the source ack backlog is bounded on v1 (below).
- **Poison record, default settings.** A record the default DLQ refuses cycles the pipeline through `Recovering`
  until `pipelines.error-recovery.max-same-record-retries` is set; it is off by default
  ([#2997](https://github.com/ConduitIO/conduit/issues/2997)).
- **A drain longer than the `shutdown.timeout` budget** is cut short and replays (Guarantee 4). On v2 the forced stop falls
  at five sixths of the budget; on v1 the wait is the full budget. This holds at any setting.
- **A source-side integer refusal** made by a plugin process on protocol v2 carries no Conduit code (Guarantee 6).
- **Ordering by partition key**, tested separately from plain source order (see Guarantee 2).

## Memory and in-flight bounds

What bounds the records and positions the engine holds, as of main:

- **Source ack backlog, both engines.** `connector.Source` holds every position `Source.Ack` has admitted until the
  plugin has received the ack. `Ack` waits once 40,000 positions (`DefaultSourceAckBacklogLimit`) or 128 MiB of
  position bytes (`DefaultSourceAckBacklogBytes`) are held, so a plugin that takes acks slower than the engine
  delivers them slows the pipeline instead of growing memory. The count never exceeds the larger of the limit and the
  largest single `Ack`; the byte bound never admits fewer than two of the largest `Ack`s. A waiting `Ack` that is
  cancelled returns `AckWaitCanceledError` and is treated as a stop (`pkg/connector/source.go`, `admitAck`; guard
  `source-ack-backlog-bound`; runbook [Source ack backlog](../operations/source-ack-backlog.md); design
  [`20261130-bounded-source-ack-backlog`](../design-documents/20261130-bounded-source-ack-backlog.md), #3446).
- **Destination write-ahead, v2, one destination.** The engine writes ahead of the destination's acks, so a
  destination that acks only after it has seen N records can make progress. Records written and not acked are bounded
  by `writeCredit()` = (`maxInFlightFlushes` + 2) x the destination's batch size B, which is `sdk.batch.size` when it is
  above 1 and 3000 otherwise: 4 x B, 12,000 records by default per destination
  (`pkg/lifecycle-poc/funnel/destination_ahead.go`, `destination_batch.go`; #3498). At the bound the engine stops
  sending and reading. A destination that sends no ack for one minute at the bound (`destinationStallTimeout`) fails
  the run with `pipeline.destination_withheld_acks` (`CodeDestinationWithheldAcks`); nothing is acked for those
  records and they replay on restart. Runbook
  [A destination that withholds acknowledgements](../operations/archv2-destination-withheld-acks.md).
- **Destination fan-out, v2.** A pipeline with more than one destination does not write ahead
  (`DestinationTask.SetPipelined` is not called for fan-out): a destination with no batching writes a chunk and waits for
  its acks, so one source batch per worker is in flight. A batching destination buffers instead:
  `DestinationTask.doBuffered` (`pkg/lifecycle-poc/funnel/destination_batch.go`) returns `errBuffered` on the
  synchronous path too, so the worker reads on until the buffer reaches the destination's effective batch size
  (`sdk.batch.size`, or 3000 with delay only) or its flush timer fires, and the buffered records stay unacked until
  that flush is acked. The same one-minute stall fails the run with the same code, without a
  write-ahead bound in the message.

"One batch in flight by construction" is therefore no longer true on v2 for a single-destination pipeline.

## Keeping this page honest

When a PR changes engine behaviour, it updates the guarantee it touches in the same PR, and it moves
a claim to "tested" only with a test that fails without the change (CLAUDE.md: every bug fix ships
with the test that would have caught it). When a guarantee turns out not to hold, the page says so
and links the issue; it does not get reworded to fit. The coverage floor is live as a ratchet, and
the benchi regression gate is live and blocking — see the process-maturity table in `CLAUDE.md` for
what each actually enforces and what is still not required.
