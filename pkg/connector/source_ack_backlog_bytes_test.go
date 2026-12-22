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
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
	"pgregory.net/rapid"
)

// The tests in this file pin the byte bound of the ack backlog (#3446,
// docs/design-documents/20261130-bounded-source-ack-backlog.md, "Amendment: a
// byte bound"). Each one fails without the change.

// sizedPositions returns n positions of exactly size bytes each, unique by
// their index so order is checkable.
func sizedPositions(start, n, size int) []opencdc.Position {
	out := make([]opencdc.Position, n)
	for i := range out {
		p := fmt.Sprintf("p-%07d", start+i)
		out[i] = opencdc.Position(p + strings.Repeat("x", size-len(p)))
	}
	return out
}

// openBytesSource opens a Source over persister with the byte cap (and,
// when limit > 0, the count limit) overridden.
func openBytesSource(ctx context.Context, t *testing.T, persister *Persister, limit int, capBytes int64) (*Source, pconnector.SourceRunStreamServer) {
	t.Helper()
	is := is.New(t)
	ctrl := gomock.NewController(t)
	src, sourceMock := newTestSourceWithPersister(ctx, t, ctrl, persister)
	src.ackBacklogLimit = limit
	src.ackBytesLimit = capBytes
	// Drift fails the test instead of healing.
	src.testAckAccountingErr = func(msg string) { t.Errorf("ack backlog accounting drift: %s", msg) }
	stream := expectSourceOpen(src, sourceMock)
	sourceMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
	sourceMock.EXPECT().Teardown(gomock.Any(), pconnector.SourceTeardownRequest{}).
		Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
	is.NoErr(src.Open(ctx))
	return src, stream.Server()
}

// flushEveryPersist flushes on every Persist, like newTestSource.
func flushEveryPersist() *Persister {
	return NewPersister(log.Nop(), &inmemory.DB{}, DefaultPersisterDelayThreshold, 1)
}

// frozenPersister never flushes on its own: threshold 10,000 and a clock that
// is never advanced, so only an explicit Flush makes anything durable.
func frozenPersister(db database.DB) *Persister {
	p := NewPersister(log.Nop(), db, DefaultPersisterDelayThreshold, DefaultPersisterBundleCountThreshold)
	p.clock = newFakeClock()
	return p
}

// countingReceiver counts ack positions without keeping them.
func startCountingReceiver(server pconnector.SourceRunStreamServer, delay time.Duration) *atomic.Int64 {
	var n atomic.Int64
	go func() {
		for {
			req, err := server.Recv()
			if err != nil {
				return
			}
			n.Add(int64(len(req.AckPositions)))
			if delay > 0 {
				time.Sleep(delay)
			}
		}
	}()
	return &n
}

// fillBytesCap acks k single 100 B positions: with a 300 B cap, three fill it.
func fillBytesCap(t *testing.T, src *Source, k int) {
	t.Helper()
	for i := 0; i < k; i++ {
		if err := src.Ack(context.Background(), sizedPositions(i, 1, 100)); err != nil {
			t.Fatal(err)
		}
	}
}

func heldBytes(src *Source) (count int, bytes int64) {
	src.ackMu.Lock()
	defer src.ackMu.Unlock()
	return src.ackBacklog, src.ackBytes
}

// TestSource_AckBacklogBytesAreBounded is the byte guard's test
// (source-ack-backlog-byte-bound). With the plugin not reading, Ack admits
// positions only up to the cap; once it reads, every position arrives once, in
// order, and the held bytes never exceed max(cap, 2 x largest Ack).
func TestSource_AckBacklogBytesAreBounded(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const size, fit, calls = 3616, 5, 100 // 3,616 B is a 50-table Postgres position
	capBytes := int64(fit * size)
	src, server := openBytesSource(ctx, t, flushEveryPersist(), 0, capBytes)
	r := startReceiver(server, time.Millisecond)

	var returned atomic.Int64
	var high atomic.Int64
	done := make(chan error, 1)
	go func() {
		for i := 0; i < calls; i++ {
			if err := src.Ack(ctx, sizedPositions(i, 1, size)); err != nil {
				done <- err
				return
			}
			returned.Add(1)
			if _, b := heldBytes(src); b > high.Load() {
				high.Store(b)
			}
		}
		done <- nil
	}()

	time.Sleep(300 * time.Millisecond)
	if got := returned.Load(); got != fit {
		t.Fatalf("Ack admitted %d positions with the plugin not reading; the byte cap admits %d (#3446)", got, fit)
	}

	close(r.gate)
	for running := true; running; {
		select {
		case err := <-done:
			is.NoErr(err)
			running = false
		default:
			if _, b := heldBytes(src); b > high.Load() {
				high.Store(b)
			}
			time.Sleep(200 * time.Microsecond)
		}
	}
	if high.Load() > capBytes {
		t.Fatalf("held %d bytes, above max(cap %d, 2 x largest Ack %d)", high.Load(), capBytes, 2*size)
	}
	waitFor(t, 5*time.Second, func() bool { return r.received.Load() == calls },
		"plugin did not receive every acked position")
	r.mu.Lock()
	for i, p := range r.got {
		is.True(strings.HasPrefix(p, fmt.Sprintf("p-%07d", i))) // every position once, in order
	}
	r.mu.Unlock()
	is.NoErr(src.Teardown(ctx))
}

// TestSource_AckByteWaitFlushesPersister is the flush guard's test
// (source-ack-byte-wait-flushes). The persister's clock never advances and its
// count threshold is 10,000, and the cap fills at 5 positions. Only a flush
// requested by the waiter makes the backlog durable and so lets it drain.
func TestSource_AckByteWaitFlushesPersister(t *testing.T) {
	ctx := context.Background()
	const size, fit, calls = 1000, 5, 20
	src, server := openBytesSource(ctx, t, frozenPersister(&inmemory.DB{}), 0, fit*size)
	recv := startCountingReceiver(server, 0)

	done := make(chan error, 1)
	go func() {
		for i := 0; i < calls; i++ {
			if err := src.Ack(ctx, sizedPositions(i, 1, size)); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		src.FinalizeAckRelease()
		t.Fatal("Ack stayed parked on bytes: nothing flushed the persister (flush-on-wait missing)")
	}
	waitFor(t, 5*time.Second, func() bool { return recv.Load() >= calls-fit },
		"durable positions were not delivered")
	src.teardownFlushTimeout = time.Second
	is := is.New(t)
	is.NoErr(src.Teardown(ctx))
}

// countingDB counts write transactions, one per persister flush attempt.
type countingDB struct {
	database.DB
	writes atomic.Int64
}

func (c *countingDB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	if update {
		c.writes.Add(1)
	}
	return c.DB.NewTransaction(ctx, update)
}

// TestSource_AckByteWaitFlushCount is the storm test: a plugin-limited source
// must not cost one store write per Ack. The persister's flush count stays at
// or below registered bytes / max(cap - largest Ack, cap/2), plus timer ticks
// (none: the clock is frozen) and failed persists (none).
func TestSource_AckByteWaitFlushCount(t *testing.T) {
	for _, tc := range []struct {
		name         string
		perAck, size int
		capPositions float64 // cap, in positions' worth of bytes
		calls        int
	}{
		{"one position per Ack, 200 tables", 1, 14266, 64, 1500},
		{"eight positions per Ack", 8, 1000, 64, 600},
		{"one Ack above half the cap", 1, 6000, 10, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			db := &countingDB{DB: &inmemory.DB{}}
			capBytes := int64(tc.capPositions * float64(tc.size))
			src, server := openBytesSource(ctx, t, frozenPersister(db), 0, capBytes)
			recv := startCountingReceiver(server, 100*time.Microsecond) // a slow runAck

			done := make(chan error, 1)
			go func() {
				for i := 0; i < tc.calls; i++ {
					if err := src.Ack(ctx, sizedPositions(i*tc.perAck, tc.perAck, tc.size)); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			select {
			case err := <-done:
				is.NoErr(err)
			case <-time.After(20 * time.Second):
				src.FinalizeAckRelease()
				t.Fatal("Ack stayed parked")
			}
			total := int64(tc.calls * tc.perAck)
			waitFor(t, 20*time.Second, func() bool {
				_, b := heldBytes(src)
				return recv.Load() >= total-capBytes/int64(tc.size) || b == 0
			}, "positions were not delivered")

			b := int64(tc.perAck * tc.size)
			denom := max(capBytes-b, capBytes/2)
			bound := int64(tc.calls)*b/denom + 2 // +2: the first request and the final partial window
			got := db.writes.Load()
			t.Logf("%d Acks, %d flushes (bound %d)", tc.calls, got, bound)
			if got > bound {
				t.Fatalf("%d store writes for %d Acks exceeds the argued bound %d: flush-on-wait is storming", got, tc.calls, bound)
			}
			src.teardownFlushTimeout = time.Second
			is.NoErr(src.Teardown(ctx))
		})
	}
}

// slowDB delays every write transaction, so a flush that is triggered stays in
// flight for a while.
type slowDB struct {
	database.DB
	writes atomic.Int64
	delay  time.Duration
}

func (d *slowDB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	if update {
		d.writes.Add(1)
		time.Sleep(d.delay)
	}
	return d.DB.NewTransaction(ctx, update)
}

// TestSource_AckByteWaitFlushCountSlowStore is the slow-store variant of the
// flush-count test: the store takes 15 ms per write, and the persister's timer
// is real in some cases so timer flushes are in flight while a waiter parks.
// Counting all pending bytes (round 2's condition) requests a flush for a
// waiter whose cap is held by a write already in flight; counting only
// unrequested bytes does not. The assertion is on flush-on-wait requests (and on
// store writes), against registered bytes / max(cap - Ack, cap/2), and that at
// most one request is ever in flight, so none parks on the persister's mutex
// behind another.
func TestSource_AckByteWaitFlushCountSlowStore(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		perAck, size, capPos, calls int
		pluginDelay, timer          time.Duration // timer 0: frozen clock
	}{
		{"fast plugin", 1, 1000, 64, 1500, 20 * time.Microsecond, 0},
		{"slow plugin", 1, 1000, 64, 600, 300 * time.Microsecond, 0},
		{"8 per Ack", 8, 1000, 64, 300, 20 * time.Microsecond, 0},
		{"large Ack", 40, 1000, 64, 60, 20 * time.Microsecond, 0},
		{"timer flushes in flight", 1, 1000, 64, 1500, 20 * time.Microsecond, 4 * time.Millisecond},
		{"timer flushes in flight, 8 per Ack", 8, 1000, 64, 300, 20 * time.Microsecond, 4 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			db := &slowDB{DB: &inmemory.DB{}, delay: 15 * time.Millisecond}
			capBytes := int64(tc.capPos * tc.size)
			persister := frozenPersister(db)
			if tc.timer > 0 {
				persister = NewPersister(log.Nop(), db, tc.timer, DefaultPersisterBundleCountThreshold)
			}
			src, server := openBytesSource(ctx, t, persister, 0, capBytes)
			recv := startCountingReceiver(server, tc.pluginDelay)

			done := make(chan error, 1)
			go func() {
				for i := 0; i < tc.calls; i++ {
					if err := src.Ack(ctx, sizedPositions(i*tc.perAck, tc.perAck, tc.size)); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			select {
			case err := <-done:
				is.NoErr(err)
			case <-time.After(60 * time.Second):
				src.FinalizeAckRelease()
				t.Fatal("Ack stayed parked")
			}
			total := int64(tc.calls * tc.perAck)
			// The last Acks may sit under the frozen clock's threshold; the
			// two-Ack floor leaves at most max(cap, 2 Acks) undelivered.
			waitFor(t, 60*time.Second, func() bool { return recv.Load() >= total-int64(max(tc.capPos, 2*tc.perAck)) },
				"positions were not delivered")

			b := int64(tc.perAck * tc.size)
			bound := int64(tc.calls)*b/max(capBytes-b, capBytes/2) + 2
			src.ackMu.Lock()
			requests, inFlightMax := int64(src.ackFlushRequests), src.ackFlushInFlightMax
			src.ackMu.Unlock()
			t.Logf("%d Acks: %d flush requests, %d store writes (bound %d)", tc.calls, requests, db.writes.Load(), bound)
			if requests > bound {
				t.Fatalf("%d flush-on-wait requests for %d Acks exceed the argued bound %d: a waiter whose cap is held by a write in flight must not request another flush", requests, tc.calls, bound)
			}
			is.True(inFlightMax <= 1) // never two requests, so none parks on the persister mutex
			src.teardownFlushTimeout = 2 * time.Second
			is.NoErr(src.Teardown(ctx))
		})
	}
}

// TestSource_AckBacklog200TablesLiveness: 14,266 B positions (200 Postgres
// tables), 8,192-position Acks and the real persister at default thresholds
// with a frozen clock. 100,000 positions must complete; the cap sits under one
// persister bundle for these, which is what flush-on-wait is for. Every Ack
// reuses one buffer: the counters count len, not distinct memory.
func TestSource_AckBacklog200TablesLiveness(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const batch, total = 8192, 106496 // 13 batches, past 100,000
	pos := postgresPosition(200)
	batchPositions := make([]opencdc.Position, batch)
	for i := range batchPositions {
		batchPositions[i] = pos
	}
	oneAck := int64(batch * len(pos))
	src, server := openBytesSource(ctx, t, frozenPersister(&inmemory.DB{}), 0, 0)
	recv := startCountingReceiver(server, 0)

	var high int64
	done := make(chan error, 1)
	go func() {
		for i := 0; i < total/batch; i++ {
			if err := src.Ack(ctx, batchPositions); err != nil {
				done <- err
				return
			}
			if _, b := heldBytes(src); b > high {
				high = b
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		is.NoErr(err)
	case <-time.After(60 * time.Second):
		src.FinalizeAckRelease()
		t.Fatal("200-table pipeline did not complete")
	}
	if high > 2*oneAck {
		t.Fatalf("held %d bytes, above 2 x one Ack (%d)", high, 2*oneAck)
	}
	// The last batch may sit under the persister's count threshold, which only
	// the (frozen) timer would flush; flush it as Teardown would.
	src.Instance.persister.Flush(ctx)
	waitFor(t, 30*time.Second, func() bool { c, _ := heldBytes(src); return c == 0 }, "backlog did not drain")
	// The backlog is released once Send returns, which can be before the
	// receiver has counted the last batch: wait for it, do not read it.
	waitFor(t, 30*time.Second, func() bool { return recv.Load() == int64(total) }, "receiver did not count every position")
	is.NoErr(src.Teardown(ctx))
}

// TestSource_AckBacklogOversizedAckBytes: an Ack above the cap is admitted
// alone, a same-size Ack joins it, a third waits, and a smaller Ack waits while
// the big one is held. admitAck is driven with a canceled context: a call that
// fits is admitted, one that must wait returns AckWaitCanceledError.
func TestSource_AckBacklogOversizedAckBytes(t *testing.T) {
	is := is.New(t)
	s := &Source{ackBytesLimit: 100}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waits := func(b int64) bool {
		err := s.admitAck(ctx, 1, b)
		var w *AckWaitCanceledError
		if err == nil {
			return false
		}
		is.True(cerrors.As(err, &w))
		return true
	}
	is.True(!waits(300)) // alone, above the cap
	is.True(!waits(300)) // a same-size Ack joins it: 300+300 <= 2*300
	is.True(waits(300))  // a third waits
	is.True(waits(10))   // a smaller Ack waits while the big one is held
	_, b := heldBytes(s)
	is.Equal(b, int64(600))
}

// TestSource_AckBacklogBytesReturnToZero is the release guards' test
// (source-ack-bytes-release-*). After every outcome of an admitted call, count
// and bytes are both zero; a failed persist leaves both held.
func TestSource_AckBacklogBytesReturnToZero(t *testing.T) {
	waitZero := func(t *testing.T, src *Source) {
		t.Helper()
		waitFor(t, 5*time.Second, func() bool { c, b := heldBytes(src); return c == 0 && b == 0 },
			"count and bytes did not both return to zero")
	}
	ctx := context.Background()
	pos := func(i int) []opencdc.Position { return sizedPositions(i, 3, 100) }

	t.Run("delivered", func(t *testing.T) {
		src, server := openBytesSource(ctx, t, flushEveryPersist(), 0, 0)
		startCountingReceiver(server, 0)
		is.New(t).NoErr(src.Ack(ctx, pos(0)))
		waitZero(t, src)
	})
	t.Run("io.EOF", func(t *testing.T) {
		src, _ := openBytesSource(ctx, t, flushEveryPersist(), 0, 0)
		src.stream = &faultySourceStream{SourceRunStreamClient: src.stream, failsLeft: 1 << 30, failErr: io.EOF}
		is.New(t).NoErr(src.Ack(ctx, pos(0)))
		waitZero(t, src)
	})
	t.Run("retries exhausted", func(t *testing.T) {
		src, _ := openBytesSource(ctx, t, flushEveryPersist(), 0, 0)
		src.stream = &faultySourceStream{SourceRunStreamClient: src.stream, failsLeft: 1 << 30, failErr: cerrors.New("broken")}
		src.deferredAckMaxRetries = 2
		src.deferredAckBackoffCap = time.Millisecond
		go func() { <-src.Errors() }() // the escalation is read, as the node does
		is.New(t).NoErr(src.Ack(ctx, pos(0)))
		waitZero(t, src)
	})
	t.Run("teardown drop", func(t *testing.T) {
		src, _ := openBytesSource(ctx, t, flushEveryPersist(), 0, 0) // nothing reads acks
		src.teardownFlushTimeout = 100 * time.Millisecond
		is.New(t).NoErr(src.Ack(ctx, pos(0)))
		_ = src.Teardown(ctx)
		waitZero(t, src)
	})
	t.Run("queue closed", func(t *testing.T) {
		src, _ := openBytesSource(ctx, t, flushEveryPersist(), 0, 0)
		src.ackMu.Lock()
		src.deferredAckClosed = true // onPersistFlushed skips and releases
		src.ackMu.Unlock()
		is.New(t).NoErr(src.Ack(ctx, pos(0)))
		waitZero(t, src)
	})
	t.Run("admitted but failed", func(t *testing.T) {
		src, _ := newTestSource(ctx, t, gomock.NewController(t)) // never opened
		is.New(t).True(src.Ack(ctx, pos(0)) != nil)
		waitZero(t, src)
	})
	t.Run("persist failure leaves both held", func(t *testing.T) {
		is := is.New(t)
		persister := newFailingWritePersister("test-connector-id", cerrors.New("store down"))
		src, srcMock := newTestSourceWithPersister(ctx, t, gomock.NewController(t), persister)
		// Already ran with this config: Open writes nothing, so the failing
		// store fails only the Acks below (#3813).
		src.Instance.LastActiveConfig = src.Instance.Config
		expectSourceOpen(src, srcMock)
		srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
			Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
		srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).
			Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
		is.NoErr(src.Open(ctx))
		errs := src.Errors()
		is.NoErr(src.Ack(ctx, pos(0)))
		persister.Flush(ctx)
		select {
		case <-errs:
		case <-time.After(3 * time.Second):
			t.Fatal("persist failure did not reach errs")
		}
		c, b := heldBytes(src)
		is.Equal(c, 3)
		is.Equal(b, int64(300))
	})
}

// TestSource_AckBacklogBytesAccountingProperty: at every step of random
// interleavings of admit, persist, persist failure, deliver, release, re-arm
// and stop, ackBytes and ackBacklog equal the sums over the held units and
// ackPendingBytes the sum over the pending ones. Outside a release or stop the
// bounds hold, and at the end everything is zero.
//
//nolint:gocyclo // a state machine: one branch per action
func TestSource_AckBacklogBytesAccountingProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		const capBytes, limit = 100, 12
		s := &Source{ackBytesLimit: capBytes, ackBacklogLimit: limit, Instance: &Instance{}}
		// A persister, so a parked admit reaches the flush path (the flush
		// itself is a no-op: the model never registers a Persist).
		s.Instance.Init(log.Nop(), frozenPersister(&inmemory.DB{}))
		s.testAckAccountingErr = func(msg string) { rt.Fatalf("accounting drift: %s", msg) }
		type unit struct {
			seq     uint64
			n       int
			b       int64
			durable bool
		}
		var held []unit // pending then queued, in admission order
		var rearms []func()
		var largestN int
		var largestB int64
		stopped := false
		relaxed := false // a release or stop admits past the bound for good (until drained)
		canceled, cancel := context.WithCancel(context.Background())
		cancel()

		check := func() {
			s.ackMu.Lock()
			defer s.ackMu.Unlock()
			var n int
			var b, pend, unreq int64
			for _, u := range held {
				n += u.n
				b += u.b
				if !u.durable {
					pend += u.b
					if u.seq > s.ackFlushReqSeq {
						unreq += u.b
					}
				}
			}
			if s.ackBacklog != n || s.ackBytes != b || s.ackPendingBytes != pend || s.ackUnrequestedBytes != unreq {
				rt.Fatalf("counters (%d, %d, pending %d, unrequested %d) != model (%d, %d, pending %d, unrequested %d)",
					s.ackBacklog, s.ackBytes, s.ackPendingBytes, s.ackUnrequestedBytes, n, b, pend, unreq)
			}
			if !relaxed {
				if s.ackBacklog > max(limit, largestN) || s.ackBytes > max(capBytes, 2*largestB) {
					rt.Fatalf("bound exceeded: %d positions, %d bytes", s.ackBacklog, s.ackBytes)
				}
			}
		}

		rt.Repeat(map[string]func(*rapid.T){
			"admit": func(rt *rapid.T) {
				n := rapid.IntRange(1, 4).Draw(rt, "n")
				b := int64(rapid.IntRange(n, 90).Draw(rt, "bytes"))
				if err := s.admitAck(canceled, n, b); err != nil {
					return // it would have waited
				}
				s.ackMu.Lock()
				s.nextAckSeq++
				seq := s.nextAckSeq
				s.pendingAcks = append(s.pendingAcks, pendingAck{seq: seq, positions: make([]opencdc.Position, n), bytes: b})
				s.ackPendingBytes += b
				s.ackUnrequestedBytes += b
				s.ackMu.Unlock()
				held = append(held, unit{seq: seq, n: n, b: b})
				largestN, largestB = max(largestN, n), max(largestB, b)
			},
			"persist ok": func(rt *rapid.T) {
				var pending []int
				for i, u := range held {
					if !u.durable {
						pending = append(pending, i)
					}
				}
				if len(pending) == 0 {
					return
				}
				at := rapid.IntRange(0, len(pending)-1).Draw(rt, "at")
				seq := held[pending[at]].seq
				s.onPersistFlushed(seq, nil)
				if stopped { // the queue is closed: durable units are released
					var rest []unit
					for _, u := range held {
						if u.seq > seq || u.durable {
							rest = append(rest, u)
						}
					}
					held = rest
					return
				}
				for i := range held {
					if held[i].seq <= seq {
						held[i].durable = true
					}
				}
			},
			"persist fails": func(rt *rapid.T) {}, // a failed persist changes no counter
			"deliver": func(rt *rapid.T) {
				s.ackMu.Lock()
				if len(s.deferredAckQueue) == 0 {
					s.ackMu.Unlock()
					return
				}
				u := s.deferredAckQueue[0]
				s.deferredAckQueue = s.deferredAckQueue[1:]
				s.releaseAckLocked(len(u.positions), u.bytes)
				s.ackMu.Unlock()
				for i, h := range held {
					if h.durable && h.b == u.bytes && h.n == len(u.positions) {
						held = append(held[:i], held[i+1:]...)
						break
					}
				}
			},
			"release": func(rt *rapid.T) {
				relaxed = true
				rearms = append(rearms, s.ReleaseAckWaiters())
			},
			"re-arm": func(rt *rapid.T) {
				if len(rearms) > 0 {
					rearms[0]()
					rearms = rearms[1:]
				}
			},
			"stop": func(rt *rapid.T) {
				s.FinalizeAckRelease()
				s.ackMu.Lock()
				s.deferredAckClosed = true
				s.ackMu.Unlock()
				stopped = true
				relaxed = true
			},
			"": func(rt *rapid.T) { check() },
		})

		s.ackFlushWg.Wait()
		// Drain: persist everything, deliver everything. Zero at the end.
		if len(held) > 0 {
			s.onPersistFlushed(held[len(held)-1].seq, nil)
		}
		s.ackMu.Lock()
		queue := s.deferredAckQueue
		s.deferredAckQueue = nil
		for _, u := range queue {
			s.releaseAckLocked(len(u.positions), u.bytes)
		}
		backlog, bytes, pend := s.ackBacklog, s.ackBytes, s.ackPendingBytes
		s.ackMu.Unlock()
		if backlog != 0 || bytes != 0 || pend != 0 {
			rt.Fatalf("not zero at the end: %d positions, %d bytes, %d pending", backlog, bytes, pend)
		}
	})
}

// TestSource_AckBacklogPendingBytes: ackPendingBytes is the bytes in
// pendingAcks, ackUnrequestedBytes the bytes registered since the last flush
// request, and no flush is requested when nothing is unrequested.
func TestSource_AckBacklogPendingBytes(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	// Frozen persister, nothing reads: units stay pending, then we flush by hand.
	persister := frozenPersister(&inmemory.DB{})
	src, _ := openBytesSource(ctx, t, persister, 0, 1000)

	for i := 0; i < 4; i++ {
		is.NoErr(src.Ack(ctx, sizedPositions(i, 1, 200)))
	}
	src.ackMu.Lock()
	is.Equal(src.ackPendingBytes, int64(800))
	is.Equal(src.ackUnrequestedBytes, int64(800))
	is.Equal(src.ackFlushReqSeq, uint64(0))
	src.ackMu.Unlock()

	// The fifth fits exactly (1000), so nothing waits and nothing is requested.
	is.NoErr(src.Ack(ctx, sizedPositions(4, 1, 200)))
	src.ackMu.Lock()
	is.True(!src.ackFlushOutstanding)
	is.Equal(src.ackFlushReqSeq, uint64(0))
	src.ackMu.Unlock()

	// The sixth waits on bytes: unrequested 1000 + 200 > 1000, so it requests.
	parked := make(chan error, 1)
	go func() { parked <- src.Ack(ctx, sizedPositions(5, 1, 200)) }()
	waitFor(t, 5*time.Second, func() bool {
		src.ackMu.Lock()
		defer src.ackMu.Unlock()
		return src.ackFlushReqSeq == 5 && src.ackUnrequestedBytes == 0
	}, "a waiter blocked on bytes did not request a flush")
	// The flush makes the five durable and queues them (nobody reads, so
	// they stay held): pending falls to zero and the waiter is still parked.
	waitFor(t, 5*time.Second, func() bool {
		src.ackMu.Lock()
		defer src.ackMu.Unlock()
		return src.ackPendingBytes == 0
	}, "the requested flush did not make the pending units durable")
	select {
	case err := <-parked:
		t.Fatalf("waiter admitted although delivery holds the bytes: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	src.FinalizeAckRelease()
	<-parked
}

// TestSource_AckBacklogSnapshotGate: a source that emits record k+1 only after
// ack k (a snapshot handoff) completes with positions above cap/2.
func TestSource_AckBacklogSnapshotGate(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	const size, calls = 600, 30 // above cap/2 for a 1,000 B cap
	// A real timer, not the frozen clock: the gate stops the source from
	// registering anything while it waits, so only the timer can flush.
	src, server := openBytesSource(ctx, t, NewPersister(log.Nop(), &inmemory.DB{}, 5*time.Millisecond, DefaultPersisterBundleCountThreshold), 0, 1000)
	recv := startCountingReceiver(server, 0)

	for i := 0; i < calls; i++ {
		done := make(chan error, 1)
		go func() { done <- src.Ack(ctx, sizedPositions(i, 1, size)) }()
		select {
		case err := <-done:
			is.NoErr(err)
		case <-time.After(5 * time.Second):
			src.FinalizeAckRelease()
			t.Fatalf("Ack %d wedged", i)
		}
		// The gate: the next record exists only once this ack reached the plugin.
		waitFor(t, 5*time.Second, func() bool { return recv.Load() >= int64(i+1) },
			"the gating ack never reached the plugin")
	}
	src.teardownFlushTimeout = time.Second
	is.NoErr(src.Teardown(ctx))
}

// TestSource_AckBacklogByteCapPinned pins the throughput floor: at 50 tables the
// cap admits at least three persister bundles. The 200-table figure is logged.
func TestSource_AckBacklogByteCapPinned(t *testing.T) {
	at50 := DefaultSourceAckBacklogBytes / len(postgresPosition(50))
	t.Logf("positions admitted at 128 MiB: 50 tables %d, 200 tables %d",
		at50, DefaultSourceAckBacklogBytes/len(postgresPosition(200)))
	if at50 < 3*DefaultPersisterBundleCountThreshold {
		t.Fatalf("the byte cap admits %d positions at 50 tables, under 3 persister bundles (%d)",
			at50, 3*DefaultPersisterBundleCountThreshold)
	}
}

// TestSource_AckBacklogBytesUnderflowHeals: a subtraction below zero clamps to
// zero and reports; a residue at an empty count is zeroed and reports.
func TestSource_AckBacklogBytesUnderflowHeals(t *testing.T) {
	is := is.New(t)
	src, _ := newTestSource(context.Background(), t, gomock.NewController(t))
	var msgs []string
	src.testAckAccountingErr = func(msg string) { msgs = append(msgs, msg) }

	src.ackMu.Lock()
	src.ackBacklog, src.ackBytes = 2, 5
	src.releaseAckLocked(1, 10) // injected drift: more bytes out than in
	is.Equal(src.ackBytes, int64(0))
	is.Equal(len(msgs), 1)
	is.True(src.ackAccountingErrLogged) // logged, once per source

	src.ackBacklog, src.ackBytes, src.ackPendingBytes = 1, 7, 3
	src.releaseAckLocked(1, 0) // count is zero with bytes left over
	is.Equal(src.ackBytes, int64(0))
	is.Equal(src.ackPendingBytes, int64(0))
	is.Equal(len(msgs), 2)

	src.ackBacklog = 0
	src.releaseAckLocked(1, 0) // count underflow
	is.Equal(src.ackBacklog, 0)
	is.Equal(len(msgs), 3)
	src.ackMu.Unlock()

	// onPersistFlushed: a unit on the unrequested side (seq > ackFlushReqSeq)
	// that holds more bytes than ackUnrequestedBytes is drift. It must be
	// reported through the coded path, not clamped silently.
	msgs = nil
	src.ackMu.Lock()
	src.ackFlushReqSeq = 0
	src.ackUnrequestedBytes = 5
	src.ackPendingBytes = 10
	src.ackBacklog, src.ackBytes = 1, 10
	src.pendingAcks = []pendingAck{{seq: 1, positions: make([]opencdc.Position, 1), bytes: 10}}
	src.deferredAckClosed = true // release instead of queueing for delivery
	src.ackMu.Unlock()
	src.onPersistFlushed(1, nil)
	src.ackMu.Lock()
	is.Equal(src.ackUnrequestedBytes, int64(0))
	src.ackMu.Unlock()
	is.True(len(msgs) >= 1)
	is.Equal(msgs[0], "unrequested bytes went below zero")
}

// TestSource_AckBacklogBytesGauge: the held-bytes gauge follows the counter and
// the cap and flush-on-wait gauges are set from the accessors admission reads.
func TestSource_AckBacklogBytesGauge(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src, server := openBytesSource(ctx, t, flushEveryPersist(), 0, 12345)
	r := startReceiver(server, 0)
	is.NoErr(src.Ack(ctx, sizedPositions(0, 2, 100)))
	_, b := heldBytes(src)
	is.Equal(b, int64(200))
	is.Equal(src.ackBytesCap(), int64(12345))
	is.True(src.ackFlushOnWait())
	close(r.gate)
	waitFor(t, 5*time.Second, func() bool { c, b := heldBytes(src); return c == 0 && b == 0 }, "bytes not released")
	is.NoErr(src.Teardown(ctx))
}

// TestSource_ReleaseAndRearmBytes: a stop's release admits an Ack parked on
// bytes (and still counts its bytes), and re-arm restores the byte bound.
func TestSource_ReleaseAndRearmBytes(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src, server := openBytesSource(ctx, t, flushEveryPersist(), 0, 300)
	r := startReceiver(server, 0) // closed gate: nothing drains

	fillBytesCap(t, src, 3)
	parked := make(chan error, 1)
	go func() { parked <- src.Ack(ctx, sizedPositions(3, 1, 100)) }()
	select {
	case err := <-parked:
		t.Fatalf("Ack was admitted past the byte cap: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	rearm := src.ReleaseAckWaiters()
	select {
	case err := <-parked:
		is.NoErr(err)
	case <-time.After(2 * time.Second):
		t.Fatal("the release did not wake an Ack parked on bytes")
	}
	_, b := heldBytes(src)
	is.Equal(b, int64(400)) // counted while released

	rearm()
	again := make(chan error, 1)
	go func() { again <- src.Ack(ctx, sizedPositions(6, 1, 100)) }()
	select {
	case err := <-again:
		t.Fatalf("the byte bound was not restored by the re-arm: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	src.FinalizeAckRelease()
	<-again
	close(r.gate)
	src.teardownFlushTimeout = time.Second
	_ = src.Teardown(ctx)
}

// TestSource_OverlappingStopsKeepReleaseBytes: with an Ack parked on bytes, stop
// A failing and re-arming must not re-park what stop B released, in both orders.
func TestSource_OverlappingStopsKeepReleaseBytes(t *testing.T) {
	for _, order := range []string{"A-rearms-first", "B-rearms-first"} {
		t.Run(order, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			src, server := openBytesSource(ctx, t, flushEveryPersist(), 0, 300)
			r := startReceiver(server, 0)

			fillBytesCap(t, src, 3)
			rearmA := src.ReleaseAckWaiters()
			rearmB := src.ReleaseAckWaiters()
			if order == "A-rearms-first" {
				rearmA()
			} else {
				rearmB()
			}
			admitted := make(chan error, 1)
			go func() { admitted <- src.Ack(ctx, sizedPositions(3, 1, 100)) }()
			select {
			case err := <-admitted:
				is.NoErr(err)
			case <-time.After(2 * time.Second):
				t.Fatal("an Ack parked on bytes re-parked although one stop still holds its release")
			}
			rearmA()
			rearmB()
			close(r.gate)
			src.teardownFlushTimeout = time.Second
			_ = src.Teardown(ctx)
		})
	}
}

// TestSource_TeardownReleasesAckParkedOnBytes: Teardown finalizes the release
// first, so an Ack parked on bytes cannot hold it up, and its flush goroutine is
// joined.
func TestSource_TeardownReleasesAckParkedOnBytes(t *testing.T) {
	ctx := context.Background()
	src, _ := openBytesSource(ctx, t, frozenPersister(&inmemory.DB{}), 0, 300)
	src.teardownFlushTimeout = 200 * time.Millisecond

	fillBytesCap(t, src, 3)
	parked := make(chan error, 1)
	go func() { parked <- src.Ack(ctx, sizedPositions(3, 1, 100)) }()
	time.Sleep(50 * time.Millisecond)

	tdDone := make(chan error, 1)
	go func() { tdDone <- src.Teardown(ctx) }()
	select {
	case <-parked:
	case <-time.After(3 * time.Second):
		t.Fatal("Teardown did not release the Ack parked on bytes")
	}
	select {
	case <-tdDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Teardown did not finish within its budget")
	}
}

// TestSource_AckBacklogBoundedWhilePersistFailsBytes: with the store refusing
// writes, bytes stay held and bounded, and a failing store gets at most one flush
// request per registered Ack, none while delivery holds the bytes.
func TestSource_AckBacklogBoundedWhilePersistFailsBytes(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	persister := newFailingWritePersister("test-connector-id", cerrors.New("store down"))
	src, srcMock := newTestSourceWithPersister(ctx, t, gomock.NewController(t), persister)
	// Already ran with this config: Open writes nothing, so the failing
	// store fails only the Acks below (#3813).
	src.Instance.LastActiveConfig = src.Instance.Config
	src.ackBytesLimit = 600
	expectSourceOpen(src, srcMock)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
	is.NoErr(src.Open(ctx))

	is.NoErr(src.Ack(ctx, sizedPositions(0, 3, 100)))
	is.NoErr(src.Ack(ctx, sizedPositions(3, 3, 100)))
	parked := make(chan error, 1)
	go func() { parked <- src.Ack(ctx, sizedPositions(6, 3, 100)) }()
	select {
	case err := <-parked:
		t.Fatalf("Ack admitted past the byte cap while persists fail: %v", err)
	case <-time.After(300 * time.Millisecond): // many flush periods; one request only
	}
	src.ackMu.Lock()
	is.True(src.ackBytes <= 600)
	is.Equal(src.ackFlushReqSeq, uint64(2)) // one request, covering the two registered Acks
	src.ackMu.Unlock()

	errs := src.Errors()
	select {
	case err := <-errs:
		is.True(err != nil)
	case <-time.After(3 * time.Second):
		t.Fatal("the persist failure did not reach errs")
	}
	src.FinalizeAckRelease()
	<-parked
}

// BenchmarkSource_AckAdmissionBatch measures admission for an 8,192-position
// Ack, so the one pass over the slice headers that sums bytes is measured.
func BenchmarkSource_AckAdmissionBatch(b *testing.B) {
	s := &Source{}
	ctx := context.Background()
	p := make([]opencdc.Position, 8192)
	for i := range p {
		p[i] = opencdc.Position("0123456789abcdef")
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var sum int64
		for _, pos := range p {
			sum += int64(len(pos))
		}
		if err := s.admitAck(ctx, len(p), sum); err != nil {
			b.Fatal(err)
		}
		s.ackMu.Lock()
		s.releaseAckLocked(len(p), sum)
		s.ackMu.Unlock()
	}
}

// TestSource_AckParkedDuringOutstandingFlushIsWoken is the test of
// source-ack-flush-done-wakes (#3667). A flush returns and its bytes are
// delivered and released, but its flushOnWait goroutine has not yet cleared the
// outstanding mark. The Ack goroutine fills the cap again with units registered
// after that flush's request and parks: it is refused a request because one is
// outstanding. Nothing releases bytes any more (the persister is frozen), so
// only clearing the mark can wake it.
func TestSource_AckParkedDuringOutstandingFlushIsWoken(t *testing.T) {
	ctx := context.Background()
	const size, fit = 100, 3
	src, server := openBytesSource(ctx, t, frozenPersister(&inmemory.DB{}), 0, fit*size)
	startCountingReceiver(server, 0)

	returned := make(chan struct{}) // the first flush has returned
	hold := make(chan struct{})     // closed to let flushOnWait clear its mark
	var once sync.Once
	src.testAckFlushReturned = func() {
		once.Do(func() {
			close(returned)
			<-hold
		})
	}

	var admitted atomic.Int64
	done := make(chan error, 1)
	go func() {
		// 3 fill the cap; the 4th parks and requests the flush; once it is
		// delivered the 4th..6th fill the cap again; the 7th parks while the
		// first flush is still marked outstanding.
		for i := 0; i < 7; i++ {
			if err := src.Ack(ctx, sizedPositions(i, 1, size)); err != nil {
				done <- err
				return
			}
			admitted.Add(1)
			if i == 5 {
				<-returned // the flush is back, its mark is not cleared
			}
		}
		done <- nil
	}()
	waitFor(t, 10*time.Second, func() bool {
		src.ackMu.Lock()
		defer src.ackMu.Unlock()
		return admitted.Load() == 6 && src.ackWaiters == 1 && src.ackFlushOutstanding
	}, "the 7th Ack did not park behind the outstanding flush")
	close(hold)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		src.FinalizeAckRelease()
		t.Fatal("Ack stayed parked after the outstanding flush finished (lost wake-up)")
	}
	src.teardownFlushTimeout = time.Second
	if err := src.Teardown(ctx); err != nil {
		t.Fatal(err)
	}
}
