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

The 2026-12-02 amendment, "Amendment: a byte bound", adds a second bound in bytes (`DefaultSourceAckBacklogBytes`,
128 MiB), because positions are not small: a Postgres position grows with the table count, so 40,000 of them hold
544 MiB at 200 tables. The count is unchanged. A waiter that is blocked on bytes asks the persister to flush, so the
byte bound does not depend on the persister's 1 s timer.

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
change to either constant cannot break this silently. (The byte bound has no such ratio: see the 2026-12-02
amendment, which removes the timer stall with a flush from the waiter.)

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
    worst-case position exceeds about 1.6 KB (see Sizing). **Adopted 2026-12-02**, as a second bound beside the
    count (see the amendment "a byte bound"). The cost concern was small: `len` of a `[]byte` is a header read.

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
  thousand records per second. A byte bound needs the persister to flush on bytes too, and it follows
  #482. (Superseded 2026-12-02: the byte bound ships with flush-on-wait, in the amendment "a byte bound".)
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
  to the version 5 size. The byte bound was approved on 2026-12-02 and is designed in the amendment "a byte
  bound"; until it ships, the memory table above overstates the cost by about half.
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

## Amendment: a byte bound (2026-12-02)

DeVaris approved this direction on 2026-12-02. This is the design gate; it contains no code. Line references are to
`main` at 78fbaf7f (the code differs from the line numbers cited in the sections above, which were taken at
implementation time).

Risk tier: **Tier 1** (ack path: `pkg/connector`, and the persister it drives).

### Why the position count is not enough

The count bound limits positions, not memory. A Postgres position carries one 16-character hash per captured table
(position version 6, v0.24.0), so its size grows with the table count. The pinned sizes
(`source_ack_backlog_sizes_test.go:89-109`, and the table in "Status after connector v0.24.0") give this, for a full
backlog of 40,000 positions:

| Postgres tables | bytes per position | held at 40,000 positions |
| --- | --- | --- |
| 1 | 137 | 5.2 MiB |
| 10 | 776 | 29.6 MiB |
| 50 | 3,616 | 137.9 MiB |
| 200 | 14,266 | 544.2 MiB |

A position grows by about 71 B per table. "Alternatives considered" item 10 said to revisit a byte bound when a
worst-case position passes about 1.6 KB, and `TestSource_AckBacklogPositionSizes` pins the 64 MiB budget at that size
(`source_ack_backlog_sizes_test.go:30-33, 41-80`). A Postgres source passes it at about 22 tables. So the count bound
alone no longer bounds memory for a supported connector.

The earlier decision to ship the count alone (the Postgres amendment above) rested on one fact: a byte bound without a
persister flush on bytes would admit fewer positions than the persister's 10,000-position threshold, and every flush
would wait for the 1 s timer. This amendment removes that fact. It adds the flush (see "Flush-on-wait"), so the byte
bound no longer depends on the timer.

### Decision

1. **Two bounds, both exact.** `Source.Ack` admits a call of `n` positions and `b` bytes only while the count fits
   under `DefaultSourceAckBacklogLimit` (40,000) **and** the held bytes fit under `DefaultSourceAckBacklogBytes`
   (128 MiB). The count rule is unchanged.
2. **A floor of two Acks, not of a count.** The byte cap never admits less than two of the largest Acks in flight, so
   persisting one batch can overlap with admitting the next. Held bytes never exceed
   `max(cap, 2 x largest single Ack in bytes)`.
3. **Flush-on-wait.** An Ack that waits because of bytes asks the persister to flush. The persister keeps its
   thresholds.
4. **Bytes are the sum of `len(position)` over the call's positions**, added at admission and subtracted by the same
   stored number at every release site.
5. **A constant, not a setting.** There is no flag and no pipeline or connector option in this change. Proposed; DeVaris
   confirms at sign-off.
6. **The default is provisional until measured.** 128 MiB stays provisional until benchmark arms D and E have run
   (see the benchmark plan).
7. **The two-Ack floor, not a hard cap.** Proposed; DeVaris confirms at sign-off.
8. **Underflow clamps, with three conditions** (see Accounting). Proposed; DeVaris confirms at sign-off.

### The rule

```go
// DefaultSourceAckBacklogBytes bounds the position bytes admitted by Source.Ack
// that the plugin has not yet received. See
// docs/design-documents/20261130-bounded-source-ack-backlog.md.
const DefaultSourceAckBacklogBytes = 128 << 20
```

A call with `n` positions and `b` bytes is admitted when both conditions hold:

- **count:** `ackBacklog == 0 || ackBacklog + n <= DefaultSourceAckBacklogLimit` (unchanged,
  `source.go:1413`);
- **bytes:** `ackBytes + b <= max(DefaultSourceAckBacklogBytes, 2*b)`.

The bytes rule has one input from the call itself, `b`, and no stored high-water mark, so one outlier cannot raise the
bound for the rest of the run. It has two regimes:

- **`b <= cap/2`:** it reads `ackBytes + b <= cap`. This is the common case.
- **`b > cap/2`:** it reads `ackBytes <= b`. The call is admitted while at most one Ack of its own size is ahead of it.
  When nothing is held, `ackBytes` is 0 and the call is admitted, so a single Ack larger than the cap is always
  admitted alone. This is the byte form of the count rule's `ackBacklog == 0` clause, and it keeps the same
  guarantee: no Ack waits for a drain that only another Ack could cause.

So, outside a stop (see below), exactly:

```text
ackBacklog <= max(DefaultSourceAckBacklogLimit, largest single Ack, in positions)
ackBytes   <= max(DefaultSourceAckBacklogBytes, 2 x largest single Ack, in bytes)
```

Proof of the second line: an Ack is admitted only when `ackBytes_before + b <= max(cap, 2b)`. After the add,
`ackBytes <= max(cap, 2b) <= max(cap, 2 x largest)`. The admit check and the add are one step under `ackMu`
(`admitAck`, `source.go:1403-1450`), so two callers cannot both pass a check that only one of them fits.

During a stop, `ReleaseAckWaiters` still admits without checking either bound (`source.go:1413` tests `ackReleases`,
`ackFinal`; `source.go:1555-1565`), and it still counts. Bytes follow the same exception as positions: they can pass the
bound only while a stop is in progress, and the excess is bounded by the stop deadline. The same `ackReleases` count
and the same `rearm` serve both bounds. There is no second release mechanism.

The count rule caps the two-Ack floor. It admits an Ack of more than 20,000 positions only when nothing is held, so the
floor can only apply when `2n <= 40,000`. Held bytes are therefore at most
`min(count-only bound, max(cap, 2 x largest Ack))`, and never exceed today's count-only figure (544 MiB at 200 tables).
The byte bound can only lower what ships today, never raise it.

#### Worked numbers

The "largest single Ack" is one source batch in the funnel, which is not a property of the pipeline's table count
(`worker.go:1286` acks `originalBatch.positions`, one position per record; `worker.go:853` is the hot path), and one
message in the classic engine (`source_acker.go:115, 173`).

| Postgres tables | bytes per position | positions admitted at 128 MiB | against the 40,000 count limit |
| --- | --- | --- | --- |
| 1 | 137 | 979,691 | count binds (5.2 MiB held) |
| 10 | 776 | 172,960 | count binds (29.6 MiB held) |
| 50 | 3,616 | 37,117 | 7% under; about 3.7 persister bundles |
| 200 | 14,266 | 9,408 | 76% under; 0.94 of one persister bundle |

The byte cap binds from about 3,355 B per position, which is about 46 tables on v0.24.0. Below that, pipelines behave
exactly as they do today. At 50 tables the cap costs 7% of the count. At 200 tables it holds under one bundle, which
is the case flush-on-wait exists for.

With an 8,192-record batch (the read size in pass J, #3440), one Ack at 200 tables is 8,192 x 14,266 B = 111.5 MiB.
The two-Ack floor then admits a second batch while the first is in flight, and the bound is 223 MiB, not 128 MiB. At
50 tables one batch is 28.3 MiB and the cap governs. This is deliberate and stated so nobody is surprised by the
gauge: the engine holds each batch's records in memory while it is acked, and records are far larger than their
positions, so two batches' positions are not the dominant cost at that point.

### The floor

CLAUDE.md asks that the byte cap never cut the admitted count below what liveness or throughput needs. The two needs
have different answers.

**Liveness needs no floor beyond "admit alone when empty", provided the held bytes can drain without new Acks.** A held
position is in exactly one place:

- **`pendingAcks`, not yet durable.** Every `Persist` either triggers the threshold flush or finds the persister's
  timer armed or arms it (`persister.go:206-216`), so each registered unit is durable within one timer period, or the
  store fails and the pipeline fails through `errs`. Flush-on-wait only makes that sooner.
- **`deferredAckQueue` or in a `Send`.** `deliverDeferredAcks` drains it with no further Ack
  (`source.go:863-880`). That is the property the count bound already relies on (see Liveness).
- **Persist failed.** It stays held and the pipeline fails through `errs` (see the failure-mode table). Unchanged.

So no cap value, however small, can deadlock a pipeline, and liveness never depends on flush-on-wait. Every change
that lowers `ackBytes` goes through `releaseAckLocked`, which broadcasts. The one move that wakes nobody, pending to
queue in `onPersistFlushed` (`source.go:779-799`), only lowers `ackPendingBytes`, which can only turn the flush
condition from true to false, so a skipped wake there never hides a needed flush. Flush-on-wait is a throughput
mechanism. Only the frozen-clock tests rely on it to finish. The persister's 10,000-position threshold does not enter
the liveness argument. This replaces the count design's `DefaultSourceAckBacklogLimit >= 4 *
DefaultPersisterBundleCountThreshold` pin for the byte side: that pin existed because the count bound relied on the
persister's own triggers (`persister.go:31-32, 206`).

**Throughput needs two floors.**

1. **Two Acks in flight.** With one, every batch waits for the previous batch's persist and delivery before it is
   admitted, and the pipeline runs stop-and-wait at batch granularity. Two is the least that overlaps them. It is the
   `2*b` term above. Whether two is enough at 200 tables is an open question for the benchmark.
2. **Three bundles at the reference Postgres size.** At 50 tables the cap admits 37,117 positions, 3.7 times
   `DefaultPersisterBundleCountThreshold`. Three bundles is one persisting, one delivering and one accumulating, the same
   headroom the count design argued for (40,000 / 10,000, "The count and the bound"). A unit test pins
   `DefaultSourceAckBacklogBytes / len(postgresPosition(50)) >= 3 * DefaultPersisterBundleCountThreshold`, so a later
   change to the cap, the persister threshold or the position format cannot break it silently. 200 tables is below
   this floor by design; it is covered by flush-on-wait, and what it costs is measured, not assumed.

### Flush-on-wait

**The problem.** The persister flushes when 10,000 positions have accumulated across all connectors or when its timer
fires; the first `Persist` after a flush arms the timer (`persister.go:201-218`, `:31-32`). A source whose cap fills
at 9,408 positions (200 tables) never reaches the count threshold alone. The unpersisted part of its backlog waits for
the timer, so each cycle costs up to `DefaultPersisterDelayThreshold` (1 s) and the pipeline would run at roughly the
cap per second.

**The mechanism.** A waiter that is blocked on bytes asks the persister to flush, from the goroutine that is already
waiting. The persister callback is not involved.

- The persister's `Flush` is public and `Source.Teardown` already calls it with a detached context
  (`source.go:483`). `triggerFlush` snapshots the batch, which holds the last `Persist` call's callback and prepared
  state for every connector that has one (`persister.go:353-385`, `store.go:146-168`). The state is cumulative, so one
  flush makes every earlier registered position of this source durable. Nothing in the persister changes.
- `Ack` stores the registered sequence number (`ackRegisteredSeq`, an atomic) after `Persist` returns nil, i.e. after
  the position is in the persister's batch. This is one atomic store on the hot path.
- `ackPendingBytes` (`int64`, under `ackMu`) is the bytes of the units in `pendingAcks`, the part of the backlog that is
  not yet durable. It is added at the `pendingAcks` append (`source.go:719`) and subtracted in `onPersistFlushed` when
  a unit moves to `deferredAckQueue` or is dropped as closed (`source.go:779-799`), by the number stored with the unit.
  `ackBytes - ackPendingBytes` is what delivery holds.
- `ackUnrequestedBytes` (`int64`, under `ackMu`) is the part of `ackPendingBytes` that no flush request has covered yet,
  the units registered after `ackFlushReqSeq`. `admitAck` adds to it at the `pendingAcks` append. A request moves
  everything to the requested side (`ackUnrequestedBytes = 0`, `ackFlushReqSeq = ackRegisteredSeq`).
  `onPersistFlushed` subtracts a unit's bytes from `ackPendingBytes` and, only for a unit with
  `seq > ackFlushReqSeq`, from `ackUnrequestedBytes` too (it walks the head of `pendingAcks` already).
- Before parking because of bytes, `admitAck` asks one question under `ackMu`: do the pending bytes that no request has
  covered block this call on their own? It requests a flush only when
  `ackUnrequestedBytes > 0 && ackUnrequestedBytes + b > max(cap, 2*b)` and no request is outstanding. Then it sets
  `ackFlushReqSeq = ackRegisteredSeq`, zeroes `ackUnrequestedBytes`, and, after unlocking, starts one goroutine that
  calls `persister.Flush(context.Background())`.
- **The trade, in one sentence:** counting only unrequested bytes admits fewer positions only when the store is slow
  (57,236 against 63,982 registrations, in simulation ticks, not records/s; the real figure comes from arm G),
  because it stops flushing tiny batches back to back while a write is in flight.
- **Why that condition.** A flush frees no bytes. It moves pending units behind the delivery queue, and delivery frees
  them. A waiter that delivery can admit by draining (`ackBytes + b <= max(cap, 2*b)` after one release) needs no
  flush. A flush helps only when the pending bytes alone exceed what the waiter can fit beside, so delivery draining
  completely would still not admit it. (Round 1's condition, `ackBytes - ackPendingBytes + b <= max(cap, 2*b)`, was
  true after almost every admission in a plugin-limited source: one release admits one Ack, which registers, and the
  next Ack parks with `P > 0` and room on the delivery side, so every Ack requested a flush. A simulation with a
  64-unit cap and 100,000 acks gave 100,000 flushes under it and 1,500 under this condition, with equal throughput.)
- The outstanding flag clears when `Flush` returns, which is when the write is triggered, not when it completes
  (`persister.go:353-385`). It dedupes concurrent waiters. It is not the storm control; the condition is.
  Round 2's condition counted all of `ackPendingBytes`, which still holds the units of a flush that is triggered but
  not yet written (`onPersistFlushed` moves them out only when the write lands, `source.go:779-799`). With a slow store
  that gave about one flush per write duration, each one parked on `<-p.flush.writeDone` while holding the persister's
  mutex (`persister.go:366-368`) and blocking every other pipeline's `Persist` (1,989 flushes against a bound of
  1,017 in the simulation; 978 against 994 with unrequested bytes).
- It runs on a side goroutine, not inline, so that the waiter stays interruptible by its ctx and by a stop's release.
  `Flush` can block on the previous flush's store write while it holds the persister's mutex (`persister.go:367`); an
  inline call would hold the waiter in that wait, where `ReleaseAckWaiters` cannot reach it. The goroutine does not
  wake anyone when `Flush` returns: the write has only been triggered, so a woken waiter would find nothing new. The
  wake comes from `onPersistFlushed` and delivery, as before.
- `Teardown` joins the flush goroutines inside its existing flush-and-drain deadline (`source.go:477-489`), after
  `FinalizeAckRelease` (`source.go:446`), so no new request starts. When that deadline expires, a goroutine can still
  be inside `Flush`, which can block on the previous write while it holds the persister's mutex (`persister.go:367`).
  That goroutine outlives `Teardown`, bounded by the store write. It is the same bounded leak the existing
  `WaitPendingWritesContext` wait already has (`persister.go:324`), and it holds no `Source` lock.
- **Serialization premise.** The lost-request argument below assumes what the engines already guarantee: acks on one
  source are serialized (classic semaphore, `processingLock`, `ackBehind`; see "Order"). A parked waiter is then the only
  caller, and every earlier Ack has returned and registered, so the marker read sees all of them. If an unserialized
  caller ever appears, close the race instead of relying on the timer: after storing `ackRegisteredSeq`, if a byte
  waiter is parked (an atomic counter), request the flush from `Ack`.

**Why it is safe.**

- **#2680, the persister callback never blocks on the plugin.** No new code runs in a callback. `onPersistFlushed`
  is unchanged and still only moves positions to `deferredAckQueue` (`source.go:756-806`). Callbacks still run in
  their own goroutines (`persister.go:431`).
- **Invariant 1.** The flush only makes positions durable earlier. A position still reaches the plugin only from
  `onPersistFlushed` after its own write is confirmed. No ack moves earlier.
- **Invariant 5.** The flush is the persister's normal atomic batch write (`persister.go:484`, `writeBatch`). There is no
  new write path and no new crash point.
- **Snapshot-handoff deadlock** (`20260728-snapshot-handoff-deferred-ack-deadlock.md`). That deadlock was a
  delivery that never happened because the boundary ack was dropped or stuck behind a wait. Flush-on-wait does not touch
  delivery. It makes the delivery precondition (durability) arrive sooner. A boundary ack that must be admitted is
  admitted when nothing is held, or when it fits; every position ahead of it drains without new records, so the wait
  never depends on the plugin emitting more. A test drives a source that gates each record on the previous ack, with
  positions larger than half the cap.
- **No flush storm.** Persister flushes are process-wide: one takes every connector's batch, resets `bundleCount` and
  can hold the persister's mutex while it waits on the previous write (`persister.go:366-368`), which stalls every other
  pipeline's `Persist`. A request per admitted Ack would therefore hurt neighbours. The first draft of this section had
  that flaw: in a plugin-limited source each delivery release admits one Ack, which registers, and the next Ack parks and
  requests again, one store write per Ack (one per record in the classic engine). Three things stop it now. The
  condition above is true only when the pending bytes alone block the waiter. A request needs a registration newer
  than the last request,
  so a failing store gets one attempt per registered Ack, not a loop. An idle waiter does not repeat requests. The test
  plan measures the flush count in exactly the plugin-limited shape (see Tests).
- **A lost request is bounded, not a deadlock.** A registration that lands after the marker read is not covered by
  that flush. The same `Persist` armed the persister's timer, so the worst case is today's behaviour: one timer
  period (`persister.go:213`).
- **Cost.** Zero when the cap is not reached. When it is reached, the bound is argued, not asserted. A request needs
  `ackUnrequestedBytes + b > max(cap, 2*b)`, and the unrequested bytes are exactly those registered since the previous
  request, so more than `max(cap, 2b) - b` bytes have registered since then. That is `cap - b` for `b <= cap/2`. For
  `b > cap/2` it is `b`, so never less than `cap/2`. Therefore:
  `flushes <= registered bytes / max(cap - largest Ack, cap/2) + timer ticks + failed persists`.
  This holds with a slow store too, because in-flight bytes are no longer counted. When delivery is what blocks, the
  condition is false and there are none. `TestSource_AckByteWaitFlushCount` asserts this bound, and the benchmark
  records the persister's flush rate per arm.

**Alternative: a byte threshold in the persister.** `Persist(ctx, conn, count, bytes, cb)` would flush on 10,000
positions or on a byte threshold, whichever comes first.

- It works without waiter coordination, and it shortens the reactive stall (the flush starts before the cap fills).
- It lost on four counts. It changes the signature of a function shared by every connector and lifecycle event
  (`source.go:319` also calls it). The threshold is process-wide while the cap is per source, so the threshold must be
  a fraction of the cap to protect a single source, and then it flushes at that fraction in the common unthrottled case
  too. At 200 tables, a threshold of cap/4 is 2,352 positions, about 26 flushes per second at 60,000 records/s against
  6 today, all of them extra store writes. And it adds a second tuning knob on a path that already has two.
- It is the right fallback if the benchmark shows the reactive stall costs more than 10%. In that case the byte
  threshold is added on top, not instead.

### Accounting

**Which bytes.** The sum of `len(position)` over the positions of the Ack call. Not the records: the engine does not
retain them past delivery (the heap evidence in "What we observed" shows positions, not payloads). Not the 24 B slice
header, and not the allocator's size-class rounding. Held heap is therefore somewhat above the counted bytes. The
benchmark measures the ratio; see the open questions.

**Cost.** `len` of a `[]byte` is read from the slice header, so the sum is one sequential pass over the call's
`[]opencdc.Position`. For an 8,192-position batch that is 196 KB of headers, a few microseconds, against about
26.8 us for one Postgres `Ack` at 50 tables (see "Status after merge"). `BenchmarkSource_AckAdmission` gains an
8,192-position case so the claim is measured. This also withdraws part of item 10 below, which feared the
per-position `len` on the hot path; the last-position shortcut of `notePositionBytes` (`source.go:1455`) is not exact
enough for a bound, because positions can grow within a batch.

**Where it is added and subtracted.** `ackBytes` is an `int64` guarded by `ackMu`, next to `ackBacklog`. The bytes a
call added travel with its positions, so subtraction never recomputes `len` from a slice that a caller could have
reused:

| event | site | bytes |
| --- | --- | --- |
| admit | `admitAck` (`source.go:1403`) | `+= b`, in the same `ackMu` hold as `ackBacklog += n` |
| admitted but not registered | the owned-defer in `Ack` (`source.go:685-692`) | `-= b` (guard) |
| queued | `pendingAcks` append (`source.go:719`) | stored: `pendingAck.bytes` |
| skipped because `deferredAckClosed` | `onPersistFlushed` (`source.go:796`) | `-= pendingAck.bytes` (guard) |
| handed to delivery | `deferredAckQueue` append (`source.go:791`) | stored: the queue element carries `bytes` |
| delivered, `io.EOF`, exhausted or dropped | `deliverDeferredAcks` (`source.go:878`) | `-= element.bytes` (guard) |
| persist failed | none | stays held, like the count (`source.go:758-766`) |
| re-arm | none | the count of releases changes, not the bytes |

Each of the three subtractions marked (guard) carries
`// guard: source-ack-backlog-bytes-release tests=^TestSource_AckBacklogBytesReturnToZero$`, because removing any one
leaves bytes held for good and wedges admission, a liveness break.

`releaseAckLocked(n)` becomes `releaseAckLocked(n int, b int64)`, so no call site can release the count and forget the
bytes; the compiler rejects it. The queue element type changes from `[]opencdc.Position` to a small struct with the
positions and the bytes. That is the whole structural change.

**Exactness under concurrency.** Every add and subtract is under `ackMu`, and every subtract uses the number stored at
the add. A property test (see Tests) checks that `ackBytes` equals the sum of the bytes of the units held in
`pendingAcks`, the queue and the in-flight `Send`, at every quiescent point, under random interleavings of admit,
persist, deliver, release, re-arm and stop.

**Underflow and overflow.**

- `int64` cannot overflow at heap scale, and the sum is `int64` before it is compared, so `linux/386` (a required
  context) cannot wrap a 32-bit `int`.
- A subtraction that would go below zero is an engine bug, not input. It is fail-loud and self-healing, not silent:
  clamp to 0, and log an error with the stable code `CONNECTOR_SOURCE_ACK_BYTES_ACCOUNTING` and the held count. The
  error log fires once per source. Clamping is proposed (DeVaris confirms at sign-off): "fail closed" is for
  decision points where
  continuing can skip, duplicate or change records, and this counter guards memory. Failing a correct pipeline on an
  engine accounting bug would be a self-inflicted outage. Three conditions keep the heal from hiding a bug:
  1. The zero-count heal below logs the same coded error. A residue at an empty count is an over-count, and it must not
     be zeroed silently.
  2. Tests panic on any underflow or heal through a hook, so drift fails CI instead of healing.
  3. An exported counter, `conduit_source_ack_accounting_errors_total{component_id}`, counts every clamp and heal, so it
     can be alerted on, not only searched for in logs.
- When `ackBacklog` reaches 0, `ackBytes`, `ackPendingBytes` and `ackUnrequestedBytes` are set to 0, with the error,
  the log and the counter above if any was not already 0. Nothing is held, so any residue is drift. This keeps a
  drift from ever wedging admission (the empty case admits unconditionally), and it is the byte analogue of the
  count's clause.
- The count gets the same underflow check in the same change, because it is the same line of code and has none today
  (`source.go:1475-1481`).

### Configuration

A constant, `DefaultSourceAckBacklogBytes`, with a test-only override field beside `ackBacklogLimit`
(`source.go:170-172`). No flag, no setting.

- **The count is a constant.** There is no evidence yet that the byte cap needs to differ.
- **A setting is a public contract.** CLAUDE.md treats the pipeline config schema and CLI as contracts with a
  deprecation policy. Adding a setting later is additive. Removing one costs two minor versions.
- **Operators have signals but not yet a need.** The gauge, the wait reason and the runbook tell them when the cap
  binds. The remedy today, fewer tables per pipeline, is also the one that makes acks cheaper.
- **Revisit trigger.** A report that a pipeline is throttled by the cap and cannot shrink, with the held-bytes gauge
  as evidence. Then add one engine-level setting, not a per-connector one, with the default unchanged and a validation
  error that names the minimum (two largest Acks), following the error conventions in CLAUDE.md.

### Observability

- **`conduit_source_ack_backlog_bytes{component_id}`** (gauge, new). Held bytes. Set at the same sites as the count
  gauge (`source.go:1473-1482`). The label is `component_id`, as the existing metrics are
  (`measure.go:93-107`); the Observability section above lists `pipeline_id, connector_id`, which is wrong.
- **`conduit_source_ack_backlog_bytes_cap{component_id}`** and **`conduit_source_ack_flush_on_wait{component_id}`**
  (gauges, new; the second is 0 or 1). Set once at source open from the same accessors `admitAck` reads, so they show
  the values admission uses. They are what the benchmark harness checks (see the arm build rules), and what the
  runbook alert divides by.
- **`conduit_source_ack_wait_seconds`** gains a `reason` label with values `count` and `bytes`. The reason is the one
  at the moment the wait ends, whether by admission or by cancel (`AckWaitCanceledError` also observes the wait,
  `source.go:1433`). A wait whose reason changes midway is recorded once, under its last reason. If both bounds fail,
  the reason is `bytes`, because that is the one flush-on-wait acts on and the one the operator can change by shrinking
  positions. The existing alert, `rate(conduit_source_ack_wait_seconds_count[5m]) > 0`, still works: it now evaluates
  per reason (`measure.go:103-110`).
- **The "backlog full" info log** gains the reason, `held_bytes` and `cap_bytes`, at the same once-a-minute rate
  (`source.go:1527-1546`). A request for a flush is a debug log with the registered sequence number.
- **`conduit_source_ack_accounting_errors_total{component_id}`** (counter, new). Every byte-counter clamp or heal. Any
  non-zero value is an engine bug; alert on `increase(...[1h]) > 0`.
- **`conduit_source_position_bytes_max`** stays (`measure.go:96-101`). It is what the operator reads to predict
  where the cap binds.
- **Runbook changes** in `docs/operations/source-ack-backlog.md`:
  - the introduction says "40,000 positions or 128 MiB";
  - the memory sentence and the figures for 50 and 200 tables are replaced by the bound;
  - the alert `ConduitSourceAckBacklogMemoryHigh`, which multiplies the max position by 40,000, is replaced by one on
    `conduit_source_ack_backlog_bytes / conduit_source_ack_backlog_bytes_cap > 0.9`, the held bytes as a share of the
    cap gauge, so it stays right if the default changes after arms D and E;
  - a new entry, "The pipeline is throttled by the byte cap": symptom (wait reason `bytes`, backlog bytes at the cap,
    count below 40,000), diagnosis (positions are large because the source has many tables), remediation (fewer tables
    per pipeline or newer connector; do not raise anything).
- There is no new CLI, API or MCP surface. The one new error code is the accounting code above.

### Failure-mode analysis (byte bound)

| Case | What happens | Why it is safe |
| --- | --- | --- |
| The cap fills with fewer than 10,000 unpersisted positions | The waiter requests a flush. The persister writes the batch, `onPersistFlushed` queues the positions, delivery sends them, the release wakes the waiter. The timer is not needed. | Flush-on-wait. Ack-after-durable is unchanged (Invariant 1). A test freezes the persister's clock and still completes. |
| A single position or Ack larger than the cap | Admitted when `ackBytes <= b`, which holds when nothing is held. A same-size Ack joins it; anything else waits. Held bytes stay at or below `2b`. | The empty case admits unconditionally, and the held Ack drains without new Acks. The gauge shows a held figure above the cap, and the log says why. |
| Persist fails with bytes held | The positions stay in `pendingAcks` and stay counted, so bytes cannot grow past the bound. `reportPersistError` fails the pipeline (`source.go:817-846`), and the stop releases the waiters. Flush-on-wait does not retry in a loop. | Memory is bounded where it was not before the count bound. A failing store gets at most one flush request per newly registered Ack, and none while delivery holds the bytes. |
| Stop, release and re-arm with bytes held | Release admits without checking either bound but still counts bytes. Re-arm restores both bounds together, from the same `ackReleases`. Teardown finalizes. | One mechanism for two bounds. The excess is bounded by the stop deadline, and a test pins it for bytes. |
| Overlapping stops, A fails while B runs | Unchanged. A's re-arm takes `ackReleases` from 2 to 1; B's release holds. | Counted releases (see "Release on a committed stop"). |
| Byte counter underflow | Clamp to 0, error log with the stable code, once per source. | Fails loud. A residue above zero when the count is 0 is zeroed, so a drift cannot wedge admission. |
| Byte counter overflow | Not reachable: `int64`, sum taken as `int64`. `linux/386` is covered. | |
| The plugin's `Ack` hangs with the cap full | Memory is bounded. The stall lasts until the plugin recovers or a stop releases the waiters. The wait reason is `bytes` or `count`. Held positions are durable and sit in the queue; `ackPendingBytes` is 0, so no flush is requested. | Same as the count case in the first table. A stop releases both bounds. |
| Plugin-limited source, bytes held by delivery | Each delivery release admits one Ack and wakes waiters. A flush is requested only when the pending bytes alone block the waiter, so there is no flush per Ack. | The reviewer's storm case. `TestSource_AckByteWaitFlushCount` asserts the argued flush bound. |
| A flush request races a registration | The marker is read before `Flush`. A later registration is not covered, but its own `Persist` armed the timer. | Worst case is today's behaviour: one timer period. |
| Flush goroutine in flight at `Teardown` | `Teardown` finalizes the release first (`source.go:446`), so no new request starts, then waits for the goroutine inside its existing flush-and-drain deadline. | Bounded leak: the goroutine can outlive `Teardown` by the length of one store write, like the existing `WaitPendingWritesContext` wait. A late `Flush` on an empty batch is a no-op. |
| Snapshot-boundary ack with large positions | The boundary ack is admitted when it fits or when nothing is held. Every position ahead of it is persisted by flush-on-wait and delivered without new records. | Delivery never waits on new records. A test drives a gating source with positions above cap/2. |
| Held heap exceeds the counted bytes | A position that is a subslice of a larger buffer pins that buffer, or size-class rounding adds a few percent. The counted bytes understate the heap. | An external-system premise, not assumed. The 200-table run records `inuse_space` of positions against `conduit_source_ack_backlog_bytes`; the gate is a ratio of 1.5 or less. |
| A caller reuses the positions slice after `Ack` returns | The engine already retains `p` in `pendingAcks` without copying (`source.go:719`), so this is not new. | Bytes are stored at admission, so a reuse cannot desynchronize the counter. |
| A connector upgrade grows its position | The cap admits fewer positions. Nothing breaks, throughput may fall. | The gauge, the wait reason and the max-position gauge show it. `TestSource_AckBacklogPostgresPositionGrowth` pins the version 6 size. |
| SIGKILL while a flush request is outstanding or the waiter is parked | Nothing new is written by a parked waiter. A flush in progress is the persister's normal write. | Replays from the last durable position (Invariants 3 and 7). One chaos case drives it. |

### Upgrade and rollback

There is no change to serialized state, the protocol or configuration. Rollback is a revert.

- **Changed behaviour.** Memory falls for pipelines whose positions exceed 3,355 B. Throughput can fall for them if the
  cap, not the plugin, is the bottleneck. This is the open question below. Pipelines below that size are unaffected.
- **Older Postgres connectors.** The cap admits fewer positions with version 5 positions (7,566 B at 50 tables:
  17,739 positions; 30,066 B at 200 tables: 4,464). A user who pins an older connector gets less throughput headroom
  and the same safety. The runbook says so.
- **Mixed positions after an upgrade.** Positions written by an earlier release keep their longer entries until each
  table has been seen again (runbook). The first run after a connector upgrade can hold more bytes per position, so
  the cap binds earlier.
- **Cross-version.** The ack backlog is process-local and rebuilt from the durable position at restart, so there is no
  N / N+1 interaction.

### Tests

Every test is written first and must fail without the change. Guards are marked `// guard: <name> tests=<regexp>`
and listed in `.github/guardmut-guards.txt`, and the baseline stays empty.

- **`TestSource_AckBacklogBytesAreBounded`.** A fake plugin with a slow `runAck`; Acks of 3,616 B positions in a
  tight loop; the high-water bytes are at most `max(cap, 2 x largest Ack)`, and every position reaches the plugin once,
  in order. Guard `source-ack-backlog-byte-bound` on the byte condition in `admitAck`.
- **`TestSource_AckByteWaitFlushesPersister`.** The persister's clock is a `fakeClock` that is never advanced
  (`persister_test.go:283`), the threshold is 10,000, and the cap fills at fewer positions. The pipeline must
  complete. Without flush-on-wait it blocks until the test times out, so it fails. Guard
  `source-ack-byte-wait-flushes` on the flush request.
- **`TestSource_AckByteWaitFlushCount`.** The storm case. A slow `runAck`, one-position Acks of 14,266 B
  (`postgresPosition(200)`), a small cap (for example 64 positions' worth), the real persister with a counting
  wrapper. The persister's flush count must stay at or below
  `registered bytes / max(cap - largest Ack, cap/2)` plus timer ticks plus failed persists (see Flush-on-wait, Cost),
  and must not approach the number of registrations. It fails on both earlier conditions (round 0: every
  registration; round 1: every Ack once the delivery side has room). Variants:
  - **Slow store:** a persister store whose write blocks on a channel, released on a fake schedule, with the same bound.
  - **Funnel, small batches:** for example 8 positions per Ack through `funnel.Worker`, with the same bound.
  - **Large Ack:** one Ack above half the cap, so the `cap/2` term of the denominator governs.
  - Every variant asserts that no flush-on-wait `Flush` is parked on the persister's mutex while another one is
    pending, so at most one is pending at a time.
- **`TestSource_AckBacklog200TablesLiveness`.** 14,266 B positions (`postgresPosition(200)`), 8,192-position Acks, the
  real persister at default thresholds with a frozen clock. 100,000 positions must complete, and the high-water bytes
  are at most `2 x` one Ack. This is the case the cap puts under one bundle. Every Ack reuses one position buffer
  (the same 8,192 slices over one backing array), because 100,000 distinct 14 KB positions would be 1.36 GB; the
  counter counts `len`, not distinct memory, so the test is still exact.
- **`TestSource_AckBacklogOversizedAckBytes`.** A single Ack above the cap is admitted alone. A second Ack of the same
  size is admitted while the first is held. A third waits. A smaller Ack waits while the big one is held.
- **`TestSource_AckBacklogBytesReturnToZero`.** After each outcome: delivered, `io.EOF`, exhausted retries,
  teardown drop, the `deferredAckClosed` skip, an admitted-but-failed `Ack`. `ackBytes` and `ackBacklog` are both 0.
  A persist failure leaves both held.
- **`TestSource_AckBacklogBytesAccountingProperty`**, using `pgregory.net/rapid`. A state machine over admit, persist
  ok, persist fail, deliver, release, re-arm, stop. At every step `ackBytes` equals the sum over the held units. Outside
  a stop it never exceeds `max(cap, 2 x largest)`. At the end it is 0.
- **`TestSource_AckBacklogBytesUnderflowHeals`.** An injected drift clamps to 0, logs the code once, and a residue at
  an empty count is zeroed.
- **`TestSource_ReleaseAndRearm`** is extended: bytes are counted while released, a waiter parked on bytes is admitted
  by the release, and re-arm restores the byte bound with the count bound. `TestSource_OverlappingStopsKeepRelease`
  is run for a byte-parked Ack, in both orders.
- **`TestSource_AckBacklogBoundedWhilePersistFails`** is extended for bytes, and asserts that a failing store gets at
  most one flush request per registered Ack, and none while delivery holds the bytes. (This was the only flush
  assertion in the first draft, and it allowed the storm; `TestSource_AckByteWaitFlushCount` replaces it as the
  storm test.)
- **`TestSource_AckBacklogPendingBytes`.** `ackPendingBytes` equals the bytes in `pendingAcks` at every step of the
  property test, `ackUnrequestedBytes` equals the bytes of the units with `seq > ackFlushReqSeq`, and no flush is
  requested when `ackUnrequestedBytes == 0`.
- **`TestSource_AckBacklogSnapshotGate`.** A source that emits record k+1 only after ack k, with positions above cap/2,
  completes.
- **`TestSource_AckBacklogByteCapPinned`.** Pins `DefaultSourceAckBacklogBytes / len(postgresPosition(50)) >= 3 *
  DefaultPersisterBundleCountThreshold`, and logs the 200-table figure.
- **`TestSource_AckBacklogPositionSizes`** keeps its 64 MiB assertion for the bounded formats and adds that
  `DefaultSourceAckBacklogBytes >= maxAckBacklogBytes`, so the budget the test names is the cap the code enforces.
- **Metrics:** `TestSource_AckBacklogBytesGauge`, and the wait timer's `reason` label for both values.
- **Funnel:** `TestWorker_StopWithParkedInlineAck` and `TestWorker_StopDrainWithHungPluginWithinDeadline` run a variant
  where the Ack is parked on bytes, not count. They must fail if the release is after the lock.
- **Classic:** `TestSourceNode_StopWithBackpressuredHungPlugin` runs the same variant.
- **`BenchmarkSource_AckAdmission`** gains an 8,192-position case and stays within noise of `main` for the one-position
  case.
- **Race detector** at `-count=200` on admission, release, flush request and underflow tests.
- **`tests/chaos`:** one new case. SIGKILL while a waiter is parked on bytes with a flush requested; the restart
  replays from the last durable position. There is no new write path, so no other case changes.
- **Docs:** `docs/operations/source-ack-backlog.md`, the metric help text, and `llms.txt` and the `conduit.io` docs
  source for the new gauges and label, in the same PR (CLAUDE.md, "Docs move with code").

### Benchmark plan and gate

All arms use benchi, committed configs and the environment spec, medians with variance over at least three rounds.
Postgres connector v0.24.1, arch-v2, Postgres to file and Postgres to Kafka.

| arm | tables | build | purpose |
| --- | --- | --- | --- |
| A | 50 | `main` 936a472c | The control. 60,000 records/s offered. The earlier baseline run on 78fbaf7f (label `multitable-50t-cap60k-pg0240`) is not this arm's control; see the note below the table. |
| B | 50 | implementation | The default at the reference size. Expected to match A, because the cap admits 37,117 positions. |
| C | 200 | `main` 936a472c | The 200-table control. It tells us whether the plugin's ack rate, not the cap, is already the limit. |
| D | 200 | implementation, 128 MiB | The open question. |
| E | 200 | implementation plus a per-arm patch, one image per cap: 64, 256 and 512 MiB (128 MiB is arm D) | The cap sweep. |
| F | 200 | implementation plus a per-arm patch that disables flush-on-wait | Shows the cost of the 1 s timer, which flush-on-wait removes. Not a candidate. |
| G | 200 + 1 | implementation, two pipelines in one process: one throttled at 200 tables, one small and unthrottled | Measures the neighbour's throughput. `Flush` is process-wide, so a throttled pipeline must not cost its neighbour. Against the same shape on `main`. |

**Control commit (amended 2026-12-02).** A and C build `main` at 936a472c, the merge base of the implementation
(#3471), not 78fbaf7f. 78fbaf7f pins Postgres connector v0.24.0 and #3471 pins v0.24.1 (#3465), so A against B on
those two commits would measure the connector bump as well as the byte bound. 936a472c pins v0.24.1, the same as the
implementation. The harness refuses a control and implementation pair whose `go.mod` pins two connector versions. This
changes which commit the controls run, not the plan or any decision.

**How arms E and F are built.** The struct field that overrides the limit (`source.go:170-172`) is test-only, and a
`const` cannot be set at run time, so a real binary needs a different mechanism. The design's choice is a
committed patch per arm. The release path is not touched, so it needs no separate decision.

- Patches live under the benchi tree, `benchi/v021-cdc-parity/patches/<arm>.patch`. Each changes the constant (arm E) or
  turns flush-on-wait off (arm F), and nothing else.
- The harness applies the patch to its build tree before it builds that arm's image, and tags the image per arm. The
  `Dockerfile` and `Makefile` are not changed. The patched tree is a scratch copy, so the release path never builds it.
- **Fail closed.** Every build sets the gauges `conduit_source_ack_backlog_bytes_cap` and
  `conduit_source_ack_flush_on_wait` at source open (see Observability), and logs the same two values once at info
  level for humans. The harness scrapes the Conduit container's `/metrics` once the pipelines are running and before
  load starts, and applies these rules:
  1. A missing series, more than one distinct value, or any source whose series differs from what the arm requested
     fails the arm. Arm G has two sources, so each source's series must match.
  2. The log level is irrelevant, because the check reads the gauges, not a log line. An error-level line was rejected:
     it would write an uncoded error line on every source open in every deployment and trip error-rate alerting.
  3. The gauges are set from the value `admitAck` reads, through the same accessor (`ackLimit()`'s byte counterpart and
     the flush-on-wait mode accessor), not a separate copy of the constant. A patch that changes one and not the other
     fails the check.
  4. The check applies to the implementation arms (B, D, E, F, G) only. The `main` controls, A and C, have no such
     series and are exempt. Do not remove the check to make a control pass.
- **Patch application.** The harness runs `git apply --check` first, and then `git apply`, in a fresh copy of the tree
  for each arm (`run-aws.sh` rsyncs the local tree over the clone, so a shared tree could carry one arm's patch into the
  next). `run.sh` runs under `set -euo pipefail` (`run.sh:47`), so a failed apply stops the run.
- Arm E's caps are 64, 256 and 512 MiB. A 128 MiB cap is the default and equals arm D, so it has no patch, and a patch
  that failed to apply there could not be detected.
- `environment.txt` records the patch name and its hash for each arm.
- Published numbers come only from unpatched builds.
- This is not a setting. There is no flag, environment variable or config key, so nothing enters the public contract.

**Rejected: `-ldflags -X` variables.** The first revision of this section used two package-level string variables set
with `-X`. It lost for two reasons found in review:

- There is no route into the image. The `Dockerfile` has no `ARG` and runs `make build`, whose ldflags are fixed
  (`Makefile:23`), and the harness builds one tag with no build argument (`run.sh:186`). Adding one means editing three
  release-path files.
- It fails open. A misspelled `-X pkg.name=value` builds with exit 0 and leaves the variable empty, so the binary runs
  the default cap and the results are filed under the arm's label. A malformed-value check cannot catch it, because
  the value it sees is empty.

Recorded for each: sustained records/s (benchi's ground truth, acked at the destination), peak Conduit RSS, maximum of
`conduit_source_ack_backlog_bytes`, the sum of `conduit_source_ack_wait_seconds` per reason divided by wall time, and
a heap profile near the end of the 200-table arms. The profile gives `inuse_space` of position allocations. The ratio
to the gauge is the check on the held-heap premise.

**Regression gate.** A loss of more than 10% in sustained throughput on any arm against the same-shape control (B
against A, D against C) fails the implementation PR, per the benchi gate in the process table. The existing gates still
apply: bench-engine within its A/A floor, the file, s3 and Kafka arms within their A/A spread.

**Open question: does 128 MiB throttle 200 tables materially?** It cannot be answered from the design. The Postgres
`Ack` costs 1.83 us at 1 table, 6.42 us at 10 and 26.8 us at 50 (see "Status after merge"); extrapolated, 200 tables is
about 100 us per position, or about 10,000 records/s per `runAck` goroutine. The pipeline may therefore already be
bound by the plugin's ack rate before the cap matters, in which case arms C and D match. If D loses more than 10%
against C, the decision rule is:

1. If a cap of 256 MiB or less recovers it (arm E), the default becomes that cap and the sizing table above changes.
2. If it does not, flush-on-wait is not the limiting factor either way and the byte-threshold alternative is added on
   top (see the alternative above).
3. If neither recovers it, the default is kept and the loss is the cost of bounding memory at 200 tables. DeVaris
   decides that, in writing on the PR, because it trades throughput for memory; it is not a data-loss gap.

The default is not final until arms D and E are in.

### What changes in the sections above

- **Summary.** Gains a paragraph pointing here. "The resulting bound is exact" still holds for the count.
- **"The count and the bound".** The sentence that a full backlog could be all positions waiting for the 1 s timer
  still holds for the count. For bytes the same stall is removed by flush-on-wait, not by a ratio.
- **"Alternatives considered", item 10.** It said to revisit a byte bound at about 1.6 KB. That point was passed (about
  22 Postgres tables), and the item is now adopted by this amendment.
- **"Amendment: Postgres positions are not bounded by their format".** Its sentence that a byte bound "needs the
  persister to flush on bytes too" is answered by flush-on-wait here.
- **"Status after connector v0.24.0".** The last bullet's open decision is made by this amendment.
- **"Observability" and "Tests".** Extended by the sections of this amendment, not rewritten.

### Decided, proposed and still open

Decided (DeVaris, 2026-12-02): add a byte limit to the ack backlog. Nothing else in this amendment is recorded as
decided.

Proposed by this design; DeVaris confirms at sign-off:

- **The two-Ack floor**, not a hard cap. The count rule caps it at today's count-only bound.
- **Underflow clamps**, with the three conditions in Accounting.
- **The cap is a constant.** The revisit trigger is in Configuration.

Provisional: **128 MiB** until arms D and E have run.

### Status after implementation (#3446, byte bound)

Implemented in `pkg/connector/source.go` as specified above: `DefaultSourceAckBacklogBytes` (128 MiB), the
`max(cap, 2*b)` rule, flush-on-wait with `ackUnrequestedBytes`, bytes stored with each unit and released at every site,
underflow clamping with the coded error and counter, and the metrics and runbook changes. Differences from the text
above, none of which changes behaviour:

- The three release guards carry distinct names, because guardmut requires unique guard names:
  `source-ack-bytes-release-unregistered`, `-closed` and `-delivered`, all with
  `tests=^TestSource_AckBacklogBytesReturnToZero$`. The names `source-ack-backlog-byte-bound` and
  `source-ack-byte-wait-flushes` are as specified.
- `TestSource_AckBacklogBytesAreBounded` uses a 5-position cap at 3,616 B, not the production cap, so it runs in
  milliseconds. The 200-table test uses the production cap.
- The funnel and classic stop tests (`TestWorker_StopWithParkedInlineAck`, `TestSourceNode_StopReleasesAckWaiters`) use
  fake sources that park without a reason; the bytes variants live at `connector.Source` level
  (`TestSource_ReleaseAndRearmBytes`, `TestSource_OverlappingStopsKeepReleaseBytes`,
  `TestSource_TeardownReleasesAckParkedOnBytes`).
- The flush request records `ackFlushReqSeq = nextAckSeq`, not an `ackRegisteredSeq` atomic (which was removed). Every
  unit appended before the request is then on the requested side, which is exactly what zeroing `ackUnrequestedBytes`
  does, so the subtraction in `onPersistFlushed` is exact and a would-be negative value is reported through
  `CONNECTOR_SOURCE_ACK_BYTES_ACCOUNTING` like the other counters. A unit appended but not yet registered when the
  flush runs is covered by its own `Persist` arming the timer, as the lost-request argument already says.
- The slow-store variant is `TestSource_AckByteWaitFlushCountSlowStore`. It asserts on requests, not only writes, with a
  15 ms store and, in two cases, a real persister timer so a flush is in flight when a waiter parks. That is the case
  that separates `ackUnrequestedBytes` from `ackPendingBytes` (round 2): against round 2 it sees 40 requests for 1,500
  Acks against a bound of 25.
- The funnel variant is `TestFunnel_ByteWaitFlushCount` (`tests/chaos`): a real `connector.Source` and persister behind
  a real `funnel.Worker` for inline acks, sub-batch acks (nacks to a DLQ), a batching destination (`ackBehind`) and a
  fan-out (run ledger), with the persister timer at 10 minutes.
- The chaos case is `TestSIGKILL_AckParkedOnBytes` (`tests/chaos`): positions padded to 256 KiB, the plugin stops taking
  acks after 5, the child is killed while an `Ack` is parked on bytes and flush-on-wait has made the backlog durable.
- Not yet done: benchmark arms A to G (the default stays provisional). The maintainer session runs them.

Still open, to resolve with data: whether 128 MiB throttles 200 tables materially (arms C, D, E), and whether
counted bytes track held heap (ratio of 1.5 or less, from the 200-table heap profile).

## Related

- #3446: the defect.
- #3440: the results, at 9b0f7a52 and 80470de4.
- `20260723-source-ack-persist-ordering-fix.md`: Approach A.
- `20260728-snapshot-handoff-deferred-ack-deadlock.md`: Approach A2, which introduced the queue this bounds.
- #2680: the persister callback must not block.
- #1659: a stop must not mask the real cause.
- `20261130-cdc-position-encoding-and-the-ack-path.md`: the `runAck` ceiling and item F.
