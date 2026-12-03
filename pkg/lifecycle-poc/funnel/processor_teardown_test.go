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
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
)

// lockPanicProcessor panics in Process while holding mu, which its own
// Teardown needs: after the recovery (#3478) Teardown can never return (#3479).
type lockPanicProcessor struct{ mu sync.Mutex }

func (p *lockPanicProcessor) Open(context.Context) error { return nil }

func (p *lockPanicProcessor) Process(context.Context, []opencdc.Record) []sdk.ProcessedRecord {
	p.mu.Lock() // never released
	panic("boom while holding the lock")
}

func (p *lockPanicProcessor) Teardown(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return nil
}

// isCode reports whether err is, or wraps, a coded error with the given reason.
func isCode(err error, reason string) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == reason
}

// closeRecordingDestination records that Teardown (the destination's close and
// final flush) ran.
type closeRecordingDestination struct {
	*fakeDestination
	tornDown chan struct{}
}

func (d *closeRecordingDestination) Teardown(context.Context) error {
	close(d.tornDown)
	return nil
}

func TestProcessorTask_Close_HungTeardownReturnsCodedError(t *testing.T) {
	is := is.New(t)
	task := NewProcessorTask("locky", &lockPanicProcessor{}, log.Test(t), NoOpProcessorMetrics{})
	task.teardownTimeout = 100 * time.Millisecond
	// Hold the lock the way a panicking Process would.
	task.processor.(*lockPanicProcessor).mu.Lock()

	start := time.Now()
	err := task.Close(context.Background())

	is.True(err != nil)
	is.True(isCode(err, panicguard.CodeProcessorTeardownTimeout.Reason()))
	is.True(time.Since(start) < 5*time.Second)
}

// The #3479 scenario end to end on arch v2: the processor panics holding a lock
// its Teardown needs. Worker.Stop and Worker.Close must return within the
// bound, every record the source was acked for stays acked (positions were
// handed to the source before the hang), the coded error is returned, and the
// tasks after the processor (destination) and the DLQ are still closed.
// Fails on main (#3479): Close never returns, so the destination and the DLQ are
// never closed.
func TestWorker_ProcessorTeardownHang_StopAndCloseCompleteAndCloseRest(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	recs := randomRecords(3)

	src := newFakeSource("src", nil)
	dest := &closeRecordingDestination{fakeDestination: newFakeDestination("dest"), tornDown: make(chan struct{})}
	dlqDest := &closeRecordingDestination{fakeDestination: newFakeDestination("dlq"), tornDown: make(chan struct{})}
	proc := &lockPanicProcessor{}
	procTask := NewProcessorTask("locky", proc, logger, NoOpProcessorMetrics{})
	procTask.teardownTimeout = 100 * time.Millisecond

	destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
	procNode := &TaskNode{Task: procTask, Next: []*TaskNode{destNode}}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 0, 0), logger, noop.Timer{})
	is.NoErr(err)

	// Window 0 routes the nack to the DLQ, which acks the batch at the source:
	// the panicking batch is preserved in the DLQ, so acking it is safe.
	is.NoErr(w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w)))
	is.Equal(src.ackedPositions(), posOf(recs...))

	type result struct{ stopErr, closeErr error }
	resCh := make(chan result, 1)
	go func() {
		var r result
		r.stopErr = w.Stop(ctx)
		r.closeErr = w.Close(ctx)
		resCh <- r
	}()
	var r result
	select {
	case r = <-resCh:
	case <-time.After(10 * time.Second):
		t.Fatal("Worker.Stop/Close hung on a processor Teardown that cannot return")
	}

	is.NoErr(r.stopErr)
	is.True(r.closeErr != nil)
	is.True(isCode(r.closeErr, panicguard.CodeProcessorTeardownTimeout.Reason()))
	is.Equal(src.ackedPositions(), posOf(recs...)) // positions persisted, none lost
	select {
	case <-dest.tornDown:
	default:
		t.Fatal("destination was not closed after the processor teardown timed out")
	}
	select {
	case <-dlqDest.tornDown:
	default:
		t.Fatal("DLQ was not closed after the processor teardown timed out")
	}
}

// markableLockProcessor records that the engine marked its Teardown abandoned.
type markableLockProcessor struct {
	lockPanicProcessor
	marked chan struct{}
}

func (p *markableLockProcessor) MarkTeardownAbandoned() { close(p.marked) }

// A timed-out Close marks the processor abandoned, so the instance refuses
// restart/update/delete with a coded error rather than running a second plugin
// beside the stuck one.
func TestProcessorTask_Close_TimeoutMarksProcessorAbandoned(t *testing.T) {
	is := is.New(t)
	proc := &markableLockProcessor{marked: make(chan struct{})}
	proc.mu.Lock()
	task := NewProcessorTask("locky", proc, log.Test(t), NoOpProcessorMetrics{})
	task.teardownTimeout = 50 * time.Millisecond

	is.True(isCode(task.Close(context.Background()), panicguard.CodeProcessorTeardownTimeout.Reason()))
	select {
	case <-proc.marked:
	default:
		t.Fatal("processor was not marked abandoned after the Teardown timeout")
	}
}

// Teardown returning just after the bound must not race with Close (-race).
func TestProcessorTask_Close_LateTeardownNoRace(t *testing.T) {
	is := is.New(t)
	proc := &lockPanicProcessor{}
	proc.mu.Lock()
	task := NewProcessorTask("locky", proc, log.Test(t), NoOpProcessorMetrics{})
	task.teardownTimeout = 30 * time.Millisecond

	is.True(task.Close(context.Background()) != nil)
	proc.mu.Unlock() // the abandoned Teardown now returns
	time.Sleep(50 * time.Millisecond)
}
