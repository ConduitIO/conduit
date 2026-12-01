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
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/matryer/is"
)

// Compile-time: the production source must implement the release seam, or
// Worker.Stop silently skips the release and a hung plugin wedges every stop
// (#3446). The type assertion in releaseAckWaiters would otherwise fail open.
var _ AckWaitReleaser = (*connector.Source)(nil)

// parkingSource models connector.Source with a full ack backlog and a plugin
// that takes no acks: its first Ack parks until a stop releases it, exactly
// like admitAck. ignoreRelease models a release that cannot free the lock
// holder in time, to drive Stop's failure path.
type parkingSource struct {
	*teardownSource
	parked        chan struct{}
	parkedOnce    sync.Once
	released      chan struct{}
	releaseOnce   sync.Once
	ignoreRelease bool
	releases      atomic.Int32
	rearms        atomic.Int32
}

func newParkingSource(recs []opencdc.Record) *parkingSource {
	return &parkingSource{
		teardownSource: &teardownSource{fakeSource: newFakeSource("src", recs)},
		parked:         make(chan struct{}),
		released:       make(chan struct{}),
	}
}

func (s *parkingSource) Ack(ctx context.Context, p []opencdc.Position) error {
	s.parkedOnce.Do(func() { close(s.parked) })
	select {
	case <-s.released:
	case <-ctx.Done():
		return &connector.AckWaitCanceledError{Err: ctx.Err()}
	}
	return s.teardownSource.Ack(ctx, p)
}

func (s *parkingSource) ReleaseAckWaiters() func() {
	s.releases.Add(1)
	if !s.ignoreRelease {
		s.releaseOnce.Do(func() { close(s.released) })
	}
	var once sync.Once
	return func() { once.Do(func() { s.rearms.Add(1) }) }
}

func newParkingWorker(t *testing.T, src *parkingSource) *Worker {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	dt := NewDestinationTask("dest", newFakeDestination("dest"), logger, NoOpConnectorMetrics{})
	is.NoErr(dt.Open(ctx))
	srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{{Task: dt}}}
	dlq := NewDLQ("dlq", newFakeDestination("dlq"), logger, NoOpConnectorMetrics{}, 10, 10)
	w, err := NewWorker(srcNode, dlq, logger, noop.Timer{})
	is.NoErr(err)
	return w
}

// TestWorker_StopWithParkedInlineAck is the guard's test
// (worker-stop-releases-ack-waiters). The first task holds the processing lock
// across its inline Ack. With that Ack parked on the ack backlog, Stop must
// release it before taking the lock; otherwise Stop waits on the lock until its
// deadline and the source is never torn down.
func TestWorker_StopWithParkedInlineAck(t *testing.T) {
	is := is.New(t)
	recs := randomRecords(2)
	src := newParkingSource(recs)
	w := newParkingWorker(t, src)

	doDone := make(chan error, 1)
	go func() { doDone <- w.Do(context.Background()) }()
	select {
	case <-src.parked:
	case <-time.After(5 * time.Second):
		t.Fatal("the inline Ack never parked")
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	is.NoErr(w.Stop(stopCtx)) // fails with a ctx error if the release is not ahead of the lock
	is.Equal(src.releases.Load(), int32(1))
	is.Equal(src.rearms.Load(), int32(0)) // the stop committed: nothing to re-arm

	accepted, refused := src.snapshot()
	is.Equal(accepted, stopDrainPositions(recs...)) // the released ack persisted, not dropped
	is.Equal(len(refused), 0)
	select {
	case <-doDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Do did not return after Stop")
	}
}

// TestWorker_FailedStopRearmsBound: when Stop cannot take the processing lock
// it never commits, so it must re-arm exactly its own release; the bound is
// never left off while the pipeline keeps running.
func TestWorker_FailedStopRearmsBound(t *testing.T) {
	is := is.New(t)
	src := newParkingSource(randomRecords(1))
	src.ignoreRelease = true // the parked Ack stays parked: the lock is never freed
	w := newParkingWorker(t, src)

	doCtx, doCancel := context.WithCancel(context.Background())
	doDone := make(chan error, 1)
	go func() { doDone <- w.Do(doCtx) }()
	<-src.parked

	stopCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	is.True(w.Stop(stopCtx) != nil)
	is.Equal(src.releases.Load(), int32(1))
	is.Equal(src.rearms.Load(), int32(1))

	doCancel() // the parked Ack returns AckWaitCanceledError; Do unwinds
	select {
	case <-doDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Do did not return after its context ended")
	}
}

// countingTimer counts latency observations.
type countingTimer struct{ n atomic.Int64 }

func (c *countingTimer) Update(time.Duration)  { c.n.Add(1) }
func (c *countingTimer) UpdateSince(time.Time) { c.n.Add(1) }

// TestWorker_AckWaitCanceledIsNotRootCause: a backlog wait cancelled by a stop
// is not a pipeline failure (it must not mask the real cause, #1659), and the
// records were not acked, so no latency is recorded for them.
func TestWorker_AckWaitCanceledIsNotRootCause(t *testing.T) {
	is := is.New(t)
	src := newParkingSource(nil)
	src.ignoreRelease = true
	w := newParkingWorker(t, src)
	timer := &countingTimer{}
	w.timer = timer

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the wait ends at once with AckWaitCanceledError
	is.NoErr(w.Ack(ctx, NewBatch(randomRecords(3))))
	is.Equal(timer.n.Load(), int64(0))
	accepted, _ := src.snapshot()
	is.Equal(len(accepted), 0)
}

// TestWorker_StopDrainWithHungPluginWithinDeadline covers the other places a
// source ack is issued: a pipelined batching destination's flusher, and a
// fan-out, where the ack is released under the batch's multiAckNacker mutex.
// With the ack parked, Stop must still release it, drain and tear down inside
// its deadline, and the drained records must be acked, not refused.
func TestWorker_StopDrainWithHungPluginWithinDeadline(t *testing.T) {
	builders := map[string]func(t *testing.T, logger log.CtxLogger) []*TaskNode{
		"pipelined-batching": func(t *testing.T, logger log.CtxLogger) []*TaskNode {
			dt := NewBatchingDestinationTask("dest", newFakeDestination("dest"), logger, NoOpConnectorMetrics{}, 2, 0)
			dt.SetPipelined()
			is.New(t).NoErr(dt.Open(context.Background()))
			return []*TaskNode{{Task: dt}}
		},
		"fan-out": func(t *testing.T, logger log.CtxLogger) []*TaskNode {
			var dests []*TaskNode
			for _, id := range []string{"a", "b"} {
				dt := NewDestinationTask(id, newFakeDestination(id), logger, NoOpConnectorMetrics{})
				is.New(t).NoErr(dt.Open(context.Background()))
				dests = append(dests, &TaskNode{Task: dt})
			}
			return []*TaskNode{{Task: passthroughTask{id: "shared"}, Next: dests}}
		},
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			logger := log.Test(t)
			recs := randomRecords(2)
			src := newParkingSource(recs)
			srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: build(t, logger)}
			dlq := NewDLQ("dlq", newFakeDestination("dlq"), logger, NoOpConnectorMetrics{}, 10, 10)
			w, err := NewWorker(srcNode, dlq, logger, noop.Timer{})
			is.NoErr(err)

			doDone := make(chan error, 1)
			go func() { doDone <- w.Do(context.Background()) }()
			select {
			case <-src.parked:
			case <-time.After(5 * time.Second):
				t.Fatal("the source ack never parked")
			}

			stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			is.NoErr(w.Stop(stopCtx))
			accepted, refused := src.snapshot()
			is.Equal(accepted, stopDrainPositions(recs...))
			is.Equal(len(refused), 0)
			select {
			case <-doDone:
			case <-time.After(5 * time.Second):
				t.Fatal("Do did not return after Stop")
			}
		})
	}
}
