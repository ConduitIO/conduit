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
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
)

// This file is the write-ahead half of the pipelined destination task
// (docs/design-documents/20261202-archv2-withheld-acks-and-bounded-shutdown.md,
// Decision 2, option A; #2990).
//
// A destination the funnel cannot configure may hold records across Write calls
// and ack only when it has seen N of them. The flusher used to write a flush and
// then read acks until every record of it was acked, so such a destination never
// received the records it was waiting for. Now two goroutines split the work:
//
//   - the flusher (the writer) sends flushes in order and keeps sending while
//     earlier records are unacked, up to a bound;
//   - the acker reads acks, maps them first-in first-out onto the records
//     written, marks per-record nacks, and releases each flush's source acks in
//     flush order once every one of its records has an ack.
//
// Invariants:
//
//   - 1: a source batch is acked (runAcker, only for a batch whose every record
//     has its ack) strictly after the destination acked all of
//     its records.
//   - 3: any failure fails the whole task closed (failAhead). Flushes not yet
//     complete are dropped, never acked, and replay on restart.
//   - 4: the acker is the only goroutine that completes flushes and it completes
//     them first-in first-out, so source acks leave in source order exactly as
//     before. The writer is the only caller of Destination.Write and the acker
//     the only caller of Destination.Ack, so the stream stays single-writer and
//     single-reader and acks arrive in write order.
//   - 7: Drain's barrier is completed by the acker, behind every earlier flush.

// destinationStallTimeout is how long the writer waits at the write-ahead bound
// for any ack before it fails the task with CodeDestinationWithheldAcks. It is
// an engine constant, not a configuration key: a destination that acks nothing
// for this long with writeCredit records outstanding is not slow, it is waiting
// for something the engine cannot send. See SetStallTimeout.
const destinationStallTimeout = time.Minute

// aheadFlush is one flush on its way through the write-ahead: handed to Write
// (in chunks) by the writer and acked by the acker. Fields other than the
// immutable ones are guarded by DestinationTask.ackMu.
type aheadFlush struct {
	pending []pendingBatch
	spans   []flushSpan
	records []opencdc.Record
	start   time.Time

	// sentPos are the positions handed to Write, in order, and sentIdx the index
	// of each in records. They differ from the full range only when an oversize
	// record was nacked instead of sent (nextChunk).
	sentPos []opencdc.Position
	sentIdx []int
	// acked counts how many of the sent records have their ack.
	acked int
	// sealed is set once the writer has handed the last chunk to Write.
	sealed bool

	// ends[i] is the index into records that pending[i] needs acked before its
	// source ack may run (the end of its span; the running end for an item with
	// no records), and released how many leading items have been released. A
	// flush's batches are released as their own records are acked, in order,
	// not only when the whole flush is: a flush can be several coalesced source
	// batches, and a destination that acks in groups must not hold back batches
	// it has already acked behind a tail it has not.
	ends     []int
	released int
}

// ackedThrough is the index into records below which every record is acked (or
// was nacked at write time as oversize). ackMu must be held.
func (f *aheadFlush) ackedThrough() int {
	switch {
	case f.acked < len(f.sentPos):
		return f.sentIdx[f.acked]
	case f.sealed:
		return len(f.records)
	case len(f.sentIdx) > 0:
		return f.sentIdx[len(f.sentIdx)-1] + 1
	default:
		return 0
	}
}

// takeReleasableLocked returns the leading unreleased items whose records are
// all acked, in order, and marks them released. Only the acker calls it. ackMu
// must be held.
func (f *aheadFlush) takeReleasableLocked() []pendingBatch {
	through := f.ackedThrough()
	from := f.released
	for f.released < len(f.pending) && f.ends[f.released] <= through {
		f.released++
	}
	return f.pending[from:f.released]
}

// complete reports whether every record of the flush was sent and acked.
// ackMu must be held.
func (f *aheadFlush) complete() bool {
	return f.sealed && f.acked == len(f.sentPos)
}

// SetStallTimeout overrides destinationStallTimeout. It exists for tests, which
// cannot wait a minute; production uses the constant. Call before Open.
func (t *DestinationTask) SetStallTimeout(d time.Duration) {
	t.stallTimeout = d
}

// writeCredit is the write-ahead bound: the most records that may be written and
// not yet acked. It is the bound the funnel already accepts for read-ahead
// ((maxInFlightFlushes+2) flushes of effectiveBatchSize records), so it adds no
// configuration. A destination that holds more than this many records before it
// acks stalls and is failed with CodeDestinationWithheldAcks.
func (t *DestinationTask) writeCredit() int {
	return (maxInFlightFlushes + 2) * t.effectiveBatchSize()
}

// errWithheldAcks is the coded stall error. bound is the write-ahead bound, or
// 0 on the synchronous path, which writes a flush and waits for its acks.
func (t *DestinationTask) errWithheldAcks(unacked int, wait time.Duration, bound int) error {
	if bound == 0 {
		ce := conduiterr.New(CodeDestinationWithheldAcks, fmt.Sprintf(
			"destination %s has %d records written and not acknowledged and sent no acknowledgement for %s",
			t.id, unacked, wait.Round(time.Millisecond),
		))
		ce.Suggestion = "the destination connector is holding acknowledgements, and this destination does not " +
			"write ahead of them (it is one of several destinations of the pipeline, or the dead-letter queue); " +
			"lower its own batch settings (sdk.batch.size, sdk.batch.delay or the connector's equivalent) so it " +
			"acknowledges within a minute, and check its logs. No records were acknowledged upstream for the " +
			"unacknowledged ones and they are redelivered on restart"
		return ce
	}
	ce := conduiterr.New(CodeDestinationWithheldAcks, fmt.Sprintf(
		"destination %s has %d records written and not acknowledged (the engine writes ahead of acks up to %d) "+
			"and sent no acknowledgement for %s",
		t.id, unacked, bound, wait.Round(time.Millisecond),
	))
	ce.Suggestion = "the destination connector is holding acknowledgements until it has more records than the " +
		"engine will send ahead of them; lower its own batch settings (sdk.batch.size, sdk.batch.delay or the " +
		"connector's equivalent) so it acknowledges before " + fmt.Sprint(bound) + " records, and check " +
		"its logs. No records were acknowledged upstream for the unacknowledged ones and they are redelivered on restart"
	return ce
}

// ackOrStall is Destination.Ack for the synchronous paths (fan-out, the DLQ,
// Close's flush), which write a chunk and then wait for its acks with nothing
// else to do. A wait with no ack for the stall timeout fails with
// CodeDestinationWithheldAcks, so no destination shape stalls without an error.
// The timeout restarts with every call, that is, with every ack response.
//
// Invariant 3 (enforcement site): the write fails and nothing is acked upstream.
// An Ack abandoned on a deadline stays pending on the connector, which is torn
// down by the failure.
func (t *DestinationTask) ackOrStall(ctx context.Context, unacked int) ([]connector.DestinationAck, error) {
	if t.stallTimeout <= 0 {
		return t.destination.Ack(ctx)
	}
	w := &t.syncStall
	w.mu.Lock()
	defer w.mu.Unlock()
	w.arm(ctx, t.stallTimeout)
	acks, err := t.destination.Ack(w.ctx)
	w.timer.Stop()
	// guard: dest-sync-stall-fails-closed tests=^TestDestinationTask_SyncPath_NeverAcks_FailsClosedWithCode$
	if err != nil && w.fired.Load() && ctx.Err() == nil {
		return nil, t.errWithheldAcks(unacked, t.stallTimeout, 0)
	}
	return acks, err
}

// stallWatch is the stall timer of the synchronous paths. A context with a
// deadline per Ack costs a timer and three allocations on every record of an
// unbatched destination, which showed up as a double-digit throughput loss in
// bench-engine-ab, so the watch keeps one cancellable context (per parent) and
// one reusable timer, and a firing timer cancels the context. That context is
// then cancelled for good, which is fine: a stall fails the task. mu serialises
// the callers; a destination has one ack reader at a time anyway.
type stallWatch struct {
	mu     sync.Mutex
	parent context.Context
	ctx    context.Context
	cancel context.CancelFunc
	timer  *time.Timer
	fired  atomic.Bool
}

// arm readies the watch for one Ack under parent and starts the timer. mu held.
func (w *stallWatch) arm(parent context.Context, d time.Duration) {
	if w.ctx == nil || w.parent != parent || w.ctx.Err() != nil {
		w.release()
		w.parent = parent
		w.ctx, w.cancel = context.WithCancel(parent)
		cancel := w.cancel
		w.timer = time.AfterFunc(d, func() {
			w.fired.Store(true)
			cancel()
		})
	}
	w.fired.Store(false)
	w.timer.Reset(d)
}

// release frees the watch's context and timer.
func (w *stallWatch) release() {
	if w.timer != nil {
		w.timer.Stop()
	}
	if w.cancel != nil {
		w.cancel()
	}
	w.ctx, w.cancel, w.timer, w.parent = nil, nil, nil, nil
}

// notify wakes the goroutine on the other end of ch without blocking; a pending
// wake-up already covers this one (every reader re-checks state under ackMu).
func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// enqueueAhead registers a flush with the acker, before any of its records is
// written, so no ack can arrive for a record the acker does not know. It returns
// the flush, or the task's write-ahead error if the task already failed (the
// flush's slot is then released here: nothing will complete it).
func (t *DestinationTask) enqueueAhead(ctx context.Context, pending []pendingBatch) (*aheadFlush, error) {
	f := &aheadFlush{pending: pending, start: time.Now()}
	f.spans = make([]flushSpan, 0, len(pending))
	f.ends = make([]int, len(pending))
	for i, p := range pending {
		if p.action == nil && p.done == nil {
			if active := p.batch.ActiveRecords(); len(active) > 0 {
				f.spans = append(f.spans, flushSpan{p: p, activeStart: len(f.records), activeEnd: len(f.records) + len(active)})
				f.records = append(f.records, active...)
			}
			// else a filtered-only batch: no records, acked in its place
		}
		f.ends[i] = len(f.records)
	}

	t.ackMu.Lock()
	if err := t.aheadErr; err != nil {
		t.ackMu.Unlock()
		t.finishFlush(ctx, nil) // release only: the failure is already recorded
		return nil, err
	}
	if len(f.records) == 0 {
		f.sealed = true
	}
	t.ackQ = append(t.ackQ, f)
	t.ackMu.Unlock()
	notify(t.ackWork)
	return f, nil
}

// writeAhead sends one flush to the destination without waiting for its acks.
// On error the task has already been failed (failAhead) and the flush's slot
// released; the caller must not release it again.
func (t *DestinationTask) writeAhead(ctx context.Context, pending []pendingBatch) error {
	f, err := t.enqueueAhead(ctx, pending)
	if err != nil {
		return err
	}

	for from := 0; from < len(f.records); {
		// Invariant 3/6 (#3668): nack a record the destination's protocol cannot
		// carry exactly at its own index, like an oversize one; it never
		// reaches the stream and the DLQ policy decides.
		// guard: funnel-destination-integer-refusal-nacked-ahead tests=^TestDestinationTask_IntegerRefusal_Ahead
		if rerr := t.refusal(f.records[from]); rerr != nil {
			t.markSpans(f.spans, []connector.DestinationAck{{Position: f.records[from].Position, Error: rerr}}, from)
			from++
			continue
		}
		end, oversize := nextChunk(f.records, from, t.writeLimit, t.maxReceive)
		if !oversize {
			end = t.cutAtRefusal(f.records, from, end)
		}
		if oversize {
			// Invariant 3: nack a record that can never be received instead of
			// sending it. It is marked at its own index, so the source order
			// of the batch is unchanged; it simply never reaches the stream.
			t.markSpans(f.spans, []connector.DestinationAck{{
				Position: f.records[from].Position,
				Error:    t.errRecordTooLarge(f.records[from].Position, recordWireSize(f.records[from])),
			}}, from)
			from = end
			continue
		}
		n := end - from
		if err := t.awaitCredit(ctx, n); err != nil {
			return t.failAhead(ctx, err, 0)
		}

		// Registered before Write: the acker may see this chunk's acks before
		// Write returns.
		t.ackMu.Lock()
		if err := t.aheadErr; err != nil {
			t.ackMu.Unlock()
			return err
		}
		for i := from; i < end; i++ {
			f.sentPos = append(f.sentPos, f.records[i].Position)
			f.sentIdx = append(f.sentIdx, i)
		}
		if t.unacked == 0 {
			t.ackedAt = time.Now() // the stall clock starts when records first wait
		}
		t.unacked += n
		t.inWrite = n
		t.ackMu.Unlock()

		if err := t.write(ctx, f.records[from:end]); cerrors.Is(err, errReplan) {
			// Nothing was sent: undo this chunk's registration and re-plan it
			// per record.
			t.ackMu.Lock()
			f.sentPos = f.sentPos[:len(f.sentPos)-n]
			f.sentIdx = f.sentIdx[:len(f.sentIdx)-n]
			// Invariant 3 (#3668): without this the refused chunk counts as
			// outstanding for the life of the task, and awaitCredit would raise
			// the withheld-acks stall error with nothing in flight.
			// guard: funnel-destination-integer-refusal-unacked-rollback tests=^TestDestinationTask_IntegerRefusal_Ahead$
			t.unacked = t.unacked - n //nolint:gocritic // guardmut guards only a plain "=" assignment
			t.inWrite = 0
			t.ackMu.Unlock()
			notify(t.ackWork)
			continue
		} else if err != nil {
			t.metrics.ObserveError()
			return t.failAhead(ctx, cerrors.Errorf("failed to write %d records to destination: %w", n, err), 0)
		}
		t.ackMu.Lock()
		t.inWrite = 0
		t.ackMu.Unlock()
		notify(t.ackWork)
		from = end
	}

	t.ackMu.Lock()
	f.sealed = true
	t.ackMu.Unlock()
	notify(t.ackWork)
	return nil
}

// awaitCredit blocks until n more records fit under the write-ahead bound (a
// chunk always fits when nothing is outstanding, so one larger than the bound
// is not starved). It returns the stall error when the bound is held and no ack
// arrives for the stall timeout, the task's write-ahead error if it failed, or
// the context's error.
//
// Invariant 3 (enforcement site): this is where an engine that cannot tell a
// slow destination from a withholding one stops and fails closed.
func (t *DestinationTask) awaitCredit(ctx context.Context, n int) error {
	var blockedSince time.Time
	for {
		t.ackMu.Lock()
		if err := t.aheadErr; err != nil {
			t.ackMu.Unlock()
			return err
		}
		// One critical section for all three: the pause and the clock restart are
		// made together by the acker (nextAckWork, endRelease).
		unacked, lastAck, paused := t.unacked, t.ackedAt, t.releasing > 0
		t.ackMu.Unlock()

		// guard: dest-write-ahead-bound tests=^TestDestinationTask_WriteAhead_BoundedByCredit$
		if unacked > 0 && unacked+n > t.writeCredit() {
			now := time.Now()
			if blockedSince.IsZero() {
				blockedSince = now
			}
			ref := blockedSince
			if lastAck.After(ref) {
				ref = lastAck
			}
			// The stall timer measures time spent waiting on the destination for
			// acks, nothing else. While the acker is released into the source ack,
			// a nack's dead-letter write or the shared DLQ's write lock (#3508), it
			// is not reading the destination, so no ack can arrive however healthy
			// the destination is: the clock does not run, and restarts when the
			// acker is done (endRelease sets ackedAt).
			// guard: dest-stall-excludes-downstream tests=^(TestDestinationTask_WriteAhead_DownstreamBlockDoesNotStall|TestDestinationTask_WriteAhead_SharedDLQLockDoesNotStall|TestDestinationTask_WriteAhead_StallClockRestartIsAtomicWithResume)$
			if paused {
				ref = now
			}
			wait := t.stallTimeout - now.Sub(ref)
			// guard: dest-stall-fails-closed tests=^TestDestinationTask_WriteAhead_NeverAcks_FailsClosedWithCode$
			if wait <= 0 {
				return t.errWithheldAcks(unacked, now.Sub(ref), t.writeCredit())
			}
			timer := time.NewTimer(wait)
			select {
			case <-t.ackProgress:
			case <-timer.C:
			case <-t.aheadFailed:
			case <-ctx.Done():
				timer.Stop()
				return cerrors.Errorf("destination %s: write-ahead abandoned: %w", t.id, ctx.Err())
			}
			timer.Stop()
			continue
		}
		return nil
	}
}

// runAcker reads the destination's acks and completes flushes in order. It runs
// until the writer is done and every flush is complete, a failure, or ctx ends.
func (t *DestinationTask) runAcker(ctx, runCtx context.Context) {
	defer close(t.ackerDone)
	empty := 0
	for {
		stop, idle := t.ackIteration(ctx, runCtx, &empty)
		if stop {
			return
		}
		if idle {
			select {
			case <-t.ackWork:
			case <-ctx.Done():
				_ = t.failAhead(runCtx, cerrors.Errorf("destination %s acker stopped: %w", t.id, ctx.Err()), 0)
				return
			}
		}
	}
}

// ackIteration is one unit of the acker's work: release the source batches at
// the front of the queue whose records are all acked, or read one ack response,
// or report that there is nothing to do. Only the acker goroutine calls it.
func (t *DestinationTask) ackIteration(ctx, runCtx context.Context, empty *int) (stop, idle bool) {
	w := t.nextAckWork()
	switch {
	case w.failed:
		return true, false
	case w.next != nil || len(w.release) > 0:
		return t.releaseWork(runCtx, w), false
	case w.reading:
		return !t.receiveAcks(ctx, runCtx, empty), false
	case w.finished:
		return true, false
	default:
		return false, true
	}
}

// ackWork is what nextAckWork found for the acker to do.
type ackWork struct {
	failed   bool           // the task failed
	next     *aheadFlush    // a flush whose records are all acked, popped from the queue
	release  []pendingBatch // source batches to release, in order
	reading  bool           // records are written and unacked: read their acks
	finished bool           // the writer is done and the queue is empty
}

// nextAckWork picks the acker's next unit of work in one critical section. When
// it hands out batches to release it also starts the release (releasing), in the
// same section, so the stall timer never sees an acker that has taken work and
// not yet been marked busy with it.
func (t *DestinationTask) nextAckWork() ackWork {
	t.ackMu.Lock()
	defer t.ackMu.Unlock()
	if t.aheadErr != nil {
		return ackWork{failed: true}
	}
	var w ackWork
	if len(t.ackQ) > 0 {
		f := t.ackQ[0]
		w.release = f.takeReleasableLocked()
		if f.complete() {
			w.next = f
			t.ackQ = t.ackQ[1:]
		}
	}
	if len(w.release) > 0 {
		t.releasing++
	}
	w.reading = w.next == nil && len(w.release) == 0 && t.unacked > t.inWrite
	w.finished = w.next == nil && len(w.release) == 0 && !w.reading && t.writerDone && len(t.ackQ) == 0
	return w
}

// releaseWork releases the source batches of w and completes its flush. It
// returns true when the task failed and the acker must stop.
//
// Invariant 1/4: every record of these batches has its ack, and every earlier
// batch was released before them (the queue is first-in first-out and only the
// acker pops it or releases from it).
func (t *DestinationTask) releaseWork(runCtx context.Context, w ackWork) (stop bool) {
	held := 0
	if w.next != nil {
		held = 1
	}
	if len(w.release) > 0 && !t.releaseBatches(runCtx, w.release, held) {
		return true
	}
	if w.next != nil {
		t.finishFlush(runCtx, nil)
		for _, p := range w.next.pending {
			if p.done != nil {
				close(p.done)
			}
		}
	}
	return false
}

// releaseBatches runs the source acks and nacks of batches, which can wait on a
// source's ack backlog, a dead-letter write or the shared DLQ's write lock
// (#3508). It returns false when one failed and the task was failed closed.
// nextAckWork marked the acker as releasing; endRelease unmarks it.
func (t *DestinationTask) releaseBatches(runCtx context.Context, batches []pendingBatch, held int) bool {
	for _, p := range batches {
		if err := t.ackPending(runCtx, p); err != nil {
			t.endRelease()
			_ = t.failAhead(runCtx, err, held)
			return false
		}
	}
	if t.testReleaseEnding != nil {
		t.testReleaseEnding()
	}
	t.endRelease()
	return true
}

// endRelease ends the acker's release and restarts the stall clock in one
// critical section: the time just spent was not the destination's, and the
// writer must never see the pause lifted while ackedAt is still the value from
// before it (awaitCredit reads both under the same lock).
func (t *DestinationTask) endRelease() {
	t.ackMu.Lock()
	t.releasing--
	t.ackedAt = time.Now()
	t.ackMu.Unlock()
	notify(t.ackProgress)
}

// receiveAcks reads one ack response from the destination and applies it. It
// returns false when the task has failed (failAhead ran) and the acker must
// stop. empty counts consecutive empty responses across calls.
func (t *DestinationTask) receiveAcks(ctx, runCtx context.Context, empty *int) bool {
	acks, err := t.destination.Ack(ctx)
	if err != nil {
		t.metrics.ObserveError()
		_ = t.failAhead(runCtx, cerrors.Errorf("failed to receive acks for %d records from destination: %w", t.unackedCount(), err), 0)
		return false
	}
	// Engine policy, see maxConsecutiveEmptyAcks.
	if len(acks) == 0 {
		if *empty++; *empty >= maxConsecutiveEmptyAcks {
			t.metrics.ObserveError()
			_ = t.failAhead(runCtx, t.errEmptyAckFlood(t.unackedCount()), 0)
			return false
		}
		return true
	}
	*empty = 0
	t.ackMu.Lock()
	err = t.applyAcksLocked(acks)
	if err == nil {
		t.ackedAt = time.Now()
	}
	t.ackMu.Unlock()
	if err != nil {
		t.metrics.ObserveError()
		_ = t.failAhead(runCtx, cerrors.Errorf("failed to validate acks: %w", err), 0)
		return false
	}
	notify(t.ackProgress)
	return true
}

func (t *DestinationTask) unackedCount() int {
	t.ackMu.Lock()
	defer t.ackMu.Unlock()
	return t.unacked
}

// applyAcksLocked maps acks, first-in first-out, onto the records written and
// not yet acked, which can span flushes. It validates every position against
// the one written, marks per-record nacks on the owning source batches and
// advances the counters. ackMu must be held.
func (t *DestinationTask) applyAcksLocked(acks []connector.DestinationAck) error {
	remaining := acks
	for _, f := range t.ackQ {
		if len(remaining) == 0 {
			return nil
		}
		n := min(len(remaining), len(f.sentPos)-f.acked)
		if n == 0 {
			continue
		}
		// guard: dest-ack-position-validated tests=^TestDestinationTask_WriteAhead_WrongPosition_FailsClosed$
		if err := t.validateAcks(remaining[:n], f.sentPos[f.acked:]); err != nil {
			return err
		}
		// Mark in runs of consecutive records: sentIdx is contiguous unless an
		// oversize record was skipped.
		for k := 0; k < n; {
			lo := f.sentIdx[f.acked+k]
			j := k + 1
			for j < n && f.sentIdx[f.acked+j] == f.sentIdx[f.acked+j-1]+1 {
				j++
			}
			t.markSpans(f.spans, remaining[k:j], lo)
			t.metrics.Observe(f.records[lo:lo+(j-k)], f.start)
			k = j
		}
		f.acked += n
		t.unacked -= n
		remaining = remaining[n:]
	}
	if len(remaining) > 0 {
		return cerrors.Errorf("received %d acks, but expected at most %d", len(acks), len(acks)-len(remaining))
	}
	return nil
}

// failAhead fails the write-ahead closed with err and returns the error the
// caller should return. It is idempotent: the first call wins.
//
// Invariant 3 (enforcement site): every flush still in the queue, and the
// held flushes the caller already popped (held, 0 or 1), is dropped without a
// source ack and its slot released, with the flush error recorded in the same
// critical section as the first release (finishFlush), so a sibling's ordered
// ack never sees an idle task with no error. They replay on restart.
func (t *DestinationTask) failAhead(ctx context.Context, err error, held int) error {
	t.ackMu.Lock()
	first := t.aheadErr == nil
	if first {
		t.aheadErr = err
		close(t.aheadFailed)
	}
	owned := held + len(t.ackQ)
	t.ackQ = nil
	cause := t.aheadErr
	t.ackMu.Unlock()

	if first {
		t.ackCancel() // unblocks an acker parked in Destination.Ack
	}
	for i := 0; i < owned; i++ {
		if first && i == 0 {
			// guard: dest-write-ahead-fails-closed tests=^TestDestinationTask_WriteAhead_AckError_FailsClosed$
			t.finishFlush(ctx, cause)
			continue
		}
		t.finishFlush(ctx, nil)
	}
	if first && owned == 0 {
		t.setFlushErr(cause)
		t.reportFlushFailure(ctx, cause)
	}
	return cause
}
