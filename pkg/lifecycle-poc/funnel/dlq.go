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

package funnel

import (
	"context"
	"sync"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/lifecycle/enginefatal"
	"github.com/conduitio/conduit/pkg/pipeline"
)

// DLQ is a pipeline's dead-letter queue: ONE per pipeline, shared by every
// source Worker of an N-source pipeline, as classic's one DLQ per pipeline is.
//
// Sharing is what makes two properties hold across sources:
//   - the nack window and its threshold are pipeline-wide (a threshold of K
//     tolerates K nacks, not K*N, #3500), and
//   - writes to the DLQ target go through one connector instance, one at a
//     time. A target that is not safe for several writers (the builtin file
//     destination appends with no cross-instance lock, and its buffered writer
//     splits a large batch over several write calls) would otherwise interleave
//     records, and a record routed to the DLQ is acked at its source, so a torn
//     DLQ write is a lost record (invariants 1 and 3, #3501).
//
// Every Worker calls Open and Close. The connector is opened by the first Open
// and closed by the last Close, so it outlives every worker that can still nack
// into it. Nack and Ack are safe for concurrent use; which source a nacked
// record is acked to stays the calling Worker's business (Worker.Nack).
//
// Operator note: a record nacked after its source was torn down (the shared
// sink's last flush on stop) is written to the DLQ but its source ack is
// rejected, so it replays on restart and can appear in the DLQ twice. DLQ
// entries are at-least-once, never lost.
type DLQ struct {
	task *DestinationTask

	windowSize          int
	windowNackThreshold int

	// window keeps track of the last N acks and nacks. m guards it; it is held
	// only for the window arithmetic, never across a DLQ write, so a source's
	// Ack never waits behind another source's slow DLQ write.
	window *dlqWindow
	m      sync.Mutex

	// writeMu serialises the writes of Nack: the DLQ connector takes one write
	// at a time. It is acquired with the caller's context, so a worker blocked
	// behind a wedged DLQ write still honours its stop deadline.
	writeMu ctxMutex

	// openMu guards refs, the number of Workers that have the DLQ open.
	openMu sync.Mutex
	refs   int
}

func NewDLQ(
	id string,
	destination Destination,
	logger log.CtxLogger,
	metrics ConnectorMetrics,

	windowSize int,
	windowNackThreshold int,
) *DLQ {
	return &DLQ{
		task:                NewDestinationTask(id, destination, logger, metrics),
		windowSize:          windowSize,
		windowNackThreshold: windowNackThreshold,

		window: newDLQWindow(windowSize, windowNackThreshold),
	}
}

// SetMaxReceiveRecordSize applies connectors.max-receive-record-size to the DLQ
// destination, as DestinationTask.SetMaxReceiveRecordSize does for a pipeline
// destination: a standalone DLQ connector rejects an over-limit request, so a
// DLQ record that alone exceeds it fails with a coded error naming the limit
// instead of an uncoded stream failure. Must be called before Open.
func (d *DLQ) SetMaxReceiveRecordSize(n int) {
	d.task.SetMaxReceiveRecordSize(n)
}

// WriteLimit returns the byte budget of one DLQ Write, 0 if unlimited.
func (d *DLQ) WriteLimit() int {
	return d.task.WriteLimit()
}

func (d *DLQ) ID() string {
	return d.task.id
}

// Open opens the DLQ connector for the calling Worker. The connector is opened
// once, by the first caller; a failed Open leaves the DLQ unopened for the next.
func (d *DLQ) Open(ctx context.Context) error {
	d.openMu.Lock()
	defer d.openMu.Unlock()
	if d.refs == 0 {
		if err := d.task.Open(ctx); err != nil {
			return err
		}
	}
	d.refs++
	return nil
}

// Close releases the calling Worker's hold on the DLQ connector and closes it
// when the last holder lets go. Closing it earlier would tear down a connector
// a still-running source can nack into: the record could then neither reach
// the DLQ nor be acked (it replays), and the pipeline would fail for no reason.
func (d *DLQ) Close(ctx context.Context) error {
	d.openMu.Lock()
	defer d.openMu.Unlock()
	// A Close with no holder (a worker closed without a successful Open, on a
	// rollback) still reaches the connector, as it always did: Teardown of a
	// connector that was never opened is a no-op.
	if d.refs > 0 {
		d.refs--
	}
	// Invariants 1 and 3: a sibling that still runs can nack into the DLQ.
	// guard: funnel-dlq-closed-by-last-worker tests=^TestDLQ_OpenedOnceClosedByLastWorker$
	if d.refs > 0 {
		return nil
	}
	return d.task.Close(ctx)
}

func (d *DLQ) Ack(_ context.Context, batch *Batch) {
	if len(batch.records) == 0 {
		return
	}

	d.m.Lock()
	defer d.m.Unlock()

	d.window.Ack(len(batch.records))
}

func (d *DLQ) Nack(ctx context.Context, batch *Batch, taskID string) (int, error) {
	if len(batch.records) == 0 {
		return 0, nil
	}

	d.m.Lock()
	nacked := d.window.Nack(len(batch.records))
	d.m.Unlock()

	if nacked > 0 {
		b := batch
		if nacked < len(batch.records) {
			b = batch.sub(0, nacked)
		}

		// The window successfully accepted nacks (at least some of them), send
		// them to the DLQ.
		//
		// Invariants 1 and 3: one writer at a time on the DLQ target.
		locked := false
		// guard: funnel-dlq-writes-serialised tests=^TestDLQ_ConcurrentNacksNeverOverlapWrites$
		if d.writeMu.LockCtx(ctx) == nil {
			locked = true
		}
		if !locked {
			// Nothing was written and nothing is acked: the records replay.
			return 0, cerrors.FatalError(cerrors.Errorf("failed to write %d records to the DLQ: %w", nacked, ctx.Err()))
		}
		successCount, err := func() (int, error) {
			defer d.writeMu.Unlock() // also on a panic recovered further up
			return d.sendToDLQ(ctx, b, taskID)
		}()
		if err != nil {
			// The DLQ write failed, we need to stop the pipeline, as recovering
			// could lead to an endless loop of restarts.
			return successCount, cerrors.FatalError(err)
		}
	}
	if nacked < len(batch.records) {
		// Not all records were nacked, we need to return an error.
		if d.windowNackThreshold > 0 {
			// If the threshold is greater than 0 the DLQ is enabled and we
			// need to respect the threshold by stopping the pipeline with a
			// fatal error.
			return nacked, cerrors.FatalError(
				cerrors.Errorf(
					"DLQ nack threshold exceeded (%d/%d), original error: %w",
					d.windowNackThreshold, d.windowSize, batch.recordStatuses[nacked].Error,
				),
			)
		}
		// DLQ is disabled, we don't need to wrap the error message, but an
		// engine-owned code on the closed list is fatal (#2997): returning it
		// plain would send the worker around the recovery loop, re-reading the
		// same record. Any refused record of the batch counts, not only the
		// first: a processor panic nacks every record of its call. The records
		// stay unacked and replay (invariants 1 and 3).
		// guard: dlq-engine-fatal-code-degrades tests=^TestWorker_DefaultDLQ_EngineFatalCodes$
		if fatalErr := engineFatalRefusal(batch.recordStatuses[nacked:]); fatalErr != nil {
			return nacked, fatalErr
		}
		// A nil reason carries no engine code, so it is not fatal: it is wrapped
		// into pipeline.nack_without_reason and recovered like any other nack
		// (#2997, invariants 1 and 3). The fatal check runs first, on the raw
		// reason, so #3486's closed list still wins when a code is present.
		return nacked, pipeline.NewNackedError(batch.recordStatuses[nacked].Error)
	}

	return nacked, nil
}

// engineFatalRefusal returns the first listed-code error among the refused
// records as a fatal error, and nil when none carries a code on the closed list.
func engineFatalRefusal(refused []RecordStatus) error {
	for _, st := range refused {
		if enginefatal.IsFatalCode(st.Error) {
			return enginefatal.Classify(st.Error)
		}
	}
	return nil
}

func (d *DLQ) sendToDLQ(ctx context.Context, batch *Batch, taskID string) (int, error) {
	// Create a new batch with the DLQ records and write it to the destination.
	dlqRecords := make([]opencdc.Record, len(batch.records))
	for i, req := range batch.records {
		dlqRecords[i] = d.dlqRecord(req, batch.recordStatuses[i], taskID)
	}
	dlqBatch := NewBatch(dlqRecords)

	err := d.task.Do(ctx, dlqBatch)
	if err != nil {
		return 0, cerrors.Errorf("failed to write %d records to the DLQ: %w", len(dlqRecords), err)
	}

	ackCount := 0
	for ackCount < len(dlqRecords) && dlqBatch.recordStatuses[ackCount].Flag == RecordFlagAck {
		ackCount++
	}
	if ackCount < len(dlqRecords) {
		// Not all records were acked, we need to return an error.
		return ackCount, cerrors.Errorf("failed to write record %d to the DLQ: %w", ackCount, dlqBatch.recordStatuses[ackCount].Error)
	}

	return ackCount, nil
}

func (d *DLQ) dlqRecord(r opencdc.Record, status RecordStatus, taskID string) opencdc.Record {
	out := opencdc.Record{
		Position:  r.Position,
		Operation: opencdc.OperationCreate,
		Metadata:  opencdc.Metadata{},
		Key:       nil,
		Payload: opencdc.Change{
			Before: nil,
			After:  opencdc.StructuredData(r.Map()), // failed record is stored here
		},
	}

	connID, _ := r.Metadata.GetConduitSourceConnectorID()

	out.Metadata.SetCreatedAt(time.Now())
	out.Metadata.SetConduitSourceConnectorID(connID)
	out.Metadata.SetConduitDLQNackError(status.Error.Error())
	out.Metadata.SetConduitDLQNackNodeID(taskID) // TODO rename to DLQNackTaskID
	return out
}

// dlqWindow is responsible for tracking the last N nacks/acks and enforce a
// threshold of nacks that should not be exceeded.
type dlqWindow struct {
	// window acts as a ring buffer for storing acks/nacks (true = nack).
	// When initialized it contains only acks.
	window []bool
	// cursor is the index pointing to the last message in the window.
	cursor int
	// nackThreshold represents the number of tolerated nacks, if the threshold
	// is exceeded the window is frozen and returns an error for all further
	// nacks.
	nackThreshold int

	ackCount  int
	nackCount int
}

func newDLQWindow(size, threshold int) *dlqWindow {
	if size > 0 && threshold == 0 {
		// optimization - if threshold is 0 the window size does not matter,
		// setting it to 1 ensures we don't use more memory than needed
		size = 1
	}
	return &dlqWindow{
		window:        make([]bool, size),
		cursor:        0,
		nackThreshold: threshold,

		ackCount:  size,
		nackCount: 0,
	}
}

// Ack stores an ack in the window.
func (w *dlqWindow) Ack(count int) {
	if w.nackCount == 0 {
		return // Shortcut for the common case where no nacks are present
	}
	_ = w.store(count, false)
}

// Nack stores a nack in the window and returns true (ok). If the nack threshold
// gets exceeded the window will be frozen and will return false for all further
// calls to Nack.
func (w *dlqWindow) Nack(count int) int {
	return w.store(count, true)
}

func (w *dlqWindow) store(count int, nacked bool) int {
	if len(w.window) == 0 {
		return count // window disabled
	}
	if w.nackThreshold < w.nackCount {
		return 0 // threshold already reached
	}

	for i := range count {
		// move cursor before updating the window
		w.cursor = (w.cursor + 1) % len(w.window)
		if w.window[w.cursor] == nacked {
			continue // the old message has the same status, nothing changes
		}

		w.window[w.cursor] = nacked
		switch nacked {
		case false:
			w.nackCount--
			w.ackCount++
		case true:
			w.nackCount++
			w.ackCount--
			if w.nackThreshold < w.nackCount {
				return i
			}
		}
	}

	return count
}
