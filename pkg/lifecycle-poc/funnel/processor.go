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

//go:generate mockgen -typed -destination=processor_mock_test.go -package=funnel . Processor

package funnel

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
)

type ProcessorTask struct {
	// teardownTimeout bounds Close; zero means panicguard.DefaultTeardownTimeout.
	teardownTimeout time.Duration

	id        string
	processor Processor
	logger    log.CtxLogger

	metrics ProcessorMetrics

	// unusable holds the code of the failure that made the processor unusable:
	// a panic in Process (#3474) or a standalone guest that timed out (#2998).
	// Its state is unknown from then on, so Do refuses to call it again. The task
	// is built per pipeline run, so a restart gets a fresh processor and no code.
	unusable atomic.Pointer[conduiterr.Code]
}

type Processor interface {
	// Open configures and opens a processor plugin
	Open(ctx context.Context) error
	Process(context.Context, []opencdc.Record) []sdk.ProcessedRecord
	// Teardown tears down a processor plugin.
	// In case of standalone plugins, that means stopping the WASM module.
	Teardown(context.Context) error
}

func NewProcessorTask(
	id string,
	processor Processor,
	logger log.CtxLogger,
	metrics ProcessorMetrics,
) *ProcessorTask {
	logger = logger.WithComponent("task:processor")
	logger.Logger = logger.With().Str(log.ProcessorIDField, id).Logger()
	return &ProcessorTask{
		id:        id,
		processor: processor,
		logger:    logger,
		metrics:   metrics,
	}
}

func (t *ProcessorTask) ID() string {
	return t.id
}

func (t *ProcessorTask) Open(ctx context.Context) error {
	t.logger.Debug(ctx).Msg("opening processor")
	var err error
	if pErr := panicguard.Call(ctx, t.logger, t.id, panicguard.PhaseOpen, func() {
		err = t.processor.Open(ctx)
	}); pErr != nil {
		err = pErr
	}
	if err != nil {
		return cerrors.Errorf("failed to open processor: %w", err)
	}
	t.logger.Debug(ctx).Msg("processor open")
	return nil
}

func (t *ProcessorTask) Close(ctx context.Context) error {
	t.logger.Debug(ctx).Msg("tearing down processor")
	// Invariant 7: bounded, so a Teardown that can never return (a processor that
	// panicked holding a lock Teardown needs, #3479) does not stop Worker.Close
	// from closing the tasks after this one (the destination flush) and the DLQ.
	// guard: funnel-processor-teardown-bounded tests=^TestProcessorTask_Close_
	if err := panicguard.CallBounded(ctx, t.logger, t.id, panicguard.PhaseTeardown, t.teardownTimeout, func() error {
		return t.processor.Teardown(ctx)
	}); err != nil {
		if panicguard.IsTeardownTimeout(err) {
			// The instance stays marked running until the stuck Teardown
			// returns: start/update/delete fail with a coded error.
			// guard: funnel-teardown-abandoned-marked tests=^TestProcessorTask_Close_TimeoutMarksProcessorAbandoned$
			panicguard.MarkTeardownAbandoned(t.processor)
		}
		return err
	}
	return nil
}

// Do processes a batch of records using the processor plugin. It returns
// an error if the processor fails to process the records, or if the
// processor returns an invalid number of records.
//
// If the batch contains filtered records, the processor will only process
// the active records.
// For instance:
//   - Consider a batch with 5 records, 2 of which are filtered. A represents
//     the active records, and F represents the filtered records:
//     [A, A, F, A, F]
//   - The processor will only process the active records, so it will receive
//     [A, A, A].
//   - The processor will return the processed records, which will be
//     [X, X, X], where X represents the processed records. The records are
//     either processed, filtered or errored.
//   - When marking the records in the batch as processed, filtered or
//     errored, the ProcessorTask takes into account the indices of the filtered
//     records, so it marks the correct records in the batch. In the example that
//     we used, the processor will mark the batch as [X, X, F, X, F], leaving the
//     filtered records as is.
func (t *ProcessorTask) Do(ctx context.Context, b *Batch) error {
	// Invariant 1/3: once the processor has panicked its state is unknown, so
	// nothing more is handed to it. Returning an error leaves this batch unacked
	// and unnacked: the source replays it on restart, so no record is lost and
	// none is acked unprocessed. Fatal, so the pipeline degrades instead of
	// recovering in a loop (#2997).
	// guard: funnel-processor-panicked-refuses-more-records tests=^TestProcessorTask_Do_Panic
	if code := t.unusable.Load(); code != nil {
		what, doc := "panicked", "processor-panic.md"
		if *code == panicguard.CodeProcessorTimeout {
			what, doc = "timed out", "processor-timeout.md"
		}
		ce := conduiterr.New(*code, fmt.Sprintf(
			"processor %q %s on an earlier batch and its state is unknown; "+
				"refusing to process %d more record(s)", t.id, what, len(b.ActiveRecords())))
		ce.Suggestion = "restart the pipeline to get a fresh processor. No record in this batch was " +
			"acked, so it is redelivered. See docs/operations/" + doc
		return cerrors.FatalError(ce)
	}

	start := time.Now()
	recsIn := b.ActiveRecords()
	var recsOut []sdk.ProcessedRecord
	panicErr := panicguard.Call(ctx, t.logger, t.id, panicguard.PhaseProcess, func() {
		recsOut = t.processor.Process(ctx, recsIn)
	})
	// A processor that gave up on the call (a standalone guest that hit its
	// process timeout, #2998) says so in error records and is as unusable as one
	// that panicked: handle it by the same branch below.
	// guard: funnel-processor-unusable-result-degrades tests=^TestProcessorTask_Do_Timeout
	if panicErr == nil {
		panicErr = panicguard.UnusableResult(recsOut)
	}
	// Invariant 1/3: the processor did not process these records, so nack every
	// one of them with the coded error and let the DLQ policy decide; never ack
	// them and never drop them. A batch call cannot say which record panicked,
	// so the whole call is nacked. The next Do call degrades the pipeline.
	// guard: funnel-processor-panic-nacks-batch tests=^TestProcessorTask_Do_Panic
	if panicErr != nil {
		t.markUnusable(panicErr)
		recsOut = make([]sdk.ProcessedRecord, 0, len(recsIn))
		for range recsIn {
			recsOut = append(recsOut, sdk.ErrorRecord{Error: panicErr})
		}
	}

	// Invariant 1/3: a batch processor that failed as a whole (ProcessBatch
	// returned an error) says nothing about any record in the batch, so none is
	// nacked toward the DLQ for it and none is acked. Returning the error leaves
	// the batch neither acked nor nacked: the source replays it under the
	// pipeline's error recovery, which replays it at most 3 times by default
	// (recoverytrack.BatchReplayLimit, also when
	// pipelines.error-recovery.max-same-record-retries is off; a setting of 1 or
	// more replaces it) and then degrades with processor.batch_replay_exhausted.
	// The error is not fatal: the processor's own failure may be transient.
	// guard: funnel-batch-failure-replays-batch tests=^TestProcessorTask_Do_BatchFailure
	if bf := panicguard.BatchFailure(recsOut); bf != nil {
		return bf
	}

	if len(recsOut) == 0 {
		return cerrors.Errorf("processor didn't return any records")
	}
	t.metrics.Observe(len(recsOut), start)

	if len(recsIn) > len(recsOut) {
		// Processor skipped some records, append empty records, so that we can
		// mark them to be retried.
		recsOut = append(recsOut, make([]sdk.ProcessedRecord, len(recsIn)-len(recsOut))...)
	}

	// Mark records in the batch as processed, filtered or errored.
	// We do this a bit smarter, by collecting ranges of records that are
	// processed, filtered or errored, and then marking them in one go.
	// We need to account for the fact that the batch might have filtered
	// records, so we mark them from the end towards the start. This way we
	// don't have to worry about filtered records messing with the indices of
	// active records.

	to := len(recsOut)
	for i := len(recsOut) - 1; i >= 0; i-- {
		if i == 0 ||
			!t.isSameType(recsOut[i-1], recsOut[i]) {
			// We have a range of records that are the same type.
			// Mark them in one go.
			t.markBatchRecords(b, i, recsOut[i:to])
			to = i
		}
	}

	return nil
}

// markBatchRecords marks a range of records in a batch as processed, filtered or
// errored, based on the type of records returned by the processor. The worker
// can then use this information to continue processing the batch.
func (t *ProcessorTask) markBatchRecords(b *Batch, from int, records []sdk.ProcessedRecord) {
	if len(records) == 0 {
		return // This can happen if the first record is not a SingleRecord.
	}
	switch records[0].(type) {
	case sdk.SingleRecord:
		recs := make([]opencdc.Record, len(records))
		for i, rec := range records {
			recs[i] = opencdc.Record(rec.(sdk.SingleRecord))
		}
		b.SetRecords(from, recs)
	case sdk.FilterRecord:
		b.Filter(from, from+len(records))
	case sdk.ErrorRecord:
		errs := make([]error, len(records))
		for i, rec := range records {
			errs[i] = rec.(sdk.ErrorRecord).Error
		}
		b.Nack(from, errs...)
	case sdk.MultiRecord:
		// #2728: iterate end->start, exactly like Do's outer loop does across
		// type-boundaries (see the comment there). b.Filter and b.SplitRecord
		// both resolve their index against activeRecordIndices(), which is
		// recomputed on every call; Filter shrinks the active set (and
		// SplitRecord can grow it, if called on a batch that already has
		// filtered records ahead of it). Marking forward meant a Filter or
		// SplitRecord call at a lower index invalidated the "from+i" indices
		// of every later entry still to be processed in this same loop -
		// either indexing past the end of activeRecordIndices() (a panic
		// that takes down the whole process, e.g.
		// [MultiRecord{}, MultiRecord{a,b}]) or silently landing on the wrong
		// physical record (e.g. [MultiRecord{a,b}, MultiRecord{}], where the
		// filter meant for the second output record landed on a split piece
		// of the first instead - see TestProcessorTask_Do_MultiRecord_*
		// regression tests). Processing the highest index first means a
		// mutation only ever affects indices ABOVE it, all of which this
		// loop has already resolved and acted on - never the lower indices
		// still to come.
		for i := len(records) - 1; i >= 0; i-- {
			multiRec := records[i].(sdk.MultiRecord)

			switch len(multiRec) {
			case 0:
				// MultiRecord with no records, we mark it to be filtered.
				b.Filter(from + i)
			case 1:
				// MultiRecord with a single record, we don't split it.
				b.SetRecords(from+i, multiRec)
			default:
				// MultiRecord with multiple records, we split it.
				b.SplitRecord(from+i, multiRec)
			}
		}
	case nil:
		// Empty records are not processed, we mark them to be retried.
		// This can happen if the processor returns fewer records than it
		// received.
		b.Retry(from, from+len(records))
	}
}

// isSameType checks if two records are of the same type. This is used to
// determine if we can mark a range of records in the batch as processed,
// filtered or errored.
func (t *ProcessorTask) isSameType(a, b sdk.ProcessedRecord) bool {
	switch a.(type) {
	case sdk.SingleRecord:
		_, ok := b.(sdk.SingleRecord)
		return ok
	case sdk.FilterRecord:
		_, ok := b.(sdk.FilterRecord)
		return ok
	case sdk.ErrorRecord:
		_, ok := b.(sdk.ErrorRecord)
		return ok
	case sdk.MultiRecord:
		_, ok := b.(sdk.MultiRecord)
		return ok
	case nil:
		return b == nil
	default:
		return false
	}
}

// markUnusable records that the processor must not be called again. Fail
// closed: an error without a code is still a reason to stop, so it is recorded
// as a panic rather than skipped.
func (t *ProcessorTask) markUnusable(err error) {
	code := panicguard.CodeProcessorPanic
	if ce, ok := conduiterr.Get(err); ok {
		code = ce.Code
	}
	t.unusable.Store(&code)
}
