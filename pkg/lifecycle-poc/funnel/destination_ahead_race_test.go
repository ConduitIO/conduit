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

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// The stall clock's pause (the acker is releasing) and its restart (ackedAt)
// are one critical section. The test holds the acker at the end of a release,
// the window between "its source acks are done" and "the clock restarts", for
// several times the stall timeout while the writer sits at the write-ahead
// bound. If lifting the pause and restarting the clock were two steps, the
// writer would see the pause lifted and the clock still at its value from before
// the release, and fail a healthy destination with
// pipeline.destination_withheld_acks.
func TestDestinationTask_WriteAhead_StallClockRestartIsAtomicWithResume(t *testing.T) {
	is := is.New(t)
	const batch, stall, total = 4, 100 * time.Millisecond, 60
	dest := newWithholdingDestination(1) // acks every record as it arrives
	task := newAheadTask(t, dest, batch, stall)
	acker := &positionAcker{}

	var once sync.Once
	hold := make(chan struct{})
	entered := make(chan struct{})
	t.Cleanup(func() { // runs before the task's own cleanup
		select {
		case <-hold:
		default:
			close(hold)
		}
	})
	task.testReleaseEnding = func() {
		once.Do(func() {
			close(entered)
			select {
			case <-hold:
			case <-time.After(5 * time.Second):
			}
		})
	}

	go func() { _ = feed(context.Background(), task, acker, 0, total) }()
	<-entered // the acker released its first batches and is held before it restarts the clock
	credit := (maxInFlightFlushes + 2) * batch
	waitUntil(t, "bound reached", func() bool { return dest.writtenCount() >= credit })
	time.Sleep(4 * stall) // the writer's timer fires several times inside the window
	select {
	case err := <-task.flushFailuresCh():
		t.Fatalf("a healthy destination was failed inside the pause/restart window: %v", err)
	default:
	}
	close(hold)

	waitUntil(t, "all acked", func() bool { return len(acker.snapshot()) == total })
	is.Equal(dest.writtenCount(), total)
}

// dlqAcker is a source acker whose nacks go to a real DLQ, as ackPending's
// do in production: the acker goroutine calls dlq.Nack, which waits for the
// shared DLQ's write lock.
type dlqAcker struct {
	positionAcker
	dlq *DLQ
}

func (a *dlqAcker) Nack(ctx context.Context, b *Batch, taskID string) error {
	if _, err := a.dlq.Nack(ctx, b, taskID); err != nil {
		return err
	}
	return a.positionAcker.Ack(ctx, b) // a routed nack is acked at the source
}

// nackingDestination acks every record at once, and acks the record at
// position "0" with an error: a nack.
type nackingDestination struct{ *withholdingDestination }

func newNackingDestination() *nackingDestination {
	return &nackingDestination{newWithholdingDestination(1)}
}

func (d *nackingDestination) Ack(ctx context.Context) ([]connector.DestinationAck, error) {
	acks, err := d.withholdingDestination.Ack(ctx)
	for i := range acks {
		if string(acks[i].Position) == "0" {
			acks[i].Error = cerrors.New("rejected by the destination")
		}
	}
	return acks, err
}

// The merged path (#3508): a nack waits for the shared DLQ's write lock because
// another source's nack holds it inside a slow DLQ write. The acker is blocked
// on that lock for several times the stall timeout, reads no acks, and the
// writer sits at the write-ahead bound. The destination acked everything; the
// pipeline must not fail with pipeline.destination_withheld_acks.
func TestDestinationTask_WriteAhead_SharedDLQLockDoesNotStall(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const batch, stall, total = 4, 100 * time.Millisecond, 60

	probe := &dlqProbe{hold: make(chan struct{}), entered: make(chan struct{}, 4)}
	dlq := NewDLQ("dlq", probe, log.Test(t), NoOpConnectorMetrics{}, 10_000, 9_999)
	is.NoErr(dlq.Open(ctx))
	t.Cleanup(func() { _ = dlq.Close(ctx) })
	var releaseOnce sync.Once
	releaseDLQ := func() { releaseOnce.Do(func() { close(probe.hold) }) }
	t.Cleanup(releaseDLQ)

	// Another source's nack holds the DLQ write lock inside a held Write.
	other := make(chan error, 1)
	go func() {
		_, err := dlq.Nack(ctx, nackedBatch("other-", 1), "other")
		other <- err
	}()
	<-probe.entered

	dest := newNackingDestination()
	task := newAheadTask(t, dest, batch, stall)
	acker := &dlqAcker{dlq: dlq}
	go func() { _ = feed(ctx, task, acker, 0, total) }()

	credit := (maxInFlightFlushes + 2) * batch
	waitUntil(t, "bound reached", func() bool { return dest.writtenCount() >= credit })
	time.Sleep(6 * stall) // the acker has waited for the DLQ lock far longer than the stall timeout
	select {
	case err := <-task.flushFailuresCh():
		t.Fatalf("a healthy destination was failed while a nack waited for the shared DLQ lock: %v", err)
	default:
	}
	releaseDLQ()

	waitUntil(t, "all acked", func() bool { return len(acker.snapshot()) == total })
	is.NoErr(<-other)
	select {
	case err := <-task.flushFailuresCh():
		t.Fatalf("unexpected failure: %v", err)
	default:
	}
	_, written, _, _ := probe.snapshot()
	is.Equal(written, 2) // the other source's record and this destination's nacked record
}
