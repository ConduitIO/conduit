# Bounding the source ack backlog

## Summary

`connector.Source` holds every position that `Source.Ack` has admitted until the plugin has received it. Such a
position sits in `pendingAcks` until the persister confirms it is durable. It then sits in `deferredAckQueue` until
the delivery goroutine sends it. Nothing bounds the total. If a pipeline delivers records faster than the plugin
accepts acks, the backlog grows at the difference between the two rates. It keeps growing until the pipeline stops, or
until the process runs out of memory (#3446).

This change bounds that total. Each position is counted from the moment `Source.Ack` admits it until the delivery
goroutine is done with it. A call is admitted only if it fits under `DefaultSourceAckBacklogLimit` (40,000 positions).
Until it fits, the call waits, and it holds no lock while waiting. A call that is larger than the limit on its own is
admitted only when the backlog is empty. Both engines release the waiters when a stop is committed, and re-arm the
bound if that stop fails.

The resulting bound is exact. The count never exceeds `max(limit, largest single Ack)`. It does not depend on persister
timing or on batch configuration.

A pipeline whose plugin acks more slowly than records are delivered then runs at the plugin's ack rate, with bounded
memory. A pipeline whose acks keep up never reaches the limit.

This is a permanent guard, not a stopgap. Making acks cheaper (see the alternatives) raises the rate at which a
pipeline reaches the bound. It does not remove the need for one, because any plugin can ack more slowly than the
engine delivers.

Risk tier: **Tier 1** (ack path: `pkg/connector`, `pkg/lifecycle-poc/funnel`, `pkg/lifecycle/stream`).

## Context

### What we observed

The evidence comes from the v021-cdc-parity kafka arm: arch-v2, c6i.8xlarge, 175k ops/s offered, with postgres#479,
postgres#480 and #3444 applied. The raw data is in #3440 (80470de4), under `benchi/v021-cdc-parity/results-aws/`:

| run | ref | Conduit container memory |
| --- | --- | --- |
| `20261130T233046-profK-main` | main (67bc9d64) | flat, 202-222 MiB |
| `20261130T232423-profK-new-items123` | items 1-3 (ffe972a) | 376 MiB to 2.87 GiB; 26 MB of heap at exit |
| `20261130T233923-profK-midrun` | ffe972a with heap snapshots every 20 s (4ace146, not for merge) | 372 MiB to 2.07 GiB |

The mid-run snapshots show this:

- Live heap was 364 MB, then 605 MB, then 970 MB. Goroutines stayed at 53 to 56.
- 755 MB of the 970 MB are source positions. `json.Marshal` allocated them in `logrepl.(*CDCHandler).buildPositionAt`,
  and they were still held after their records had been delivered. Record payloads were not retained.
- The exit profile holds only 26 MB, because teardown drains the queue.

The profile does not show where the positions are held. We infer `deferredAckQueue` from the code: it is the only FIFO
on that path that holds only positions. These runs are diagnostic only (`PROFILE=1`, one round). None of their rates
is published.

### The mechanism

1. **`Source.Ack`** (`source.go:628-666`). It calls `preparePluginCall`. Under `Instance.Lock` it writes `State`
   (`:643`), appends `pendingAck{seq, positions}` under `ackMu`, and registers a `Persist`.
2. **The persister.** It flushes when 10,000 positions have accumulated across all connectors (`persister.go:32, 206`),
   or when a 1 s timer fires. The first `Persist` arms that timer. Each batch's callbacks run in their own goroutines
   (`persister.go:431-434`). `onPersistFlushed` moves every pending ack with `seq <= durableAckSeq` onto
   `deferredAckQueue` (`source.go:723-727`).
3. **`deliverDeferredAcks`.** One goroutine per source swaps the queue out (`source.go:796-800`). It sends each position
   set over the run stream, which is unbuffered in-process for built-in connectors.
4. **The SDK's `runAck`.** One goroutine per plugin calls `impl.Ack` once for each position.

Nothing makes stages 1 and 2 wait for stages 3 and 4. That is deliberate. Approach A2
(`20260728-snapshot-handoff-deferred-ack-deadlock.md`) moved the `Send` off the persister callback, so that a slow
plugin could not stall the process-wide flush (#2680). A2 put a queue between the two sides, but it did not bound it.

So the backlog grows by `(delivery rate - plugin ack rate)` positions per second.

- The ceiling is the Postgres plugin's per-position `Ack`. One `runAck` goroutine is measured in
  `20261130-cdc-position-encoding-and-the-ack-path.md`.
- The kafka arm on `main` delivers about 92k/s, which is under that ceiling.
- With the 8192 read size and the schema cache, it delivers about 140k/s (pass J1, #3440 at 9b0f7a52). That is over the
  ceiling.

### What this is not, and what it withdraws

This is not data loss. A position reaches `deferredAckQueue` only after it is durable (Invariant 1,
`onPersistFlushed`). After a kill, the plugin reopens from the durable position. The worst case is duplicates, never a
gap. It is still a defect: an unbounded queue on the data path ends in an OOM kill.

It withdraws one number. Pass J1's kafka figure, 140,183 rec/s (0.890 against Connect), appears in only these places:

- #3440;
- the pass J comments on postgres#479, postgres#480 and #3444;
- #3446.

It appears in no published page, release note or README. The kafka row of any results page waits for the post-fix run
that the implementation must deliver (see Regression gate).

### Constraints

- **Invariant 1.** No ack may move earlier.
- **Invariants 2 and 4.** The bound must not reorder acks that the engines serialize today. It need not order
  concurrent callers that are unordered today.
- **#2680.** The persister callback must not block on the plugin.
- **Snapshot handoff.** Postgres emits nothing until its snapshot-boundary ack is delivered. The wait must never
  depend on the plugin producing more records.
- **Stop.** Stopping a pipeline whose plugin has hung must take no longer than it does today. This holds in both
  engines.
- **2026-10 postmortem.** A failure on a decision path must not leave the guard silently off while the pipeline keeps
  running.

## Decision

### The count and the bound

`ackBacklog` counts every position from the moment `Ack` admits it until the delivery goroutine has finished with it.
That covers positions in `pendingAcks`, in `deferredAckQueue`, and in a `Send`.

```go
// DefaultSourceAckBacklogLimit bounds positions admitted by Source.Ack that the
// plugin has not yet received. See
// docs/design-documents/20261130-bounded-source-ack-backlog.md.
const DefaultSourceAckBacklogLimit = 40_000
```

A call with `n` positions is admitted when either condition holds:

- `ackBacklog + n <= DefaultSourceAckBacklogLimit`; or
- `ackBacklog == 0`. This lets a single oversized call through, but only when nothing else is in the backlog.

So, exactly, `ackBacklog <= max(DefaultSourceAckBacklogLimit, largest single Ack)`. The largest single `Ack` is:

- in the funnel, one source batch (the configured or adaptive `sdk.batch.size`);
- in the classic engine, one message.

The bound does not depend on the persister's thresholds, its timer, or how its callbacks interleave.

The limit must be well above the persister's count threshold (10,000). Otherwise a full backlog could consist entirely
of positions waiting for the 1 s timer, and every bundle would stall for a second. 40,000 leaves three bundles of
headroom. A unit test pins `DefaultSourceAckBacklogLimit >= 4 * DefaultPersisterBundleCountThreshold`, so a later
change to either constant cannot break this silently.

Counting from admission rather than from `onPersistFlushed` also bounds growth while persists are slow or failing (see
failure modes).

### Liveness: the count drains without new acks

A waiter needs the backlog to shrink. Every admitted position leaves the count without any further `Ack`:

- **Persisted.** The persister flushes on its count threshold or on its timer, which the first `Persist` armed.
  `onPersistFlushed` then queues the position. The delivery goroutine decrements the count after `deliverOneAck`
  returns, whatever the outcome: delivered, `io.EOF`, retries exhausted (escalated), or dropped in teardown.
- **Persist failed.** The position stays in `pendingAcks` (`source.go:691-699`). While the pipeline runs,
  `reportPersistError` fails it through `errs`. The stop then releases the waiters (below). Teardown does not reset the
  count: `ackFinal` turns the bound off for good once teardown starts, so leftover counted positions cannot hold
  anything up. The count is not decremented on a failed persist, because the position is still owed an ack once a later
  flush covers it.
- **Skipped in `onPersistFlushed`** because `deferredAckClosed` is set (`source.go:724`). The count is decremented
  there.
- **Admitted but not registered** (`preparePluginCall` or `Persist` fails after admission). `Ack` decrements what it
  added before returning the error.

### The wait

The admission check, the increment, the release check and capturing the wake channel all happen under one `ackMu`
hold. That closes the lost-wakeup window. Because admission and the increment are one step, two callers cannot both
pass a check that only one of them fits.

```go
func (s *Source) admitAck(ctx context.Context, n int) error {
	s.ackMu.Lock()
	for s.ackReleases == 0 && !s.ackFinal && s.ackBacklog > 0 && s.ackBacklog+n > DefaultSourceAckBacklogLimit {
		wake := s.ackWake
		s.ackWaiters++
		s.ackMu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			s.ackMu.Lock()
			s.ackWaiters--
			s.ackMu.Unlock()
			return &AckWaitCanceledError{Err: ctx.Err()}
		}
		s.ackMu.Lock()
		s.ackWaiters--
	}
	s.ackBacklog += n
	s.ackMu.Unlock()
	return nil
}

// releaseAckLocked requires ackMu. It broadcasts only when someone is waiting,
// so the uncontended path never closes or allocates a channel.
func (s *Source) releaseAckLocked(n int) {
	s.ackBacklog -= n
	if s.ackWaiters > 0 {
		close(s.ackWake)
		s.ackWake = make(chan struct{})
	}
}
```

The wait runs at the top of `Ack`, before `preparePluginCall` and before `Instance.Lock`. Holding a `wg` slot while
waiting would deadlock `Teardown`'s `s.wg.Wait()`. Holding `Instance.Lock` would deadlock the delivery goroutine's
`RLock`.

`ackWake` is created in the `Source` constructor (`instance.go:203`), not in `Open`. `Teardown` and
`FinalizeAckRelease` run on every shutdown path, including after a failed `Open` (`worker.go:129-141, 421-430`), and
must never close a nil channel.

With no waiters and room in the backlog, the cost is one `ackMu` lock and an add. No channel is closed or allocated.
This matters because the classic engine calls `Ack` once per message (`source_acker.go:114, 163`).
`BenchmarkSource_AckAdmission` pins it within noise of `main`'s `Ack`.

### Order

The bound does not order concurrent callers. Today, two concurrent `Ack` calls on one source are ordered only by
whichever wins `Instance.Lock`. After admission they race for it the same way, so the wait changes nothing there.

The order that the invariants rely on comes from the callers, and the wait preserves it:

- **Classic:** one caller per source, through `SourceAckerNode`'s semaphore (`source_acker.go:37-39, 99`).
- **arch-v2, inline acks:** `processingLock` (`worker.go:811-815`).
- **arch-v2, fan-out:** one batch's `multiAckNacker` releases under its `m.mu` (`worker.go:1840, 1886, 1965+`).
  `deferOrdered` and `ackBehind` order acks across batches (`worker.go:1190-1196`).

A serialized caller waits and then proceeds. No later caller can overtake it, because the next one does not exist until
it returns.

One interaction is new. A fan-out flusher waiting for admission holds that batch's `m.mu`, so the other branches
voting on the batch block behind it. This cannot deadlock, for three reasons:

- the delivery goroutine needs nothing under `m.mu`;
- the backlog drains without new acks (see Liveness);
- a stop releases the waiter.

### Release on a committed stop, re-arm on a failed one

Releases are counted, not flagged, so that overlapping stops cannot undo each other. All of the following state is
guarded by `ackMu`:

- **`ReleaseAckWaiters()`** increments `ackReleases` and wakes every waiter. While `ackReleases > 0`, `admitAck` admits
  without checking the bound, but it still counts.
- **The `rearm` function `ReleaseAckWaiters` returns** decrements `ackReleases` and never takes it below zero. It is
  once-only (`sync.Once`), so a stop path can only re-arm its own release, and only once. A stop calls it when it fails
  before teardown is committed. The bound returns only when every
  stop that released it has either re-armed or committed. A failed stop A therefore cannot re-park acks that a
  still-running stop B depends on. Once both have failed, the bound is back, so it is never left off while the pipeline
  runs.
- **`FinalizeAckRelease()`** sets `ackFinal`, which never resets. `Teardown` calls it as its first statement, and so
  does `ForceStop`. Both are final: nothing re-arms after them.
- **Neither call sets `tearingDown`.** Only `Teardown` sets that flag. So if every stop fails and the pipeline keeps
  running, delivery retries still escalate.

Each stop path keeps the `rearm` returned by its own release and calls it on the failure branch. A path can therefore
never re-arm a release it did not make, or re-arm twice. (An earlier revision named a separate `RearmAckBacklog()`; a
returned once-only closure enforces the pairing in the type instead of by convention.)

| engine | release point | re-arm when |
| --- | --- | --- |
| arch-v2 | `funnel.Worker.Stop`, first statement, before `acquireProcessingLock` (`worker.go:272`) | `acquireProcessingLock` fails (`:273-275`); that stop's own release only |
| classic, graceful | `SourceNode.stopGraceful`, before `InjectControlMessage` (`stream/source.go:241`) | `InjectControlMessage` fails; that stop's own release only |
| classic, force | `SourceNode.ForceStop` (`stream/source.go:246`), via `FinalizeAckRelease` | never; force-stop is final |
| both | `Source.Teardown`, first statement, via `FinalizeAckRelease` | never |

**Why the arch-v2 release sits before the lock.** The first task holds `processingLock` across its inline `Ack`
(`worker.go:811-815, 839`), and `Stop` takes that lock before it sets `w.stop` (`worker.go:272-285`). Without the
release, `Stop` would wait on the lock until its deadline. With it:

- the waiting `Ack` is admitted and persists;
- the task drops the lock;
- `Stop` drains and tears down within its usual budget.

**Why the classic release sits before the stop message.** Once an ack waits:

- the acker's semaphore holds every later ack, and the node channels fill;
- `Run` blocks in `n.base.Send` (`stream/source.go:166`);
- the stop message is never read, because `InjectControlMessage` sends on an unbuffered channel (`base.go:271-283`);
- the deferred teardown before `openMsgTracker.Wait()` (`stream/source.go:120-123`) never runs.

Releasing before the stop message is injected unblocks the acker. The pipeline drains, `Run` reads the stop message,
and teardown proceeds. The previous revision placed the release in that deferred teardown, which cannot be reached in
this state.

Released acks still persist before the plugin learns of them, so no ack moves earlier (Invariant 1). The count may pass
the limit only while a stop is in progress. That excess is bounded by the stop deadline, and a test pins it.

### Errors

A cancelled wait returns `*AckWaitCanceledError`, which wraps `ctx.Err()` and has a stable error code.

- **arch-v2.** `Worker.Ack` (`worker.go:1272-1285`) and the partial ack on the nack path (`worker.go:1356-1360`) do not
  fail the pipeline on it. They return at once and skip `w.DLQ.Ack` and `updateTimer`, so the DLQ nack window and the
  throughput metrics do not count records that were not acked. The error must not mask the real cause (#1659).
- **Classic.** `SourceAckerNode` handles it the same way.

What happens to the records of a cancelled call depends on what comes after it:

- **No later ack persists.** The records replay from the last durable position (at-least-once).
- **A later ack persists a newer cumulative position.** This is the usual case in arch-v2. The records do not replay.
  That is safe, because `Ack` is only called after the destination made them durable (Invariant 1). The plugin never
  receives an ack for those positions:
  - A cumulative plugin (Postgres, Kafka offsets) is unaffected.
  - A per-message-ack plugin (RabbitMQ, SQS) sees those messages as never acked. The broker redelivers them after its
    visibility timeout or a reconnect, so they become duplicates.

Today, any `Ack` error has these same outcomes, so the cancel path does not widen them. The runbook says so.

## Alternatives considered

1. **Count from `onPersistFlushed`, not from admission** (the previous revision).
   - The bound would depend on persister internals. Callbacks run in their own goroutines, so up to two flushes' worth
     could land on top of the limit.
   - The size of a flush depends on batch configuration.
   - It leaves growth during failing persists unbounded.
   - Rejected in favour of counting from admission, which is exact.
2. **Block in `onPersistFlushed`.** One slow plugin would stall every connector's flush (#2680). Rejected.
3. **Coalesce the queue to the newest position.** This would make the backlog O(1) for Postgres, whose ack is a
   cumulative LSN.
   - The SDK contract is one ack per position. Kafka commits per partition; RabbitMQ and SQS ack individual messages.
   - The strategic version is a capability a plugin declares, `AckCumulative`, under which the engine delivers only
     the newest queued position. That is a `conduit-connector-protocol` change, with its own versioning discussion.
   - Rejected as the fix. Tracked as a follow-up, and the strongest lever on Postgres's ack ceiling.
4. **Send several queued sets in one `Send`.** `runAck` still calls `impl.Ack` once per position. It raises the ceiling
   a little and bounds nothing. Follow-up.
5. **Make the plugin's `Ack` cheaper**, for example item F in `20261130-cdc-position-encoding-and-the-ack-path.md`. It
   raises the ceiling and bounds nothing. Follow-up.
6. **Bound acks in the funnel with an engine-wide credit.** The funnel cannot see the plugin's ack rate, and the logic
   would be duplicated in the classic engine. Rejected.
7. **Drop the oldest queued acks when full.**
   - A snapshot-gating source deadlocks if its boundary ack is dropped.
   - Postgres WAL retention grows without bound.
   - Rejected.
8. **FIFO tickets for admission** (the previous revision).
   - After admission, callers race for `Instance.Lock` again, so tickets cannot guarantee the order of `State` writes.
   - Every caller the invariants rely on is already serialized.
   - Rejected for simplicity. Revisit only if an unserialized caller appears, and then move `seq` assignment under the
     ticket.
9. **A weighted semaphore (`x/sync/semaphore`).** It has no release-all for stop, `Acquire(n > size)` blocks forever,
   and it has no re-arm. Rejected.
10. **Bound by bytes, not positions.** That needs `len()` of every position on the hot path. Revisit if a source's
    worst-case position exceeds about 1.6 KB (see Sizing).

## Sizing

The bound is `max(40,000, largest single Ack)` positions. Each built-in source's worst-case position size is derived
from its position format, using field maxima, not samples:

| connector | worst-case position | at 40,000 positions |
| --- | --- | --- |
| file v0.13.0 | 149 B (`v1:` offset, dev, ino, fingerprint length, SHA-256 hex) | 5.7 MiB |
| kafka v0.18.0 | 581 B (JSON; topic capped at 249 by Kafka; group ID assumed 255, Kafka does not cap it) | 22 MiB |
| s3 v0.13.0 | 1,045 B (key capped at 1,024 bytes by S3, type, Unix seconds) | 40 MiB |
| Postgres v0.22.0, 1 table | 216 B | 8 MiB |

`TestSource_AckBacklogPositionSizes` asserts that each of these times 40,000 is under 64 MiB, about 1.6 KB per
position. A format that grows past that fails the test and reopens this decision with a byte bound.

### Amendment: Postgres positions are not bounded by their format

Deriving the Postgres row in the implementation PR found that every CDC position carries the full `SchemaHistory`:
up to 10 column-set versions for every table (`conduit-connector-postgres#482`). The position grows with the schema:

| Postgres tables, 1 schema version each | bytes per position | at 40,000 positions |
| --- | --- | --- |
| 1 | 216 | 8 MiB |
| 10 | 1,566 | 60 MiB |
| 50 | 7,566 | 289 MiB |
| 200 | 30,066 | 1,147 MiB |

With 10 versions per table, 50 tables reach 2.2 GB. This breaks the 64 MiB rule above for Postgres pipelines of more
than about 10 tables.

**Decision (DeVaris, 2026-11-30): ship the position-count bound, and fix the position size upstream.**

- The count bound is a strict improvement. Every case is bounded, where before none was. It fixes the OOM that was
  observed.
- A byte bound alone was rejected for now. With large positions it would admit fewer positions than the persister's
  10,000-position flush threshold, so flushes would wait on the 1 s timer and cap multi-table pipelines at a few
  thousand records per second. A byte bound needs the persister to flush on bytes too, and it follows #482.
- `TestSource_AckBacklogPostgresPositionGrowth` pins the growth in place of a 64 MiB assertion for Postgres. It
  fails if positions stop growing with the table count, which is the signal to tighten it once #482 lands.
- `conduit_source_position_bytes_max`, an exported gauge, reports the largest position each source has seen. The
  runbook (`docs/operations/source-ack-backlog.md`) tells operators what a multi-table Postgres pipeline holds.

The issue (#482) also matters for throughput. Each ack parses a position that holds the full schema history, on the single
`runAck` goroutine. At 50 tables that is a 7.5 KB JSON decode per record. No benchmark measures this yet, because
every arm uses one table.

### Status after merge (2026-12-01)

The decision above came with two conditions, recorded on `conduit-connector-postgres#482`:

- #482 is the next Tier 1 item on the ack path.
- #482 is not done without a multi-table benchi arm. The harness for it is #3449, a 50-table Postgres source with
  file and Kafka destinations.

Where things stand:

- This design merged as #3448 (63cca24d). Pass K (#3450) ran the kafka arm at shipped defaults: Conduit's RSS stayed
  at 369-412 MiB in every round, against 1.7-2.5 GiB without the bound. The sustainable rate is 121,595 records/s.
- `conduit-connector-postgres#483` (merged as 18652fd4) makes the Postgres ack scan the position for the type, LSN and
  change key without decoding the schema history, unless a drift halt is pending. Its benchmark puts `Ack` at
  1.83 µs for 1 table, 6.42 µs for 10 and 26.8 µs for 50, 3-4x cheaper than the full decode but still growing
  with the position, because the scan reads every byte. This applies from the first connector release that includes
  it. It does not change the position's size, so the memory table
  above still holds.
- #482's design is `conduit-connector-postgres#484`: one hash per table in place of the history, behind a new position
  version with a migration path. When it ships, tighten `TestSource_AckBacklogPostgresPositionGrowth` to the 64 MiB
  rule, and reconsider the byte bound.

### Status after connector v0.24.0 (2026-12-02)

- #482 shipped as position version 6 (`conduit-connector-postgres#492`, released in v0.24.0, bumped here by #3462). A
  position keeps one 16-character hash per table. Sizes, from the connector's writer and pinned on both sides
  (`Test_ToSDKPosition_V6Format` there, `TestSource_AckBacklogPostgresPositionGrowth` here): 137 B at 1 table, 776 B at
  10, 3,616 B at 50 and 14,266 B at 200, against 216 B, 1,566 B, 7,566 B and 30,066 B for version 5. A full backlog of
  40,000 positions holds about 5 MiB, 30 MiB, 138 MiB and 544 MiB.
- The tightening to the 64 MiB rule cannot be met past about 22 tables, because positions still grow with the table
  count. `TestSource_AckBacklogPostgresPositionGrowth` instead fails if 50 tables exceed 4,000 B, which catches a return
  to the version 5 size. Whether to add a byte bound on the backlog is an open decision for DeVaris; until then the
  memory table above overstates the cost by about half.
- The 50-table benchi pair (#3461) measured the throughput side: postgres to file went from 13,374/s, saturated, to the
  full 20,000/s offered, and peak Conduit RSS from about 2.0 GiB to 0.65 GiB.

## Failure-mode analysis

| Case | What happens | Why it is safe |
| --- | --- | --- |
| Plugin `Ack` hangs; arch-v2 stop with an inline ack | `Worker.Stop` releases before it takes the lock. The parked `Ack` is admitted and persists, and the lock drops. The drain and teardown run within their usual budget. | Same outcome and same bound as today's hung-plugin stop. Positions after the last durable one replay. |
| Plugin `Ack` hangs; arch-v2 stop with a flusher or fan-out ack | The release wakes the flusher. If it holds `m.mu`, the other branches unblock once it returns. The drain proceeds. | Same as above. A test drives this case within the stop ctx. |
| Plugin `Ack` hangs; classic graceful stop | The node releases before `InjectControlMessage`. The acker unblocks, the channels drain, `Run` reads the stop message, and teardown runs. | Same as today. The test first drives a full pipeline into back-pressure. |
| Plugin `Ack` hangs; classic force-stop | `ForceStop` releases. | Force-stop is final. |
| Plugin `Ack` hangs; no stop | The pipeline stalls with bounded memory. The wait metric and the log show the stall. | A stall is visible and recoverable. The alternative was an OOM kill. |
| Stop fails before teardown commits (`acquireProcessingLock` or `InjectControlMessage` error) | That stop re-arms its own release. `tearingDown` was never set, so delivery failures still escalate. | Once every stop has failed, the bound is back. A test covers the failed `Stop`. |
| Overlapping stops: A fails while B is still in flight | A's re-arm takes `ackReleases` from 2 to 1. B's release still holds, so no parked ack re-parks and B finishes within its budget. | Releases are counted per stop. A test runs overlapping stops in both orders. |
| `ctx` cancelled while waiting | `AckWaitCanceledError`. Nothing is counted, queued or persisted for that call. | See Errors: the records replay or a later cumulative ack covers them. Per-message-ack plugins see duplicates, as they do with any `Ack` error today. |
| `Teardown` while a caller waits | `Teardown` releases first. The caller proceeds through the existing `s.wg` and `ErrPluginNotRunning` paths. | The waiter held no `wg` slot and no lock. |
| `Teardown` after a failed `Open` | `FinalizeAckRelease` closes the `ackWake` that the constructor made. | Never nil. A test covers it. |
| Delivery retries exhausted while running | The failure is escalated on `errs`, and the count is decremented. Waiters wake when the stop that follows the pipeline failure releases them (both engines), or when the arch-v2 tomb ctx is cancelled. | The pipeline fails loudly. |
| Plugin ended the stream (`io.EOF`) | The ack is dropped, the count is decremented, and later sends fail fast. | Unchanged (#1659). |
| Persist fails while running | The positions stay in `pendingAcks` and stay counted, so the backlog cannot grow past the bound. `reportPersistError` fails the pipeline, and the stop releases the waiters. | No ack is sent for a position that is not durable (Invariant 1). Memory is bounded, which it was not before. |
| Persist fails during teardown | `Teardown` returns the error. | Unchanged. |
| Snapshot-boundary ack (Postgres) | It is admitted before any later ack waits, and it is delivered. | Delivery never waits on new records. |
| An `Ack` larger than the limit | It is admitted when the backlog is empty. | The count drains to zero without new acks. |
| SIGKILL while callers wait | The queued positions are already durable. | The restart replays them. The tests/chaos kill-mid-ack cases cover this. |

## Backward compatibility, upgrade and rollback

There is no change to serialized state, the protocol or configuration. Rollback is a revert.

- **Unchanged:** for every `Ack` that is admitted, the plugin still receives each position once, in order.
- **Changed:** a cancelled wait (see Errors) now joins the existing `Ack` error paths. On those paths, a position whose
  call failed may never reach the plugin, because a later cumulative ack covered it. Cumulative plugins see nothing
  new. Per-message-ack plugins see broker redelivery, which is the same behaviour any `Ack` error produces today. This
  is the one contract-visible difference, and the runbook entry and the connector docs on ack semantics state it.

## Observability

- `conduit_source_ack_backlog{pipeline_id, connector_id}` (gauge). At the limit, the plugin is the bottleneck.
- `conduit_source_ack_wait_seconds{pipeline_id, connector_id}` (timer). A non-zero rate means the pipeline runs at the
  plugin's ack rate.
- An info log the first time a source waits, then at most once a minute:
  `source ack backlog full: pipeline running at the connector's ack rate`. Release and re-arm are each logged once per
  stop.
- A runbook entry in `docs/operations/`. A rising wait rate is not a fault: check the plugin's `Ack` cost. For
  per-message-ack plugins, the entry also covers the duplicate behaviour described under Errors.
- There is no new CLI, API or MCP surface. The one new error code is `AckWaitCanceledError`'s.

## Tests

Every test is written first and must fail without the fix.

- **`TestSource_AckBacklogIsBounded`.** A fake plugin whose `runAck` sleeps per position; `Ack` is called in a tight
  loop. The high-water mark must be `<= max(limit, largest call)`. With no cancellation, every position must reach the
  plugin exactly once, in order. This is the guard's `tests=` target.
- **`TestSource_AckBacklogOversizedCall`.** A call larger than the limit is admitted only at an empty backlog, and does
  not wedge.
- **`TestSource_AckBacklogBoundedWhilePersistFails`.** The store fails its writes. The count stays at or below the
  bound, and the persist error reaches `errs`.
- **`TestSource_AckBacklogWaitHonorsContext`.** A cancelled ctx returns `AckWaitCanceledError`, and nothing is counted
  or persisted for that call.
- **`TestSource_AckAdmissionUndoneOnError`.** If `preparePluginCall` or `Persist` fails after admission, the count
  returns to its prior value.
- **`TestSource_AckBacklogReleasedOnEveryOutcome`.** The count returns to zero after each of: delivered, `io.EOF`,
  exhausted retries, teardown drop, and the `deferredAckClosed` skip.
- **`TestSource_ReleaseAndRearm`.** Release does not set `tearingDown`. Re-arm restores the bound only when every
  release has been re-armed, and it never goes below zero. `FinalizeAckRelease` is sticky against a later re-arm.
  `Teardown` after a failed `Open` does not panic.
- **`TestSource_OverlappingStopsKeepRelease`.** Two releases are taken, and one re-arms while an `Ack` is parked. The
  `Ack` stays admitted and does not re-park. Both orders are tested. This must fail with a single boolean flag.
- **`TestSource_LimitAboveBundleThreshold`.** Pins `DefaultSourceAckBacklogLimit >= 4 *
  DefaultPersisterBundleCountThreshold`.
- **`BenchmarkSource_AckAdmission`.** The cost when nothing waits stays within noise of `main`.
- **Funnel tests:**
  - `TestWorker_StopWithParkedInlineAck`. It must fail if the release is placed after `acquireProcessingLock`.
  - `TestWorker_StopDrainWithHungPluginWithinDeadline`. Covers the batching path and fan-out, including a flusher
    parked under `m.mu`.
  - `TestWorker_FailedStopRearmsBound`.
  - `TestWorker_AckWaitCanceledIsNotRootCause`. Also checks that `DLQ.Ack` and `updateTimer` are not called.
- **Classic tests:**
  - `TestSourceNode_StopWithBackpressuredHungPlugin`. A full pipeline is first driven into back-pressure; a graceful
    stop must then complete within its budget.
  - `TestSourceAckerNode_AckWaitCanceled`.
- **Race detector.** Runs with `-count=200` on the admission and release tests.
- **Guards.** `// guard: source-ack-backlog-bound`, `// guard: worker-stop-releases-ack-waiters` and
  `// guard: classic-stop-releases-ack-waiters` go in `.github/guardmut-guards.txt`.
- **tests/chaos.** Unchanged. The fix adds no state and no crash point, and an `Ack` that is still waiting has written
  nothing.

## Regression gate

The implementation PR is not done until all of these hold:

- bench-engine shows no change beyond its A/A floor.
- `BenchmarkSource_AckAdmission` is within noise of `main`.
- The AWS kafka arm, run for three rounds at pass J's configuration, shows flat Conduit memory in every round. Its
  measured rate is committed and replaces J1's 140k everywhere that figure appears (listed above). The rate is expected
  to drop to about the plugin's ack rate, but that is a prediction until it is measured.
- The AWS file, s3 and pg arms stay within their A/A spread.

## Related

- #3446: the defect.
- #3440: the results, at 9b0f7a52 and 80470de4.
- `20260723-source-ack-persist-ordering-fix.md`: Approach A.
- `20260728-snapshot-handoff-deferred-ack-deadlock.md`: Approach A2, which introduced the queue this bounds.
- #2680: the persister callback must not block.
- #1659: a stop must not mask the real cause.
- `20261130-cdc-position-encoding-and-the-ack-path.md`: the `runAck` ceiling and item F.
