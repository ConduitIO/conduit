# Bounding the source ack backlog

## Summary

`connector.Source` holds positions that are already durable in
`deferredAckQueue` until its delivery goroutine hands them to the plugin.
Nothing limits the size of that queue. If a pipeline delivers records faster
than the plugin accepts acks, the queue grows at the difference between the two
rates. It keeps growing until the pipeline stops, or until the process runs out
of memory (#3446).

This change makes `Source.Ack` wait while the post-persist backlog is at or
above a soft limit of 40,000 positions:

- The wait holds no lock.
- Callers pass the wait in the order they arrived.
- The wait is released by delivery progress, by `ctx`, and by a new
  `Source.ReleaseAckWaiters` that both engines call at the start of a stop.

With this change, a pipeline whose plugin acks more slowly than records are
delivered runs at the plugin's ack rate, with bounded memory. A pipeline whose
acks keep up never reaches the limit and sees no change.

Risk tier: **Tier 1** (ack path, `pkg/connector`, `pkg/lifecycle-poc/funnel`,
`pkg/lifecycle/stream`).

This is a permanent guard, not a bridge. The levers that make acks cheaper
(below) raise the rate at which a pipeline reaches the limit, but they do not
remove the need for one. Any plugin can be slower at acking than the engine is
at delivering.

## Context

### What we observed

The evidence comes from the v021-cdc-parity kafka arm: arch-v2, c6i.8xlarge,
175k ops/s offered, with postgres#479, postgres#480 and #3444 applied. The raw
data is committed in #3440 at 80470de4, under
`benchi/v021-cdc-parity/results-aws/`:

| run | what | Conduit container memory |
| --- | --- | --- |
| `20261130T233046-profK-main` | main (67bc9d64) | flat, 202-222 MiB |
| `20261130T232423-profK-new-items123` | items 1-3 (ffe972a) | 376 MiB to 2.8 GiB; heap at exit 26 MB |
| `20261130T233923-profK-midrun` | ffe972a plus heap snapshots every 20 s (`diag/kafka-heap-midrun`, 4ace146, not for merge) | 372 MiB to 2.07 GiB |

In the mid-run snapshots, live heap was 364 MB, then 605 MB, then 970 MB. The
goroutine count stayed at about 54. 755 MB of the 970 MB were source positions,
allocated by `json.Marshal` in `logrepl.(*CDCHandler).buildPositionAt` and held
after their records had been delivered. Record payloads were not retained. The
heap profile at exit holds 26 MB because teardown drains the queue, which is
why earlier profiling missed the growth.

These runs are diagnostic only (`PROFILE=1`, one round). No rate in them is
published.

### The mechanism

An ack goes through four stages:

1. **`Source.Ack`** (`source.go:628`). Under `Instance.Lock` it writes
   `State`, appends `pendingAck{seq, positions}` and registers a `Persist`.
2. **The persister.** It flushes when 10,000 positions have accumulated
   (`persister.go:206`, counted across all connectors) or after 1 s
   (`persister.go:213`, armed by the first `Persist`). It then calls
   `onPersistFlushed`, which moves every pending ack with
   `seq <= durableAckSeq` onto `deferredAckQueue` (`source.go:723-727`).
3. **`deliverDeferredAcks`**, one goroutine per source. It swaps the whole
   queue out and sends each position set over the run stream. The in-process
   stream used by built-in connectors is unbuffered.
4. **The SDK's `runAck`**, one goroutine per plugin. It calls `impl.Ack` once
   for each position.

Stages 1 and 2 are never slowed by stages 3 and 4. That is deliberate:
Approach A2 (`20260728-snapshot-handoff-deferred-ack-deadlock.md`) moved the
`Send` off the persister callback so that a slow plugin could not stall the
process-wide flush (#2680). A2 put a queue between the two sides, but it never
bounded that queue.

The backlog therefore grows by `(delivery rate - plugin ack rate)` positions per
second:

- The Postgres plugin's per-position `Ack` is the bottleneck. The ceiling of one
  `runAck` goroutine is measured in
  `20261130-cdc-position-encoding-and-the-ack-path.md`.
- The kafka arm on `main` delivered about 92k/s and stayed under it.
- With the 8192 read size and the schema cache it delivered about 140k/s (pass
  J1, #3440 at 9b0f7a52), and the backlog grew.

### What this is not, and what it withdraws

It is not data loss. A position reaches `deferredAckQueue` only after it is
durable (Invariant 1, `onPersistFlushed`). After a kill, the plugin reopens
from the durable position, so the worst outcome is duplicates, never a gap. It
is still a defect: an unbounded queue on the data path ends in an OOM kill.

It withdraws a number. Pass J1's kafka figure of 140,183 rec/s, a 0.890 ratio
against Connect, is not a sustainable rate. It appears in only three places:

- #3440 (commit 9b0f7a52 and the PR body);
- the pass J comments on postgres#479, postgres#480 and #3444;
- #3446.

It appears in no published page, release note or README. The kafka row of any
results page waits for the post-fix run that this change must deliver (see
Regression gate).

### Constraints

- **Invariant 1.** No ack may move earlier.
- **Invariants 2 and 4.** Acks reach the plugin in the order `Ack` assigned
  them a `seq`, and `State` only moves forward. A wait in front of `Ack` must
  not let a later caller overtake an earlier one.
- **#2680.** The persister callback must not block on the plugin.
- **Snapshot handoff.** Postgres emits nothing until its snapshot-boundary ack
  is delivered, so the wait must never depend on the plugin producing more
  records.
- **Stop.** Stopping a pipeline whose plugin has hung must take no longer than
  it does today.

## Decision

### The bound

`ackBacklog` counts positions that are durable but not yet delivered: those in
`deferredAckQueue`, plus those `deliverDeferredAcks` is currently delivering.
`Source.Ack` waits while `ackBacklog >= DefaultSourceAckBacklogLimit`.

```go
// DefaultSourceAckBacklogLimit is the soft bound on positions that are durable
// but not yet delivered to the plugin. See
// docs/design-documents/20261130-bounded-source-ack-backlog.md.
const DefaultSourceAckBacklogLimit = 4 * DefaultPersisterBundleCountThreshold // 40,000
```

It is a soft limit. Admission checks the count before the caller's positions
are queued, and `onPersistFlushed` then moves a whole flush's worth at once. The
hard bound is therefore:

    ackBacklog < DefaultSourceAckBacklogLimit + F

`F` is the most positions one flush can move. A flush moves every pending ack
whose `seq` is now durable.

- When the count threshold is crossed, `triggerFlush` resets `bundleCount` and
  waits for any previous flush (`persister.go:206, 353-368`). It does this
  inside `Persist`, under `Instance.Lock`.
- The timer-driven path does not block. But the next threshold crossing does,
  so pending acks cannot pile up past one threshold plus the batch that
  crossed it.
- `F` is therefore at most the persister's count threshold plus one `Ack`
  call's batch: about 10,000 + 8,192 at shipped defaults. That gives a hard bound of about 58,000 positions, or 9-12 MB at the
150-200 bytes per Postgres position measured in `profK-midrun`.

The condition is `< limit`, and the count drains to zero without any further
`Ack`. So a single `Ack` carrying more than the limit cannot wedge the source:
it waits until the backlog is below the limit and then goes in.

### Order through the wait

Each caller takes a ticket under `ackMu` on entry. It passes the wait only when
its ticket is the next one to admit and the backlog is below the limit. Callers
therefore leave the wait in the order they entered it.

The tickets are defence in depth. Both engines appear to serialize `Ack` per
source:

- **Classic:** `SourceAckerNode`'s semaphore (`source_acker.go:37-39, 99`).
- **arch-v2, inline acks:** `processingLock` (`worker.go:802-806`).
- **arch-v2, fan-out:** one batch's `multiAckNacker` releases under its own `m.mu`
  (`worker.go:1840, 1886, 1965+`). Order across batches comes from
  `deferOrdered` and `ackBehind` (`worker.go:1190-1196`).

No one has proved that serialization for every path. Without tickets, any path
that is not serialized would let a broadcast wake admit the later caller first.
Its `State` write (`source.go:656`) would then be overwritten by the earlier
caller, and the stored position would move backwards. With tickets, order
across concurrent `Ack` calls is decided at entry, exactly as `Instance.Lock`
decides it today. Tickets are removable only after `Ack` is proved serial per
source in both engines.

The fan-out path adds one lock interaction. A flusher parked in the wait holds
that batch's `m.mu`, so the other branches voting on the batch block behind it.
That resolves when the backlog drains or on release, because the parked flusher
is woken first. "No new lock order" is therefore not quite true: the backlog
wait can now sit inside `m.mu`. It never sits inside `Instance.Lock`, `ackMu` or
`processingLock`, and nothing the delivery goroutine needs is under `m.mu`.

### The wait

The waiter takes its ticket, checks the backlog, checks the release flag and
captures the wake channel, all under one `ackMu` hold. That closes the
lost-wakeup window.

**Fast path.** Most `Ack` calls never wait. The classic engine calls `Ack` once
per message (`source_acker.go:114, 163`), so the uncontended cost matters.
Under one `ackMu` hold, if no waiter is parked (`ackWaiters == 0`) and the
backlog is below the limit, `Ack` is admitted without taking a ticket and
without a broadcast. This keeps FIFO order, because nobody is ahead.
Broadcasts, which close the wake channel and allocate a new one, happen only
when `ackWaiters > 0`. The sketch below shows only the slow path.
`BenchmarkSource_AckAdmission` pins the fast path: it must be within noise of
`main`'s `Ack`.

```go
func (s *Source) waitAckBacklog(ctx context.Context) error {
	s.ackMu.Lock()
	ticket := s.nextAckTicket
	s.nextAckTicket++
	for {
		if s.ackReleased ||
			(ticket == s.admitAckTicket && s.ackBacklog < DefaultSourceAckBacklogLimit) {
			if ticket == s.admitAckTicket {
				s.admitAckTicket++
				s.broadcastAckWakeLocked() // the next ticket may now be admissible
			}
			s.ackMu.Unlock()
			return nil
		}
		wake := s.ackWake
		s.ackMu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			s.abandonAckTicket(ticket) // admits past it, see below
			return &AckWaitCanceledError{Err: ctx.Err()}
		}
		s.ackMu.Lock()
	}
}

// broadcastAckWakeLocked requires ackMu.
func (s *Source) broadcastAckWakeLocked() {
	close(s.ackWake)
	s.ackWake = make(chan struct{})
}
```

`abandonAckTicket` runs under `ackMu`.

- If the ticket is the one being admitted, it advances `admitAckTicket` past it
  and past any later tickets already abandoned, then broadcasts.
- Otherwise it adds the ticket to a small abandoned set. Admission skips
  tickets in that set when it reaches them.

Either way, one canceled waiter cannot stall the callers behind it, whether it
was the current ticket or not. `ackWake` and the ticket
counters are initialized in `Open` before the delivery goroutine starts.

The wait runs at the top of `Ack`, before `preparePluginCall` and before
`Instance.Lock`:

- If it held a `wg` slot while waiting, `Teardown`'s `s.wg.Wait()` would
  deadlock.
- If it held `Instance.Lock`, it would block the delivery goroutine's `RLock`
  in `preparePluginCall`. That is an outright deadlock.

```go
func (s *Source) Ack(ctx context.Context, p []opencdc.Position) error {
	// Invariant 7 / #3446: bound the durable-but-undelivered backlog, so a
	// plugin that acks slower than records are delivered slows the pipeline
	// instead of growing memory until the process is killed.
	// guard: source-ack-backlog-bound tests=^TestSource_AckBacklogIsBounded$
	if err := s.waitAckBacklog(ctx); err != nil {
		return err
	}
	cleanup, err := s.preparePluginCall()
	...
```

### Where the count moves

- **`onPersistFlushed`** adds `len(positions)` on the same
  `!deferredAckClosed` branch that appends to the queue. It already runs under
  `ackMu`.
- **`deliverDeferredAcks`** subtracts `len(positions)` after each
  `deliverOneAck` returns, whatever the outcome: delivered, dropped in
  teardown, `io.EOF`, or exhausted and escalated. If the count is now below
  the limit, it broadcasts the wake.
  - The counter is separate from `len(deferredAckQueue)`, because the delivery
    goroutine swaps the queue out before delivering it.
  - A position leaves the count when its `Send` returns. Retries are bounded by
    `maxDeferredAckRetries`, but a single `Send` to a hung plugin returns only
    once `Teardown` cancels the stream. Until then the waiters are released by
    `ReleaseAckWaiters`, not by the count.

### Releasing waiters on stop

`Source.ReleaseAckWaiters()` releases every waiter. It is idempotent, and
`ackReleased` never resets for the life of the `Source`. Both are required:
`Worker.Stop` can run more than once, and the funnel also reaches
`tearDownSource` from the EOF path (`worker.go:794`). Admission then stops
checking the bound, and the ack continues to `preparePluginCall` exactly as it
does today. It works in three steps:

1. Set `ackReleased` under `ackMu`.
2. Broadcast the wake.
3. Set `tearingDown`, which keeps its existing meaning for the delivery
   goroutine.

Three places call it:

- **`Teardown`, first thing.** `Teardown` already sets `tearingDown` there.
- **`funnel.Worker.Stop`, as its first statement, before
  `acquireProcessingLock` (`worker.go:272`).** `Stop` takes the lock before it
  sets `w.stop` (`worker.go:272-285`). The release therefore goes ahead of
  both, and it does not depend on `w.stop`. This is required.
  - The first task holds `processingLock` across its inline `Ack`
    (`worker.go:802-806, 839`).
  - Without this release, `Stop` would wait on the lock until its deadline, and
    `Teardown` would never run.
  - With it, the parked `Ack` proceeds the same way it does today: it
    persists, queues behind the hung delivery, and lets the worker release the
    lock. `Stop` then takes its normal drain and teardown path, and that path's
    budget bounds the hung plugin, as it does today.
- **The classic engine's `SourceNode.Run` deferred teardown, before
  `openMsgTracker.Wait()` (`pkg/lifecycle/stream/source.go:119-121`).** That
  wait blocks until every open message is acked. A message whose ack is parked
  in the backlog wait would block it forever, and `Teardown` would never run.
  `SourceAckerNode` calls `Ack` once per message (`source_acker.go:114, 163`).

After the release, every waiter passes at once, bypassing the tickets.
Concurrent callers then race on `Instance.Lock`, exactly as they do today.
`seq` is still assigned under that lock, so the durable order and the plugin's
order stay consistent with each other.

The release is sticky. If `Stop` fails and the pipeline keeps running, the
bound stays off for that `Source`. That does not happen in practice: a failed
`Stop` either retries, which releases again with no effect, or the pipeline
fails and is torn down. The next run builds a new `Source`
(`instance.go:203`), and the bound comes back. The info log notes the release.

Acks issued by the destination flusher drain also skip the bound until
`Teardown` finishes. Memory growth during a stop is therefore
bounded by the stop deadline, and a test pins that (see Tests).

Releasing on stop does not make an ack early. Released callers still persist
first, and the plugin still learns about a position only after it is durable.
The only change is that the backlog may pass the bound during a stop, which is
bounded by the stop itself.

### Errors

A canceled wait returns `*AckWaitCanceledError` (it wraps `ctx.Err()` and
carries a stable error code).

- **funnel.** `Worker.Ack` (`worker.go:1272-1279`) and the partial ack on
  the nack path (`worker.go:1356-1360`) do not fail the pipeline on it. The
  source is stopping, and the error must not mask the real cause (#1659).
  - Unlike the `io.EOF` case, they return straight away. They skip
    `w.DLQ.Ack` and `updateTimer` (`worker.go:1281-1282`), because those
    records were not acked: they replay (at-least-once).
  - The DLQ nack window and the throughput metrics do not count them.
- **Classic.** `SourceAckerNode` does the same.

Today `Source.Ack` never returns a `ctx` error, so this is a new error class.
Both callers get a test for it.

### Why the bound sits after the persister

`pendingAcks` is bounded by the persister's count threshold and 1 s timer when
flushes succeed. If the bound counted `pendingAcks` too, any limit at or below
one bundle would make `Ack` wait for the 1 s timer on every bundle.

When flushes fail, `pendingAcks` does grow (`source.go:690-700` returns early):

- While the plugin runs, `reportPersistError` sends the failure on `errs`,
  which the node reads, and the pipeline fails. The growth is therefore bounded
  by the time it takes to fail.
- During teardown, `Teardown` reports it.

The failure table below covers both cases. `pendingAcks` is not bounded
separately.

### Why 40,000, and why positions, not bytes

- **Delivery is never starved.** With four bundles queued, the delivery
  goroutine always has the next flush's work while the persister writes the
  one after it.
- **Memory is bounded.** The hard bound is about 58,000 positions. Each
  built-in source's worst-case position size comes from its position format,
  using field maxima, not from sampled data:

  | connector | worst-case position | hard bound |
  | --- | --- | --- |
  | Postgres | 150-200 B (also measured in `profK-midrun`) | 9-12 MB |
  | file, kafka, s3 | derived before merge | filled before merge |

  Filling these rows is a merge condition for the implementation PR, not for
  this design. `TestSource_AckBacklogPositionSizes` asserts that each format's
  worst case times 58,000 is under 64 MB, which is about 1.1 KB per position.
  It fails when a format grows past that, which reopens this decision with a
  byte bound. A debug-level gauge, `conduit_source_position_bytes_max`, makes
  a violation visible in production.
- **A pipeline whose acks keep up never reaches the limit.** Its steady-state
  backlog is one flush, about 10,000 positions.

A byte bound would need `len()` of every position on the hot path. A
per-pipeline setting would be a config-schema change with its own versioning
plan. Neither is justified by any measurement so far. If a source's positions
are measured above about 1 KB, this design is reopened with a byte bound.

### What users see

A pipeline that is ack-bound runs at its plugin's ack rate with flat memory.
Before this change it ran faster for a while and then was killed. There is no
new CLI surface, API field or config. Operators see the condition through
metrics and logs (see Observability).

## Alternatives considered

1. **Block in `onPersistFlushed`.**
   - This is the smallest diff.
   - It runs in the persister's shared callback goroutine, so one slow plugin
     would stall every connector's flush. That is #2680.
   - Rejected.
2. **Coalesce the queue to the newest position.**
   - It would make the backlog O(1) for Postgres, whose ack is cumulative (an
     LSN).
   - The SDK contract is one ack per position. Kafka commits per partition, and
     RabbitMQ and SQS ack individual messages.
   - The strategic version is a capability a plugin declares, such as
     `AckCumulative`, under which the engine delivers only the newest queued
     position. That is a protocol change (`conduit-connector-protocol`), so it
     needs its own versioning discussion.
   - Rejected as the fix. It is the most promising lever on Postgres's ack
     ceiling and is tracked as a follow-up.
3. **Send several queued sets in one `Send`.**
   - It saves per-`Send` overhead.
   - `runAck` still calls `impl.Ack` once per position, so it raises the
     ceiling a little and bounds nothing.
   - Follow-up.
4. **Make the plugin's `Ack` cheaper.**
   - Example: the position encoding change, item F in
     `20261130-cdc-position-encoding-and-the-ack-path.md`.
   - It raises the ceiling and bounds nothing.
   - Follow-up.
5. **Bound it in the funnel with an engine-wide ack credit.**
   - The funnel cannot see the plugin's ack rate, because the queue lives in
     `connector.Source`.
   - It would also have to be duplicated in the classic engine.
   - Rejected.
6. **Drop the oldest queued acks when full.**
   - The positions are durable, but a snapshot-gating source deadlocks if its
     boundary ack is the one dropped.
   - Postgres WAL retention would grow without bound.
   - Rejected.
7. **A weighted semaphore (`x/sync/semaphore`).**
   - It is FIFO and has no lost wakeups.
   - It has no release-all for stop, and `Acquire(n > size)` blocks forever.
   - Its release would have to be threaded through every drop path.
   - Rejected in favour of the ticketed broadcast above.

## Failure-mode analysis

| Case | What happens | Why it is safe |
| --- | --- | --- |
| Plugin `Ack` hangs; stop requested (funnel, inline ack) | `Worker.Stop` calls `ReleaseAckWaiters` before it takes `processingLock`. The parked `Ack` persists, queues and returns. `Stop` then drains and tears down within its usual budget. | Same outcome and the same bound as today's hung-plugin stop. Positions past the last durable one replay. |
| Plugin `Ack` hangs; stop requested (funnel, flusher ack) | The release wakes the flusher, its flush completes, and the drain proceeds. | Same as above. |
| Plugin `Ack` hangs; no stop | The pipeline stalls with bounded memory. The wait metric and log show it. | A stall is visible and recoverable. Unbounded growth ended in a kill. |
| `ctx` canceled while waiting | `AckWaitCanceledError`; the ticket is abandoned; nothing is queued or persisted for that call. | The records replay. It is not reported as the root cause (#1659). |
| `Teardown` while a caller waits | `ReleaseAckWaiters` runs first, and the caller proceeds into the existing paths (`s.wg`, `ErrPluginNotRunning`). | Existing `Teardown` reasoning; the waiter held no `wg` slot. |
| Delivery retries exhaust while running | Escalated on `errs`; the count is released. | The node fails the pipeline; waiters wake on the release or on stop. |
| Plugin ended the stream (`io.EOF`) | Dropped, the count is released, and later sends fail fast. | Unchanged (#1659). |
| Persist fails while running | `pendingAcks` grows until `reportPersistError` fails the pipeline via `errs`. | No ack is sent for undurable positions (Invariant 1). |
| Persist fails during teardown | `Teardown` returns the error. | Unchanged. |
| Snapshot-boundary ack (Postgres) | It is queued before any later ack waits, and it is delivered. | Delivery never waits on new records. |
| Two concurrent `Ack` callers (any path not serialized upstream) | Tickets admit them in arrival order. | No reordering beyond today's `Instance.Lock` race. |
| Fan-out flusher parked under a batch's `m.mu` | The other branches of that batch block behind it. | It clears when the backlog drains or on release. The delivery goroutine needs nothing under `m.mu`. |
| Plugin `Ack` hangs; classic stop | `SourceNode.Run` calls `ReleaseAckWaiters` before `openMsgTracker.Wait()`, and the parked ack proceeds. | Same as today's hung-plugin stop. |
| `Stop` runs twice, or EOF teardown after `Stop` | `ReleaseAckWaiters` is idempotent. | `ackReleased` never resets. |
| SIGKILL while callers wait | Queued positions are durable. | The restart replays; the existing tests/chaos kill-mid-ack cases cover it. |
| A single `Ack` larger than the limit | It waits until the backlog is below the limit, then goes in. | The count drains to zero without further `Ack` calls. |

## Backward compatibility, upgrade and rollback

- No change to serialized state, protocol or config.
- Rollback is a revert, which removes the bound and the error type.
- Connector authors see nothing new: `Ack` is still called once per position,
  in order.

## Observability

- `conduit_source_ack_backlog{pipeline_id, connector_id}` (gauge): positions
  that are durable but undelivered. A value at the limit means the plugin is
  the bottleneck.
- `conduit_source_ack_wait_seconds{pipeline_id, connector_id}` (timer): time
  spent in the wait. A non-zero rate means the pipeline runs at the plugin's
  ack rate.
- An info log the first time a source waits, then at most once a minute:
  `source ack backlog full: pipeline running at the connector's ack rate`.
  It is info rather than warn, because it describes throughput, not a fault.
- `docs/operations/` gets a runbook entry. It is not a fault: check the
  plugin's `Ack` cost (for Postgres, see item F).
- No new CLI, API or MCP surface, so no `--json` or error-code change applies
  beyond `AckWaitCanceledError`'s code.

## Tests

Every test is written first and must fail without the fix.

- **`TestSource_AckBacklogIsBounded`.** A fake plugin whose `runAck` sleeps
  for each position, with `Ack` called in a tight loop. It asserts:
  - the backlog high-water mark is below `limit + F`;
  - every position reaches the plugin exactly once, in order.

  This is the guard's `tests=` target.
- **`TestSource_AckBacklogConcurrentCallersKeepOrder`.** Two goroutines call
  `Ack` while the backlog is full. Plugin order and `State` must match ticket
  order. Run with `-race -count=200`.
- **`TestSource_ReleaseAckWaitersWakesParkedAck`.** The delivery goroutine is
  blocked in `Send` and a waiter is parked. `ReleaseAckWaiters` releases it.
  This covers the check, park and release interleavings. Run with
  `-race -count=200`.
- **`TestSource_AckBacklogWaitHonorsContext`.** A canceled `ctx` returns
  `AckWaitCanceledError`, persists nothing, and admits the next ticket. It
  covers two cases: the canceled ticket is the current one, and the canceled
  ticket is behind the current one, so the skip happens later.
- **`TestSource_ReleaseAckWaitersIdempotent`.** Calling release twice, and
  then `Teardown`, neither panics nor un-releases.
- **`TestWorker_StopDrainWithHungPluginWithinDeadline` (funnel, batching and
  fan-out).** With a hung plugin, the destination flusher drain after release
  finishes inside the stop ctx. The fan-out case parks a flusher under the
  batch's `m.mu`.
- **`TestSourceNode_StopWithParkedAck` (classic).** With a full backlog and a
  hung plugin, `Run`'s deferred teardown is not blocked by
  `openMsgTracker.Wait()`.
- **`TestSource_AckBacklogReleasedOnEveryDeliveryOutcome`.** The count returns
  to zero after each of: delivered, `io.EOF`, exhausted retries, teardown drop.
- **`TestSource_AckBacklogPositionSizes`.** Measures the maximum position size
  of each built-in source. Fails when the hard bound exceeds 64 MB.
- **`TestWorker_StopWithParkedInlineAck` (funnel).** The backlog is full, the
  plugin is hung, and the first task is parked in an inline `Ack`. `Stop`
  returns within its deadline. This test fails without the `Worker.Stop`
  release.
- **`TestWorker_AckWaitCanceledIsNotRootCause` and
  `TestSourceAckerNode_AckWaitCanceled` (classic).** A force-stop does not
  report the cancel as the pipeline's cause.
- **Guard mutation.** `// guard: source-ack-backlog-bound` and
  `// guard: worker-stop-releases-ack-waiters` go in
  `.github/guardmut-guards.txt`. Removing either must fail its test.
- **tests/chaos.** Runs unchanged. The fix adds no state and no crash point,
  and a waiting `Ack` has written nothing.

## Regression gate

The PR is not done until all three hold:

- **bench-engine** (`make bench-engine`). The fake connectors ack instantly and
  never reach the limit, so there should be no change beyond the A/A floor.
- **AWS kafka arm**, three rounds at pass J's configuration. Conduit memory is
  flat across every round. The measured rate is committed and replaces pass
  J1's 140k in every place listed under "What this is not". The rate is
  expected to drop to about the plugin's ack rate, which is a prediction until
  it is measured.
- **AWS file, s3 and pg arms.** Unchanged within their A/A spread.

## Related

- #3446: the defect. #3440: the results (9b0f7a52, 80470de4).
- `20260723-source-ack-persist-ordering-fix.md`: Approach A.
- `20260728-snapshot-handoff-deferred-ack-deadlock.md`: Approach A2, the queue
  this bounds.
- #2680: the persister callback must not block. #1659: a stop must not mask the
  real cause.
- `20261130-cdc-position-encoding-and-the-ack-path.md`: the `runAck` ceiling
  and item F.
