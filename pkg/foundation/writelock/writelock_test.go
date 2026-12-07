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

package writelock

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/matryer/is"
)

// fakeClock lets a test fire the wait bound itself, so no test depends on the
// wall clock.
type fakeClock struct {
	mu     sync.Mutex
	timers []chan time.Time
	asked  []time.Duration
}

func (c *fakeClock) timer(d time.Duration) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timers = append(c.timers, ch)
	c.asked = append(c.asked, d)
	return ch, func() {}
}

func (c *fakeClock) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// fireAll fires every timer started so far.
func (c *fakeClock) fireAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.timers {
		select {
		case ch <- time.Time{}:
		default:
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; !cond(); i++ {
		if i > 50_000_000 {
			t.Fatalf("gave up waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func TestLock_ExcludesOneKey(t *testing.T) {
	is := is.New(t)
	l := New()
	ctx := context.Background()

	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := l.Lock(ctx, "p", "op")
			if err != nil {
				t.Error(err)
				return
			}
			n := inside.Add(1)
			for {
				m := maxInside.Load()
				if n <= m || maxInside.CompareAndSwap(m, n) {
					break
				}
			}
			runtime.Gosched()
			inside.Add(-1)
			unlock()
		}()
	}
	wg.Wait()
	is.Equal(maxInside.Load(), int32(1))
	is.Equal(l.Len(), 0)
}

func TestLock_DoesNotExcludeOtherKeys(t *testing.T) {
	is := is.New(t)
	l := New()
	ctx := context.Background()

	unlockA, err := l.Lock(ctx, "a", "op")
	is.NoErr(err)
	defer unlockA()
	// b is free while a is held: Lock returns without waiting.
	unlockB, err := l.Lock(ctx, "b", "op")
	is.NoErr(err)
	unlockB()
}

func TestLock_WaiterWakesWhenHolderReleases(t *testing.T) {
	is := is.New(t)
	l := New()
	ctx := context.Background()

	unlock, err := l.Lock(ctx, "p", "first")
	is.NoErr(err)

	got := make(chan error, 1)
	go func() {
		u, err := l.Lock(ctx, "p", "second")
		if err == nil {
			u()
		}
		got <- err
	}()
	waitFor(t, "the second writer to queue", func() bool { return l.Waiters("p") == 1 })
	select {
	case err := <-got:
		t.Fatalf("the second writer got the lock while the first held it: %v", err)
	default:
	}
	unlock()
	is.NoErr(<-got)
	is.Equal(l.Len(), 0)
}

func TestLock_RefusedAfterTheBound(t *testing.T) {
	is := is.New(t)
	clock := &fakeClock{}
	l := New(WithWait(5 * time.Second))
	l.timer = clock.timer
	ctx := context.Background()

	unlock, err := l.Lock(ctx, "p", "connectors.Delete")
	is.NoErr(err)

	got := make(chan error, 1)
	go func() {
		_, err := l.Lock(ctx, "p", "processors.Create")
		got <- err
	}()
	waitFor(t, "the waiter to start its timer", func() bool { return clock.count() == 1 })
	is.Equal(clock.asked[0], 5*time.Second)
	clock.fireAll()

	err = <-got
	is.True(cerrors.Is(err, ErrBusy))
	var busy *BusyError
	is.True(cerrors.As(err, &busy))
	is.Equal(busy.HeldBy, "connectors.Delete")
	is.Equal(busy.Key, "p")

	// The refused waiter holds nothing and left no reference: the holder is
	// still the only one, and the key is forgotten once it releases.
	is.Equal(l.Waiters("p"), 0)
	unlock()
	is.Equal(l.Len(), 0)

	// And the key is usable again.
	u, err := l.Lock(ctx, "p", "again")
	is.NoErr(err)
	u()
}

func TestLock_ContextEndsWhileWaiting(t *testing.T) {
	is := is.New(t)
	l := New()

	unlock, err := l.Lock(context.Background(), "p", "holder")
	is.NoErr(err)

	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, err := l.Lock(ctx, "p", "waiter")
		got <- err
	}()
	waitFor(t, "the waiter to queue", func() bool { return l.Waiters("p") == 1 })
	cancel()
	is.True(cerrors.Is(<-got, context.Canceled))
	is.Equal(l.Waiters("p"), 0)

	unlock()
	is.Equal(l.Len(), 0)
}

func TestLock_EndedContextIsRefusedEvenWhenFree(t *testing.T) {
	is := is.New(t)
	l := New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := l.Lock(ctx, "p", "op")
	is.True(cerrors.Is(err, context.Canceled))
	is.Equal(l.Len(), 0)
}

func TestLock_UnlockIsIdempotent(t *testing.T) {
	is := is.New(t)
	l := New()
	ctx := context.Background()

	unlock, err := l.Lock(ctx, "p", "op")
	is.NoErr(err)
	unlock()
	// A second unlock must not release a lock a later holder took.
	next, err := l.Lock(ctx, "p", "next")
	is.NoErr(err)
	unlock()

	got := make(chan error, 1)
	clock := &fakeClock{}
	l.timer = clock.timer
	go func() {
		_, err := l.Lock(ctx, "p", "third")
		got <- err
	}()
	waitFor(t, "the third writer to wait", func() bool { return clock.count() == 1 })
	clock.fireAll()
	is.True(cerrors.Is(<-got, ErrBusy)) // still held by next
	next()
	is.Equal(l.Len(), 0)
}

func TestLock_ReleasedWhenTheHolderPanics(t *testing.T) {
	is := is.New(t)
	l := New()
	ctx := context.Background()

	func() {
		defer func() { _ = recover() }()
		unlock, err := l.Lock(ctx, "p", "op")
		is.NoErr(err)
		defer unlock()
		panic("boom")
	}()

	u, err := l.Lock(ctx, "p", "after")
	is.NoErr(err)
	u()
	is.Equal(l.Len(), 0)
}

// A heavy mix of holders, waiters that give up and waiters that get the lock
// leaves no reference behind.
func TestLock_StressLeavesNoReferences(t *testing.T) {
	is := is.New(t)
	l := New()

	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := string(rune('a' + (g+i)%3))
				ctx, cancel := context.WithCancel(context.Background())
				if (g+i)%5 == 0 {
					cancel() // some callers give up immediately
				}
				if unlock, err := l.Lock(ctx, key, "op"); err == nil {
					runtime.Gosched()
					unlock()
				}
				cancel()
			}
		}(g)
	}
	wg.Wait()
	is.Equal(l.Len(), 0)
}
