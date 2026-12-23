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

package connector

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// The tests in this file pin the ack backlog bound (#3446,
// docs/design-documents/20261130-bounded-source-ack-backlog.md). Each one
// fails without the fix: before it, Source.Ack admitted every call at once and
// the positions the plugin had not received grew without bound.

func positionsN(start, n int) []opencdc.Position {
	out := make([]opencdc.Position, n)
	for i := range out {
		out[i] = opencdc.Position(fmt.Sprintf("p-%05d", start+i))
	}
	return out
}

// openBacklogSource opens a Source whose persister flushes on every Persist,
// with the ack backlog limit set to limit.
func openBacklogSource(ctx context.Context, t *testing.T, limit int) (*Source, pconnector.SourceRunStreamServer) {
	t.Helper()
	is := is.New(t)
	ctrl := gomock.NewController(t)
	src, sourceMock := newTestSource(ctx, t, ctrl)
	src.ackBacklogLimit = limit
	stream := expectSourceOpen(src, sourceMock)
	sourceMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
	sourceMock.EXPECT().Teardown(gomock.Any(), pconnector.SourceTeardownRequest{}).
		Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
	is.NoErr(src.Open(ctx))
	return src, stream.Server()
}

// receiver drains the plugin side of the run stream, recording every ack
// position in arrival order.
type receiver struct {
	mu       sync.Mutex
	got      []string
	received atomic.Int64
	gate     chan struct{} // closed to let the receiver start reading
	delay    time.Duration
}

func startReceiver(server pconnector.SourceRunStreamServer, delay time.Duration) *receiver {
	r := &receiver{gate: make(chan struct{}), delay: delay}
	go func() {
		<-r.gate
		for {
			req, err := server.Recv()
			if err != nil {
				return
			}
			r.mu.Lock()
			for _, p := range req.AckPositions {
				r.got = append(r.got, string(p))
			}
			r.mu.Unlock()
			r.received.Add(int64(len(req.AckPositions)))
			if r.delay > 0 {
				time.Sleep(r.delay)
			}
		}
	}()
	return r
}

func waitFor(t *testing.T, d time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

// TestSource_AckBacklogIsBounded is the guard's test
// (source-ack-backlog-bound). With the plugin not reading acks at all, the
// positions Ack has admitted must stop at the limit; once the plugin reads,
// every position must arrive exactly once, in order.
func TestSource_AckBacklogIsBounded(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const limit, batch, calls = 10, 3, 50
	src, server := openBacklogSource(ctx, t, limit)
	r := startReceiver(server, time.Millisecond)

	var returned atomic.Int64
	done := make(chan error, 1)
	go func() {
		for i := 0; i < calls; i++ {
			if err := src.Ack(ctx, positionsN(i*batch, batch)); err != nil {
				done <- err
				return
			}
			returned.Add(batch)
		}
		done <- nil
	}()

	// The plugin is not reading. Without the bound every call returns at once.
	time.Sleep(300 * time.Millisecond)
	if got := returned.Load(); got > limit {
		t.Fatalf("Ack admitted %d positions while the plugin received none; the backlog must stop at the limit %d (#3446)", got, limit)
	}

	// Let the plugin read slowly and sample the backlog as it drains. One
	// batch of slack: a delivery can be released after the plugin's Recv
	// returns but before the receiver counts it.
	close(r.gate)
	var maxSeen int64
	for {
		select {
		case err := <-done:
			is.NoErr(err)
			goto drained
		default:
		}
		if d := returned.Load() - r.received.Load(); d > maxSeen {
			maxSeen = d
		}
		time.Sleep(time.Millisecond)
	}
drained:
	if maxSeen > limit+batch {
		t.Fatalf("backlog reached %d positions, above the bound %d", maxSeen, limit+batch)
	}

	waitFor(t, 5*time.Second, func() bool { return r.received.Load() == calls*batch },
		"plugin did not receive every acked position")
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, p := range r.got {
		is.Equal(p, fmt.Sprintf("p-%05d", i)) // every position once, in order
	}
	is.NoErr(src.Teardown(ctx))
}

// TestSource_AckBacklogOversizedCall: a call larger than the limit is admitted
// alone (at an empty backlog) and does not wedge.
func TestSource_AckBacklogOversizedCall(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src, server := openBacklogSource(ctx, t, 5)
	r := startReceiver(server, 0)
	close(r.gate)

	is.NoErr(src.Ack(ctx, positionsN(0, 12)))  // larger than the limit, backlog empty
	is.NoErr(src.Ack(ctx, positionsN(12, 12))) // waits for the first to drain, then alone
	waitFor(t, 5*time.Second, func() bool { return r.received.Load() == 24 }, "oversized calls did not drain")
	is.NoErr(src.Teardown(ctx))
}

// TestSource_AckBacklogWaitHonorsContext: a parked Ack returns a coded
// AckWaitCanceledError when its context ends, and counts nothing.
func TestSource_AckBacklogWaitHonorsContext(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src, server := openBacklogSource(ctx, t, 3)
	r := startReceiver(server, 0) // gate stays closed: nothing drains

	is.NoErr(src.Ack(ctx, positionsN(0, 3)))
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err := src.Ack(cctx, positionsN(3, 3))
	var waitErr *AckWaitCanceledError
	is.True(cerrors.As(err, &waitErr))
	is.True(cerrors.Is(err, context.DeadlineExceeded))

	src.ackMu.Lock()
	backlog := src.ackBacklog
	src.ackMu.Unlock()
	is.Equal(backlog, 3) // the cancelled call counted nothing

	close(r.gate)
	is.NoErr(src.Teardown(ctx))
}

// TestSource_AckAdmissionUndoneOnError: a call admitted and then refused
// (plugin not running) gives its positions back.
func TestSource_AckAdmissionUndoneOnError(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	src, _ := newTestSource(ctx, t, ctrl)
	src.ackBacklogLimit = 10

	err := src.Ack(ctx, positionsN(0, 4)) // never opened: preparePluginCall fails
	is.True(err != nil)
	src.ackMu.Lock()
	defer src.ackMu.Unlock()
	is.Equal(src.ackBacklog, 0)
}

// TestSource_ReleaseAndRearm: release admits parked calls without setting
// tearingDown; the bound returns only when every release is re-armed; a
// rearm is once-only; FinalizeAckRelease is sticky.
func TestSource_ReleaseAndRearm(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src, server := openBacklogSource(ctx, t, 3)
	r := startReceiver(server, 0) // closed gate: nothing drains

	is.NoErr(src.Ack(ctx, positionsN(0, 3)))
	parked := make(chan error, 1)
	go func() { parked <- src.Ack(ctx, positionsN(3, 3)) }()
	select {
	case err := <-parked:
		t.Fatalf("Ack was admitted past a full backlog: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	rearm := src.ReleaseAckWaiters()
	select {
	case err := <-parked:
		is.NoErr(err)
	case <-time.After(2 * time.Second):
		t.Fatal("ReleaseAckWaiters did not wake the parked Ack")
	}
	is.True(!src.tearingDown.Load()) // a release must not stop delivery escalation

	rearm()
	rearm() // once-only: must not go below zero or undo another release
	src.ackMu.Lock()
	is.Equal(src.ackReleases, 0)
	src.ackMu.Unlock()

	src.FinalizeAckRelease()
	rearm()
	src.ackMu.Lock()
	is.True(src.ackFinal)
	src.ackMu.Unlock()

	close(r.gate)
	is.NoErr(src.Teardown(ctx))
}

// TestSource_OverlappingStopsKeepRelease: stop A failing and re-arming must not
// re-park an Ack that stop B, still in flight, released. Fails with a single
// boolean release flag.
func TestSource_OverlappingStopsKeepRelease(t *testing.T) {
	for _, order := range []string{"A-rearms-first", "B-rearms-first"} {
		t.Run(order, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			src, server := openBacklogSource(ctx, t, 3)
			r := startReceiver(server, 0)

			is.NoErr(src.Ack(ctx, positionsN(0, 3)))
			rearmA := src.ReleaseAckWaiters()
			rearmB := src.ReleaseAckWaiters()
			if order == "A-rearms-first" {
				rearmA()
			} else {
				rearmB()
			}
			// One stop still holds its release: a new Ack is admitted.
			admitted := make(chan error, 1)
			go func() { admitted <- src.Ack(ctx, positionsN(3, 3)) }()
			select {
			case err := <-admitted:
				is.NoErr(err)
			case <-time.After(2 * time.Second):
				t.Fatal("an Ack re-parked although one stop still holds its release")
			}
			// Both re-armed: the bound is back.
			rearmA()
			rearmB()
			src.ackMu.Lock()
			is.Equal(src.ackReleases, 0)
			src.ackMu.Unlock()

			close(r.gate)
			is.NoErr(src.Teardown(ctx))
		})
	}
}

// TestSource_TeardownReleasesParkedAck: Teardown finalizes the release first,
// so an Ack parked on a plugin that never reads acks cannot hold it up.
func TestSource_TeardownReleasesParkedAck(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src, _ := openBacklogSource(ctx, t, 3) // nothing ever reads acks
	src.teardownFlushTimeout = 200 * time.Millisecond

	is.NoErr(src.Ack(ctx, positionsN(0, 3)))
	parked := make(chan error, 1)
	go func() { parked <- src.Ack(ctx, positionsN(3, 3)) }()
	time.Sleep(50 * time.Millisecond)

	tdDone := make(chan error, 1)
	go func() { tdDone <- src.Teardown(ctx) }()
	select {
	case <-parked: // released; it may succeed or fail with plugin-not-running
	case <-time.After(3 * time.Second):
		t.Fatal("Teardown did not release the parked Ack")
	}
	select {
	case <-tdDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Teardown did not finish within its budget")
	}
}

// TestSource_FinalizeAfterFailedOpen: Teardown's release must not panic on a
// Source whose Open never ran.
func TestSource_FinalizeAfterFailedOpen(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	src, _ := newTestSource(ctx, t, ctrl)
	_ = src.Teardown(ctx) // ErrPluginNotRunning is fine; a panic is not
	(&Source{}).FinalizeAckRelease()
}

// TestSource_LimitAboveBundleThreshold pins the sizing rule: below about four
// persister bundles a full backlog can be positions waiting on the 1 s timer.
func TestSource_LimitAboveBundleThreshold(t *testing.T) {
	if DefaultSourceAckBacklogLimit < 4*DefaultPersisterBundleCountThreshold {
		t.Fatalf("DefaultSourceAckBacklogLimit %d must be >= 4 * DefaultPersisterBundleCountThreshold (%d)",
			DefaultSourceAckBacklogLimit, 4*DefaultPersisterBundleCountThreshold)
	}
}

// BenchmarkSource_AckAdmission measures the uncontended admission path the
// classic engine takes once per message.
func BenchmarkSource_AckAdmission(b *testing.B) {
	s := &Source{}
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := s.admitAck(ctx, 1, 8); err != nil {
			b.Fatal(err)
		}
		s.ackMu.Lock()
		s.releaseAckLocked(1, 8)
		s.ackMu.Unlock()
	}
}

// TestSource_AckBacklogReleasedOnEveryOutcome: positions that never reach the
// plugin (teardown drops them in delivery, or skips them because the queue was
// closed) still leave the count, so nothing can wait on them forever.
func TestSource_AckBacklogReleasedOnEveryOutcome(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src, _ := openBacklogSource(ctx, t, 100) // nothing ever reads acks
	src.teardownFlushTimeout = 100 * time.Millisecond

	for i := 0; i < 5; i++ {
		is.NoErr(src.Ack(ctx, positionsN(i*3, 3)))
	}
	_ = src.Teardown(ctx) // drains what it can within budget, drops the rest

	waitFor(t, 5*time.Second, func() bool {
		src.ackMu.Lock()
		defer src.ackMu.Unlock()
		return src.ackBacklog == 0
	}, "positions dropped in teardown were not released from the ack backlog")
}

// TestSource_AckBacklogBoundedWhilePersistFails: when the store refuses writes,
// positions stay in pendingAcks (no ack for a position that is not durable,
// Invariant 1). They stay counted, so the backlog cannot grow past the bound,
// and the failure reaches errs so the pipeline stops.
func TestSource_AckBacklogBoundedWhilePersistFails(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	persister := newFailingWritePersister("test-connector-id", cerrors.New("store down"))
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, persister)
	// Already ran with this config: Open writes nothing, so the failing
	// store fails only the Acks below (#3813).
	src.Instance.LastActiveConfig = src.Instance.Config
	src.ackBacklogLimit = 6
	expectSourceOpen(src, srcMock)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
	is.NoErr(src.Open(ctx))

	is.NoErr(src.Ack(ctx, positionsN(0, 3)))
	is.NoErr(src.Ack(ctx, positionsN(3, 3)))
	parked := make(chan error, 1)
	go func() { parked <- src.Ack(ctx, positionsN(6, 3)) }()
	select {
	case err := <-parked:
		t.Fatalf("Ack admitted past the bound while persists fail: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	src.ackMu.Lock()
	is.True(src.ackBacklog <= 6)
	src.ackMu.Unlock()

	errs := src.Errors()
	persister.Flush(ctx)
	select {
	case err := <-errs:
		is.True(err != nil)
	case <-time.After(3 * time.Second):
		t.Fatal("the persist failure did not reach errs")
	}
	src.FinalizeAckRelease()
	<-parked
}
