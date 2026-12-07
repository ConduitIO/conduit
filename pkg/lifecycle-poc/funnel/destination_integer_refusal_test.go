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
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/matryer/is"
)

// wideRefusingDestination behaves like connector.Destination on a plugin that
// negotiated protocol v1 or v2: a Write holding an integer outside
// +-(2^53-1) is refused whole, before anything is sent, with the fatal coded
// error, and from then on RefuseRecord attributes the refusal per record (#3668).
type wideRefusingDestination struct {
	*fakeDestination
	refuses atomic.Bool
	writes  atomic.Int32
}

func newWideRefusingDestination(id string) *wideRefusingDestination {
	return &wideRefusingDestination{fakeDestination: newFakeDestination(id)}
}

func (d *wideRefusingDestination) Write(ctx context.Context, recs []opencdc.Record) error {
	d.writes.Add(1)
	for _, r := range recs {
		if err := r.ValidateProto(); err != nil {
			d.refuses.Store(true)
			return cerrors.FatalError(conduiterr.Wrap(plugin.CodeIntegerNotRepresentable, err.Error(), err))
		}
	}
	return d.fakeDestination.Write(ctx, recs)
}

func (d *wideRefusingDestination) RefusesWideIntegers() bool { return d.refuses.Load() }

func (d *wideRefusingDestination) RefuseRecord(rec opencdc.Record) error {
	if !d.refuses.Load() {
		return nil
	}
	if err := rec.ValidateProto(); err != nil {
		return conduiterr.Wrap(plugin.CodeIntegerNotRepresentable, err.Error(), err)
	}
	return nil
}

// refusalRecords returns n records whose key id is safe, except at the wide
// indices where it is 2^53+1.
func refusalRecords(n int, wide ...int) []opencdc.Record {
	recs := numberedRecords(0, n)
	for i := range recs {
		recs[i].Key = opencdc.StructuredData{"id": int64(i)}
	}
	for _, i := range wide {
		recs[i].Key = opencdc.StructuredData{"id": int64(9007199254740993)}
	}
	return recs
}

func refusalPositions(recs ...opencdc.Record) []string {
	out := make([]string, len(recs))
	for i, r := range recs {
		out[i] = string(r.Position)
	}
	return out
}

func asStrings(ps []opencdc.Position) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = string(p)
	}
	return out
}

func newRefusalWorker(t *testing.T, window, threshold int, task *DestinationTask) (*Worker, *TaskNode, *fakeSource, *fakeDestination) {
	t.Helper()
	logger := log.Test(t)
	src := newFakeSource("src", nil)
	destNode := &TaskNode{Task: task}
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{destNode}}
	dlqDest := newFakeDestination("dlq")
	w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, window, threshold), logger, noop.Timer{})
	if err != nil {
		t.Fatal(err)
	}
	return w, destNode, src, dlqDest
}

// DLQ that accepts: the refused record is in the DLQ and acked at the source,
// and its neighbours are delivered, in order, with every position acked in
// order. Before #3668 the whole write failed and nothing moved.
func TestDestinationTask_IntegerRefusal_SyncDLQAccepts(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest := newWideRefusingDestination("dest")
	task := NewDestinationTask("dest", dest, log.Test(t), NoOpConnectorMetrics{})
	w, destNode, src, dlqDest := newRefusalWorker(t, 10, 10, task)

	recs := refusalRecords(3, 1)
	is.NoErr(w.doTask(ctx, destNode, NewBatch(recs), newRunAckNacker(w)))

	is.Equal(asStrings(dest.receivedPositions()), refusalPositions(recs[0], recs[2])) // neighbours delivered in order
	is.Equal(asStrings(dlqDest.receivedPositions()), refusalPositions(recs[1]))       // refused record in the DLQ
	is.Equal(asStrings(src.ackedPositions()), refusalPositions(recs...))              // every position acked, in order
}

// No DLQ (default window 1, threshold 0): the pipeline degrades with the coded
// fatal error, nothing is acked at the source and nothing reaches the DLQ, so
// the batch replays on restart (at-least-once).
func TestDestinationTask_IntegerRefusal_SyncNoDLQ_HaltsAndReplays(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest := newWideRefusingDestination("dest")
	task := NewDestinationTask("dest", dest, log.Test(t), NoOpConnectorMetrics{})
	w, destNode, src, dlqDest := newRefusalWorker(t, 1, 0, task)

	recs := refusalRecords(3, 1)
	err := w.doTask(ctx, destNode, NewBatch(recs), newRunAckNacker(w))
	is.True(err != nil)
	is.True(cerrors.IsFatalError(err)) // degraded, not an endless recovery loop
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, plugin.CodeIntegerNotRepresentable)
	// The record before the refused one was delivered and acked in order; the
	// refused record and everything after it are not acked, so they replay.
	is.Equal(asStrings(src.ackedPositions()), refusalPositions(recs[0]))
	is.Equal(len(dlqDest.receivedPositions()), 0)
}

// A DLQ whose threshold is exceeded by two refused records: the pipeline stops
// with a fatal error and nothing is acked at the source.
func TestDestinationTask_IntegerRefusal_SyncDLQThresholdExceeded(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest := newWideRefusingDestination("dest")
	task := NewDestinationTask("dest", dest, log.Test(t), NoOpConnectorMetrics{})
	w, destNode, src, dlqDest := newRefusalWorker(t, 10, 1, task)

	recs := refusalRecords(4, 1, 3)
	err := w.doTask(ctx, destNode, NewBatch(recs), newRunAckNacker(w))
	is.True(err != nil)
	is.True(cerrors.IsFatalError(err))
	// The first refusal is within the threshold: it is in the DLQ and acked,
	// with the record after it. The second exceeds it and is not acked.
	is.Equal(asStrings(dlqDest.receivedPositions()), refusalPositions(recs[1]))
	is.Equal(asStrings(src.ackedPositions()), refusalPositions(recs[0], recs[1], recs[2]))
}

// The coalescing path: the refused record sits inside a flush with its
// neighbours and takes its place in the ack sequence.
func TestDestinationTask_IntegerRefusal_Batch(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest := newWideRefusingDestination("dest")
	task := NewBatchingDestinationTask("dest", dest, log.Test(t), NoOpConnectorMetrics{}, 100, 0)

	recs := refusalRecords(4, 2)
	batch := NewBatch(recs)
	alog := &eventLog{}
	err := task.doBuffered(ctx, batch, newRecordingAckNacker(alog))
	is.True(err == nil || isBuffered(err))
	is.NoErr(task.Close(ctx))

	is.Equal(asStrings(dest.receivedPositions()), refusalPositions(recs[0], recs[1], recs[3]))
	is.Equal(batch.recordStatuses[2].Flag, RecordFlagNack)
	ce, ok := conduiterr.Get(batch.recordStatuses[2].Error)
	is.True(ok)
	is.Equal(ce.Code, plugin.CodeIntegerNotRepresentable)
	is.Equal(batch.recordStatuses[0].Flag, RecordFlagAck)
	is.Equal(batch.recordStatuses[3].Flag, RecordFlagAck)
}

// The write-ahead path (pipelined): same, with the refusal learned on a chunk
// that has already been registered as in flight.
func TestDestinationTask_IntegerRefusal_Ahead(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest := newWideRefusingDestination("dest")
	task := newAheadTask(t, dest, 4, 0)

	recs := refusalRecords(4, 2)
	batch := NewBatch(recs)
	alog := &eventLog{}
	err := task.doBuffered(ctx, batch, newRecordingAckNacker(alog))
	is.True(err == nil || isBuffered(err))
	waitUntil(t, "the flush to be acked", func() bool { return len(dest.receivedPositions()) == 3 })
	waitUntil(t, "the refused record to be marked", func() bool { return len(alog.snapshot()) > 0 })
	// The refused chunk was registered as in flight before its Write was
	// refused; the rollback must take it out again, or the task counts records
	// that will never be acked.
	waitUntil(t, "no record to be outstanding", func() bool { return task.unackedCount() == 0 })

	is.Equal(asStrings(dest.receivedPositions()), refusalPositions(recs[0], recs[1], recs[3]))
	is.Equal(batch.recordStatuses[2].Flag, RecordFlagNack)
	ce, ok := conduiterr.Get(batch.recordStatuses[2].Error)
	is.True(ok)
	is.Equal(ce.Code, plugin.CodeIntegerNotRepresentable)
}
