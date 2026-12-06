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
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// dlqProbe is a DLQ destination that records how it was used: how many Writes
// ran at the same moment (a target that is not safe for several writers must
// see one), the records written, and how often it was opened and torn down.
type dlqProbe struct {
	mu       sync.Mutex
	inflight int
	maxLive  int
	written  []opencdc.Record
	pending  []connector.DestinationAck
	opens    int
	closes   int
	// hold, when set, is waited on inside Write, with the write counted as live.
	hold chan struct{}
	// entered signals each Write that started.
	entered chan struct{}
}

func (d *dlqProbe) ID() string                 { return "dlq-probe" }
func (d *dlqProbe) Errors() <-chan error       { return make(chan error) }
func (d *dlqProbe) Open(context.Context) error { d.mu.Lock(); d.opens++; d.mu.Unlock(); return nil }
func (d *dlqProbe) Teardown(context.Context) error {
	d.mu.Lock()
	d.closes++
	d.mu.Unlock()
	return nil
}

func (d *dlqProbe) Write(ctx context.Context, recs []opencdc.Record) error {
	d.mu.Lock()
	d.inflight++
	if d.inflight > d.maxLive {
		d.maxLive = d.inflight
	}
	hold, entered := d.hold, d.entered
	d.mu.Unlock()

	if entered != nil {
		entered <- struct{}{}
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	} else {
		time.Sleep(2 * time.Millisecond) // widen the window for an overlap
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.inflight--
	for _, r := range recs {
		d.written = append(d.written, r)
		d.pending = append(d.pending, connector.DestinationAck{Position: r.Position})
	}
	return nil
}

func (d *dlqProbe) Ack(context.Context) ([]connector.DestinationAck, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	acks := d.pending
	d.pending = nil
	return acks, nil
}

func (d *dlqProbe) snapshot() (maxLive, written, opens, closes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.maxLive, len(d.written), d.opens, d.closes
}

func nackedBatch(prefix string, n int) *Batch {
	recs := make([]opencdc.Record, n)
	for i := range recs {
		recs[i] = opencdc.Record{
			Position:  opencdc.Position(prefix + strconv.Itoa(i)),
			Operation: opencdc.OperationCreate,
			Payload:   opencdc.Change{After: opencdc.RawData("v")},
		}
	}
	b := NewBatch(recs)
	for i := range b.recordStatuses {
		b.recordStatuses[i] = RecordStatus{Flag: RecordFlagNack, Error: cerrors.New("rejected")}
	}
	return b
}

// Several sources nack into the pipeline's one DLQ at the same time (#3501).
// The DLQ target must never see two writes at once: the builtin file
// destination appends with no lock across instances and writes a large batch in
// several calls, so overlapping writes interleave records, and a record that
// reaches the DLQ is acked at its source (invariants 1 and 3). Every nacked
// record must be written, once.
func TestDLQ_ConcurrentNacksNeverOverlapWrites(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const sources, rounds, perBatch = 6, 20, 5

	probe := &dlqProbe{}
	dlq := NewDLQ("dlq", probe, log.Test(t), NoOpConnectorMetrics{}, 10_000, 9_999)
	is.NoErr(dlq.Open(ctx))

	var wg sync.WaitGroup
	for s := 0; s < sources; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				n, err := dlq.Nack(ctx, nackedBatch("s"+strconv.Itoa(s)+"-"+strconv.Itoa(r)+"-", perBatch), "task")
				if err != nil || n != perBatch {
					t.Errorf("Nack returned (%d, %v), want (%d, nil)", n, err, perBatch)
					return
				}
			}
		}()
	}
	wg.Wait()
	is.NoErr(dlq.Close(ctx))

	maxLive, written, _, _ := probe.snapshot()
	is.Equal(maxLive, 1)
	is.Equal(written, sources*rounds*perBatch)
}

// Sources share one nack window (#3500): a threshold of K tolerates K nacks over
// the whole pipeline, not K per source. The record past the threshold is
// refused with a fatal error and is not written.
func TestDLQ_NackThresholdIsSharedAcrossSources(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const sources, threshold = 4, 5

	probe := &dlqProbe{}
	dlq := NewDLQ("dlq", probe, log.Test(t), NoOpConnectorMetrics{}, threshold*2, threshold)
	is.NoErr(dlq.Open(ctx))
	t.Cleanup(func() { _ = dlq.Close(ctx) })

	var accepted, fatal int
	for i := 0; i < sources*threshold; i++ { // each "source" nacks its K in turn
		n, err := dlq.Nack(ctx, nackedBatch("r"+strconv.Itoa(i)+"-", 1), "task")
		accepted += n
		if err != nil {
			is.True(cerrors.IsFatalError(err))
			fatal++
		}
	}
	is.Equal(accepted, threshold)
	is.Equal(fatal, sources*threshold-threshold)
	_, written, _, _ := probe.snapshot()
	is.Equal(written, threshold)
}

// The DLQ connector is opened by the first worker and torn down by the last: a
// worker that exits early must not close the DLQ under a sibling that can still
// nack into it.
func TestDLQ_OpenedOnceClosedByLastWorker(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	probe := &dlqProbe{}
	dlq := NewDLQ("dlq", probe, log.Test(t), NoOpConnectorMetrics{}, 10, 5)
	is.NoErr(dlq.Open(ctx))
	is.NoErr(dlq.Open(ctx))
	is.NoErr(dlq.Open(ctx))
	_, _, opens, _ := probe.snapshot()
	is.Equal(opens, 1)

	is.NoErr(dlq.Close(ctx))
	is.NoErr(dlq.Close(ctx))
	_, _, _, closes := probe.snapshot()
	is.Equal(closes, 0) // a worker is still running

	n, err := dlq.Nack(ctx, nackedBatch("late-", 2), "task")
	is.NoErr(err)
	is.Equal(n, 2)

	is.NoErr(dlq.Close(ctx))
	_, _, _, closes = probe.snapshot()
	is.Equal(closes, 1)
}

// A worker whose Nack waits behind another source's DLQ write gives up with its
// context (a Stop deadline) instead of hanging behind a wedged DLQ, and nothing
// is acked for it: the records replay. A source's Ack is never held up by the
// write at all.
func TestDLQ_NackWaitHonoursContext_AckNeverWaitsForWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	probe := &dlqProbe{hold: make(chan struct{}), entered: make(chan struct{}, 1)}
	dlq := NewDLQ("dlq", probe, log.Test(t), NoOpConnectorMetrics{}, 100, 99)
	is.NoErr(dlq.Open(ctx))
	t.Cleanup(func() { _ = dlq.Close(ctx) })

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = dlq.Nack(ctx, nackedBatch("first-", 1), "task")
	}()
	<-probe.entered // the first write is in flight and held

	ackDone := make(chan struct{})
	go func() {
		dlq.Ack(ctx, NewBatch(randomRecords(1)))
		close(ackDone)
	}()
	select {
	case <-ackDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Ack waited behind another source's DLQ write")
	}

	stopCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	n, err := dlq.Nack(stopCtx, nackedBatch("second-", 1), "task")
	is.Equal(n, 0)
	is.True(cerrors.IsFatalError(err))

	close(probe.hold)
	<-firstDone
	_, written, _, _ := probe.snapshot()
	is.Equal(written, 1) // only the first record reached the DLQ
}

// A source that waits for the shared DLQ's write lock is not waiting for the
// DLQ destination's acks: the wait for the lock must not count toward the stall
// timeout (#2990), or a slow write by one source would fail every other source
// with pipeline.destination_withheld_acks. Source A holds the lock inside a
// write for several times the stall timeout while source B waits for it; both
// must succeed.
func TestDLQ_SharedWriteLockWaitDoesNotCountTowardsStall(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const stall = 100 * time.Millisecond

	probe := &dlqProbe{hold: make(chan struct{}), entered: make(chan struct{}, 4)}
	dlq := NewDLQ("dlq", probe, log.Test(t), NoOpConnectorMetrics{}, 10_000, 9_999)
	dlq.task.SetStallTimeout(stall)
	is.NoErr(dlq.Open(ctx))
	t.Cleanup(func() { _ = dlq.Close(ctx) })

	type result struct {
		n   int
		err error
	}
	results := make(chan result, 2)
	nack := func(prefix string) {
		n, err := dlq.Nack(ctx, nackedBatch(prefix, 3), "task")
		results <- result{n, err}
	}

	go nack("a-")
	<-probe.entered // A holds the write lock, inside Write
	go nack("b-")
	time.Sleep(4 * stall) // B has waited for the lock far longer than the stall timeout
	close(probe.hold)

	for range 2 {
		select {
		case r := <-results:
			is.NoErr(r.err)
			is.Equal(r.n, 3)
		case <-time.After(5 * time.Second):
			t.Fatal("a Nack did not return")
		}
	}
	_, written, _, _ := probe.snapshot()
	is.Equal(written, 6)
}
