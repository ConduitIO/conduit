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
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// withholdingDestination is a destination that, like a buffering non-SDK
// connector, acknowledges only when told to or once it has received threshold
// records. Its Ack blocks, as a real destination's does.
type withholdingDestination struct {
	mu        sync.Mutex
	written   []opencdc.Record
	ackable   int // records released for acking
	acked     int
	threshold int // 0: never release on its own
	ackErr    error
	wrongPos  bool
	wake      chan struct{}
}

func newWithholdingDestination(threshold int) *withholdingDestination {
	return &withholdingDestination{threshold: threshold, wake: make(chan struct{}, 1)}
}

func (d *withholdingDestination) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *withholdingDestination) ID() string                 { return "test" }
func (d *withholdingDestination) Open(context.Context) error { return nil }
func (d *withholdingDestination) Teardown(context.Context) error {
	return nil
}
func (d *withholdingDestination) Errors() <-chan error { return nil }

func (d *withholdingDestination) Write(_ context.Context, recs []opencdc.Record) error {
	d.mu.Lock()
	d.written = append(d.written, recs...)
	if d.threshold > 0 {
		d.ackable = len(d.written) / d.threshold * d.threshold // whole groups only
	}
	d.mu.Unlock()
	d.signal()
	return nil
}

func (d *withholdingDestination) Ack(ctx context.Context) ([]connector.DestinationAck, error) {
	for {
		d.mu.Lock()
		if d.ackErr != nil {
			err := d.ackErr
			d.mu.Unlock()
			return nil, err
		}
		if n := d.ackable - d.acked; n > 0 {
			acks := make([]connector.DestinationAck, n)
			for i := range acks {
				pos := d.written[d.acked+i].Position
				if d.wrongPos {
					pos = opencdc.Position("not-" + string(pos))
				}
				acks[i] = connector.DestinationAck{Position: pos}
			}
			d.acked += n
			d.mu.Unlock()
			return acks, nil
		}
		d.mu.Unlock()
		select {
		case <-d.wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (d *withholdingDestination) writtenCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.written)
}

func (d *withholdingDestination) release() {
	d.mu.Lock()
	d.ackable = len(d.written)
	d.mu.Unlock()
	d.signal()
}

func (d *withholdingDestination) failAcks(err error) {
	d.mu.Lock()
	d.ackErr = err
	d.mu.Unlock()
	d.signal()
}

// positionAcker records the first position of every batch acked, in order.
type positionAcker struct {
	mu   sync.Mutex
	acks []string
}

func (a *positionAcker) Ack(_ context.Context, b *Batch) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acks = append(a.acks, string(b.ActiveRecords()[0].Position))
	return nil
}

func (a *positionAcker) Nack(context.Context, *Batch, string) error { return nil }

func (a *positionAcker) snapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.acks...)
}

func numberedRecords(from, n int) []opencdc.Record {
	recs := make([]opencdc.Record, n)
	for i := range recs {
		recs[i] = opencdc.Record{
			Position:  opencdc.Position(strconv.Itoa(from + i)),
			Operation: opencdc.OperationCreate,
			Payload:   opencdc.Change{After: opencdc.RawData("v")},
		}
	}
	return recs
}

// newAheadTask returns an open pipelined task over dest. batchSize 0 is the
// unbatched flush-per-source-batch mode. The run context is cancelled and the
// task closed when the test ends.
func newAheadTask(t *testing.T, dest Destination, batchSize int, stall time.Duration) *DestinationTask {
	t.Helper()
	task := NewBatchingDestinationTask("test", dest, log.Test(t), NoOpConnectorMetrics{}, batchSize, 0)
	task.SetPipelined()
	task.SetStallTimeout(stall)
	ctx, cancel := context.WithCancel(context.Background())
	if err := task.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = task.Close(context.Background())
	})
	return task
}

// feed hands single-record source batches to the task from from..from+n-1,
// stopping at the first error. It returns when done or blocked behind the task.
func feed(ctx context.Context, task *DestinationTask, acker ackNacker, from, n int) error {
	for _, rec := range numberedRecords(from, n) {
		err := task.doBuffered(ctx, NewBatch([]opencdc.Record{rec}), acker)
		if !isBuffered(err) {
			return err
		}
	}
	return nil
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForCondition(t, 5*time.Second, cond)
	_ = what
}

// A destination that acks only once it holds 100 records, behind one-record
// source batches: the engine writes ahead of the acks, so the 100 arrive, and
// every source batch is acked in source order after its destination ack.
func TestDestinationTask_WriteAhead_WithheldUntilN_ProgressesInOrder(t *testing.T) {
	is := is.New(t)
	const total, threshold = 250, 100
	dest := newWithholdingDestination(threshold)
	task := newAheadTask(t, dest, 0, time.Minute)
	acker := &positionAcker{}

	// A trailing partial group is acked when the destination has seen enough:
	// the last 50 stay withheld until release.
	is.NoErr(feed(context.Background(), task, acker, 0, total))
	waitUntil(t, "200 records acked", func() bool { return len(acker.snapshot()) >= 200 })
	waitUntil(t, "all records written", func() bool { return dest.writtenCount() == total })
	time.Sleep(50 * time.Millisecond)
	is.Equal(len(acker.snapshot()), 200) // and acked nothing the destination had not acked

	dest.release()
	waitUntil(t, "all records acked", func() bool { return len(acker.snapshot()) == total })
	want := make([]string, total)
	for i := range want {
		want[i] = strconv.Itoa(i)
	}
	is.Equal(acker.snapshot(), want) // invariant 4: source order
}

// Nothing is acked to the source before the destination acks it, however many
// records have been written.
func TestDestinationTask_WriteAhead_SourceNotAckedBeforeDestinationAck(t *testing.T) {
	is := is.New(t)
	dest := newWithholdingDestination(0)
	task := newAheadTask(t, dest, 0, time.Minute)
	acker := &positionAcker{}

	is.NoErr(feed(context.Background(), task, acker, 0, 20))
	waitUntil(t, "20 written", func() bool { return dest.writtenCount() == 20 })
	time.Sleep(50 * time.Millisecond)
	is.Equal(len(acker.snapshot()), 0)

	dest.release()
	waitUntil(t, "acked", func() bool { return len(acker.snapshot()) == 20 })
}

// The records written and not yet acked are bounded by the existing in-flight
// limit: (maxInFlightFlushes+2) x batch size.
func TestDestinationTask_WriteAhead_BoundedByCredit(t *testing.T) {
	is := is.New(t)
	const batch = 4
	dest := newWithholdingDestination(0)
	task := newAheadTask(t, dest, batch, time.Hour)
	credit := (maxInFlightFlushes + 2) * batch

	go func() { _ = feed(context.Background(), task, &positionAcker{}, 0, 100) }()
	waitUntil(t, "credit reached", func() bool { return dest.writtenCount() >= credit })
	time.Sleep(100 * time.Millisecond) // a writer past the bound would have written more by now
	is.Equal(dest.writtenCount(), credit)
}

// A destination that never acks: the writer fails the task closed with the
// coded stall error, nothing is acked and the task refuses further records.
func TestDestinationTask_WriteAhead_NeverAcks_FailsClosedWithCode(t *testing.T) {
	is := is.New(t)
	const batch = 4
	dest := newWithholdingDestination(0)
	task := newAheadTask(t, dest, batch, 150*time.Millisecond)
	acker := &positionAcker{}

	go func() { _ = feed(context.Background(), task, acker, 0, 100) }()
	select {
	case err := <-task.flushFailuresCh():
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code.Reason(), CodeDestinationWithheldAcks.Reason())
		is.True(ce.Suggestion != "")
		is.True(cerrors.Is(task.flushError(), err))
	case <-time.After(5 * time.Second):
		t.Fatal("no stall error")
	}
	is.Equal(len(acker.snapshot()), 0)
	is.True(isBuffered(task.doBuffered(context.Background(), NewBatch(numberedRecords(1000, 1)), acker)) == false)
	is.Equal(len(acker.snapshot()), 0)
}

// An error receiving acks fails the task closed: the error is recorded and
// reported, and no source batch is acked.
func TestDestinationTask_WriteAhead_AckError_FailsClosed(t *testing.T) {
	is := is.New(t)
	dest := newWithholdingDestination(0)
	task := newAheadTask(t, dest, 0, time.Minute)
	acker := &positionAcker{}
	wantErr := cerrors.New("stream broke")

	is.NoErr(feed(context.Background(), task, acker, 0, 5))
	waitUntil(t, "written", func() bool { return dest.writtenCount() == 5 })
	dest.failAcks(wantErr)

	select {
	case err := <-task.flushFailuresCh():
		is.True(cerrors.Is(err, wantErr))
	case <-time.After(5 * time.Second):
		t.Fatal("ack failure not reported")
	}
	is.True(cerrors.Is(task.flushError(), wantErr))
	is.Equal(len(acker.snapshot()), 0)
}

// An ack for the wrong position is rejected and fails the task closed.
func TestDestinationTask_WriteAhead_WrongPosition_FailsClosed(t *testing.T) {
	is := is.New(t)
	dest := newWithholdingDestination(0)
	dest.wrongPos = true
	task := newAheadTask(t, dest, 0, time.Minute)
	acker := &positionAcker{}

	is.NoErr(feed(context.Background(), task, acker, 0, 3))
	waitUntil(t, "written", func() bool { return dest.writtenCount() == 3 })
	dest.release()

	select {
	case err := <-task.flushFailuresCh():
		is.True(err != nil)
	case <-time.After(5 * time.Second):
		t.Fatal("wrong position not reported")
	}
	is.Equal(len(acker.snapshot()), 0)
}

// The synchronous paths (fan-out, the DLQ) write a chunk and wait for its acks.
// A destination that never acks fails them with the same coded error after the
// stall timeout, so no destination shape stalls without one.
func TestDestinationTask_SyncPath_NeverAcks_FailsClosedWithCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(task *DestinationTask, acker *positionAcker) error
		task func(dest Destination) *DestinationTask
	}{
		{
			name: "unbatched",
			task: func(dest Destination) *DestinationTask {
				return NewDestinationTask("test", dest, log.Nop(), NoOpConnectorMetrics{})
			},
			run: func(task *DestinationTask, _ *positionAcker) error {
				return task.Do(context.Background(), NewBatch(numberedRecords(0, 3)))
			},
		},
		{
			name: "batched, not pipelined",
			task: func(dest Destination) *DestinationTask {
				return NewBatchingDestinationTask("test", dest, log.Nop(), NoOpConnectorMetrics{}, 2, 0)
			},
			run: func(task *DestinationTask, acker *positionAcker) error {
				return task.doBuffered(context.Background(), NewBatch(numberedRecords(0, 2)), acker)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			dest := newWithholdingDestination(0)
			task := tc.task(dest)
			task.SetStallTimeout(100 * time.Millisecond)
			is.NoErr(task.Open(context.Background()))
			acker := &positionAcker{}

			start := time.Now()
			err := tc.run(task, acker)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code.Reason(), CodeDestinationWithheldAcks.Reason())
			is.True(time.Since(start) < 5*time.Second)
			is.Equal(len(acker.snapshot()), 0)
		})
	}
}

// blockingAcker is a source acker whose first Ack blocks until released, as a
// nack does when it waits for the shared DLQ's write lock behind another
// source's slow write (#3508), or a source Ack parks on its backlog.
type blockingAcker struct {
	positionAcker
	first sync.Once
	hold  chan struct{}
}

func (a *blockingAcker) Ack(ctx context.Context, b *Batch) error {
	a.first.Do(func() { <-a.hold })
	return a.positionAcker.Ack(ctx, b)
}

// The stall timer measures time spent waiting on the destination for acks and
// nothing else. The destination here acks everything at once; the acker is
// stuck releasing the first source ack for several times the stall timeout, so
// no ack is read meanwhile and the writer sits at the write-ahead bound. That
// is not a destination that withholds acks, and must not fail the pipeline.
func TestDestinationTask_WriteAhead_DownstreamBlockDoesNotStall(t *testing.T) {
	is := is.New(t)
	const batch, stall, total = 4, 100 * time.Millisecond, 100
	dest := newWithholdingDestination(1) // acks every record as it arrives
	task := newAheadTask(t, dest, batch, stall)
	acker := &blockingAcker{hold: make(chan struct{})}
	var release sync.Once
	releaseHold := func() { release.Do(func() { close(acker.hold) }) }
	t.Cleanup(releaseHold) // runs before the task's own cleanup, so a failed run cannot wedge it

	go func() { _ = feed(context.Background(), task, acker, 0, total) }()
	credit := (maxInFlightFlushes + 2) * batch
	waitUntil(t, "bound reached", func() bool { return dest.writtenCount() >= credit })
	time.Sleep(4 * stall) // the acker has been blocked downstream far longer than the stall timeout
	select {
	case err := <-task.flushFailuresCh():
		t.Fatalf("a healthy destination was failed while the acker was blocked downstream: %v", err)
	default:
	}
	releaseHold()

	waitUntil(t, "all acked", func() bool { return len(acker.snapshot()) == total })
	select {
	case err := <-task.flushFailuresCh():
		t.Fatalf("unexpected failure: %v", err)
	default:
	}
	is.Equal(dest.writtenCount(), total)
}
