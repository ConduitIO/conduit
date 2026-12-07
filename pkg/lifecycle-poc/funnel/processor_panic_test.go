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
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
)

// panickingProcessor panics in the phases listed in panicIn and otherwise
// passes records through.
type panickingProcessor struct {
	panicIn map[string]bool
	calls   int
}

func (p *panickingProcessor) Open(context.Context) error {
	if p.panicIn[panicguard.PhaseOpen] {
		panic("open boom")
	}
	return nil
}

func (p *panickingProcessor) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	p.calls++
	if p.panicIn[panicguard.PhaseProcess] {
		panic("process boom")
	}
	return toProcessedRecords(recs)
}

func (p *panickingProcessor) Teardown(context.Context) error {
	if p.panicIn[panicguard.PhaseTeardown] {
		panic("teardown boom")
	}
	return nil
}

func isProcessorPanic(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == panicguard.CodeProcessorPanic.Reason()
}

// Without the recovery a panic in Process escapes Do and ends the process
// (#3474). With it, every record of the call is nacked with the coded error and
// none is acked, and the next Do refuses to call the processor again.
func TestProcessorTask_Do_PanicNacksBatchAndRefusesMore(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	proc := &panickingProcessor{panicIn: map[string]bool{panicguard.PhaseProcess: true}}
	task := NewProcessorTask("proc1", proc, log.Test(t), NoOpProcessorMetrics{})

	batch := randomBatch(3)
	is.NoErr(task.Do(ctx, batch))

	is.Equal(len(batch.recordStatuses), 3)
	for _, st := range batch.recordStatuses {
		is.Equal(st.Flag, RecordFlagNack) // never RecordFlagAck: not processed
		is.True(isProcessorPanic(st.Error))
	}
	is.True(batch.tainted)

	// The processor's state is unknown: it is not called again, the next batch
	// fails fatally and is left unacked so the source replays it.
	next := randomBatch(2)
	err := task.Do(ctx, next)
	is.True(isProcessorPanic(err))
	is.True(cerrors.IsFatalError(err))
	is.Equal(proc.calls, 1)
	for _, st := range next.recordStatuses {
		is.Equal(st.Flag, RecordFlagAck) // untouched default, never reached the worker's ack
	}
}

func TestProcessorTask_Do_NoPanicIsUnchanged(t *testing.T) {
	is := is.New(t)
	proc := &panickingProcessor{}
	task := NewProcessorTask("proc1", proc, log.Test(t), NoOpProcessorMetrics{})

	batch := randomBatch(3)
	is.NoErr(task.Do(context.Background(), batch))
	is.True(!batch.tainted)
	is.NoErr(task.Do(context.Background(), randomBatch(1)))
	is.Equal(proc.calls, 2)
}

func TestProcessorTask_OpenAndClose_PanicBecomesError(t *testing.T) {
	ctx := context.Background()

	t.Run("open", func(t *testing.T) {
		is := is.New(t)
		task := NewProcessorTask("p", &panickingProcessor{panicIn: map[string]bool{panicguard.PhaseOpen: true}}, log.Test(t), NoOpProcessorMetrics{})
		is.True(isProcessorPanic(task.Open(ctx)))
	})
	t.Run("close", func(t *testing.T) {
		is := is.New(t)
		task := NewProcessorTask("p", &panickingProcessor{panicIn: map[string]bool{panicguard.PhaseTeardown: true}}, log.Test(t), NoOpProcessorMetrics{})
		is.True(isProcessorPanic(task.Close(ctx)))
	})
}

// TestWorker_ProcessorPanic_RoutesBatchToDLQAndDegradesWithoutAckingUnprocessed
// runs the panic through a real Worker, DLQ and destination. The batch must
// reach the DLQ (window 0 routes every nack) and be acked at the source only
// because it is preserved there; the destination must receive nothing; and the
// next batch must fail the worker without any ack (invariants 1 and 3).
func TestWorker_ProcessorPanic_RoutesBatchToDLQAndDegradesWithoutAckingUnprocessed(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(4)

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	proc := &panickingProcessor{panicIn: map[string]bool{panicguard.PhaseProcess: true}}
	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: NewProcessorTask("proc1", proc, logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	dlqDest := newFakeDestination("dlq")
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 0, 0), logger, noop.Timer{})
	is.NoErr(err)

	is.NoErr(w.doTask(ctx, procNode, NewBatch(recs[:2]), newRunAckNacker(w)))
	is.Equal(dlqDest.receivedPositions(), posOf(recs[:2]...))
	is.Equal(len(dest.receivedPositions()), 0)
	is.Equal(src.ackedPositions(), posOf(recs[:2]...))

	err = w.doTask(ctx, procNode, NewBatch(recs[2:]), newRunAckNacker(w))
	is.True(isProcessorPanic(err))
	is.Equal(len(dest.receivedPositions()), 0)
	is.Equal(src.ackedPositions(), posOf(recs[:2]...)) // recs[2:] stay unacked and replay
	is.Equal(proc.calls, 1)
}

// With the default DLQ (threshold 0) the nack itself fails the worker, and the
// batch is not acked: the pipeline stops with the panic error, nothing is lost.
func TestWorker_ProcessorPanic_DefaultDLQFailsWithoutAck(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(2)

	src := newFakeSource("src", nil)
	dest := newFakeDestination("dest")
	proc := &panickingProcessor{panicIn: map[string]bool{panicguard.PhaseProcess: true}}
	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: NewProcessorTask("proc1", proc, logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	dlqDest := newFakeDestination("dlq")
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 1, 0), logger, noop.Timer{})
	is.NoErr(err)

	err = w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w))
	is.True(isProcessorPanic(err))
	is.Equal(len(src.ackedPositions()), 0)
	is.Equal(len(dest.receivedPositions()), 0)
	is.Equal(len(dlqDest.receivedPositions()), 0)
}
