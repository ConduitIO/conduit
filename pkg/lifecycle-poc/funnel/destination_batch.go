// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package funnel

import (
	"context"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
)

// defaultMaxBatchSize is the flush threshold used when a destination enables
// batching via sdk.batch.delay but leaves sdk.batch.size unset (the SDK's
// default). It bounds the pending buffer by record count, so a fast source can
// never grow it without limit. 3000 matches Kafka Connect's JDBC sink default
// (batch.size=3000), so a Conduit Postgres destination that does not configure
// batching flushes the same number of rows per round-trip as the sink it is
// benchmarked against in the v0.21 CDC-parity suite.
//
// It is a fallback, NOT a cap: effectiveBatchSize returns a larger explicit
// sdk.batch.size verbatim, so a connector that asks for more than 3000 gets it.
// See docs/design-documents/20261017-funnel-destination-batching.md.
const defaultMaxBatchSize = 3000

// maxInFlightFlushes is the read-ahead credit: how many destination flushes may
// be enqueued to the flusher goroutine (and in flight) at once, beyond the one
// the flusher is currently writing and the batch doBuffered is accumulating.
// 2 is enough to keep the destination saturated while the source reads ahead,
// and bounds buffered-but-unacked memory to (maxInFlightFlushes+2)×
// effectiveBatchSize records. See
// docs/design-documents/20261019-funnel-read-ahead-pipelining.md.
const maxInFlightFlushes = 2

// errBuffered is a sentinel returned by DestinationTask.doBuffered to signal
// that the batch was buffered but not yet flushed or acknowledged. The worker
// treats it as "continue to the next source read without acknowledging the
// source" — the source ack is deferred until the flush that durably writes the
// record (Invariant 1).
var errBuffered = cerrors.New("(internal) records buffered, awaiting flush")

// deferredAckError marks an error from a queued source ack/nack (see
// deferOrdered), e.g. a processor nack the DLQ refused. Close returns it, unlike
// other flush errors it only logs, because it is a pipeline failure the worker
// would have returned immediately before the ack was queued.
type deferredAckError struct{ err error }

func (e *deferredAckError) Error() string { return "deferred source ack failed: " + e.err.Error() }
func (e *deferredAckError) Unwrap() error { return e.err }

// isDeferredAckError reports whether err comes from a queued source ack/nack.
func isDeferredAckError(err error) bool {
	var d *deferredAckError
	return cerrors.As(err, &d)
}

// pendingBatch is one source batch whose records are buffered, awaiting flush.
// It carries the source *Batch (to mark per-record nacks and to ack/nack) and
// the ackNacker that would have acked it had it been written immediately.
//
// A pendingBatch with a non-nil action carries no records: it is an ordered
// source ack/nack (see deferOrdered) that must run only after every earlier
// pendingBatch has been written and acked.
type pendingBatch struct {
	batch *Batch
	acker ackNacker
	// action, when set, replaces the batch/acker pair: it is the source
	// ack/nack of records that bypassed the destination (filtered or nacked
	// upstream), queued so it is released in source order behind the records
	// buffered ahead of it.
	action func(context.Context) error
	// done, when set, marks a drain barrier (see Drain): it carries no records
	// and no action (batch is nil). The flusher closes it once every earlier
	// entry has been written and acked.
	done chan struct{}
}

// flushSpan is one pending batch's contiguous range in the concatenated record
// slice built by flush, so destination acks can be mapped back to the owning
// source batch.
type flushSpan struct {
	p           pendingBatch
	activeStart int // inclusive, into records/positions
	activeEnd   int // exclusive
}

// batchingEnabled reports whether this task buffers writes. It mirrors the
// connector SDK's destination batching predicate: sdk.batch.size > 1 or
// sdk.batch.delay > 0.
func (t *DestinationTask) batchingEnabled() bool {
	return t.batchSize > 1 || t.batchDelay > 0 || t.flushEach
}

// effectiveBatchSize returns the flush threshold: the configured size when set,
// otherwise the default cap so memory stays bounded even with delay-only
// batching.
func (t *DestinationTask) effectiveBatchSize() int {
	if t.batchSize > 1 {
		return t.batchSize
	}
	return defaultMaxBatchSize
}

// doBuffered is the batching counterpart of Do. It appends the batch's active
// records to the pending buffer and flushes when the buffer reaches the size
// threshold or the flush deadline has passed. It returns:
//
//   - errBuffered: the batch was buffered or handed to the flusher; the caller
//     must NOT ack it and should read the next source batch.
//   - nil: the batch (and any earlier buffered batches) was flushed and acked.
//     On the pipelined path this is only reachable for an all-filtered batch,
//     which is acked immediately; on the synchronous (fan-out) path it is the
//     pre-pipelining "flushed and acked" result.
//   - any other error: a prior flusher error, or the write/ack failed; the
//     pipeline fails.
//
// Invariant 1 (enforcement site): the source is acknowledged only from
// flushPending, strictly after the destination has written the records and
// returned their acks. No buffered record is ever acked before its flush.
func (t *DestinationTask) doBuffered(ctx context.Context, batch *Batch, acker ackNacker) error {
	// A prior flusher error is surfaced here so it propagates through the
	// worker exactly like a synchronous flush error would (and poisons a shared
	// destination on the way out).
	if err := t.flushError(); err != nil {
		return err
	}
	if t.testAfterBufferErrCheck != nil {
		t.testAfterBufferErrCheck()
	}

	records := batch.ActiveRecords()
	if len(records) == 0 {
		// Nothing to write (all records filtered upstream): no destination
		// write is owed for it. It may only be acknowledged once every earlier
		// batch is acknowledged, though: Source.Ack persists the LAST position
		// it is given, so acking this batch ahead of records still buffered or
		// in flight would persist a position past records that are not durable
		// (Invariant 1/2/3). deferOrdered acks immediately when nothing is
		// ahead of it, and queues the ack behind the earlier batches otherwise.
		return t.deferOrdered(ctx, func(ctx context.Context) error {
			return acker.Ack(ctx, batch)
		})
	}

	if t.flushCh != nil {
		// Invariant 1: "take pending + hand it to the flusher" is one unit with
		// respect to deferOrdered (another source's worker, outside any shared
		// lock). Without it that worker could queue its source ack on flushCh
		// between our take and our send, and the flusher would release it ahead
		// of the batch we took.
		t.enqueueMu.Lock()
		defer t.enqueueMu.Unlock()
	}
	// Synchronous path: the same unit, with syncMu in the role of enqueueMu, and
	// taken BEFORE pending is taken. Taken afterwards, a sibling's queued ack
	// could win syncMu in releaseSync in the gap and run ahead of the batch this
	// call already took (which may hold that sibling's earlier records).
	// Lock order: sharedMu, then syncMu, then mu.
	syncHeld := false
	if t.flushCh == nil {
		t.syncMu.Lock()
		syncHeld = true
		defer func() {
			if syncHeld {
				t.syncMu.Unlock()
			}
		}()
	}

	toFlush, shouldFlush, err := t.bufferBatch(batch, acker, records)
	if err != nil {
		return err
	}
	if !shouldFlush {
		if syncHeld {
			// Acks queued while syncMu was held could not flush (TryLock); this
			// is the re-check that releases them.
			syncHeld = false
			t.syncMu.Unlock()
			if err := t.releaseSync(ctx); err != nil {
				return err
			}
		}
		return errBuffered
	}
	if t.testAfterTake != nil {
		t.testAfterTake()
	}
	if t.flushCh == nil {
		// Pipelining not running (fan-out, or Open not called): flush
		// synchronously on the worker, the pre-pipelining behavior.
		err := t.flushTaken(ctx, toFlush) // syncMu is held
		syncHeld = false
		t.syncMu.Unlock()
		if err != nil {
			return err
		}
		// Acks other workers queued behind this flush are released now by the
		// worker that holds the shared lock, instead of waiting for the next
		// unfiltered record.
		return t.releaseSync(ctx)
	}
	return t.enqueueFlush(ctx, toFlush)
}

// writeChain writes pending, then each flush that piled up behind it while it
// wrote (nextCoalesced). On an error it returns why
// the chain stopped and the error; the flush's slot is already released.
func (t *DestinationTask) writeChain(ctx context.Context, pending []pendingBatch) (cause string, err error) {
	for pending != nil {
		// Invariant 3: the flush error can be set by paths other than this
		// goroutine's own failure (doTask poisoning the shared node, a failed
		// drain restoring batches to the front of pending). Once it is set,
		// do not write or ack what is still queued: acking it could move the
		// source past batches that were left unacknowledged. It replays.
		// Checked under mu (flushError), where the flush error is recorded.
		if ferr := t.flushError(); ferr != nil {
			t.finishFlush(ctx, nil) // release this item's slot only
			return "flush error already set", ferr
		}
		// The flush's slot is released, and its drain barriers closed, by the
		// acker when every record has its ack; on an error writeAhead has
		// already failed the task closed and released it (failAhead).
		if err := t.writeAhead(ctx, pending); err != nil {
			return "flush failed", err
		}
		pending = t.nextCoalesced()
	}
	return "", nil
}

// bufferBatch appends batch to the pending buffer under mu and, if the buffer is
// now due, takes it for flushing (counting it in outstanding).
func (t *DestinationTask) bufferBatch(batch *Batch, acker ackNacker, records []opencdc.Record) (toFlush []pendingBatch, shouldFlush bool, err error) {
	t.mu.Lock()
	// Invariant 3: re-check under the lock that decides. The early check above
	// is only a fast path; a flush can fail between it and here, and buffering
	// (then flushing and acking) this batch would move the source past the
	// batches that flush dropped.
	if err := t.flushErr; err != nil {
		t.mu.Unlock()
		return nil, false, err
	}
	if t.closed {
		t.mu.Unlock()
		return nil, false, cerrors.Errorf("destination %s is closed", t.id)
	}
	now := time.Now()
	first := t.bufferedCount == 0
	if first {
		// First record of a fresh buffer: start its linger clock and, with a
		// delay, its flush deadline. The deadline is enforced by the flush timer
		// armed below (destination_timer.go) and, cheaply, by this check on every
		// arrival, which also covers a timer whose callback is waiting on a lock.
		// Both take under mu and the same generation, so only one of them
		// flushes a given buffer.
		t.bufferedSince = now
		if t.batchDelay > 0 {
			t.flushDeadline = now.Add(t.batchDelay)
		}
	}
	t.pending = append(t.pending, pendingBatch{batch: batch, acker: acker})
	t.addBufferedLocked(records) // count and, with a byte cap, wire bytes

	// len(pending) counts queued source acks too: each pins a *Batch and the
	// source position, so a long run of them must not wait for more records. The
	// byte cap flushes before records the standalone connector could not receive
	// in one Write accumulate (and bounds memory the count alone does not).
	var trigger FlushTrigger
	switch {
	case t.flushEach && t.unwritten == 0:
		// A pipelined task with no batching of its own: the writer is idle, so
		// the buffer goes to it at once (see flushEach). While it is busy the
		// batches pile up behind it, up to the size trigger below, which is the
		// memory bound and the read-ahead's backpressure.
		trigger = FlushTriggerSize
	case t.bufferedCount >= t.effectiveBatchSize() || len(t.pending) >= t.effectiveBatchSize():
		trigger = FlushTriggerSize
	case t.bytesDueLocked():
		trigger = FlushTriggerBytes
	case t.batchDelay > 0 && !t.flushDeadline.IsZero() && now.After(t.flushDeadline):
		trigger = FlushTriggerDeadlineArrival
	}
	shouldFlush = trigger != ""
	if shouldFlush {
		// Counted in outstanding on the synchronous path too: another source's
		// filter or nack runs outside the shared lock and must see this write as
		// ahead of it. Released by runFlusher (pipelined) or flushTaken
		// (synchronous) once the flush is fully acked.
		toFlush, _, _ = t.takeLocked(trigger)
	} else if first {
		// #3231: bound the wait of a partial batch when no further record
		// arrives. Size-only batching (no delay) arms nothing, as in the SDK.
		t.armFlushTimerLocked()
	}
	t.mu.Unlock()
	return toFlush, shouldFlush, nil
}

// addBufferedLocked accounts records as buffered: their count and, when a write
// size cap is set, their estimated wire size. t.mu must be held.
func (t *DestinationTask) addBufferedLocked(records []opencdc.Record) {
	t.bufferedCount += len(records)
	if t.writeLimit > 0 {
		for _, r := range records {
			t.bufferedBytes += recordWireSize(r)
		}
	}
}

// bytesDueLocked reports whether the buffered bytes reached the write budget.
// t.mu must be held.
func (t *DestinationTask) bytesDueLocked() bool {
	return t.writeLimit > 0 && t.bufferedBytes >= t.writeLimit
}

// resetBufferedLocked clears the buffered accounting after pending was taken.
// Every site that takes pending must use it: a stale byte count would flush
// early, and a flush timer left armed for the taken buffer must not take the
// next one. It stops the timer and starts a new buffer generation, so a timer
// callback already running for the taken buffer does nothing (see
// destination_timer.go). t.mu must be held.
func (t *DestinationTask) resetBufferedLocked() {
	t.bufferedCount = 0
	t.bufferedBytes = 0
	t.flushDeadline = time.Time{}
	t.bufferedSince = time.Time{}
	t.stopFlushTimerLocked()
	t.bufferGen++
}

// deferOrdered runs ack (a source ack or nack for records that bypass this
// destination: all filtered, or nacked by a processor) in source order relative
// to the batches already handed to this task.
//
// Invariant 1/2/3 (enforcement site): connector.Source.Ack persists the last
// position it is given and has no monotonic guard, so an ack issued while an
// earlier batch is buffered or in flight would persist a position past records
// that are not yet durable, and a crash then skips them. If nothing is buffered,
// queued or in flight the ack runs inline; otherwise it is appended to the
// pending buffer, behind the earlier batches, and runs on the flusher (or on the
// synchronous flush) strictly after they have been written and acked.
//
// An action-only buffer (nothing active ahead of it) is handed to the flusher
// at once so the position is not held back until the next record arrives.
func (t *DestinationTask) deferOrdered(ctx context.Context, ack func(context.Context) error) error {
	if err := t.flushError(); err != nil {
		return err
	}
	if t.testAfterDeferErrCheck != nil {
		t.testAfterDeferErrCheck()
	}
	if t.flushCh != nil {
		t.enqueueMu.Lock() // see doBuffered
		defer t.enqueueMu.Unlock()
	}

	t.mu.Lock()
	// Invariant 3: read the flush error in the same critical section that decides
	// inline-vs-queue. The early check above is only a fast path: a flush that
	// fails after it releases its slot and records its error atomically
	// (finishFlush), and this section would otherwise see an idle task and ack
	// inline past the batch that flush dropped.
	if err := t.flushErr; err != nil {
		t.mu.Unlock()
		return err
	}
	if t.closed {
		// Close can overlap a Stop that is still draining, so "closed" does not
		// prove nothing is ahead: refuse rather than ack inline.
		t.mu.Unlock()
		return cerrors.Errorf("destination %s is closed", t.id)
	}
	// guard: funnel-ordered-source-ack tests=^(TestWorker_FilteredBatch_AckOrderedBehindInflightFlush|TestWorker_ProcessorNack_AckOrderedBehindBufferedRecords)$
	if len(t.pending) > 0 || t.outstanding > 0 {
		t.pending = append(t.pending, pendingBatch{action: ack})
		var toFlush []pendingBatch
		if t.flushCh == nil {
			// Synchronous (fan-out): see releaseSync.
			t.mu.Unlock()
			return t.releaseSync(ctx)
		}
		// Pipelined: hand the buffer to the flusher now when it is releasable
		// (see releasableLocked).
		if t.releasableLocked() {
			toFlush, _, _ = t.takeLocked(t.releaseTriggerLocked())
		}
		t.mu.Unlock()
		if toFlush == nil {
			return nil
		}
		if err := t.enqueueFlush(ctx, toFlush); !isBuffered(err) {
			return err
		}
		return nil
	}
	t.mu.Unlock()
	return ack(ctx)
}

// releasableLocked reports whether the buffer should be released now: no record
// is waiting in it (only queued source acks), the queue holds a full batch worth
// of entries (each queued ack pins a *Batch and the source position, so a long
// run of them must not wait for more records), or the flush deadline has passed.
// t.mu must be held.
func (t *DestinationTask) releasableLocked() bool {
	// After a failed flush nothing queued behind it may run (Invariant 3).
	if len(t.pending) == 0 || t.flushErr != nil {
		return false
	}
	return t.bufferedCount == 0 ||
		len(t.pending) >= t.effectiveBatchSize() ||
		(t.batchDelay > 0 && !t.flushDeadline.IsZero() && time.Now().After(t.flushDeadline))
}

// releaseTriggerLocked names why releasableLocked let the buffer go, for the
// flush metrics. t.mu must be held.
func (t *DestinationTask) releaseTriggerLocked() FlushTrigger {
	if t.bufferedCount == 0 || len(t.pending) >= t.effectiveBatchSize() {
		return FlushTriggerAckQueue
	}
	return FlushTriggerDeadlineArrival
}

// flushTaken is flushPending for the synchronous path; the caller holds syncMu,
// having taken it before it took pending. syncMu serialises every synchronous
// flush of this task: besides the worker that holds the shared lock,
// releaseSync may flush from a source-scoped processor that does not, and both
// would otherwise interleave Write/Ack on the one destination stream.
func (t *DestinationTask) flushTaken(ctx context.Context, pending []pendingBatch) error {
	err := t.flushPending(ctx, pending)
	t.finishFlush(ctx, err) // releases the slot and fails closed in one step
	return err
}

// releaseSync releases queued source acks (and the records ahead of them) on the
// synchronous path once they are releasable. A queued ack used to wait for the
// next unfiltered record or Close, pinning the source position (on Postgres, WAL
// retention) and growing memory on a filter-heavy pipeline.
//
// It flushes only if it can take syncMu without waiting. If another goroutine
// holds it (a flush in flight, which the queued ack must stay behind anyway),
// that goroutine re-checks the buffer after it unlocks, so an entry queued
// before this TryLock cannot be stranded: either this call flushes it or the
// holder's re-check does.
func (t *DestinationTask) releaseSync(ctx context.Context) error {
	for {
		if !t.syncMu.TryLock() {
			return nil
		}
		t.mu.Lock()
		var toFlush []pendingBatch
		// outstanding > 0 means a flush already took earlier work that is not yet
		// written; nothing queued may run ahead of it.
		if t.outstanding == 0 && t.releasableLocked() {
			toFlush, _, _ = t.takeLocked(t.releaseTriggerLocked())
		}
		t.mu.Unlock()
		var err error
		if toFlush != nil {
			err = t.flushPending(ctx, toFlush)
			t.finishFlush(ctx, err)
		}
		t.syncMu.Unlock()
		if err != nil {
			return err
		}
		t.mu.Lock()
		again := t.outstanding == 0 && t.releasableLocked()
		t.mu.Unlock()
		if !again {
			return nil
		}
	}
}

// flush writes all buffered records (taken from t.pending) in one Write. It is
// the synchronous path used when pipelining is not running (fan-out) and by
// Close; see flushPending for the write/ack work itself. trigger is what asked
// for it (Drain or Close), for the flush metrics.
func (t *DestinationTask) flush(ctx context.Context, trigger FlushTrigger) error {
	// syncMu before pending, as in doBuffered: take and flush are one unit.
	t.syncMu.Lock()
	t.mu.Lock()
	// Invariant 3: after a failed flush what is still pending (records and source
	// acks queued behind the batch that failed) must not run: those acks would
	// move the source past the batch the failed flush dropped. It stays
	// unacknowledged and replays on restart.
	if err := t.flushErr; err != nil {
		t.mu.Unlock()
		t.syncMu.Unlock()
		return err
	}
	pending, _, _ := t.takeLocked(trigger)
	t.mu.Unlock()
	if t.testAfterTake != nil {
		t.testAfterTake()
	}
	err := t.flushTaken(ctx, pending)
	t.syncMu.Unlock()
	if err != nil {
		return err
	}
	return t.releaseSync(ctx)
}

// finishFlush releases a flush's slot in outstanding and, if the flush failed,
// records the flush error in the SAME critical section.
//
// Invariant 3 (enforcement site): deferOrdered treats "nothing pending and
// outstanding == 0" as "nothing ahead of me" and acks inline. If the slot were
// released first and the error recorded afterwards, a sibling arriving between
// the two would see an idle task with no error and ack past the batch the failed
// flush took.
//
// A failure this call records is also reported to the run (reportFlushFailure):
// on the pipelined path no worker may be there to read flushErr.
func (t *DestinationTask) finishFlush(ctx context.Context, err error) {
	t.mu.Lock()
	t.outstanding--
	recorded := false
	if err != nil && t.flushErr == nil {
		t.flushErr = err
		recorded = true
	}
	t.mu.Unlock()
	if recorded {
		t.reportFlushFailure(ctx, err)
	}
	if t.testAfterFlushRelease != nil {
		t.testAfterFlushRelease()
	}
}

// reportFlushFailure sends err, a flush failure this task has just recorded as
// its flush error, on flushFailures, where Worker.WatchConnectorErrors reads it
// and fails the run.
//
// Invariant 3 (enforcement site): flushErr is otherwise read only on a record
// arrival (doBuffered, deferOrdered) or a stop (Drain, Close). When the flusher
// fails while the source is idle, the worker stays blocked in Source.Read, which
// does not watch its context, and the pipeline reports running with records it
// will never write. The records are not lost (nothing was acked, they replay),
// but nothing would restart the run to replay them. Failing the run ends the
// run's context, which is what unblocks the Read.
//
// It is called only where a flush's own failure is recorded: finishFlush, and
// enqueueFlush when it fails closed. Errors recorded elsewhere (a sibling's
// poisoning through setFlushErr, a drain that could not reach the flusher in
// drainNotSent) are never sent: the first already failed the run where it
// happened, the second belongs to a worker that is stopping. Only an error that
// Close would report as CodeFlushOnCloseFailed is sent (see reportsFlushFailure),
// and not one that is the flush's own context ending: the run's cancellation, or
// the stop deadline of a graceful Worker.Stop draining a synchronous
// destination. In both the worker is already going away and the records replay.
//
// err is sent as is, not rebuilt from its text, so cerrors.IsFatalError still
// finds a fatal mark in its chain (a failed DLQ write, an exceeded nack
// threshold) and the run does not go into the recovery loop for an error that
// is not recoverable.
//
// The send never blocks. The channel holds one error and a task records its
// flush error once, so at most one error is ever sent; one that nobody reads
// (the watch has stopped) is dropped with the task.
func (t *DestinationTask) reportFlushFailure(ctx context.Context, err error) {
	if t.flushFailures == nil || !t.reportsFlushFailure(err) {
		return
	}
	if ctx.Err() != nil && (cerrors.Is(err, context.Canceled) || cerrors.Is(err, ctx.Err())) {
		return
	}
	select {
	case t.flushFailures <- err:
	default:
	}
}

// flushPending writes all buffered records in one Write, drains their acks,
// marks per-record nacks on the owning source batches, and then acks/nacks
// every pending source batch in source order via its stored ackNacker. It is
// the single place the destination is written and the source is acked, and the
// only caller of Destination.Write/Ack — the flusher goroutine serializes entry
// so the destination's single gRPC stream stays single-writer, position-ordered
// FIFO (Invariant 1/4). See doBuffered for the invariant comment.
func (t *DestinationTask) flushPending(ctx context.Context, pending []pendingBatch) error {
	if len(pending) == 0 {
		return nil
	}

	// Gather active records across all pending batches, remembering each
	// batch's span in the concatenated slices so acks can be mapped back.
	spans := make([]flushSpan, 0, len(pending))
	var records []opencdc.Record
	var positions []opencdc.Position
	for _, p := range pending {
		if p.action != nil || p.done != nil {
			continue // ordered source ack or drain barrier: no records
		}
		active := p.batch.ActiveRecords()
		if len(active) == 0 {
			continue // filtered-only batch: acked after the write below
		}
		spans = append(spans, flushSpan{p: p, activeStart: len(records), activeEnd: len(records) + len(active)})
		records = append(records, active...)
		for _, rec := range active {
			positions = append(positions, rec.Position)
		}
	}

	start := time.Now()
	if len(records) > 0 {
		if err := t.writeChunks(ctx, spans, records, positions, start); err != nil {
			return err
		}
	}

	// Ack/nack every pending batch in source order, including filtered-only
	// batches (their records were filtered, not written).
	for _, p := range pending {
		if err := t.ackPending(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// writeChunks writes the concatenated records of one flush, in chunks no larger
// than the destination can receive, and drains each chunk's acks (marking
// per-record nacks on the owning batches via spans) before sending the next.
func (t *DestinationTask) writeChunks(ctx context.Context, spans []flushSpan, records []opencdc.Record, positions []opencdc.Position, start time.Time) error {
	// Invariant 1: a coalesced flush larger than the destination can receive
	// is written in chunks, each fully acked before the next is sent, so
	// acks reach markSpans in position order and the source acks below stay
	// in source order. A failure in any chunk acks nothing upstream.
	ackCount := 0
	for from := 0; from < len(records); {
		// Invariant 3/6 (#3668): nack a record the destination's protocol cannot
		// carry exactly, like an oversize one: it takes its place in the ack
		// sequence and the DLQ policy decides.
		// guard: funnel-destination-integer-refusal-nacked-batch tests=^TestDestinationTask_IntegerRefusal_Batch
		if rerr := t.refusal(records[from]); rerr != nil {
			t.markSpans(spans, []connector.DestinationAck{{Position: positions[from], Error: rerr}}, ackCount)
			ackCount++
			from++
			continue
		}
		end, oversize := nextChunk(records, from, t.writeLimit, t.maxReceive)
		if !oversize {
			end = t.cutAtRefusal(records, from, end)
		}
		if oversize {
			// Invariant 3: nack a record that can never be received instead
			// of sending it; it takes its place in the ack sequence so the
			// global indices (and source order) are unchanged.
			t.markSpans(spans, []connector.DestinationAck{{
				Position: positions[from],
				Error:    t.errRecordTooLarge(positions[from], recordWireSize(records[from])),
			}}, ackCount)
			ackCount++
			from = end
			continue
		}
		err := t.write(ctx, records[from:end])
		if cerrors.Is(err, errReplan) {
			continue // nothing was sent: re-plan the same records per record
		}
		if err != nil {
			t.metrics.ObserveError()
			return cerrors.Errorf("failed to write %d records to destination: %w", end-from, err)
		}

		empty := 0
		for ackCount < end {
			acks, err := t.ackOrStall(ctx, end-ackCount)
			if err != nil {
				t.metrics.ObserveError()
				return cerrors.Errorf("failed to receive acks for %d records from destination: %w", end-ackCount, err)
			}
			// Engine policy, see maxConsecutiveEmptyAcks.
			if len(acks) == 0 {
				if empty++; empty >= maxConsecutiveEmptyAcks {
					t.metrics.ObserveError()
					return t.errEmptyAckFlood(end - ackCount)
				}
				continue
			}
			empty = 0
			if err := t.validateAcks(acks, positions[ackCount:end]); err != nil {
				t.metrics.ObserveError()
				return cerrors.Errorf("failed to validate acks: %w", err)
			}
			t.markSpans(spans, acks, ackCount)
			t.metrics.Observe(records[ackCount:ackCount+len(acks)], start)
			ackCount += len(acks)
		}
		from = end
	}
	return nil
}

// markSpans marks per-record nacks on the owning source batches for the acks
// that arrived at global indices [ackCount, ackCount+len(acks)). Each span
// covers a contiguous range of the concatenated positions, so a global index
// maps to a local active-record offset inside exactly one batch.
func (t *DestinationTask) markSpans(spans []flushSpan, acks []connector.DestinationAck, ackCount int) {
	lo, hi := ackCount, ackCount+len(acks)
	for _, s := range spans {
		from := max(lo, s.activeStart)
		to := min(hi, s.activeEnd)
		if from < to {
			t.markBatchRecords(s.p.batch, from-s.activeStart, acks[from-lo:to-lo])
		}
	}
}

// ackPending routes a buffered source batch's records to the parent ackNacker,
// exactly as Worker.doTaskAttempt does for a batch that reached the (last)
// destination task: an untainted batch acks wholesale, a tainted batch splits
// by flag and nacks the failed records.
func (t *DestinationTask) ackPending(ctx context.Context, p pendingBatch) error {
	if p.done != nil {
		return nil // drain barrier, closed by the flusher after flushPending returns
	}
	if p.action != nil {
		if err := p.action(ctx); err != nil {
			return &deferredAckError{err: err}
		}
		return nil
	}
	b := p.batch
	if !b.tainted {
		return ownedBy(p.acker, p.acker.Ack(ctx, b))
	}

	idx := 0
	for {
		sub := subBatchByFlag(b, idx)
		if sub == nil {
			return nil
		}
		span := len(sub.positions)
		switch sub.recordStatuses[0].Flag {
		case RecordFlagAck, RecordFlagFilter:
			if err := p.acker.Ack(ctx, sub); err != nil {
				return ownedBy(p.acker, err)
			}
		case RecordFlagNack:
			if err := p.acker.Nack(ctx, sub, t.id); err != nil {
				return ownedBy(p.acker, err)
			}
		case RecordFlagRetry:
			// A destination never marks records for retry; reaching here is a
			// bug. Fail loud rather than silently acking or dropping them.
			return cerrors.Errorf("(bug) destination %s buffered a record flagged for retry", t.id)
		}
		idx += span
	}
}

// isBuffered reports whether err is the buffered sentinel. It is used by
// Worker.doTaskAttempt to decide whether to defer the source ack.
func isBuffered(err error) bool {
	return cerrors.Is(err, errBuffered)
}

// startFlusher starts the flusher goroutine that owns Destination.Write/Ack.
// It is called from Open, once, when pipelining and batching are both enabled.
// ctx is the run's context (the tomb context): it is alive during normal
// processing and graceful stop, and cancelled on a fatal error or force-stop,
// which is what unblocks a flusher wedged in a destination Ack.
func (t *DestinationTask) startFlusher(ctx context.Context) {
	t.flushCh = make(chan []pendingBatch, maxInFlightFlushes)
	t.flusherDone = make(chan struct{})
	t.flusherExited = make(chan struct{})

	t.aheadFailed = make(chan struct{})
	t.ackWork = make(chan struct{}, 1)
	t.ackProgress = make(chan struct{}, 1)
	t.ackerDone = make(chan struct{})
	ackCtx, cancel := context.WithCancel(ctx)
	t.ackCancel = cancel
	go t.runAcker(ackCtx, ctx)
	go t.runFlusher(ctx)
}

// runFlusher is the flusher goroutine, the writer half of the write-ahead
// (destination_ahead.go). It is the ONLY caller of Destination.Write (and
// runAcker the only caller of Destination.Ack), so the destination's single gRPC
// stream stays single-writer and position-ordered (Invariant 4). It hands
// flushes to Write in enqueue order without waiting for their acks, up to the
// write-ahead bound; when the channel is closed (Close) it hands over the
// trailing flush and waits for the acker to finish every one.
//
// Invariant 1 (enforcement site): a source batch is acked (by the acker, in
// completeAhead) only after the destination has returned an ack for every
// record of its flush. On a failure the task records it, fails closed and
// leaves every flush that is not complete un-acked so it replays on restart
// (Invariant 3).
func (t *DestinationTask) runFlusher(ctx context.Context) {
	defer close(t.flusherExited) // runs last, after the exit drain below
	// Stop the acker before flusherExited closes: Close tears the destination
	// down right after, and nothing may be inside Destination.Ack then. A
	// graceful exit has already waited for it; any other exit cancels it, and
	// the acker fails the flushes it still holds closed (failAhead).
	defer func() {
		t.ackCancel()
		<-t.ackerDone
	}()
	// On every exit that leaves work behind (cause != ""), close flusherDone FIRST
	// and drain flushCh AFTER it. A sender that wins the send select just as we
	// exit then either lands before the drain (we drop and count it) or after
	// flusherDone is closed (enqueueFlush sees that and reclaims it itself), so
	// no batch is left in the channel with nobody to complete or count it.
	cause := ""
	defer func() {
		close(t.flusherDone)
		if t.testMidFlusherExit != nil {
			t.testMidFlusherExit()
		}
		if cause != "" {
			t.dropQueued(ctx, cause)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			// Run context cancelled (fatal error / force-stop): stop flushing.
			// In-flight and queued records are un-acked and replay on restart.
			// Fail closed so nothing queues behind a flusher that is gone.
			t.setFlushErr(cerrors.Errorf("destination %s flusher stopped: %w", t.id, ctx.Err()))
			cause = "run context ended"
			return
		case pending, ok := <-t.flushCh:
			if !ok {
				// Channel closed by Close after the trailing flush: nothing more
				// will be written. Wait for the acker to complete every flush
				// written (or fail them closed, or the run to end).
				t.ackMu.Lock()
				t.writerDone = true
				t.ackMu.Unlock()
				notify(t.ackWork)
				<-t.ackerDone
				return
			}
			why, err := t.writeChain(ctx, pending)
			if err != nil {
				cause = why
				return
			}
		}
	}
}

// nextCoalesced is called by the writer after it handed a flush to Write. On a
// task that flushes each source batch it takes the batches that piled up in
// pending while the writer was busy as one flush, so a fast source does not pay
// a flusher round trip per batch. It takes only when no other flush is queued
// ahead (unwritten is 0 once this one is counted out): anything queued on
// flushCh is older than pending and must be written first, so the writer goes
// back to the channel and asks again after that flush.
//
// Invariant 4 (enforcement site): pending is first-in first-out and a take
// counts the flush in unwritten under mu, so nothing newer is written before an
// older flush, and the take is one critical section with the idleness check
// bufferBatch makes: either it sees the writer idle and takes, or the writer
// sees its batch here.
func (t *DestinationTask) nextCoalesced() []pendingBatch {
	if !t.flushEach {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unwritten--
	if t.unwritten > 0 || len(t.pending) == 0 || t.flushErr != nil {
		return nil
	}
	taken, _, _ := t.takeLocked(FlushTriggerSize)
	return taken
}

// Drain writes everything this task has buffered and waits until the
// destination has acked it and the source acks have been issued. It returns an
// error if a flush failed or ctx ended first (the records then replay on
// restart, never a loss: see below).
//
// Invariant 1/7 (enforcement site): Worker.Stop calls it BEFORE it tears the
// source down. Close drains the same buffers, but only after every worker has
// exited and the source is gone, so the source acks it issues fail with
// plugin.ErrPluginNotRunning and the records, though durably written, replay on
// restart as duplicates (#3231). Draining first lets those acks land.
//
// Invariant 3 (enforcement site): the buffer is shared by every worker of a
// shared destination, so Drain must never drop what it takes. If the batches
// cannot be handed to the flusher (ctx ended, flusher dead) they are put back at
// the front of the buffer, and the failure is recorded as the flush error so
// siblings fail closed instead of acking a later batch past the gap.
//
// The pipelined path is safe against concurrent doBuffered/deferOrdered
// (enqueueMu orders it behind a hand-off in progress). The synchronous path
// flushes on the calling goroutine: the caller must hold whatever serialises
// entry to the destination (see drainNode).
func (t *DestinationTask) Drain(ctx context.Context) error {
	if !t.batchingEnabled() {
		return nil
	}
	if t.flushCh == nil {
		return t.flush(ctx, FlushTriggerDrain)
	}

	// enqueueMu covers the take and the hand-off only; the wait below must not
	// hold it, or a deferOrdered queued behind the barrier would deadlock.
	if err := t.enqueueMu.LockCtx(ctx); err != nil {
		// Nothing was taken, so there is nothing to restore and no failure to
		// record: the drain simply did not start before the stop deadline.
		return &drainNotStartedError{err: cerrors.Errorf("drain of destination %s did not start: %w", t.id, err)}
	}

	done := make(chan struct{})
	t.mu.Lock()
	// After a flush error the flusher is gone or going: do not take pending and
	// send into a dead channel (nothing would count or complete it). The batches
	// stay in pending, unacknowledged.
	if err := t.flushErr; err != nil {
		t.mu.Unlock()
		t.enqueueMu.Unlock()
		return err
	}
	if t.closed {
		t.mu.Unlock()
		t.enqueueMu.Unlock()
		return nil
	}
	// The barrier flush is counted in outstanding (takeLocked), so it is ahead
	// of any deferOrdered that follows.
	taken, _, _ := t.takeLocked(FlushTriggerDrain)
	toFlush := make([]pendingBatch, 0, len(taken)+1)
	toFlush = append(toFlush, taken...)
	toFlush = append(toFlush, pendingBatch{done: done})
	t.mu.Unlock()

	select {
	case t.flushCh <- toFlush:
		t.enqueueMu.Unlock()
	case <-t.flusherDone:
		err := t.drainNotSent(taken, t.drainStopped(len(taken)))
		t.enqueueMu.Unlock()
		return err
	case <-ctx.Done():
		err := t.drainNotSent(taken, ctx.Err())
		t.enqueueMu.Unlock()
		return err
	}
	select {
	case <-done:
		return nil
	case <-t.flusherDone:
		select {
		case <-done:
			return nil
		default:
		}
		return t.drainStopped(len(taken))
	case <-ctx.Done():
		// Already handed to the flusher, which keeps going; nothing is lost.
		return ctx.Err()
	}
}

// drainNotStartedError marks a Drain that gave up before it took anything (its
// ctx ended while waiting for a lock). Callers must not poison anything for it.
type drainNotStartedError struct{ err error }

func (e *drainNotStartedError) Error() string { return e.err.Error() }
func (e *drainNotStartedError) Unwrap() error { return e.err }

func isDrainNotStarted(err error) bool {
	var d *drainNotStartedError
	return cerrors.As(err, &d)
}

// drainNotSent undoes a Drain whose take never reached the flusher: the batches
// go back at the front of the buffer, in order, and err is recorded so the
// shared destination fails closed.
func (t *DestinationTask) drainNotSent(taken []pendingBatch, err error) error {
	werr := cerrors.Errorf("drain of destination %s did not reach the flusher: %w", t.id, err)
	t.mu.Lock()
	t.outstanding--
	restored := make([]pendingBatch, 0, len(taken)+len(t.pending))
	restored = append(restored, taken...)
	restored = append(restored, t.pending...)
	t.pending = restored
	// A new generation, and no timer: flushErr is set below, so the task has
	// failed closed and a timer could only no-op.
	t.resetBufferedLocked()
	for _, p := range restored {
		if p.batch != nil {
			t.addBufferedLocked(p.batch.ActiveRecords()) // count and bytes
		}
	}
	if t.batchDelay > 0 && t.bufferedCount > 0 {
		t.flushDeadline = time.Now() // overdue: the next arrival flushes
	}
	// Invariant 3 (enforcement site): fail closed, in the same critical section
	// that releases the slot. Another worker's ordered ack (deferOrdered) and
	// doBuffered consult the flush error; recorded afterwards, a sibling could
	// see an idle task with no error and ack past a batch this drain was meant
	// to deliver.
	if t.flushErr == nil {
		t.flushErr = werr
	}
	t.mu.Unlock()
	return werr
}

// drainStopped is the error for a Drain that found the flusher already dead.
func (t *DestinationTask) drainStopped(batches int) error {
	if err := t.flushError(); err != nil {
		return err
	}
	return cerrors.Errorf("destination %s flusher stopped before draining %d buffered batches", t.id, batches)
}

// dropQueued discards what is still queued in flushCh when the flusher exits,
// releasing a slot in outstanding for each and logging how many batches will
// replay. The records were never acknowledged upstream.
func (t *DestinationTask) dropQueued(ctx context.Context, cause string) {
	if n := t.dropQueuedCount(ctx); n > 0 {
		t.logger.Warn(ctx).Int("dropped_batches", n).Str("cause", cause).Msg("queued batches not flushed (they replay on restart)")
	}
}

func (t *DestinationTask) dropQueuedCount(context.Context) int {
	n := 0
	for {
		select {
		case _, ok := <-t.flushCh:
			if !ok {
				return n // closed by Close
			}
			n++
			t.mu.Lock()
			t.outstanding--
			t.mu.Unlock()
		default:
			return n
		}
	}
}

// stopFlusher drains and stops the flusher goroutine before teardown. It is
// called from Close, after every worker has exited, so no doBuffered can race
// it. It enqueues any trailing partial batch, closes the channel so the flusher
// drains, waits for it to exit, and returns any flush error (which Close logs,
// not returns, so teardown still runs — the records replay on restart).
func (t *DestinationTask) stopFlusher(ctx context.Context) error {
	// enqueueMu orders this against every hand-off to flushCh (doBuffered,
	// deferOrdered, Drain): closing the channel while one is blocked in its send
	// would panic the process. A holder's send always resolves (send, flusherDone
	// or its ctx), so this waits instead.
	t.enqueueMu.Lock()
	defer t.enqueueMu.Unlock()

	t.mu.Lock()
	// closed under enqueueMu: a flush timer callback that takes enqueueMu after
	// this sees it and never sends on the channel closed below.
	t.closed = true
	t.stopFlushTimerLocked()
	var trailing []pendingBatch
	dropped := 0
	if len(t.pending) > 0 {
		if t.flushErr == nil {
			// Invariant 3: after a flush error the trailing batch is not sent (same
			// rule as runFlusher); it stays unacknowledged and replays.
			trailing, _, _ = t.takeLocked(FlushTriggerClose) // outstanding++ in the same critical section
		} else {
			dropped = len(t.pending)
			t.pending = nil
			t.resetBufferedLocked()
		}
	}
	t.mu.Unlock()
	if dropped > 0 {
		t.logger.Warn(ctx).Int("dropped_batches", dropped).Msg("trailing batches not flushed after a flush error (they replay on restart)")
	}

	if len(trailing) > 0 {
		select {
		case t.flushCh <- trailing:
		case <-t.flusherDone:
			// The flusher already exited (a prior error, or ctx cancellation);
			// the trailing records replay on restart.
		}
	}
	close(t.flushCh)
	<-t.flusherExited // fully returned, exit drain included
	return t.flushError()
}

// enqueueFlush hands a full buffer to the flusher goroutine and returns
// errBuffered so the worker reads the next source batch instead of blocking on
// the flush. A full channel blocks here — that is the read-ahead credit's
// backpressure: the source stalls when the destination is slower than it. A
// dead/errored flusher (flusherDone closed) or a cancelled run unblocks the
// enqueuer so it fails instead of hanging.
func (t *DestinationTask) enqueueFlush(ctx context.Context, pending []pendingBatch) error {
	var err error
	select {
	case <-t.flusherDone:
		err = cerrors.Errorf("destination %s flusher stopped before flushing %d buffered batches", t.id, len(pending))
	default:
		if t.testBeforeEnqueueSend != nil {
			t.testBeforeEnqueueSend()
		}
		select {
		case t.flushCh <- pending:
			select {
			case <-t.flusherDone:
				// The flusher exited around our send (both select cases can be
				// ready). Our batch may be sitting in the channel with nobody left
				// to write it: reclaim whatever is queued, releasing a slot for
				// each (the flusher's own exit drain may already have taken ours),
				// and fail closed. It was never acknowledged and replays.
				t.dropQueued(ctx, "flusher exited during enqueue")
				t.mu.Lock()
				recorded := t.flushErr == nil
				if recorded {
					t.flushErr = cerrors.Errorf("destination %s flusher stopped while %d batches were being queued", t.id, len(pending))
				}
				ferr := t.flushErr
				t.mu.Unlock()
				if recorded {
					t.reportFlushFailure(ctx, ferr)
				}
				return ferr
			default:
				return errBuffered
			}
		case <-t.flusherDone:
			err = cerrors.Errorf("destination %s flusher stopped before flushing %d buffered batches", t.id, len(pending))
		case <-ctx.Done():
			err = cerrors.Errorf("destination %s: enqueue of %d buffered batches abandoned: %w", t.id, len(pending), ctx.Err())
		}
	}
	// Invariant 3 (enforcement site): the taken batches are dropped (never
	// written or acked, they replay). Release the slot and fail closed in one
	// critical section, as drainNotSent does; otherwise a live flusher would go
	// on to release a later queued ack past them.
	t.logger.Warn(ctx).Int("dropped_batches", len(pending)).Err(err).Msg("buffered batches dropped before reaching the flusher (they replay on restart)")
	t.mu.Lock()
	t.outstanding--
	recorded := t.flushErr == nil
	if recorded {
		t.flushErr = err
	}
	ferr := t.flushErr
	t.mu.Unlock()
	if recorded {
		t.reportFlushFailure(ctx, ferr)
	}
	return ferr
}

// setFlushErr records the first flush error and makes the task fail closed:
// doBuffered and deferOrdered return it from then on. Called by the flusher
// goroutine, by a failed synchronous flush, and by whoever poisons the shared
// node over this task (see Worker.poisonBatchingDestinations); guarded by mu.
func (t *DestinationTask) setFlushErr(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.flushErr == nil {
		t.flushErr = err
	}
}

// flushError returns the first flush error recorded by the flusher, if any.
func (t *DestinationTask) flushError() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.flushErr
}
