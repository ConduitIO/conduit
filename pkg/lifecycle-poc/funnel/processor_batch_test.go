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
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle/recoverytrack"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
	procmock "github.com/conduitio/conduit/pkg/processor/mock"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// batchTestProcessor is an sdk processor with the batch surface, run through the
// real processor.RunnableProcessor so these tests cover the engine's dispatch
// and the task's handling of what it returns, as one.
type batchTestProcessor struct {
	sdk.UnimplementedProcessor
	batch func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error)
	calls atomic.Int32
}

func (p *batchTestProcessor) Specification() (sdk.Specification, error) {
	return sdk.Specification{Name: "batch-test"}, nil
}
func (p *batchTestProcessor) Configure(context.Context, config.Config) error { return nil }
func (p *batchTestProcessor) Process(ctx context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	out, err := p.ProcessBatch(ctx, recs)
	if err != nil {
		return []sdk.ProcessedRecord{sdk.ErrorRecord{Error: err}}
	}
	return out
}

func (p *batchTestProcessor) ProcessBatch(ctx context.Context, recs []opencdc.Record) ([]sdk.ProcessedRecord, error) {
	p.calls.Add(1)
	return p.batch(ctx, recs)
}

// runnable builds a real RunnableProcessor around proc.
func runnable(t *testing.T, proc sdk.Processor) *processor.RunnableProcessor {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	reg := procmock.NewPluginService(gomock.NewController(t))
	reg.EXPECT().NewProcessor(gomock.Any(), "batch-test", gomock.Any(), gomock.Any()).AnyTimes().Return(proc, nil)
	svc := processor.NewService(log.Nop(), &inmemory.DB{}, reg)
	inst, err := svc.Create(ctx, "proc1", "batch-test", processor.Parent{}, processor.Config{}, processor.ProvisionTypeAPI, "")
	is.NoErr(err)
	rp, err := svc.MakeRunnableProcessor(ctx, inst)
	is.NoErr(err)
	return rp
}

func hasCode(err error, code conduiterr.Code) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == code.Reason()
}

// An index-mapped result of the right length goes through the task untouched:
// the records come out in input order with their own outcomes, and an error
// record at one index nacks that record alone.
func TestProcessorTask_Do_BatchResultKeepsOrderAndPerRecordErrors(t *testing.T) {
	is := is.New(t)
	proc := &batchTestProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		out := make([]sdk.ProcessedRecord, len(in))
		for i, r := range in {
			r.Metadata["seen"] = strconv.Itoa(i)
			out[i] = sdk.SingleRecord(r)
		}
		out[1] = sdk.ErrorRecord{Error: cerrors.New("bad record")}
		out[3] = sdk.FilterRecord{}
		return out, nil
	}}
	task := NewProcessorTask("proc1", runnable(t, proc), log.Test(t), NoOpProcessorMetrics{})

	batch := randomBatch(5)
	is.NoErr(task.Do(context.Background(), batch))

	is.Equal(proc.calls.Load(), int32(1)) // the whole batch in one call
	is.Equal(len(batch.recordStatuses), 5)
	for i, st := range batch.recordStatuses {
		switch i {
		case 1:
			is.Equal(st.Flag, RecordFlagNack)
			is.Equal(st.Error.Error(), "bad record")
		case 3:
			is.Equal(st.Flag, RecordFlagFilter)
		default:
			is.Equal(st.Flag, RecordFlagAck)
			is.Equal(batch.records[i].Metadata["seen"], strconv.Itoa(i))
		}
	}
}

// Invariant 1/3: a batch processor that fails as a whole says nothing about its
// records. None is nacked toward the DLQ and none is acked: Do returns the error,
// so the source replays the batch, and the processor is not marked unusable.
func TestProcessorTask_Do_BatchFailureReplaysBatch(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	failing := atomic.Bool{}
	failing.Store(true)
	proc := &batchTestProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		if failing.Load() {
			return nil, cerrors.New("embedding service unavailable")
		}
		return toProcessedRecords(in), nil
	}}
	task := NewProcessorTask("proc1", runnable(t, proc), log.Test(t), NoOpProcessorMetrics{})

	batch := randomBatch(4)
	err := task.Do(ctx, batch)

	is.True(hasCode(err, panicguard.CodeProcessorBatchFailed))
	is.True(!cerrors.IsFatalError(err)) // the processor's failure may be transient: recoverable
	is.True(!batch.tainted)
	for _, st := range batch.recordStatuses {
		is.Equal(st.Flag, RecordFlagAck) // untouched default: never nacked, and never reaches an ack
		is.NoErr(st.Error)
	}

	// The processor is still usable: the replay of the batch is served.
	failing.Store(false)
	replay := randomBatch(4)
	is.NoErr(task.Do(ctx, replay))
	is.Equal(proc.calls.Load(), int32(2))
}

// Invariant 1/3: a result of the wrong length is not used. Every record of the
// call is nacked with the coded error, and the task refuses to call the
// processor again, as for a panic.
func TestProcessorTask_Do_BatchContractViolationNacksBatchAndRefusesMore(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	proc := &batchTestProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return toProcessedRecords(in)[:len(in)-1], nil
	}}
	task := NewProcessorTask("proc1", runnable(t, proc), log.Test(t), NoOpProcessorMetrics{})

	batch := randomBatch(4)
	is.NoErr(task.Do(ctx, batch))

	is.Equal(len(batch.recordStatuses), 4)
	for _, st := range batch.recordStatuses {
		is.Equal(st.Flag, RecordFlagNack) // none acked, none dropped, none retried through
		is.True(hasCode(st.Error, panicguard.CodeProcessorBatchContract))
	}

	next := randomBatch(2)
	err := task.Do(ctx, next)
	is.True(hasCode(err, panicguard.CodeProcessorBatchContract))
	is.True(cerrors.IsFatalError(err))
	is.Equal(proc.calls.Load(), int32(1))
}

// The crash this guard exists for: before it, a processor that returned more
// entries than records made ProcessorTask.Do index past the batch and take the
// process down. Through RunnableProcessor it is a coded nack instead.
func TestProcessorTask_Do_LongResultDoesNotCrash(t *testing.T) {
	is := is.New(t)
	proc := &plainTestProcessor{process: func(_ context.Context, in []opencdc.Record) []sdk.ProcessedRecord {
		return append(toProcessedRecords(in), sdk.SingleRecord(in[0]), sdk.SingleRecord(in[0]))
	}}
	task := NewProcessorTask("proc1", runnable(t, proc), log.Test(t), NoOpProcessorMetrics{})

	batch := randomBatch(3)
	is.NoErr(task.Do(context.Background(), batch))

	is.Equal(len(batch.recordStatuses), 3)
	for _, st := range batch.recordStatuses {
		is.Equal(st.Flag, RecordFlagNack)
		is.True(hasCode(st.Error, panicguard.CodeProcessorBatchContract))
	}
}

type plainTestProcessor struct {
	sdk.UnimplementedProcessor
	process func(context.Context, []opencdc.Record) []sdk.ProcessedRecord
}

func (p *plainTestProcessor) Specification() (sdk.Specification, error) {
	return sdk.Specification{Name: "batch-test"}, nil
}

func (p *plainTestProcessor) Process(ctx context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	return p.process(ctx, recs)
}

// Through a real Worker with the default DLQ (window 1, threshold 0): a batch
// whose processor failed as a whole reaches neither the destination, the DLQ nor
// an ack, and the worker's error is the processor's, so the pipeline recovers
// and the source replays.
func TestWorker_BatchFailure_NothingDeliveredAckedOrDLQd(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(4)

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	proc := &batchTestProcessor{batch: func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return nil, cerrors.New("embedding service unavailable")
	}}
	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: NewProcessorTask("proc1", runnable(t, proc), logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	dlqDest := newFakeDestination("dlq")
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 1, 0), logger, noop.Timer{})
	is.NoErr(err)

	err = w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w))

	is.True(hasCode(err, panicguard.CodeProcessorBatchFailed))
	is.Equal(len(src.ackedPositions()), 0)
	is.Equal(len(dest.receivedPositions()), 0)
	is.Equal(len(dlqDest.receivedPositions()), 0)
}

// The same with a DLQ that would take every nack (window 0 routes all): the
// records still do not reach it, because they were never nacked.
func TestWorker_BatchFailure_NotRoutedToAcceptingDLQ(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(3)

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	proc := &batchTestProcessor{batch: func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return nil, cerrors.New("embedding service unavailable")
	}}
	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: NewProcessorTask("proc1", runnable(t, proc), logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	dlqDest := newFakeDestination("dlq")
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 0, 0), logger, noop.Timer{})
	is.NoErr(err)

	err = w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w))

	is.True(hasCode(err, panicguard.CodeProcessorBatchFailed))
	is.Equal(len(src.ackedPositions()), 0)
	is.Equal(len(dest.receivedPositions()), 0)
	is.Equal(len(dlqDest.receivedPositions()), 0)
}

// A batch result of the wrong length through a real Worker and the default DLQ:
// the engine-fatal list stops the pipeline at once with the coded error, and no
// record is acked or delivered.
func TestWorker_BatchContractViolation_DefaultDLQDegradesWithoutAck(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(3)

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	proc := &batchTestProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return toProcessedRecords(in)[:1], nil
	}}
	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: NewProcessorTask("proc1", runnable(t, proc), logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	dlqDest := newFakeDestination("dlq")
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 1, 0), logger, noop.Timer{})
	is.NoErr(err)

	err = w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w))

	is.True(hasCode(err, panicguard.CodeProcessorBatchContract))
	is.True(cerrors.IsFatalError(err))
	is.Equal(len(src.ackedPositions()), 0)
	is.Equal(len(dest.receivedPositions()), 0)
	is.Equal(len(dlqDest.receivedPositions()), 0)
}

// A batch that fails as a whole and is replayed without any record acked in
// between is a no-progress recovery for its source, so
// pipelines.error-recovery.max-same-record-retries can bound it (#2997). Without
// the origin on the error it is an "other" recovery, which the tracker never
// counts, and a batch that fails on every attempt would loop for ever.
func TestRecoveryBound_V2_BatchFailureCountsAsNoProgress(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(3)

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	proc := &batchTestProcessor{batch: func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return nil, cerrors.New("embedding service unavailable")
	}}
	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: NewProcessorTask("proc1", runnable(t, proc), logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	w, err := NewWorker(srcNode, NewDLQ("dlq", newFakeDestination("dlq"), logger, NoOpConnectorMetrics{}, 1, 0), logger, noop.Timer{})
	is.NoErr(err)
	tracker := recoverytrack.New()
	w.Progress = tracker.Source("src-1")

	err = w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w))

	is.True(hasCode(err, panicguard.CodeProcessorBatchFailed)) // the processor's own error stays visible
	var nacked *pipeline.NackedError
	is.True(cerrors.As(err, &nacked))
	is.Equal(nacked.SourceID, "src-1")
	is.Equal(nacked.Position, recs[0].Position) // the first record of the replayed batch

	rec := tracker.RecordRecovery(err)
	is.Equal(rec.Cause, pipeline.RecoveryCauseNackNoProgress)
	is.Equal(rec.Count, 1)
	is.NoErr(tracker.Exhausted(1)) // one restart is allowed
	rec = tracker.RecordRecovery(err)
	is.Equal(rec.Count, 2)
	is.True(tracker.Exhausted(1) != nil) // the next no-progress recovery degrades, with nothing acked
	is.Equal(len(src.ackedPositions()), 0)
}

// A deterministic whole-batch failure ends in a fatal, coded error after
// recoverytrack.BatchReplayLimit replays, with the bound off, and nothing is
// acked, delivered or sent to the DLQ at any point (invariants 1 and 3). Each
// attempt is a fresh worker over the same batch, as a recovery restart is.
func TestWorker_BatchFailure_FatalAfterBoundedReplays(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(3)
	tracker := recoverytrack.New()

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	dlqDest := newFakeDestination("dlq")
	proc := &batchTestProcessor{batch: func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return nil, cerrors.New("embedding service unavailable")
	}}
	attempt := func() error {
		destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
		procNode := &TaskNode{Task: NewProcessorTask("proc1", runnable(t, proc), logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
		srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
		w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 1, 0), logger, noop.Timer{})
		is.NoErr(err)
		w.Progress = tracker.Source("src-1")
		runErr := w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w))
		tracker.RecordRecovery(runErr)
		return tracker.Exhausted(recoverytrack.Off)
	}

	for i := 1; i <= recoverytrack.BatchReplayLimit; i++ {
		is.NoErr(attempt()) // replay i is allowed
	}
	err := attempt()
	is.True(err != nil)
	is.True(cerrors.IsFatalError(err))
	is.True(hasCode(err, panicguard.CodeProcessorBatchReplayExhausted))
	is.Equal(proc.calls.Load(), int32(recoverytrack.BatchReplayLimit+1))
	is.Equal(len(src.ackedPositions()), 0) // nothing acked
	is.Equal(len(dest.receivedPositions()), 0)
	is.Equal(len(dlqDest.receivedPositions()), 0) // nothing dropped to the DLQ either
}

// With processor SDK v0.10.2 the schema-decode middleware answers an
// undecodable record in its own slot of ProcessBatch. Through the real
// middleware, RunnableProcessor, ProcessorTask, Worker and a DLQ that takes
// nacks, the poison record is written to the DLQ, the three good records reach
// the destination, and all four are acked at the source: nothing is dropped, and
// the batch is not replayed (before v0.10.2 the whole batch failed).
func TestWorker_PoisonRecordGoesToDLQThroughDecodeMiddleware(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(4)
	recs[2].Metadata = opencdc.Metadata{
		opencdc.MetadataPayloadSchemaSubject: "poison-no-such-subject",
		opencdc.MetadataPayloadSchemaVersion: "1",
	}

	inner := &batchTestProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return toProcessedRecords(in), nil
	}}
	wrapped := sdk.ProcessorWithMiddleware(inner, sdk.DefaultProcessorMiddleware()...)
	rp := runnable(t, wrapped)
	is.NoErr(rp.Open(ctx)) // configures the middleware

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	dlqDest := newFakeDestination("dlq")
	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: NewProcessorTask("proc1", rp, logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 10, 5), logger, noop.Timer{})
	is.NoErr(err)

	is.NoErr(w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w)))

	is.Equal(proc1Calls(inner), int32(1)) // one batch call, not a replay
	is.Equal(dlqDest.receivedPositions(), posOf(recs[2]))
	is.Equal(dest.receivedPositions(), posOf(recs[0], recs[1], recs[3]))
	is.Equal(len(src.ackedPositions()), 4) // every record is accounted for at the source
}

func proc1Calls(p *batchTestProcessor) int32 { return p.calls.Load() }
