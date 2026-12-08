# Life of a record

A record travels from a source connector's plugin to every destination connector's plugin. This page
follows one record through that journey, naming the types and functions that move it and the points
where the data-integrity invariants (the `// Invariant N:` comments in the code) are enforced. It
ends with what happens when each stage fails: a processor error, a destination failure, and a crash.

Two engines move the record, and they differ in how much they move at once and when they let go of
it. Everything the engines share sits below them and is described first.

| | v1 (default) | v2 (arch-v2, `--preview.pipeline-arch-v2`) |
| --- | --- | --- |
| Package | `pkg/lifecycle`, `pkg/lifecycle/stream` | `pkg/lifecycle-poc`, `pkg/lifecycle-poc/funnel` |
| Unit of work | one message per record, one goroutine per node, channels between nodes | one batch per pass, one worker per source, tasks called in sequence |
| Reads while records are unacked | yes, until the plugin boundary pushes back; no engine bound | single destination: yes, until 4 x batch size records (12,000 by default) are written and unacked; fan-out: a non-batching destination makes the next read wait for every ack of the previous batch; a batching one buffers until its effective batch size is reached (`doBuffered`) |
| Ack to the source | per record, in order, through a semaphore | per position, released as an in-order prefix |
| Destination write | one record per `Write` | one batch per `Write` |
| Bounded stop on SIGTERM | waits up to `shutdown.timeout`, then the process exits | forced stop at five sixths of `shutdown.timeout`, the drain ends by the full budget (position flush and database close follow it, outside the budget), `lifecycle_v2.shutdown_forced` and exit 1 if forced |

A single engine is planned to replace both
(ADR [`20261009-single-pipeline-engine`](../architecture-decision-records/20261009-single-pipeline-engine.md),
**proposed, held**); its design is [`20261009-staged-batch-engine`](../design-documents/20261009-staged-batch-engine.md).
The default flip is v0.24, the classic engine is removed in v0.25 and `--preview.pipeline-arch-v2` in v0.26
([classic engine deprecation](../operations/classic-engine-deprecated.md)).

## The shared connector layer

Both engines talk to `connector.Source` and `connector.Destination` (`pkg/connector`), not to the
plugin. The wrapper owns the two rules that make acknowledgment safe, and it is where positions are
persisted.

```mermaid
flowchart LR
    SP[source plugin] -->|Read| CS[connector.Source]
    CS --> E{{engine}}
    E -->|Write| CD[connector.Destination]
    CD --> DP[destination plugin]
    DP -->|ack / nack| CD
    CD -->|Ack| E
    E -->|Ack positions| CS
    CS -->|persist position| P[(persister)]
    P -->|flushed| CS
    CS -->|plugin ack| SP
```

**Source read.** `connector.Source.Read` (`pkg/connector/source.go`) receives a batch over the plugin
run stream (`pconnector.SourceRunStreamClient.Recv`), sanitizes each record (`sanitizeRecord`: fills in
nil key/payload and sets `opencdc.MetadataReadAt` / `MetadataConduitSourceConnectorID`), and hands the
batch to the engine.

**The plugin boundary.** Built-in connectors run in-process (`pkg/plugin/connector/builtin`) and pass
`opencdc.Record` values through; standalone connectors run over gRPC
(`pkg/plugin/connector/standalone`). Since v0.21 the structured values in a record cross a standalone
boundary exactly, via protocol v3 (`conduit-connector-protocol` v3 carrying the typed `opencdc.v2`
record, negotiated per peer): `int64`, `uint64`, `[]byte` and decimals keep their type and value, with
no 2^53 rounding, no `[]byte`→base64, no NaN/±Inf→string. A peer that negotiates only protocol v2
keeps `opencdc.v1`, where an integer outside ±(2^53−1) is refused loudly rather than rounded
(see [Guarantees](guarantees.md#guarantee-6--the-plugin-boundary-never-silently-mangles-values)).

**Destination write and ack.** `connector.Destination.Write` (`pkg/connector/destination.go`) sends the
records over the plugin stream; `connector.Destination.Ack` receives the plugin's acknowledgments in
write order. A destination ack is the moment a record counts as durably handled downstream.

**The checkpoint (ack back to the source).** `connector.Source.Ack` records the new position and hands
it to the persister (`pkg/connector/persister.go`), which batches writes and debounces them at 1 s or
10,000 positions. The count is positions, not calls: a source ack passes the number of positions in the
acked batch, and the threshold is crossed with `>=` because batch sizes do not divide it evenly. The plugin is
told about the ack **only after** that write has flushed durably
(`Source.onPersistFlushed`, then the per-source delivery goroutine `deliverDeferredAcks`), so a plugin
that frees upstream data on ack (a Postgres slot advancing its LSN) can never get ahead of Conduit's
own checkpoint. This is invariant 1 at the source end, and the persist-then-rename/transaction write is
invariant 5. See
[`20260723-source-ack-persist-ordering-fix`](../design-documents/20260723-source-ack-persist-ordering-fix.md).
"Flushed durably" holds against a power loss only under the conditions in
[Guarantees](guarantees.md#durability-conditions-for-the-position-store): the store refuses to open
(`store.durability_unsupported`, `store.not_durable`) where it cannot commit durably, and
`db.allowUnsyncedCommits` opts out of it.

The held-but-not-yet-delivered acks are bounded: `Source.Ack` waits once 40,000 positions or 128 MiB of positions
are held for the plugin (`admitAck`, `DefaultSourceAckBacklogLimit`, `DefaultSourceAckBacklogBytes`), on both
engines. See [Guarantees](guarantees.md#memory-and-in-flight-bounds).

## v1: a graph of nodes, one message per record

`Service.buildNodes` (`pkg/lifecycle/service.go`) builds one graph per pipeline out of
`pkg/lifecycle/stream` nodes. Nodes are goroutines connected by channels; each record is a
`stream.Message` that carries its own ack and nack handlers, so the ack travels backwards through the
same objects that carried the record forwards.

```mermaid
flowchart LR
    subgraph per source
        SN[SourceNode] --> SA[SourceAckerNode] --> SM[metrics] --> SPR[source processors]
    end
    SPR --> FI[FaninNode]
    FI --> PPR[pipeline processors]
    PPR --> FO[FanoutNode]
    subgraph per destination
        DPR[destination processors] --> DM[metrics] --> DN[DestinationNode] --> DA[DestinationAckerNode]
    end
    FO --> DPR
    SA -. nack .-> DLQ[DLQHandlerNode]
```

Forward path:

1. `SourceNode` calls `Source.Read`, wraps each returned record in a `Message` and sends it downstream.
   It keeps reading while the channels accept messages; nothing in the engine limits how many are open
   at once (see [Guarantees](guarantees.md#known-gaps)); the only bound on this path is the source ack backlog.
2. `SourceAckerNode` registers the ack and nack handlers on the message and an entry in an ordering
   semaphore, then forwards it.
3. Processor nodes transform, filter or split. `workers > 1` wraps a processor in a `ParallelNode` that
   reassembles results in dispatch order.
4. `FaninNode` merges the sources; `FanoutNode` sends a copy per destination and counts the votes.
5. `DestinationNode` writes **one record per `Write`** and passes the message to
   `DestinationAckerNode`, which runs `Destination.Ack` on its own goroutine and matches each ack to the
   next message in its queue.

Backward path:

- A destination ack acks the message. `FanoutNode` waits for every destination; the first nack wins.
- When the message is acked, the `SourceAckerNode` handler takes its turn in the semaphore (so acks reach
  the source in read order — invariant 4), calls `Source.Ack`, and reports the ack to the DLQ window.
- When it is nacked, the handler asks the `DLQHandlerNode`. If the nack window still has room, the record is
  written to the DLQ destination and then acked to the source. If not, the handler returns an error and
  the pipeline stops; a non-fatal error sends the run to recovery.

Stop: `SourceNode.Stop` asks the plugin to stop (`Source.Stop` returns the last position it produced) and
injects a control message. The node returns after emitting that position, the channels close
downstream-wards, and `SourceNode` waits for its open-message tracker, i.e. for every in-flight message to
be acked or nacked end to end, before it calls `Source.Teardown`.

## v2: one worker per source, a bounded number of records in flight

`Service.buildRunnablePipeline` (`pkg/lifecycle-poc/service.go`) builds one `funnel.Worker` per source and
one shared `funnel.Sink` for everything after the sources. The worker is a loop over tasks; there are no
goroutines or channels between them.

```mermaid
flowchart LR
    subgraph worker per source
        ST[SourceTask] --> SPT[source processor tasks]
    end
    subgraph "shared sink (serialized by sharedMu)"
        PPT[pipeline processor tasks] --> B1[destination branch 1]
        PPT --> B2[destination branch M]
    end
    SPT --> PPT
    W[Worker.Do loop] -. drives .-> ST
    B1 -->|votes| MA[multiAckNacker]
    B2 -->|votes| MA
    MA --> RA[runAckNacker] --> WA[Worker.Ack / Nack]
    WA -->|Ack positions| SRC[connector.Source]
    WA -. nack .-> DLQ[pipeline DLQ, shared by every worker]
```

One pass of `Worker.Do`:

1. `SourceTask.Do` calls `Source.Read` and gets a batch: up to the plugin's `sdk.batch.size`. Since SDK
   v0.18 the default is 100 with `sdk.batch.delay` 0 (adaptive drain: the SDK blocks for the first record and
   returns whatever else it has already queued, with no timer), so a busy source delivers up to 100 records
   per pass and a sparse one delivers one. Postgres and S3 sources pin 0 and 0 and keep their own batching;
   `sdk.batch.size: 0` with `sdk.batch.delay: 0` restores one record per read for any connector.
2. Source processor tasks run on the batch. A processor may filter records or split one into several.
3. The pass enters the shared sink under `sharedMu`, which is what serializes N sources onto one set of
   destinations. Pipeline processors run, then the batch fans out to each destination branch.
4. The destination task writes the batch. With **one destination** the task is pipelined
   (`DestinationTask.SetPipelined`): a flusher goroutine writes and an acker goroutine reads acks, so the pass hands
   the batch over and the worker reads on while earlier records are unacked, up to `writeCredit()`
   (4 x the batch size, 12,000 by default). At the bound the engine stops sending and reading, and a destination that
   acks nothing for one minute there fails the run with `pipeline.destination_withheld_acks` (#3498, #2990;
   `pkg/lifecycle-poc/funnel/destination_ahead.go`). With **fan-out** (several destinations) the task is
   synchronous: `DestinationTask.Do` calls `Destination.Write` and then `Destination.Ack` until every position has an
   ack, and **the pass does not return until then**, unless the destination batches: then
   `DestinationTask.doBuffered` (`funnel/destination_batch.go`) returns `errBuffered` and the worker reads on until the
   buffer reaches the effective batch size or the flush timer fires. The synchronous stop-and-wait
   fails with the
   same code after a minute
   without an ack, with no write-ahead bound in the message.
5. Votes go to `multiAckNacker`, which tracks ack/nack per original source position, not per batch
   (ADR [`20260731-archv2-fanout-ack-model`](../architecture-decision-records/20260731-archv2-fanout-ack-model.md)).
   A position is acked when every branch acked it; the first nack decides the outcome (invariant 3). A
   position becomes terminal only once every branch has voted, for a nack as for an ack
   (ADR [`20261103-archv2-fanout-nack-waits-for-every-vote`](../architecture-decision-records/20261103-archv2-fanout-nack-waits-for-every-vote.md)).
   It releases the leading run of terminal positions to the parent in source order (invariant 4). Because
   every branch votes in source order, this order also holds across batches while a batching destination
   still holds an earlier one. The cost: a record a sibling nacks reaches the DLQ only when the batching
   destination flushes, and with the default DLQ the pipeline fails only then. With `sdk.batch.delay` that is
   bounded by the destination's flush timer (below); with `sdk.batch.size` alone on a quiet source it is not;
   see [the runbook](../operations/archv2-destination-batching.md#fan-out-a-nack-waits-for-the-batching-destination).
   A release to the parent that fails is final: a later vote returns the same error and never retries it,
   so a record is not written to the DLQ twice. A second vote from the same branch is refused as a bug.
6. `runAckNacker` holds back the position of a record that a processor split until every piece is terminal
   (invariant 1 for split records).
7. `Worker.Ack` calls `Source.Ack` with the released positions. `Worker.Nack` writes the nacked records that
   the DLQ window accepts to the pipeline's DLQ and acks those to the source. If the window cannot take all of
   them it returns an error, and the rest stay unacked and are redelivered.

On a fan-out pipeline with non-batching destinations the loop reads again only after step 7, so a worker has at most one
batch in flight; with a batching destination it reads on until the buffer reaches the effective batch size. On a
single-destination pipeline the acks of step 7 are released by the destination's acker, behind the reads, and the
amount unacked is bounded by the write-ahead credit of step 4. In both cases the stream of acks to the source is
ordered, because positions are released as an in-order prefix.

The DLQ is **one per pipeline**, not one per source: `Service.buildDLQ` (`pkg/lifecycle-poc/service.go`) builds one
`funnel.DLQ`, named `<pipeline id>-dlq` as on the classic engine, and hands the same instance to every worker. Its
nack window and threshold are pipeline-wide (a threshold of K tolerates K nacks, not K x sources, #3500), and its
writes go through one connector instance one at a time (`DLQ.writeMu`), so a target that is unsafe for several
writers cannot interleave records (#3501, #3508). Its `Open` and `Close` are reference counted across the workers,
and the pipeline closes it after the shared sink, so a record the sink's last flush nacks still has a DLQ to go to
(#3627). A record nacked after its source was torn down is written to the DLQ but its source ack is rejected, so it
replays on restart and can appear in the DLQ twice; DLQ entries are at-least-once.

A destination that batches (`sdk.batch.size` above 1 or `sdk.batch.delay` above 0) buffers the batch
instead of writing it in step 4, and the worker reads on without acking it. The engine owns that batching
(#3321): it resolves each key from the pipeline config, else from the connector specification's default (S3
declares 1000 / 1 s), and configures the connector with `0` for each key that would turn the connector SDK's
own batcher on, so the connector acks every write when it is written. A connector batcher behind the engine
would hold back the acks the worker waits for. The classic engine passes the settings through unchanged and
lets the SDK batch. The buffer is written when it
is full, when the pipeline stops, or `sdk.batch.delay` after its first record: a one-shot timer armed by
that record (#3231, design
[`20261103-archv2-destination-batch-timing`](../design-documents/20261103-archv2-destination-batch-timing.md)),
so a source that goes quiet still gets its tail written and acked. With one destination the timer hands
the buffer to the flusher goroutine, which does every write and source ack in order. With several it
flushes while holding the processing lock of every worker that feeds the destination, so its source acks,
including a sibling's nack whose last vote that flush casts, never run during a pass. With
`sdk.batch.size` and no delay there is no timer, as in the connector SDK, and the start logs
`pipeline.archv2_destination_batch_unbounded_wait`.

Stop: `Worker.Stop` waits for the in-flight batch (it takes the processing lock the pass holds), sets the
stop flag, drains the batching destinations while the source can still be acked, then tears down the
source, which is what unblocks a `Read` that is parked. `Do` returns nil on
the next check. The shared sink is closed once, after every worker has exited
(`Sink.Close`, invariant 1 and 3), because closing it earlier would tear down a destination a sibling is
still writing to. The process-exit stop is `Service.Shutdown` (`pkg/lifecycle-poc/shutdown.go`), which does not wait
for that graceful stop to succeed: it arms a forced stop first, because `Worker.Stop` parks behind a destination that
never acks. The budget is `shutdown.timeout` (default 30 s); the forced stop fires at five sixths of it (25 s by
default), everything Shutdown started is joined before it returns, and a stop that was forced returns
`lifecycle_v2.shutdown_forced`, so `conduit run` exits 1. A forced stop acks nothing; what was unacked replays
(invariants 1, 3 and 7; #3482, #3628, runbook [Forced stop at shutdown](../operations/shutdown-forced.md)). On the
classic engine the runtime calls `StopAll` and `Service.Wait` inside the same `shutdown.timeout` budget
(`registerCleanupV1`), which only bounds how long the process waits.

## What happens on a processor error

A processor reports a failed record by returning an `sdk.ErrorRecord` (an error, not a record) from
`processor.RunnableProcessor.Process` (`pkg/processor/runnable_processor.go`); a record it drops
intentionally is an `sdk.FilterRecord`, which is an ack, not an error. On an `ErrorRecord` the engine
nacks the record it holds, which routes it to the DLQ: if the DLQ window has room the record is written
to the DLQ destination and then acked to the source; if the window cannot take it the run ends and the record
stays unacked (invariant 3). What the pipeline does next depends on the engine and on the cause:

- A processor that **panics** is recovered at the processor node boundary on both engines (`panicguard.Call`, #3478).
  The record or batch of the call is nacked with `processor.panic`, so the DLQ policy applies. The pipeline then
  degrades whether or not the DLQ took the record (on v2, at the next batch), because the processor's state is
  unknown and it is never called again. Under the default DLQ the code is on the closed engine-fatal list
  (`pkg/lifecycle/enginefatal`), so the pipeline degrades at once. On v2 a batch call cannot name the record that
  panicked, so every record of the call is nacked. Runbook [Processor panic](../operations/processor-panic.md).
- A processor with the **batch surface** (`sdk.BatchProcessor`, `ProcessBatch`, processor SDK v0.10.1) is called once
  for the whole batch and must answer with exactly one outcome per record, in input order. Both engines call it through
  `RunnableProcessor` (`invoke`); the classic engine passes a batch of one. A result of the wrong length is a processor
  bug: nothing in it is used, every record of the call is nacked with `processor.batch_contract_violation`, and the
  processor is unusable like one that panicked (engine-fatal under the default DLQ). The same code rejects a result of
  any processor with more entries than records, which used to panic arch-v2 out of range. An error return from
  `ProcessBatch` is a failure of the whole batch, not of any record: on v2 the batch is neither acked nor nacked and is
  replayed under the error recovery (`processor.batch_failed`), at most 3 times with the retry bound off, then the
  pipeline degrades with `processor.batch_replay_exhausted`; on classic it is a nack of the one record. An error
  record at one index nacks that record only. Processors without the batch surface keep `Process` and today's
  behavior. Runbook
  [Processor batch contract](../operations/processor-batch-contract.md), design
  [`20261016-processor-batch-api`](../design-documents/20261016-processor-batch-api.md).
- Any other `ErrorRecord` a DLQ does not take: on the **classic engine** the processor node returns a fatal error
  (`pkg/lifecycle/stream/processor.go`, `handleProcessedRecord`) and the pipeline degrades. On **v2** it is a nack
  like a destination failure: under the default DLQ the pipeline goes `Recovering`, restarts from the last durable
  position and reads the record again.
- That recovery loop has an optional bound. `pipelines.error-recovery.max-same-record-retries` (default `-1`, off)
  counts, per source, recoveries after a nack in which the source acked no new record. Past the configured value
  (1 or more) the pipeline degrades with `pipeline.record_recovery_exhausted`; nothing is acked or dropped
  (`pkg/lifecycle/recoverytrack`, #3484, #3521; runbook
  [Pipeline cycling in Recovering](../operations/pipeline-recovering.md)).

The record that reaches the DLQ is the record the engine holds, so a processor that edits its input and
then errors must not be able to corrupt that copy. Input isolation closes exactly that hole
([#3153](https://github.com/ConduitIO/conduit/issues/3153), design
[`20261015-processor-input-isolation-for-dlq`](../design-documents/20261015-processor-input-isolation-for-dlq.md)):
`RunnableProcessor.Process` deep-copies each input record (`opencdc.Record.Clone`) before invoking the
plugin, so a mutating-then-failing processor (for example `custom.javascript`, or a built-in that edits
shared maps before failing) only ever sees a copy. The engine's record — the one it nacks and writes to
the DLQ, and the one sibling branches still see — is untouched by construction (invariant 6). Standalone
(WASM) processors already cross their boundary serialized, which is a copy by construction; built-ins pay
one deep copy per record per invocation.

The DLQ writer differs by engine: v1 writes `msg.Record.Map()` through `pkg/lifecycle/stream/dlq.go`, v2
writes the batch record through `pkg/lifecycle-poc/funnel/dlq.go`. Both engines have one DLQ per pipeline.

## What happens on a destination failure

`connector.Destination.Write` returns an error, or `Destination.Ack` returns an ack with an error set.
Either way the engine nacks the record: with a tolerant DLQ it goes to the DLQ and the pipeline keeps
running; without one the pipeline halts, and the record is not acked, so a restart redelivers it. The
failure is never turned into a silent drop (invariant 3), and it is never acked (invariant 1).

On v2 a batching destination with a single branch writes on a flusher goroutine while the worker reads ahead,
so a failed write or ack there does not return through the pass. The flusher records it as the task's flush
error, and nothing queued behind it is written or acked. It also reports the error to the run
(`DestinationTask.reportFlushFailure`, read by `Worker.WatchConnectorErrors` next to the connectors' own
`Errors()` channels), so the run fails even when the source is idle and the worker is parked in `Read`. The
error is wrapped, not rebuilt, so a fatal one stays fatal. The same holds for a write the flush timer starts on
a fan-out pipeline. The run's cancellation, a source that was already torn down, and a drain that could not
reach the flusher, or whose flush failed because the stop deadline ended, are not reported: in those the
worker is already going away and the records replay.

Backpressure is where the two engines differ, and it is a behaviour to plan around, not a bug:

- **v2, one destination** writes ahead of the destination's acks, up to 4 x the batch size records written and
  unacked (12,000 by default), then stops sending and reading. A destination that holds its acks (for example one
  that buffers until it has a full batch) makes progress as long as it holds no more than the bound; past it, and
  with no ack for one minute, the run fails with `pipeline.destination_withheld_acks` and the unacked records replay
  (`funnel/destination_ahead.go`, #3498).
- **v2, fan-out** without batching is stop-and-wait: the worker writes a chunk and does not return until every position
  is acked; with a batching destination it buffers up to the effective batch size first (`doBuffered`). A
  minute without an ack fails with the same code. v2 also bounds
  retries (`maxRetryAttempts` / `maxRetryStall` in the funnel worker) so a non-converging batch fails rather than
  spinning forever.
- **v1** keeps reading while the channels accept messages and relies on the plugin boundary for
  backpressure — channels for built-ins, gRPC flow control for standalone connectors. There is no engine
  bound on records in flight.

Both engines bound the acks held for the source plugin (40,000 positions or 128 MiB; see above). A stop with a
destination that never acks is bounded at the process level: v2 forces it at five sixths of
`shutdown.timeout`, and the drain ends by the full budget (the position flush and database close follow it, outside
the budget), with `lifecycle_v2.shutdown_forced`; v1 stops waiting at the full budget (30 s by default). A poison record
looping under the default DLQ is bounded only when `pipelines.error-recovery.max-same-record-retries` is set (off by default,
[#2997](https://github.com/ConduitIO/conduit/issues/2997)). See [Guarantees](guarantees.md#known-gaps).

## What happens on a crash

The persisted position is the checkpoint. `Source.Ack` writes the new position to the persister, and the
persister commits it in a transaction (`persister.writeAttempt`), so a crash leaves the old position or
the new one, never a torn write (invariant 5). Because the plugin ack is deferred until after that write
flushes (`Source.onPersistFlushed`), a crash in the window before the flush means the plugin was never
told to commit past the position either — the upstream still holds the data, and on restart the source is
opened from the last durable position (`Source.open` passes `state().Position`) and redelivers. The result
is at-least-once: duplicates are possible, gaps are not (invariants 1, 2 and 3).

That holds against a power loss, not only a process crash, only when the store's commit reached stable storage.
Conduit refuses to start where it cannot know that: Badger on a volume without `F_FULLFSYNC` fails with
`store.durability_unsupported`, and Postgres as the state store with `fsync=off` or `synchronous_commit=off` fails
with `store.not_durable`, both before any position is written. `db.allowUnsyncedCommits: true` (Badger and SQLite)
removes the guarantee for a power loss: a commit survives a process crash but not a power cut, and after one Conduit
can resume from a position older than the one it already acknowledged upstream, which loses records on a source that
cannot replay below its acknowledged point. See
[Durability conditions](guarantees.md#durability-conditions-for-the-position-store) and the runbook
[Durable state commits](../operations/durable-state-commits.md).

The SIGKILL tests in [`tests/chaos`](../../tests/chaos) kill a real child process mid-snapshot,
mid-batch and mid-position-write and assert no gap on recovery; the acceptance suite v2 cases `DST-04`
and `SRC-03` (seven kills) prove the same at the connector boundary
([`20261013-acceptance-suite-v2`](../design-documents/20261013-acceptance-suite-v2.md)).

## Where the engines differ in behaviour

Differences found while building the test kit ([#3027](https://github.com/ConduitIO/conduit/pull/3027)) and in
the existing parity work. None is a bug on its own; each matters to anyone moving a pipeline between engines.

| Behaviour | v1 | v2 |
| --- | --- | --- |
| Source returns `io.EOF` | pipeline error: `source stream was stopped unexpectedly` | that source ends gracefully; siblings keep running |
| Position on a DLQ record | a message ID | the source position; the original record is also in the payload |
| Destination that acks only when it has a full batch (SDK batching, delay 0, reads smaller than the batch) | works: the next record is written without waiting | single destination: works up to the write-ahead bound (4 x batch size), then `pipeline.destination_withheld_acks`; fan-out: fails after a minute with the same code |
| Processor `workers > 1` | honoured, order preserved | ignored |
| Records read ahead of a destination that holds its acks | unbounded in the engine | single destination: 4 x batch size written and unacked; fan-out: one batch, or up to the effective batch size for a batching destination |
| SIGTERM with a destination that never acks | waits up to `shutdown.timeout`, then the process exits | forced stop at five sixths of `shutdown.timeout`, the drain ends by the full budget (position flush and database close follow it), exit code 1 with `lifecycle_v2.shutdown_forced` |
| Poison record with the default DLQ (window 1, threshold 0) | destination write or ack errors loop in `Recovering`; a processor error is fatal and degrades the pipeline | every nack type loops in `Recovering` ([#2997](https://github.com/ConduitIO/conduit/issues/2997)); both engines degrade at once on an engine-fatal code such as `processor.panic`, and on `pipeline.record_recovery_exhausted` if `pipelines.error-recovery.max-same-record-retries` is set |
| DLQ | one per pipeline | one per pipeline, shared by every source's worker |

## Where to look next

- [Guarantees](guarantees.md): what each engine promises and which test enforces it.
- `pkg/lifecycle/stream/doc.go` for the v1 message states; `pkg/connector/doc.go`,
  `pkg/processor/doc.go`, `pkg/plugin/doc.go` and `pkg/schemaregistry/doc.go` for the layer around them.
- [`docs/package_structure.md`](../package_structure.md) for the wider package layout.
- [`CONTRIBUTING.md`](../../CONTRIBUTING.md#changing-a-pipeline-engine) before changing either engine.
