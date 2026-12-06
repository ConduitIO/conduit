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

// Package writelock is a keyed mutex for config writes: one lock per key
// (a pipeline ID), taken with a context and a bounded wait, reference-counted
// so a key nobody holds or wants takes no memory.
//
// It exists to make a writer's checks and its write one step with respect to
// every other writer of the same pipeline (#2992, design document
// 20261203-serialized-config-writes). A caller that reads a pipeline, tests
// it, and then writes, must hold the lock from before the first read it acts
// on until its last write, including any rollback, has finished.
//
// The lock is process-local memory. It is not a clustering primitive and does
// not exclude a second Conduit process on the same store. A crash releases it.
//
// # Lock order
//
// This package imports nothing of the engine, so it can sit at the top of the
// order for every caller: writelock, then the DB transaction, then the
// lifecycle's mutation mark, then the services' own mutexes. A caller holds at
// most one key at a time. Lock never blocks on anything but the key's holder,
// the context and the wait bound, so a cycle that slipped through ends in
// ErrBusy and not in a hang.
package writelock

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
)

// DefaultWait is how long Lock waits for a held key before it gives up. Writes
// hold the lock across store writes (and, for a connector delete, the plugin's
// delete hook), which are milliseconds; five seconds is long enough that two
// ordinary near-simultaneous calls both succeed and short enough that a stuck
// holder is reported, not queued behind.
const DefaultWait = 5 * time.Second

// ErrBusy is the sentinel a *BusyError wraps: the key stayed held for the whole
// wait.
var ErrBusy = cerrors.New("another change to the pipeline is in progress")

// BusyError is returned by Lock when the key stayed held for the whole wait.
// It satisfies errors.Is(err, ErrBusy).
type BusyError struct {
	// Key is the key that was held.
	Key string
	// HeldBy is the op the holder passed to Lock, "" if it was released
	// while the error was built.
	HeldBy string
	// Wait is the bound that elapsed.
	Wait time.Duration
}

func (e *BusyError) Error() string {
	if e.HeldBy == "" {
		return fmt.Sprintf("%v: %q was still held after %v", ErrBusy, e.Key, e.Wait)
	}
	return fmt.Sprintf("%v: %q was still held by %s after %v", ErrBusy, e.Key, e.HeldBy, e.Wait)
}

// Is reports whether target is ErrBusy.
func (e *BusyError) Is(target error) bool { return target == ErrBusy }

// Locks is a set of keyed locks. The zero value is not usable: use New.
type Locks struct {
	wait time.Duration
	// timer returns a channel that fires after d and a stop for it. Tests
	// replace it; production uses time.Timer.
	timer func(d time.Duration) (<-chan time.Time, func())

	mu sync.Mutex
	m  map[string]*entry
}

// entry is one key's lock. refs, held and holder are guarded by Locks.mu; slot
// is a one-slot semaphore: a send takes the lock, a receive releases it.
type entry struct {
	slot chan struct{}
	refs int // holder plus every goroutine in Lock for this key
	// waiting is the number of goroutines blocked behind the holder.
	waiting int
	held    bool
	holder  string
}

// Option configures New.
type Option func(*Locks)

// WithWait sets the bound Lock waits for a held key. d <= 0 means DefaultWait.
func WithWait(d time.Duration) Option {
	return func(l *Locks) {
		if d > 0 {
			l.wait = d
		}
	}
}

// New returns an empty set of locks.
func New(opts ...Option) *Locks {
	l := &Locks{
		wait: DefaultWait,
		timer: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTimer(d)
			return t.C, func() { t.Stop() }
		},
		m: make(map[string]*entry),
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

// Lock takes the lock for key and returns the function that releases it. op
// names the caller for the error a waiter gets and for diagnostics.
//
// It waits for the current holder at most the configured bound and never past
// ctx: it returns a *BusyError (errors.Is(err, ErrBusy)) when the bound
// elapses and ctx.Err() when ctx ends first, holding nothing in both cases. An
// already ended ctx is refused even when the key is free.
//
// unlock is idempotent, so it is safe to defer and also call early. Waiters are
// served in no particular order.
func (l *Locks) Lock(ctx context.Context, key, op string) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	l.mu.Lock()
	e := l.m[key]
	if e == nil {
		e = &entry{slot: make(chan struct{}, 1)}
		l.m[key] = e
	}
	e.refs++
	l.mu.Unlock()

	select {
	case e.slot <- struct{}{}:
	default:
		// Held: wait, bounded.
		fired, stop := l.timer(l.wait)
		defer stop()
		l.mu.Lock()
		e.waiting++
		l.mu.Unlock()
		defer func() {
			l.mu.Lock()
			e.waiting--
			l.mu.Unlock()
		}()
		select {
		case e.slot <- struct{}{}:
		case <-ctx.Done():
			l.drop(key, e)
			return nil, ctx.Err()
		case <-fired:
			l.mu.Lock()
			berr := &BusyError{Key: key, HeldBy: e.holder, Wait: l.wait}
			l.mu.Unlock()
			l.drop(key, e)
			return nil, berr
		}
	}

	l.mu.Lock()
	e.held, e.holder = true, op
	l.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			e.held, e.holder = false, ""
			l.mu.Unlock()
			<-e.slot
			l.drop(key, e)
		})
	}, nil
}

// drop gives up one reference to e and forgets the key when it was the last.
func (l *Locks) drop(key string, e *entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.refs--; e.refs == 0 {
		delete(l.m, key)
	}
}

// Waiters reports how many callers are blocked in Lock behind the holder of
// key. It is for tests and diagnostics.
func (l *Locks) Waiters(key string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.m[key]; e != nil {
		return e.waiting
	}
	return 0
}

// Len reports how many keys are held or waited for. It is for tests: a set
// nobody uses is empty.
func (l *Locks) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.m)
}
