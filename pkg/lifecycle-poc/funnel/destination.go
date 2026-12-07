// Copyright © 2024 Meroxa, Inc.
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

//go:generate mockgen -typed -destination=destination_mock_test.go -package=funnel . Destination

package funnel

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin"
)

// maxConsecutiveEmptyAcks bounds how many ack responses in a row may carry no
// ack while records are still unacked. The connector protocol allows an empty
// response, so this is engine policy, not protocol enforcement: it keeps a
// misbehaving destination from holding the writer in a receive loop forever.
const maxConsecutiveEmptyAcks = 1000

// errEmptyAckFlood is the coded error for maxConsecutiveEmptyAcks.
func (t *DestinationTask) errEmptyAckFlood(unacked int) error {
	ce := conduiterr.New(CodeDestinationEmptyAckFlood, fmt.Sprintf(
		"destination %s sent %d consecutive ack responses with no acks while %d records were still unacked",
		t.id, maxConsecutiveEmptyAcks, unacked,
	))
	ce.Suggestion = "the destination connector is answering writes with empty ack responses; check its logs " +
		"and version. No records were acked upstream and they are redelivered on restart"
	return ce
}

type DestinationTask struct {
	// runCtx is the context Open was given (the run's). Close uses it to tell the
	// run's own cancellation, an expected replay, from a context.Canceled that a
	// destination plugin's transport returned while the run is alive.
	runCtx      context.Context
	id          string
	destination Destination
	logger      log.CtxLogger

	metrics ConnectorMetrics

	// Batching state (see destination_batch.go). Zero values mean batching is
	// disabled and the task writes every batch immediately (the pre-batching
	// behavior, still used by the DLQ).
	batchSize  int
	batchDelay time.Duration

	// writeLimit is the byte budget of one destination Write, derived from
	// connectors.max-receive-record-size (0 = unlimited). Set once, before Open,
	// by SetMaxReceiveRecordSize.
	writeLimit int
	// maxReceive is connectors.max-receive-record-size itself (0 = unlimited): a
	// single record whose request exceeds it can never be received.
	maxReceive int

	mu            sync.Mutex
	pending       []pendingBatch // buffered source batches awaiting flush
	bufferedCount int            // number of active records currently buffered
	bufferedBytes int            // estimated wire size of the buffered records (only when writeLimit > 0)
	flushDeadline time.Time      // zero when nothing is buffered
	// bufferedSince is when the first record of the current buffer arrived; zero
	// when no record is buffered. It is the start of the linger metric.
	bufferedSince time.Time
	// flushTimer is the one-shot timer that takes a partial buffer at its
	// sdk.batch.delay deadline when no arrival does (see destination_timer.go);
	// nil when not armed. bufferGen identifies the buffer it was armed for:
	// every take bumps it (resetBufferedLocked), so a callback that lost the
	// race finds a different generation and does nothing. Both guarded by mu.
	flushTimer *time.Timer
	bufferGen  uint64
	// feeders are the workers whose passes reach this task, in the order they
	// were built, and feederShared the shared boundary node above the task (nil
	// if none). The synchronous timer flush holds every feeder's processing
	// lock (see flushDueSync). Registered by NewWorker, before any record;
	// guarded by mu.
	feeders      []*Worker
	feederShared *TaskNode
	// flushMetrics observes every take of the buffer (see FlushMetrics).
	flushMetrics FlushMetrics
	// outstanding counts flushes handed to the flusher and not yet fully acked
	// (queued or in flight); guarded by mu. Together with pending it tells
	// deferOrdered whether any earlier batch is still ahead of a source ack.
	outstanding int

	// Pipelining state (see destination_batch.go). Zero values mean the
	// flusher goroutine is not running (pipelining disabled, batching
	// disabled, or Open not called yet).
	//
	// pipelined is set once, by SetPipelined, before Open; it is not mutated
	// after Open and is therefore read without t.mu.
	pipelined bool
	// flushCh is the bounded hand-off from doBuffered to the flusher goroutine.
	// Its capacity is the read-ahead credit (maxInFlightFlushes). A full channel
	// blocks doBuffered, which is the backpressure when the destination is
	// slower than the source.
	flushCh chan []pendingBatch
	// flushErr holds the first error the flusher hit; guarded by mu. It is
	// surfaced by the next doBuffered (and by Close), which propagates it
	// through the worker exactly like a synchronous flush error would. A flush's
	// own failure is also sent on flushFailures, for a worker that is idle.
	flushErr error
	// flushFailures carries the flush failure this task records, so that it
	// fails the run even when no record arrives to read flushErr (see
	// reportFlushFailure). Capacity 1, at most one send; nil when batching is
	// disabled, since an unbatched write fails on the worker's own goroutine.
	// Read by Worker.WatchConnectorErrors.
	flushFailures chan error
	// flusherDone is closed when the flusher goroutine exits (on a flush error,
	// run-context cancellation, or Close draining the channel).
	flusherDone chan struct{}
	// flusherExited is closed when the flusher goroutine has fully returned,
	// after its exit drain (flusherDone is closed before that drain).
	flusherExited chan struct{}

	// flushEach makes a pipelined task with no batching of its own flush every
	// source batch as its own flush, so the write-ahead (destination_ahead.go)
	// also covers a destination that gets one source batch per Write. Set by
	// SetPipelined; not mutated after Open.
	flushEach bool
	// unwritten counts flushes taken and not yet handed to Write in full (queued
	// on flushCh or being written); guarded by mu, flushEach only. While it is
	// positive the writer is busy, and bufferBatch lets source batches pile up in
	// pending instead of queueing one flush each; the writer takes them when it
	// finishes (nextCoalesced). The trigger is writer idleness, never an ack, so
	// a destination that withholds acks still receives every record.
	unwritten int

	// Write-ahead state (destination_ahead.go); pipelined path only. The
	// flusher writes, the acker reads acks. ackMu guards ackQ, unacked, ackedAt,
	// writerDone and aheadErr, and the fields of every aheadFlush in ackQ. It
	// is a leaf lock: nothing else is taken while it is held except metrics.
	ackMu sync.Mutex
	// ackQ is the flushes handed to Write (or being written) and not yet
	// completed, in write order.
	ackQ []*aheadFlush
	// unacked counts records registered for Write and not yet acked; inWrite is
	// the part of it inside a Destination.Write call that has not returned. The
	// acker starts a receive only for records whose Write returned
	// (unacked > inWrite), so a destination is never asked for an ack before
	// its Write call is done.
	unacked, inWrite int
	// ackedAt is when an ack last arrived, or when records first began to wait.
	ackedAt time.Time
	// writerDone is set when the flusher will hand the acker no more flushes.
	writerDone bool
	// releasing is positive while the acker is inside the release of source acks
	// and nacks (source Ack, DLQ write, shared DLQ lock), where it is not reading
	// the destination; the stall timer does not run then (awaitCredit).
	// Guarded by ackMu, with unacked and ackedAt.
	releasing int
	// testReleaseEnding, if set, is called by the acker after it released its
	// source batches and before it ends the release (restarts the stall clock).
	// Tests use it to hold the acker in that window; nil in production.
	testReleaseEnding func()
	// aheadErr is the first write-ahead failure; aheadFailed is closed with it.
	aheadErr    error
	aheadFailed chan struct{}
	// ackWork wakes the acker; ackProgress wakes a writer waiting for credit.
	ackWork     chan struct{}
	ackProgress chan struct{}
	// ackerDone is closed when the acker goroutine returns; ackCancel ends the
	// context its Destination.Ack receive blocks on.
	ackerDone chan struct{}
	ackCancel context.CancelFunc
	// syncStall is the stall timer of the synchronous Ack waits (ackOrStall).
	syncStall stallWatch
	// stallTimeout is how long the writer waits at the write-ahead bound for an
	// ack before failing with CodeDestinationWithheldAcks.
	stallTimeout time.Duration
	// closed is set by Close before it flushes what is left (on the pipelined
	// path by stopFlusher, under enqueueMu, before it drains the flusher);
	// guarded by mu. doBuffered, deferOrdered and the flush timer refuse after
	// it, so no batch can be appended behind the final flush and nothing
	// touches the destination after Teardown.
	closed bool

	// enqueueMu makes "take pending + send on flushCh" atomic with respect to
	// deferOrdered on the pipelined path. Lock order: enqueueMu, then mu. The
	// flusher never takes it.
	enqueueMu ctxMutex
	// syncMu serialises synchronous (non-pipelined) flushes; see flushTaken. Lock order: sharedMu, syncMu, mu.
	syncMu sync.Mutex

	// testAfterTake, if set, is called by doBuffered after it took the pending
	// buffer to flush and before it hands it to the flusher. Tests use it to
	// hold that window open; nil in production.
	testAfterTake func()
	// testAfterFlushRelease, if set, is called right after a flush released its
	// slot in outstanding, i.e. at the point a sibling can first see the task
	// idle. Tests use it to interleave a sibling's ordered ack; nil in production.
	testAfterFlushRelease func()
	// testAfterDeferErrCheck, if set, is called by deferOrdered right after its
	// early flush-error check, before it takes any lock. Tests use it to land a
	// flush failure in the window between the check and the decision.
	testAfterDeferErrCheck func()
	// testAfterBufferErrCheck is the same window in doBuffered.
	testAfterBufferErrCheck func()
	// testBeforeEnqueueSend is called by enqueueFlush right before its send
	// select, after its "flusher already gone" pre-check.
	testBeforeEnqueueSend func()
	// testMidFlusherExit is called by the flusher's exit path between closing
	// flusherDone and draining flushCh; nil in production.
	testMidFlusherExit func()
	// testBeforeTimerFlush is called at the start of the flush timer's callback,
	// before it takes any lock; nil in production.
	testBeforeTimerFlush func()
	// testTimerHoldsLocks is called by the synchronous timer flush once it holds
	// every feeder's processing lock, before it flushes; nil in production.
	testTimerHoldsLocks func()
	// testAfterFeederLock is called by the synchronous timer flush right after
	// it acquired feeder i's processing lock; nil in production.
	testAfterFeederLock func(i int)
}

type Destination interface {
	ID() string
	Open(context.Context) error
	Write(context.Context, []opencdc.Record) error
	Ack(context.Context) ([]connector.DestinationAck, error)
	Teardown(context.Context) error
	// Errors carries failures the connector reports asynchronously, chiefly
	// a state write the persister could not commit. Worker.WatchConnectorErrors
	// reads it and the run fails on the first error (#2929).
	Errors() <-chan error
}

func NewDestinationTask(
	id string,
	destination Destination,
	logger log.CtxLogger,
	metrics ConnectorMetrics,
) *DestinationTask {
	return newDestinationTask(id, destination, logger, metrics, 0, 0)
}

// NewBatchingDestinationTask returns a destination task that buffers records
// and flushes them in one multi-record Write when batchSize records are
// pending or batchDelay has elapsed since the first buffered record (see
// destination_batch.go). The delay is enforced by a timer, so a partial batch
// is written within batchDelay even when no further record arrives
// (destination_timer.go); with batchDelay <= 0 a partial batch waits for more
// records or a stop, as in the connector SDK. batchSize <= 1 and
// batchDelay <= 0 together disable batching; a batchDelay > 0 without a
// batchSize uses defaultMaxBatchSize to bound memory.
func NewBatchingDestinationTask(
	id string,
	destination Destination,
	logger log.CtxLogger,
	metrics ConnectorMetrics,
	batchSize int,
	batchDelay time.Duration,
) *DestinationTask {
	return newDestinationTask(id, destination, logger, metrics, batchSize, batchDelay)
}

func newDestinationTask(
	id string,
	destination Destination,
	logger log.CtxLogger,
	metrics ConnectorMetrics,
	batchSize int,
	batchDelay time.Duration,
) *DestinationTask {
	logger = logger.WithComponent("task:destination")
	logger.Logger = logger.With().Str(log.ConnectorIDField, id).Logger()
	t := &DestinationTask{
		id:          id,
		destination: destination,
		logger:      logger,
		metrics:     metrics,
		batchSize:   batchSize,
		batchDelay:  batchDelay,

		flushMetrics: NoOpFlushMetrics{},

		stallTimeout: destinationStallTimeout,
	}
	if t.batchingEnabled() {
		t.flushFailures = make(chan error, 1)
	}
	return t
}

func (t *DestinationTask) ID() string {
	return t.id
}

// SetMaxReceiveRecordSize bounds every Write to this destination by the
// estimated wire size of its records (see recordWireSize): a batch, or a
// coalesced flush, larger than connectors.max-receive-record-size is sent as
// several Writes whose acks are drained in order. It exists for standalone
// connectors, whose gRPC server rejects a request over that size; leave it
// unset (0) for a built-in connector, which has no such limit. Must be called
// before Open.
func (t *DestinationTask) SetMaxReceiveRecordSize(n int) {
	t.writeLimit = writeLimit(n)
	t.maxReceive = n
}

// WriteLimit returns the byte budget of one multi-record Write, 0 if unlimited.
func (t *DestinationTask) WriteLimit() int {
	return t.writeLimit
}

// errRecordTooLarge is the coded error a record is nacked with when it alone
// exceeds the connector's receive limit.
func (t *DestinationTask) errRecordTooLarge(pos opencdc.Position, size int) error {
	ce := conduiterr.New(CodeRecordExceedsMaxReceiveSize, fmt.Sprintf(
		"record (position hash %s) is %d bytes on the wire, over connectors.max-receive-record-size (%d bytes), "+
			"so destination %s cannot receive it",
		log.KeyHash(pos), size, t.maxReceive, t.id,
	))
	ce.Suggestion = "raise connectors.max-receive-record-size (the plugin must accept it too), shrink the record " +
		"upstream (a processor can drop or truncate large fields), or route it to the dead-letter queue"
	return ce
}

// SetPipelined enables read-ahead pipelining (a dedicated flusher goroutine)
// for this destination. It must be called before Open, and only for a
// destination that is not part of a destination fan-out: with M>1 destinations,
// M flushers would race on the single Worker's cross-batch source ack, so
// fan-out keeps the synchronous flush (see
// docs/design-documents/20261019-funnel-read-ahead-pipelining.md). The flush
// timer follows the same split: pipelined, it only hands the buffer to the
// flusher; synchronous, it flushes under the processing lock of every worker
// that feeds the task (see destination_timer.go).
func (t *DestinationTask) SetPipelined() {
	t.pipelined = true
	if !t.batchingEnabled() {
		// A task the funnel does not batch still gets the flusher, with one
		// flush per source batch, so it writes ahead of its acks like a
		// batching one (#2990). It reports flush failures the way a batching
		// task does, since its writes no longer fail on the worker's goroutine.
		t.flushEach = true
		t.flushFailures = make(chan error, 1)
	}
}

func (t *DestinationTask) Open(ctx context.Context) error {
	t.runCtx = ctx
	t.logger.Debug(ctx).Msg("opening destination")
	err := t.destination.Open(ctx)
	if err != nil {
		return cerrors.Errorf("failed to open destination connector: %w", err)
	}
	if t.pipelined && t.batchingEnabled() {
		// Invariant 1/4 (enforcement site): start the flusher goroutine that
		// owns the single-writer, position-ordered Write/Ack pairing on the
		// destination's gRPC stream. doBuffered hands full buffers to it and
		// keeps reading, so the source read overlaps the destination write
		// while acks are still issued in enqueue (source) order.
		t.startFlusher(ctx)
	}
	t.logger.Debug(ctx).Msg("destination open")
	return nil
}

func (t *DestinationTask) connectorErrors() <-chan error {
	return t.destination.Errors()
}

// flushFailuresCh returns the channel a batching task reports its flush failure
// on (see reportFlushFailure), or nil if the task does not batch.
func (t *DestinationTask) flushFailuresCh() <-chan error {
	return t.flushFailures
}

// reportsFlushFailure reports whether Close reports err, a flush error, as
// CodeFlushOnCloseFailed: everything except a source that was already torn down
// (plugin.ErrPluginNotRunning) and the run's own cancellation, which are the
// expected replay cases. reportFlushFailure uses the same rule, so a failure
// that fails the run while it is idle is exactly one Close would report.
func (t *DestinationTask) reportsFlushFailure(err error) bool {
	return !cerrors.Is(err, plugin.ErrPluginNotRunning) && !t.runCancelled(err)
}

// runCancelled reports whether err is the run's own cancellation: the run
// context is done and err is a cancellation. A bare context.Canceled while the
// run is alive came from elsewhere (a plugin's transport) and is a real failure.
func (t *DestinationTask) runCancelled(err error) bool {
	return t.runCtx != nil && t.runCtx.Err() != nil &&
		(cerrors.Is(err, context.Canceled) || cerrors.Is(err, t.runCtx.Err()))
}

func (t *DestinationTask) Close(ctx context.Context) error {
	// Invariant 7: flush any buffered records before tearing down the
	// destination so a graceful stop writes them durably instead of dropping
	// them. On a graceful stop Worker.Stop has already drained this task
	// (Drain) while the source was still running, so there is normally nothing
	// left here. After a force-stop or error the source may already be torn down
	// and the deferred source acks fail: the records were written durably but
	// replay on restart — at-least-once, never a loss. A flush error is
	// therefore logged, not returned, so teardown still runs.
	//
	// On the pipelined path this also drains the flusher goroutine: the
	// trailing partial batch is enqueued, the channel is closed, and Close
	// waits for the flusher to finish every in-flight flush before teardown.
	//
	// closed is set first, on both paths (stopFlusher sets it under enqueueMu).
	// It is set here and not in flush: on the synchronous path Drain is flush,
	// and closing there would close a shared fan-out destination under its
	// sibling workers. A flush timer callback that started before Close holds
	// enqueueMu or syncMu, which stopFlusher and flush wait for, or takes them
	// afterwards and sees closed, so nothing touches the destination after
	// Teardown (Invariant 3).
	defer func() {
		t.syncStall.mu.Lock()
		t.syncStall.release()
		t.syncStall.mu.Unlock()
	}()
	var flushErr error
	if t.pipelined && t.flusherDone != nil {
		flushErr = t.stopFlusher(ctx)
	} else {
		t.mu.Lock()
		t.closed = true
		t.stopFlushTimerLocked()
		t.mu.Unlock()
		flushErr = t.flush(ctx, FlushTriggerClose)
	}
	var closeErr error
	if flushErr != nil {
		t.logger.Err(ctx, flushErr).Msg("failed to flush buffered records before destination teardown (records replay on restart)")
		// Report it so a stop that left records unwritten is not mistaken for a
		// clean one. A source already torn down, or a run that was cancelled, is
		// the expected replay case and stays a warning.
		if t.reportsFlushFailure(flushErr) {
			ce := conduiterr.Wrap(CodeFlushOnCloseFailed,
				fmt.Sprintf("destination %s was closed with records it could not write and acknowledge", t.id), flushErr)
			ce.Suggestion = "no records were lost: they were not acknowledged upstream and are redelivered on restart; " +
				"check the destination connector's logs for the cause"
			closeErr = ce
		}
	}
	return cerrors.Join(closeErr, t.destination.Teardown(ctx))
}

func (t *DestinationTask) Do(ctx context.Context, batch *Batch) error {
	records := batch.ActiveRecords()

	// Store the positions of the records in the batch to be used for
	// validation of acks.
	positions := make([]opencdc.Position, len(records))
	for i, rec := range records {
		positions[i] = rec.Position
	}

	// Invariant 1: a batch larger than the destination can receive is written as
	// several chunks, each fully acked before the next is sent, so acks stay in
	// source order. Nothing is acked upstream until Do returns, so a failure in
	// a later chunk replays the whole batch (at-least-once).
	start := time.Now()
	if len(records) == 0 {
		return t.writeChunk(ctx, batch, records, positions, 0, start)
	}
	from := 0
	for {
		// Invariant 3/6 (#3668): a record the destination's protocol cannot
		// carry exactly is nacked on its own, so the DLQ policy decides; the
		// default DLQ stops the pipeline with the record unacked.
		// guard: funnel-destination-integer-refusal-nacked tests=^TestDestinationTask_IntegerRefusal_Sync
		if rerr := t.refusal(records[from]); rerr != nil {
			t.markBatchRecords(batch, from, []connector.DestinationAck{{Position: positions[from], Error: rerr}})
			from++
			if from >= len(records) {
				return nil
			}
			continue
		}
		end, oversize := nextChunk(records, from, t.writeLimit, t.maxReceive)
		if !oversize {
			end = t.cutAtRefusal(records, from, end)
		}
		if oversize {
			// Invariant 3: a record that can never be received is nacked, so the
			// DLQ policy decides (the default DLQ stops the pipeline), instead of
			// being sent to fail the whole stream and replay forever.
			t.markBatchRecords(batch, from, []connector.DestinationAck{{
				Position: positions[from],
				Error:    t.errRecordTooLarge(positions[from], recordWireSize(records[from])),
			}})
		} else if err := t.writeChunk(ctx, batch, records[from:end], positions[from:end], from, start); cerrors.Is(err, errReplan) {
			continue // the destination refused a wide integer: re-plan per record
		} else if err != nil {
			return err
		}
		from = end
		if from >= len(records) {
			return nil
		}
	}
}

// writeChunk writes records (a chunk of the batch starting at active index base)
// and drains the acks for exactly those records.
func (t *DestinationTask) writeChunk(
	ctx context.Context,
	batch *Batch,
	records []opencdc.Record,
	positions []opencdc.Position,
	base int,
	start time.Time,
) error {
	err := t.write(ctx, records)
	if err != nil {
		if cerrors.Is(err, errReplan) {
			return err // not a failure: nothing was sent, the chunk is re-planned
		}
		t.metrics.ObserveError()
		return cerrors.Errorf("failed to write %d records to destination: %w", len(positions), err)
	}

	// Invariant 1 (enforcement site): count acked RECORDS, never responses. The
	// protocol allows a response with no acks (the Go SDK never sends one), so
	// bounding this loop by len(positions) responses could leave it with records
	// unacked and return nil, and the worker would then ack them upstream. Keep
	// reading until every record has its ack; a stream that ends first surfaces
	// as an Ack error, and an over-long response is rejected by validateAcks.
	ackCount := 0
	empty := 0
	for ackCount < len(positions) {
		acks, err := t.ackOrStall(ctx, len(positions)-ackCount)
		if err != nil {
			t.metrics.ObserveError()
			return cerrors.Errorf("failed to receive acks for %d records from destination: %w", len(positions), err)
		}
		// Engine policy (the protocol allows empty responses): bound the run of
		// consecutive empty responses. The count resets on any response with acks.
		if len(acks) == 0 {
			if empty++; empty >= maxConsecutiveEmptyAcks {
				t.metrics.ObserveError()
				return t.errEmptyAckFlood(len(positions) - ackCount)
			}
			continue
		}
		empty = 0

		if err := t.validateAcks(acks, positions[ackCount:]); err != nil {
			t.metrics.ObserveError()
			return cerrors.Errorf("failed to validate acks: %w", err)
		}
		t.metrics.Observe(records[ackCount:ackCount+len(acks)], start)
		t.markBatchRecords(batch, base+ackCount, acks)

		ackCount += len(acks)
	}

	return nil
}

func (t *DestinationTask) validateAcks(acks []connector.DestinationAck, positions []opencdc.Position) error {
	if len(acks) > len(positions) {
		return cerrors.Errorf("received %d acks, but expected at most %d", len(acks), len(positions))
	}

	for i, ack := range acks {
		if !bytes.Equal(positions[i], ack.Position) {
			return cerrors.Errorf("received unexpected ack, expected position hash %s but got %s", log.KeyHash(positions[i]), log.KeyHash(ack.Position))
		}
	}

	return nil
}

// markBatchRecords marks every errored ack in acks as nacked in b.
//
// #2729: iterate end->start, same discipline as ProcessorTask.markBatchRecords
// (#2728) and Do's outer range-collapsing loop. b.Nack resolves "from+i"
// against activeRecordIndices(), which is recomputed on every call; a Nack
// call used to be able to change what that mapping considers active (see
// batch.go's Nack/setFlagWithErr for why that propagation was itself removed
// as the root cause), which shifted the indices of every later entry still to
// be processed in this same forward pass. The confirmed failure: nacking an
// early split-run member reshuffled the active set so a LATER ack for an
// unrelated ordinary record (e.g. p1) resolved to the wrong physical record,
// which both let the genuinely-failed record get acked to the source as a
// success and attached its error to the wrong DLQ entry. Marking end->start
// means a mutation at index i only affects indices ABOVE it, all already
// resolved and acted on - never the lower indices still to come. This is now
// Scope of the guarantee, stated precisely: Do calls this once per
// destination.Ack() return, with an INCREASING `from`, so the global order of
// Nack calls is "chunk 0 reversed, then chunk 1 reversed, ...". The reversal
// therefore protects indices within ONE ack chunk. If a future change made
// Nack mutate the active set, a mutation in chunk 0 would still shift every
// index in chunk 1 — closing that would require resolving all physical
// indices up front, before any mutation. Do not read this reversal as a
// blanket guarantee against index shift across the whole batch.
func (t *DestinationTask) markBatchRecords(b *Batch, from int, acks []connector.DestinationAck) {
	for i := len(acks) - 1; i >= 0; i-- {
		if acks[i].Error != nil {
			b.Nack(from+i, acks[i].Error)
		}
	}
}
