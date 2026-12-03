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
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/badger"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// Regression tests for #2953: a flush that does not fit in one transaction
// used to fail the connectors whose writes crossed the store's transaction
// limit (always the last ones by ID, on every flush). It must split across
// transactions instead, keeping each connector's write atomic.

var errTxnTooBigInjected = cerrors.New("Txn is too big to fit into one request")

// limitedTxnDB models badger's transaction size limit with an injectable
// byte budget: a Set that would take the transaction past maxTxnBytes fails
// with errTxnTooBigInjected and is not applied, and the transaction stays
// usable, exactly like badger's ErrTxnTooBig. It also records the order of
// commits so tests can check what a crash between two of them leaves behind.
type limitedTxnDB struct {
	database.DB
	maxTxnBytes int
	// maxCommits, if > 0, makes every NewTransaction after that many commits
	// fail, which stands in for the process dying between two transactions:
	// nothing after the last commit reaches the store.
	maxCommits int

	mu      sync.Mutex
	used    map[database.Transaction]int
	commits [][]string // keys written by each committed transaction
	pending map[database.Transaction][]string
	events  []string // "commit" entries, and whatever tests append
}

type limitedTxn struct {
	database.Transaction
	db *limitedTxnDB
}

type limitedTxnKey struct{}

func newLimitedTxnDB(maxTxnBytes int) *limitedTxnDB {
	return &limitedTxnDB{
		DB:          &inmemory.DB{},
		maxTxnBytes: maxTxnBytes,
		used:        map[database.Transaction]int{},
		pending:     map[database.Transaction][]string{},
	}
}

func (d *limitedTxnDB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	d.mu.Lock()
	if d.maxCommits > 0 && len(d.commits) >= d.maxCommits {
		d.mu.Unlock()
		return nil, ctx, cerrors.New("injected: process died before this transaction")
	}
	d.mu.Unlock()
	tx, txCtx, err := d.DB.NewTransaction(ctx, update)
	if err != nil {
		return nil, ctx, err
	}
	w := &limitedTxn{Transaction: tx, db: d}
	return w, context.WithValue(txCtx, limitedTxnKey{}, w), nil
}

func (d *limitedTxnDB) Set(ctx context.Context, key string, value []byte) error {
	if tx, ok := ctx.Value(limitedTxnKey{}).(*limitedTxn); ok {
		d.mu.Lock()
		if d.used[tx]+len(value) > d.maxTxnBytes {
			d.mu.Unlock()
			return errTxnTooBigInjected
		}
		d.used[tx] += len(value)
		d.pending[tx] = append(d.pending[tx], key)
		d.mu.Unlock()
	}
	return d.DB.Set(ctx, key, value)
}

func (t *limitedTxn) Commit() error {
	if err := t.Transaction.Commit(); err != nil {
		return err
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.commits = append(t.db.commits, t.db.pending[t])
	t.db.events = append(t.db.events, "commit")
	delete(t.db.pending, t)
	return nil
}

func (t *limitedTxn) Discard() {
	t.Transaction.Discard()
	t.db.mu.Lock()
	delete(t.db.pending, t)
	t.db.mu.Unlock()
}

func (d *limitedTxnDB) commitCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.commits)
}

// splitConn builds a source connector whose stored value is about size bytes.
func splitConn(id string, size int, fill byte) *Instance {
	return &Instance{
		ID:    id,
		Type:  TypeSource,
		State: SourceState{Position: opencdc.Position(bytes.Repeat([]byte{fill}, size))},
	}
}

// storedValueSize returns the size of the value the store writes for conn,
// so the tests can set a limit that fits a known number of connectors.
func storedValueSize(t *testing.T, conn *Instance) int {
	t.Helper()
	probe := &limitedTxnDB{DB: &inmemory.DB{}, maxTxnBytes: 1 << 30, used: map[database.Transaction]int{}, pending: map[database.Transaction][]string{}}
	is := is.New(t)
	set, err := NewStore(probe, log.Nop()).PrepareSet(conn.ID, conn)
	is.NoErr(err)
	is.NoErr(set(context.Background()))
	raw, err := probe.DB.Get(context.Background(), storeKeyPrefix+conn.ID)
	is.NoErr(err)
	return len(raw)
}

// TestPersister_OversizedBatchIsSplit: six connectors, two fit per
// transaction. On main the last four failed with "Txn is too big". Now all six
// commit, in several transactions, and every callback runs only after the
// last commit (invariant 1: no ack is released while part of the flush is
// still unwritten).
func TestPersister_OversizedBatchIsSplit(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Nop()

	const size = 1000
	one := storedValueSize(t, splitConn("conn-0", size, 'a'))
	db := newLimitedTxnDB(2*one + one/2) // room for two, not three
	persister := NewPersister(logger, db, time.Hour, 100)

	const conns = 6
	var cbMu sync.Mutex
	cbSawCommits := map[string]int{}
	waits := make([]func() error, conns)
	for i := range conns {
		id := fmt.Sprintf("conn-%d", i)
		inner, wait := collectCallback(t)
		waits[i] = wait
		cb := func(err error) {
			cbMu.Lock()
			cbSawCommits[id] = db.commitCount()
			cbMu.Unlock()
			inner(err)
		}
		is.NoErr(persister.Persist(ctx, splitConn(id, size, byte('a'+i)), 1, cb))
	}
	persister.Flush(ctx)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 10*time.Second))

	store := NewStore(db, logger)
	for i, wait := range waits {
		id := fmt.Sprintf("conn-%d", i)
		is.NoErr(wait()) // told it landed
		got, err := store.Get(ctx, id)
		is.NoErr(err) // and it did, whole
		is.Equal(got.State, SourceState{Position: opencdc.Position(bytes.Repeat([]byte{byte('a' + i)}, size))})
	}
	is.True(db.commitCount() >= 3) // it really was split
	is.Equal(len(cbSawCommits), conns)
	for _, n := range cbSawCommits {
		is.Equal(n, db.commitCount()) // every callback ran after the last commit
	}
}

// TestPersister_SingleOversizedWriteFailsClosed: one connector's own state is
// larger than the transaction limit, so it cannot be written atomically no
// matter how the batch is split. It must fail with its own coded error and
// not be stored. The connectors around it, before and after, must commit.
func TestPersister_SingleOversizedWriteFailsClosed(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Nop()

	one := storedValueSize(t, splitConn("a", 1000, 'x'))
	db := newLimitedTxnDB(2*one + one/2)
	persister := NewPersister(logger, db, time.Hour, 100)

	conns := []*Instance{
		splitConn("a-small", 1000, 'a'),
		splitConn("b-huge", 10_000, 'b'), // alone is over the limit
		splitConn("c-small", 1000, 'c'),
		splitConn("d-small", 1000, 'd'),
	}
	waits := map[string]func() error{}
	for _, c := range conns {
		cb, wait := collectCallback(t)
		waits[c.ID] = wait
		is.NoErr(persister.Persist(ctx, c, 1, cb))
	}
	persister.Flush(ctx)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 10*time.Second))

	hugeErr := waits["b-huge"]()
	is.True(hugeErr != nil)
	is.True(cerrors.Is(hugeErr, errTxnTooBigInjected)) // the store's own error is the cause
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(hugeErr, &ce))
	is.Equal(ce.Code, CodeConnectorStatePersistFailed) // a coded error, not a dropped write
	for _, id := range []string{"a-small", "c-small", "d-small"} {
		is.NoErr(waits[id]())
	}

	store := NewStore(db, logger)
	_, err := store.Get(ctx, "b-huge")
	is.True(cerrors.Is(err, database.ErrKeyNotExist)) // told it failed, and nothing of it is stored
	for _, id := range []string{"a-small", "c-small", "d-small"} {
		_, err := store.Get(ctx, id)
		is.NoErr(err)
	}
}

// TestPersister_SplitCrashBetweenTransactions: the process dies after the
// first transaction of a split flush committed (injected as: no transaction
// can start after it). Reopening the store must show every connector either
// with the state it had before the flush or with its new state, whole, never a
// mix, and no callback may have reported success for a connector that did not
// land. A connector that did land is ahead of its callback only, which means a
// restart replays at most what was already delivered (at-least-once).
func TestPersister_SplitCrashBetweenTransactions(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Nop()

	const size = 1000
	one := storedValueSize(t, splitConn("conn-0", size, 'a'))
	db := newLimitedTxnDB(2*one + one/2)
	store := NewStore(db, logger)

	// Previous durable state of every connector: position "old".
	const conns = 6
	for i := range conns {
		id := fmt.Sprintf("conn-%d", i)
		set, err := store.PrepareSet(id, splitConn(id, size, 'o'))
		is.NoErr(err)
		is.NoErr(set(ctx))
	}
	db.maxCommits = db.commitCount() + 1 // the first split transaction commits, then the process "dies"

	persister := NewPersister(logger, db, time.Hour, 100)
	waits := make([]func() error, conns)
	for i := range conns {
		id := fmt.Sprintf("conn-%d", i)
		cb, wait := collectCallback(t)
		waits[i] = wait
		is.NoErr(persister.Persist(ctx, splitConn(id, size, 'n'), 1, cb))
	}
	persister.Flush(ctx)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 10*time.Second))

	var landed int
	for i, wait := range waits {
		id := fmt.Sprintf("conn-%d", i)
		cbErr := wait()
		got, err := store.Get(ctx, id)
		is.NoErr(err)
		pos := got.State.(SourceState).Position
		is.True(len(pos) == size)
		whole := bytes.Equal(pos, bytes.Repeat([]byte{'o'}, size)) || bytes.Equal(pos, bytes.Repeat([]byte{'n'}, size))
		is.True(whole) // never a torn or mixed state
		if bytes.Equal(pos, bytes.Repeat([]byte{'n'}, size)) {
			landed++
		}
		if cbErr == nil {
			is.True(bytes.Equal(pos, bytes.Repeat([]byte{'n'}, size))) // success reported only for a landed write
		}
	}
	is.Equal(landed, 2) // exactly the first transaction landed
}

// TestPersister_Badger_OversizedBatchIsSplit is the same scenario on the real
// default store and its real ErrTxnTooBig. Sixteen connectors with ~800 KB of
// state each exceed badger's per-transaction limit (~9.6 MB); every one of
// them must commit, and a later reopen of the store must see all of them.
func TestPersister_Badger_OversizedBatchIsSplit(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Nop()

	dir := t.TempDir()
	db, err := badger.New(zerolog.Nop(), dir)
	is.NoErr(err)
	persister := NewPersister(logger, db, time.Hour, 100)

	const conns = 16
	pos := opencdc.Position(bytes.Repeat([]byte{'x'}, 600_000))
	waits := make([]func() error, conns)
	for i := range conns {
		cb, wait := collectCallback(t)
		waits[i] = wait
		is.NoErr(persister.Persist(ctx, &Instance{ID: fmt.Sprintf("big-%02d", i), Type: TypeSource, State: SourceState{Position: pos}}, 1, cb))
	}
	persister.Flush(ctx)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 30*time.Second))
	for _, wait := range waits {
		is.NoErr(wait())
	}
	is.NoErr(db.Close())

	db, err = badger.New(zerolog.Nop(), dir)
	is.NoErr(err)
	t.Cleanup(func() { _ = db.Close() })
	got, err := NewStore(db, logger).GetAll(ctx)
	is.NoErr(err)
	is.Equal(len(got), conns)
}
