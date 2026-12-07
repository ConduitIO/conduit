# arch-v2: a destination that withholds acks, and a SIGTERM that must still exit

## Summary

Issue #2990 reports two liveness gaps on arch-v2. Both were reproduced on `origin/main` (362d610c).

1. **SIGTERM hangs while a destination withholds acks.** Fixed in this change. The runtime called
   `StopAll(ctx, false)` synchronously, with a context that has no deadline, and only then started the
   forced-stop escalation. `Worker.Stop` waits for the worker's processing lock, which is held across a
   destination write and its acks, so a destination that never acks parks the graceful `StopAll` forever and
   the escalation never starts. Measured with the real binary: no exit 50 s after SIGTERM, where the exit
   timeout is 30 s. With the fix the process exits 25 s after SIGTERM.
2. **A non-SDK destination that buffers can still stall the pipeline.** Reproduced, **not fixed here**. The fix
   is a design decision with a memory/liveness trade-off (or a connector-protocol change), so this document
   stops at the options and a recommendation. A decision from DeVaris is needed before code.

Neither gap loses or duplicates a record. Nothing is acked upstream in either case, so everything replays on
restart (invariants 1 and 3 hold).

## Context

arch-v2's destination task writes a chunk and then reads acks until every record of that chunk has one
(`funnel/destination.go` `writeChunk`, `funnel/destination_batch.go` `writeChunks`). The next chunk is not
written, and the next source read does not happen, until then.

For an SDK destination this is covered: the funnel batches the destination's writes itself and configures the
plugin not to batch (`20261017-funnel-destination-batching.md`,
`20261103-archv2-destination-batch-timing.md`), and `sdk.batch.delay` bounds a partial batch. The dead letter
queue is not wired through that path and is refused at start when it sets `sdk.batch.*` (#2979).

What remains is a destination the funnel cannot configure: one that holds records across `Write` calls and
acks only when it has seen N of them, or when its own trigger fires. The engine cannot send that trigger.

### Reproduction (in-process harness, `pkg/internal/enginetest/engines`)

The harness already carries cases for this, skipped on v2 with a pointer to #2990. Un-skipped on `origin/main`:

| test | v2 result |
| --- | --- |
| `TestLiveness_DestinationBatchingBehindSingleRecordReads` (destination holds until 100, source reads 1) | no record acked in 20 s (context deadline), stalls until the test gives up |
| `TestInvariant1_WithSDKBatching_AckOnlyAfterDestinationAck/partial-batch` | no second `Write` ever arrives while the first write's acks are outstanding, so `WaitDelivered(5)` times out at 20 s |
| `TestInvariant7_GracefulStopWithWithheldAcksIsBounded` | `Stop` blocks to the end of its context (5 s here) and the run does not end; `Wait` also times out. Source acked: 0. v1 fails the same assertion. |

A probe on v2 (synchronous and batching destination tasks, ack gate closed, `Stop` with a 3 s context):

- `Stop` returned at 3.000 s with `context deadline exceeded`. It never acquired the processing lock, so the
  stop was never armed and the source was not torn down.
- `Kill` (context cancel) then ended the run: source and destination torn down, 0 source acks, 1 (synchronous)
  or 100 (batching) records written and never acked.

Those two assertions, "Stop returns inside the bound" and "the run ends", cannot hold for an engine-level
`Stop(ctx)` whose caller supplies the bound: returning before ctx expires needs the engine to invent its own
deadline. The bound belongs to the caller. That is the first fix below, and the harness test keeps its skip with
the reason updated.

## Decision 1 (implemented): bound the exit by arming the forced stop first

`Service.Shutdown(ctx, timeout, onWait)` (new, `pkg/lifecycle-poc/shutdown.go`) replaces the sequence in
`Runtime.registerCleanupV2`:

1. arm the forced stop: after `timeout` minus one sixth, call `StopAll(ctx, true)`;
2. in a goroutine, call `StopAll(ctx, false)`, the graceful request;
3. `Wait(timeout)`.

The forced stop is armed before the graceful call and does not depend on it returning. Cancelling the run
releases the worker the graceful stop is parked on, so the graceful call then completes too. The process exits
within `exitTimeout` (30 s) whatever a destination does. The progress log lines and the close-on-return of the
escalation goroutine are unchanged in behaviour; the escalation goroutine is now stopped by `Shutdown`
returning.

### Behaviour change: the drain is now capped at 25 s

This is a change, not a no-op. Before, a slow graceful drain ran for the graceful `StopAll`'s own unbounded
duration, and the forced stop was armed only after it returned, so the total was that duration plus up to 25 s.
Now the total from SIGTERM is 25 s: the forced stop fires at the start of the last of six steps of the
hard-coded `exitTimeout` constant (`pkg/conduit/runtime.go`, 30 s, not configurable), whatever the drain is
doing. A healthy pipeline whose drain takes longer than 25 s (a large buffered batch, a slow bulk insert) is
therefore force-stopped. Nothing is acked early: the source is acked only after the destination's ack, so the
records not yet acknowledged downstream stay unacked and replay on restart (at-least-once, as after `kill -9`).
The cost is duplicate delivery and an unclean checkpoint for those records, on a pipeline that was making
progress. Operators with drains longer than 25 s need a configurable exit timeout, which this change does not add.

Invariants: nothing here acks. A drain that finishes inside 25 s is unaffected (the graceful stop completes first, the
escalation goroutine is stopped, no forced stop is issued). A wedged one ends by the existing forced stop,
whose semantics (cancel the run, tear down, replay) are those of `kill`.

### Alternatives considered

- **Give `Worker.Stop` its own drain deadline.** Rejected. There is no safe default and a configuration knob is
  a public contract. `exitTimeout` is already the deadline operators size their termination grace period to.
  Note that the chosen fix also cuts off a slow but progressing drain at 25 s (see "Behaviour change"); the
  difference is that the cap is the existing process-level constant, not a new one.
- **Bound only the graceful `StopAll` context (`WithTimeout`) and keep the sequence.** Rejected. It still
  delays the escalation by the whole bound, so the total becomes bound + exitTimeout, not exitTimeout.
- **Make `Stop` non-blocking on the processing lock.** Rejected. The lock is what stops `Stop` from
  interleaving with a batch in flight (`Worker.Stop`, invariant 1/7 notes); removing the wait trades a hang for
  a race on the ack path.

### Failure modes

| situation | outcome |
| --- | --- |
| destination withholds acks, SIGTERM | graceful stop parks; at 25 s the forced stop cancels the run; exit at about 25 s; the held records are unacked upstream and replay |
| healthy pipeline whose drain takes longer than 25 s | force-stopped at 25 s after SIGTERM; nothing is acked early (invariant 1) and the records not yet acknowledged downstream replay on restart (invariant 3). See "Behaviour change" |
| graceful stop completes before 25 s | `Wait` returns, `Shutdown` returns, the escalation goroutine exits without forcing |
| a second SIGTERM | unchanged: hard `os.Exit` (`CancelOnInterrupt`) |
| graceful `StopAll` still running after the forced one | it ends when the run is cancelled; its error is logged. It cannot outlive the process |

### Upgrade / rollback

No persisted format, config key, error code or protocol field changes. Rollback is a revert of
`Runtime.registerCleanupV2` and `Service.Shutdown`. The classic engine's cleanup is untouched.

### Observability

The existing "waiting for pipelines to stop running (time left: ...)" lines still appear every five seconds, and
the final "some pipelines did not stop in time" or "stopped with an error" lines are unchanged. A forced exit
shows as the pipeline ending with the `force stop` fatal error. No new alert is needed.

## Decision 2 (needs DeVaris): a destination that buffers and withholds acks

The task is a liveness gap, not a loss: the stalled pipeline holds records unacked and replays them. It is
still a stall, and "documented limitation" is not an acceptable resolution under the October 2026 rules for a
data-loss gap; this one is liveness, so the options below are real choices, not deferrals. None is implemented.

The engine cannot know a non-SDK destination's flush threshold. Any in-engine fix is therefore a bound on how
many records may be outstanding (written, unacked), and a destination whose threshold exceeds the bound still
stalls, now visibly instead of silently.

### Option A: read acks on their own goroutine, bounded write-ahead (what #2990 asks for)

`DestinationTask` writes continuously while a second goroutine reads acks and maps them, FIFO by position, onto
the outstanding writes. At most W records are outstanding; the writer blocks beyond that. Source acks still
happen only after the owning acks arrive (invariant 1), in source order (invariant 4).

- Fixes any destination whose threshold is at most W.
- W costs memory: outstanding records are held until acked. A natural W is the existing bound
  `(maxInFlightFlushes + 2) x effectiveBatchSize` (default 5 x 3000 = 15000 records). That bound is what the
  funnel already accepts for SDK batching.
- A destination whose threshold exceeds W stalls exactly as today. It needs a coded stall error
  (`pipeline.destination_withheld_acks`, with the destination id, the outstanding count and the config path of
  the batch settings) after no ack for a bounded time, which is a new config key or a fixed engine constant.
- Touches the write/ack ordering core of `destination.go`, `destination_batch.go`, the shared-destination
  fan-out path and drain. It needs its own design pass (ack matching across writes, partial acks spanning
  writes, drain under outstanding writes, poisoning) and the chaos and guard work that goes with a Tier 1
  change to that path. It is the largest item on the list and should not be bundled with the shutdown fix.

### Option B: a flush request in the connector protocol

The engine sends a flush request when it has nothing more to write and acks are outstanding, and a destination
answers by flushing. It fixes the problem for every threshold and needs no memory bound. It is a change to
`conduit-connector-protocol` and every destination SDK, so it needs the versioning discussion CLAUDE.md
requires, and it does nothing for destinations that do not implement it. Not started.

### Option C: stall detection only

Fail closed with the coded error when a write's acks do not arrive within a bound, without decoupling. It turns
a silent stall into a loud one but also kills a destination that is merely slow, and the bound is a new config
key. A fallback for destinations above W under option A, not a fix.

### Recommendation

A, with the coded stall error from C as its fail-closed edge, as a separate design and PR. B only if the
destinations that matter are ones we control the SDK of, and then in addition to A, not instead of it. Decision
needed: A or B, and whether W reuses the existing in-flight bound or gets a configuration key.

## Decision 2 as implemented: option A, with the in-flight bound and a stall error

DeVaris chose option A, the existing in-flight limit as the bound, no new configuration key, and a coded stall error.
Implemented in `pkg/lifecycle-poc/funnel/destination_ahead.go`.

**Mechanism.** The pipelined destination task's flusher goroutine is now the writer: it sends each flush with
`Destination.Write` and does not wait for acks. A second goroutine, the acker, calls `Destination.Ack`, maps the acks
first-in first-out onto the records written (a response can span flushes), marks per-record nacks, and completes flushes
in order: when every record of the oldest flush has its ack, it releases that flush's source acks and nacks
(`ackPending`, unchanged) and its drain barriers, then frees the flush's slot in `outstanding`. The flusher is still the
only caller of `Write` and the acker the only caller of `Ack`; the acker is the only goroutine that issues source acks,
as the flusher was, so source order is unchanged (invariant 4). The acker only starts a receive for records whose `Write`
returned.

A task with no batching of its own (`sdk.batch.size` <= 1, no delay: the file, Kafka, log and Postgres destinations by
default, and any connector the engine does not batch) now also uses the flusher when the pipeline has a single
destination, with one flush per source batch (`flushEach`, set by `SetPipelined`). Without this the unbatched
synchronous `Do` still holds the worker until every ack arrives, and the case in #2990 (one record per read) is not
fixed. A fan-out keeps the synchronous task, as before.

**Coalescing.** A flush per source batch costs two goroutine hand-offs per record when the source reads one record at a
time and the destination is instant (0.53x on the zero-latency one-record shape of `make bench-engine-ab`). While the
writer is busy, source batches now pile up in the task's pending buffer and the writer takes them as one flush when it
finishes (`nextCoalesced`), up to `effectiveBatchSize` records, which is also the read-ahead's memory bound. The trigger
is writer idleness, never an ack, so a destination that withholds acks still receives every record. Because a flush can
now hold many source batches, the acker releases a flush's source batches as their own records are acked, in order,
instead of only when the whole flush is acked.

**The synchronous path.** A fan-out destination and the dead-letter queue still write a chunk and wait for its acks. They
now fail with the same `pipeline.destination_withheld_acks` when that wait sees no ack for the stall timeout (`ackOrStall`),
so no destination shape stalls without an error. A fan-out destination that holds acks for longer than a minute by design
(an `sdk.batch.delay` above one minute) is failed by it; that is the cost of not writing ahead there.

**Bound.** At most `(maxInFlightFlushes + 2) x effectiveBatchSize` records (12,000 for an unbatched destination, 4 x
`sdk.batch.size` otherwise) may be written and not yet acked. The writer waits for credit before each `Write`; a chunk
always fits when nothing is outstanding. This is the in-flight limit the funnel already accepted for read-ahead. Memory
is the unacked source batches, which the engine held before as well, plus the flush channel.

**Stall.** When the writer waits for credit and no ack arrives for `destinationStallTimeout` (one minute, an engine
constant; `SetStallTimeout` exists for tests) the task fails closed with `pipeline.destination_withheld_acks`, naming the
destination, the outstanding count and the bound, with a suggestion to lower the connector's own batch settings. The
clock restarts on every ack. A destination that acknowledges anything inside the minute is slow, not stalled, and is
left alone. Any other failure (a write error, an ack error, a wrong position, an empty-ack flood, a source ack that is
refused) fails the task the same way.

**Failure modes.**

| situation | outcome |
| --- | --- |
| destination holds N records, N at most the bound | the engine writes N, the destination acks, progress |
| destination holds more than the bound | stall error after one minute; nothing acked for the held records; they replay |
| destination never acks | same, with the bound's worth of records written |
| destination slow, but acks within a minute | no error; the writer waits for credit |
| write fails with records outstanding | the task fails closed; every flush not complete is dropped and replays; flushes already complete were acked legitimately |
| ack for the wrong position, or more acks than records written | `failed to validate acks`; fails closed |
| SIGKILL with records written and unacked | they replay; the source position never passed the last acked record (invariants 1 and 3; `tests/chaos`) |
| SIGTERM | `Worker.Stop` drains through a barrier completed by the acker, behind every earlier flush; the exit is bounded by `Service.Shutdown` as in Decision 1 |
| an oversize record (over `connectors.max-receive-record-size`) | nacked when written, as before; it is never sent |

**Nack ordering.** An oversize record is nacked at write time, ahead of acks still in flight for earlier records of the
same flush. The nacks are marks on the source batch by index; the source acks and nacks still go out only when the whole
flush has its acks, in order, so which order the marks were made in does not change what the DLQ or the source sees.

**What it does not cover.** A fan-out destination does not write ahead; it fails with the coded error after a minute
without an ack instead (runbook: `docs/operations/archv2-destination-withheld-acks.md`).
`TestInvariant7_GracefulStopWithWithheldAcksIsBounded` is still skipped (Decision 1's follow-up).

**Upgrade / rollback.** No persisted format, config key or protocol field. A new error code. Rollback is a revert.

## Failure modes for the whole change

| question | answer |
| --- | --- |
| crash mid-operation | no data-path code changed; positions and acks are untouched |
| duplicate delivery | a forced stop replays what was written and not acked, as `kill -9` already does |
| out-of-order | not affected |
| malformed input | not applicable |
| disk full | not affected |

## Tests

- `pkg/lifecycle-poc/shutdown_test.go`: `TestService_Shutdown_WedgedDestination_IsBoundedAndForced` (real
  service, mock plugins, destination that never acks) and `TestService_StopAll_Graceful_WedgedDestination_DoesNotReturn`
  (the premise, measured).
- Guard `lifecycle-poc-shutdown-force-armed-before-graceful-stop`, killed by guardmut.
- `tests/chaos/sigterm_withheld_acks_test.go`: the real binary, arch-v2, a standalone destination whose `Write`
  never returns. Fails on `origin/main` (no exit in 50 s) and passes with the fix (exit at 25 s).

## Related

- #2990, #2979, #2971
- `20260704-graceful-shutdown-sigterm.md`
- `20261103-archv2-destination-batch-timing.md`
- `20261129-funnel-flush-on-idle-and-the-ack-floor.md`
- `20261130-bounded-source-ack-backlog.md`
