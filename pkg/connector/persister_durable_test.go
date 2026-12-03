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
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// Tests for #3470 (docs/design-documents/20261202-durable-state-commits.md).
//
// The persister's half of the durability contract: an upstream ack (the
// persister callback receiving nil) follows a Commit that returned nil. The
// store's half, that a Commit which returned is on stable storage, is the
// conduit-commons stores' (v0.14.0 and later) and is not tested here.
//
// crashDB models a power loss without depending on any store internals: a
// transaction's writes become part of the state a restart would restore only
// when its Commit returns nil. restore() is that state.

// crashDB is a database.DB that keeps committed state apart from the writes
// of open transactions.
type crashDB struct {
	mu        sync.Mutex
	committed map[string][]byte

	// commitEntered is closed when the first Commit starts; commitGate, when
	// non-nil, blocks every Commit until it is closed (a crash can be taken
	// while the commit is in flight).
	commitEntered chan struct{}
	enteredOnce   sync.Once
	commitGate    chan struct{}
	// commitErr, when set, is returned by Commit with nothing applied (an
	// fsync-style failure).
	commitErr error
}

type crashTxn struct {
	db      *crashDB
	pending map[string][]byte
}

type crashTxnKey struct{}

func newCrashDB() *crashDB {
	return &crashDB{committed: map[string][]byte{}, commitEntered: make(chan struct{})}
}

func (d *crashDB) NewTransaction(ctx context.Context, _ bool) (database.Transaction, context.Context, error) {
	tx := &crashTxn{db: d, pending: map[string][]byte{}}
	return tx, context.WithValue(ctx, crashTxnKey{}, tx), nil
}

func (d *crashDB) Set(ctx context.Context, key string, value []byte) error {
	if tx, ok := ctx.Value(crashTxnKey{}).(*crashTxn); ok {
		tx.pending[key] = append([]byte(nil), value...)
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.committed[key] = append([]byte(nil), value...)
	return nil
}

func (d *crashDB) Get(_ context.Context, key string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.committed[key]
	if !ok {
		return nil, database.ErrKeyNotExist
	}
	return v, nil
}

func (d *crashDB) GetKeys(_ context.Context, prefix string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var keys []string
	for k := range d.committed {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func (d *crashDB) Close() error                 { return nil }
func (d *crashDB) Ping(_ context.Context) error { return nil }

func (t *crashTxn) Commit() error {
	t.db.enteredOnce.Do(func() { close(t.db.commitEntered) })
	if t.db.commitGate != nil {
		<-t.db.commitGate
	}
	if t.db.commitErr != nil {
		return t.db.commitErr
	}
	t.db.mu.Lock()
	for k, v := range t.pending {
		t.db.committed[k] = v
	}
	t.db.mu.Unlock()
	return nil
}

func (t *crashTxn) Discard() { t.pending = nil }

// restore returns the state a restart after a power loss at this instant
// would see: only what a Commit returned nil for.
func (d *crashDB) restore() database.DB {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := &inmemory.DB{}
	for k, v := range d.committed {
		_ = r.Set(context.Background(), k, v)
	}
	return r
}

// restoredPosition is the source position a restart would resume from, or ""
// when nothing was committed for id.
func restoredPosition(t *testing.T, d *crashDB, id string) string {
	t.Helper()
	inst, err := NewStore(d.restore(), log.Nop()).Get(context.Background(), id)
	if cerrors.Is(err, database.ErrKeyNotExist) {
		return ""
	}
	is.New(t).NoErr(err)
	return string(inst.State.(SourceState).Position)
}

func durableTestConn(id string, pos int) *Instance {
	return &Instance{
		ID:    id,
		Type:  TypeSource,
		State: SourceState{Position: opencdc.Position(fmt.Sprintf("pos-%06d", pos))},
	}
}

// TestPersister_AckedPositionsSurviveCrash: no upstream ack is released
// before the Commit that covers it returned (invariants 1, 2, 3 and 5).
//
// Case A takes the crash while a Commit is blocked: nothing may be acked,
// because a restart now restores no position. Then, over several flushes, the
// state a crash taken inside each ack would restore must already hold the
// acked position. Case B is a Commit that fails (an fsync error): the
// callback gets the coded error and no ack is released.
//
// It fails on a persister that releases the ack without waiting for the
// commit (see the guard in writeAttempt).
func TestPersister_AckedPositionsSurviveCrash(t *testing.T) {
	t.Run("crash while commit is blocked", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		db := newCrashDB()
		db.commitGate = make(chan struct{})
		p := NewPersister(log.Nop(), db, time.Hour, 1000)

		var mu sync.Mutex
		var acked []string
		acks := make(chan struct{}, 1)
		conn := durableTestConn("src", 1)
		is.NoErr(p.Persist(ctx, conn, 1, func(err error) {
			if err == nil {
				mu.Lock()
				acked = append(acked, string(conn.State.(SourceState).Position))
				mu.Unlock()
			}
			acks <- struct{}{}
		}))
		p.Flush(ctx)

		select {
		case <-db.commitEntered:
		case <-acks:
			t.Fatal("an ack was released without any commit")
		case <-time.After(5 * time.Second):
			t.Fatal("the persister never committed")
		}
		// Give a persister that acks without waiting for Commit time to do so.
		select {
		case <-acks:
			t.Fatal("an ack was released while the commit was still in flight")
		case <-time.After(100 * time.Millisecond):
		}

		// The crash: the restart sees only what Commit returned nil for.
		mu.Lock()
		ackedAtCrash := append([]string(nil), acked...)
		mu.Unlock()
		restored := restoredPosition(t, db, "src")
		for _, a := range ackedAtCrash {
			is.True(restored >= a) // an acked position is older than the restored one
		}
		is.Equal(len(ackedAtCrash), 0)
		is.Equal(restored, "")

		close(db.commitGate)
		select {
		case <-acks:
		case <-time.After(5 * time.Second):
			t.Fatal("no callback after the commit returned")
		}
		p.Wait()
		is.Equal(restoredPosition(t, db, "src"), "pos-000001")
	})

	t.Run("every ack is covered by a returned commit", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		db := newCrashDB()
		p := NewPersister(log.Nop(), db, time.Hour, 1000)

		const flushes = 5
		for i := 1; i <= flushes; i++ {
			conn := durableTestConn("src", i)
			want := string(conn.State.(SourceState).Position)
			done := make(chan struct{})
			var restoredAtAck string
			is.NoErr(p.Persist(ctx, conn, 1, func(err error) {
				defer close(done)
				if err != nil {
					t.Errorf("unexpected flush error: %v", err)
					return
				}
				// The crash taken at the instant the ack is released.
				restoredAtAck = restoredPosition(t, db, "src")
			}))
			p.Flush(ctx)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("no callback after flush")
			}
			is.True(restoredAtAck >= want) // acked position was committed first
		}
		p.Wait()
	})

	t.Run("failed commit releases no ack", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		db := newCrashDB()
		db.commitErr = cerrors.New("fsync: input/output error")
		p := NewPersister(log.Nop(), db, time.Hour, 1000)

		got := make(chan error, 1)
		is.NoErr(p.Persist(ctx, durableTestConn("src", 1), 1, func(err error) { got <- err }))
		p.Flush(ctx)
		var err error
		select {
		case err = <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("no callback after flush")
		}
		p.Wait()

		is.True(err != nil) // no nil callback, so no ack
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, CodeConnectorStatePersistFailed)
		is.True(strings.Contains(err.Error(), "fsync"))
		is.Equal(restoredPosition(t, db, "src"), "") // nothing restored either
	})
}
