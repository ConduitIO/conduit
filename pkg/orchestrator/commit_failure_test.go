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

package orchestrator

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/badger"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/orchestrator/mock"
	"github.com/conduitio/conduit/pkg/pipeline"
	procMock "github.com/conduitio/conduit/pkg/plugin/processor/mock"
	"github.com/conduitio/conduit/pkg/processor"
	procSvcMock "github.com/conduitio/conduit/pkg/processor/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// faultDB wraps a real store and makes Commit fail on demand. A failing Commit
// discards the underlying transaction first, which is what badger does
// (badger/v4 txn.go: `defer txn.Discard()` at the top of Commit), so a write
// issued through the transaction's context afterwards fails with
// ErrDiscardedTxn. The in-memory store has no such behaviour, which is why a
// rollback that writes through a dead transaction passed there and panicked
// on badger (#3643).
type faultDB struct {
	database.DB
	failCommit atomic.Pointer[error]
}

func (d *faultDB) failNextCommits(err error) { d.failCommit.Store(&err) }
func (d *faultDB) heal()                     { d.failCommit.Store(nil) }

func (d *faultDB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	txn, ctx, err := d.DB.NewTransaction(ctx, update)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // test double
	}
	// ctx keeps carrying the inner transaction: the store looks it up there.
	return &faultTxn{Transaction: txn, db: d}, ctx, nil
}

type faultTxn struct {
	database.Transaction
	db *faultDB
}

func (t *faultTxn) Commit() error {
	if err := t.db.failCommit.Load(); err != nil {
		t.Transaction.Discard()
		return *err
	}
	return t.Transaction.Commit() //nolint:wrapcheck // test double
}

// forEachFaultStore runs f against every store the orchestrator ships with: the
// in-memory one and badger, the default on disk store.
func forEachFaultStore(t *testing.T, f func(t *testing.T, db *faultDB)) {
	t.Helper()
	t.Run("inmemory", func(t *testing.T) {
		f(t, &faultDB{DB: &inmemory.DB{}})
	})
	t.Run("badger", func(t *testing.T) {
		bdb, err := badger.New(zerolog.Nop(), t.TempDir()+"/test.db", badger.AllowUnsyncedCommits())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bdb.Close() })
		f(t, &faultDB{DB: bdb})
	})
}

// commitFailureEnv is the real service stack (pipeline, connector, processor)
// over one store, with only plugins and the lifecycle mocked.
type commitFailureEnv struct {
	ctx    context.Context
	db     *faultDB
	pls    *pipeline.Service
	conns  *connector.Service
	procs  *processor.Service
	orc    *Orchestrator
	pl     *pipeline.Instance
	logger log.CtxLogger
}

func newCommitFailureEnv(t *testing.T, db *faultDB) *commitFailureEnv {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	logger := log.Nop()
	ctrl := gomock.NewController(t)

	sdkProc := procMock.NewProcessor(ctrl)
	sdkProc.EXPECT().Teardown(gomock.Any()).Return(nil).AnyTimes()
	reg := procSvcMock.NewPluginService(ctrl)
	reg.EXPECT().NewProcessor(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(sdkProc, nil).AnyTimes()

	connPlugins := mock.NewConnectorPluginService(ctrl)
	connPlugins.EXPECT().ValidateSourceConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	connPlugins.EXPECT().ValidateDestinationConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	lifecycle := mock.NewLifecycleService(ctrl)
	lifecycle.EXPECT().IsActive(gomock.Any()).Return(false).AnyTimes()
	lifecycle.EXPECT().TryLockForMutation(gomock.Any()).Return(func() {}, true).AnyTimes()

	pls := pipeline.NewService(logger, db)
	conns := connector.NewService(logger, db, nil)
	procs := processor.NewService(logger, db, reg)
	orc := NewOrchestrator(db, logger, pls, conns, procs, connPlugins, mock.NewProcessorPluginService(ctrl), lifecycle)

	pl, err := pls.Create(ctx, uuid.NewString(), pipeline.Config{Name: "p-" + uuid.NewString()}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)
	pl.SetStatus(pipeline.StatusUserStopped)
	return &commitFailureEnv{ctx: ctx, db: db, pls: pls, conns: conns, procs: procs, orc: orc, pl: pl, logger: logger}
}

// addConnector creates a stored connector the way the API would, before any
// failure is injected.
func (e *commitFailureEnv) addConnector(t *testing.T, cfg connector.Config) *connector.Instance {
	t.Helper()
	is := is.New(t)
	created, err := e.orc.Connectors.Create(e.ctx, connector.TypeSource, "builtin:generator", e.pl.ID, cfg)
	is.NoErr(err)
	// The orchestrator returns a snapshot (#3651). These tests compare against
	// the live instance the service keeps, which is what a rollback restores.
	conn, err := e.conns.Get(e.ctx, created.ID)
	is.NoErr(err)
	return conn
}

func (e *commitFailureEnv) addProcessor(t *testing.T, parent processor.Parent, cfg processor.Config) *processor.Instance {
	t.Helper()
	is := is.New(t)
	created, err := e.orc.Processors.Create(e.ctx, "builtin:base64.encode", parent, cfg, "")
	is.NoErr(err)
	// See addConnector.
	proc, err := e.procs.Get(e.ctx, created.ID)
	is.NoErr(err)
	return proc
}

// restarted loads what a restart would see: fresh services over the same store.
func (e *commitFailureEnv) restarted(t *testing.T) (*pipeline.Service, *connector.Service, *processor.Service) {
	t.Helper()
	is := is.New(t)
	ctrl := gomock.NewController(t)
	pls := pipeline.NewService(e.logger, e.db)
	is.NoErr(pls.Init(e.ctx))
	conns := connector.NewService(e.logger, e.db, nil)
	is.NoErr(conns.Init(e.ctx))
	procs := processor.NewService(e.logger, e.db, procSvcMock.NewPluginService(ctrl))
	is.NoErr(procs.Init(e.ctx))
	return pls, conns, procs
}

// requireCommitFailed asserts the coded error a failed commit returns, and
// that the cause is still reachable.
func requireCommitFailed(t *testing.T, err, cause error) {
	t.Helper()
	is := is.New(t)
	is.True(err != nil)
	is.True(cerrors.Is(err, cause))
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), CodeCommitFailed.Reason())
	is.True(ce.Suggestion != "")
}

func TestConnectorOrchestrator_Update_CommitFailureKeepsConfig(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		is := is.New(t)
		e := newCommitFailureEnv(t, db)
		oldCfg := connector.Config{Name: "src", Settings: map[string]string{"k": "old"}}
		conn := e.addConnector(t, oldCfg)
		oldUpdatedAt := conn.UpdatedAt

		wantErr := cerrors.New("commit refused")
		db.failNextCommits(wantErr)
		_, err := e.orc.Connectors.Update(e.ctx, conn.ID, "builtin:generator", connector.Config{Name: "src", Settings: map[string]string{"k": "new"}})
		requireCommitFailed(t, err, wantErr)

		// Memory is what it was: the same instance, the old config.
		got, err := e.conns.Get(e.ctx, conn.ID)
		is.NoErr(err)
		is.True(got == conn)
		is.Equal(got.Config, oldCfg)
		is.Equal(got.Plugin, "builtin:generator")
		is.True(got.UpdatedAt.Equal(oldUpdatedAt))

		// The store is what it was: a restart sees the old config.
		_, conns, _ := e.restarted(t)
		stored, err := conns.Get(e.ctx, conn.ID)
		is.NoErr(err)
		is.Equal(stored.Config, oldCfg)
		is.Equal(stored.Plugin, "builtin:generator")

		// The write path is still usable once the store recovers.
		db.heal()
		updated, err := e.orc.Connectors.Update(e.ctx, conn.ID, "builtin:generator", connector.Config{Name: "src", Settings: map[string]string{"k": "newer"}})
		is.NoErr(err)
		is.Equal(updated.Config.Settings["k"], "newer")
	})
}

// TestConnectorOrchestrator_Update_CommitFailureRestoresPlugin: an update that
// changes the plugin and then fails to commit must put the old plugin back in
// memory, not only the old config (#3643). Without the plugin in the rollback
// the instance keeps naming a plugin the store never recorded.
func TestConnectorOrchestrator_Update_CommitFailureRestoresPlugin(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		is := is.New(t)
		e := newCommitFailureEnv(t, db)
		oldCfg := connector.Config{Name: "src", Settings: map[string]string{"k": "old"}}
		conn := e.addConnector(t, oldCfg)
		is.Equal(conn.Plugin, "builtin:generator")

		wantErr := cerrors.New("commit refused")
		db.failNextCommits(wantErr)
		_, err := e.orc.Connectors.Update(e.ctx, conn.ID, "builtin:file", connector.Config{Name: "src", Settings: map[string]string{"k": "new"}})
		requireCommitFailed(t, err, wantErr)

		got, err := e.conns.Get(e.ctx, conn.ID)
		is.NoErr(err)
		is.Equal(got.Plugin, "builtin:generator")
		is.Equal(got.Config, oldCfg)

		_, conns, _ := e.restarted(t)
		stored, err := conns.Get(e.ctx, conn.ID)
		is.NoErr(err)
		is.Equal(stored.Plugin, "builtin:generator")
	})
}

func TestProcessorOrchestrator_Update_CommitFailureKeepsConfig(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		is := is.New(t)
		e := newCommitFailureEnv(t, db)
		oldCfg := processor.Config{Settings: map[string]string{"k": "old"}, Workers: 1}
		proc := e.addProcessor(t, processor.Parent{ID: e.pl.ID, Type: processor.ParentTypePipeline}, oldCfg)
		oldUpdatedAt := proc.UpdatedAt

		wantErr := cerrors.New("commit refused")
		db.failNextCommits(wantErr)
		_, err := e.orc.Processors.Update(e.ctx, proc.ID, "builtin:base64.encode", processor.Config{Settings: map[string]string{"k": "new"}, Workers: 2})
		requireCommitFailed(t, err, wantErr)

		got, err := e.procs.Get(e.ctx, proc.ID)
		is.NoErr(err)
		is.True(got == proc)
		is.Equal(got.Config, oldCfg)
		is.True(got.UpdatedAt.Equal(oldUpdatedAt))

		_, _, procs := e.restarted(t)
		stored, err := procs.Get(e.ctx, proc.ID)
		is.NoErr(err)
		is.Equal(stored.Config, oldCfg)

		db.heal()
		updated, err := e.orc.Processors.Update(e.ctx, proc.ID, "builtin:base64.encode", processor.Config{Settings: map[string]string{"k": "newer"}, Workers: 2})
		is.NoErr(err)
		is.Equal(updated.Config.Settings["k"], "newer")
	})
}

func TestConnectorOrchestrator_Create_CommitFailure(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		is := is.New(t)
		e := newCommitFailureEnv(t, db)
		existing := e.addConnector(t, connector.Config{Name: "existing"})
		wantIDs := []string{existing.ID}
		plUpdatedAt := e.pl.UpdatedAt

		wantErr := cerrors.New("commit refused")
		db.failNextCommits(wantErr)
		got, err := e.orc.Connectors.Create(e.ctx, connector.TypeDestination, "builtin:file", e.pl.ID, connector.Config{Name: "new"})
		requireCommitFailed(t, err, wantErr)
		is.True(got == nil)

		// Memory: only the existing connector, and the pipeline lists only it.
		is.Equal(len(e.conns.List(e.ctx)), 1)
		is.Equal(e.pl.ConnectorIDs, wantIDs)
		is.True(e.pl.UpdatedAt.Equal(plUpdatedAt))

		// Store: a restart sees the same.
		pls, conns, _ := e.restarted(t)
		is.Equal(len(conns.List(e.ctx)), 1)
		storedPl, err := pls.Get(e.ctx, e.pl.ID)
		is.NoErr(err)
		is.Equal(storedPl.ConnectorIDs, wantIDs)

		db.heal()
		_, err = e.orc.Connectors.Create(e.ctx, connector.TypeDestination, "builtin:file", e.pl.ID, connector.Config{Name: "new"})
		is.NoErr(err)
		is.Equal(len(e.conns.List(e.ctx)), 2)
	})
}

func TestConnectorOrchestrator_Delete_CommitFailure(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		is := is.New(t)
		e := newCommitFailureEnv(t, db)
		first := e.addConnector(t, connector.Config{Name: "first"})
		second := e.addConnector(t, connector.Config{Name: "second"})
		wantIDs := []string{first.ID, second.ID}

		wantErr := cerrors.New("commit refused")
		db.failNextCommits(wantErr)
		err := e.orc.Connectors.Delete(e.ctx, first.ID)
		requireCommitFailed(t, err, wantErr)

		got, err := e.conns.Get(e.ctx, first.ID)
		is.NoErr(err)
		is.True(got == first)
		is.Equal(e.pl.ConnectorIDs, wantIDs) // order included

		pls, conns, _ := e.restarted(t)
		_, err = conns.Get(e.ctx, first.ID)
		is.NoErr(err)
		storedPl, err := pls.Get(e.ctx, e.pl.ID)
		is.NoErr(err)
		is.Equal(storedPl.ConnectorIDs, wantIDs)
	})
}

// processorParents runs f once with the pipeline as the processors' parent
// and once with a connector of that pipeline, and hands f a function that
// reads the parent's stored processor list from a restarted service stack.
func processorParents(t *testing.T, e *commitFailureEnv, f func(t *testing.T, parent processor.Parent, memIDs func() []string, storedIDs func(t *testing.T) []string)) {
	t.Helper()
	t.Run("pipeline parent", func(t *testing.T) {
		f(t, processor.Parent{ID: e.pl.ID, Type: processor.ParentTypePipeline},
			func() []string { return e.pl.ProcessorIDs },
			func(t *testing.T) []string {
				pls, _, _ := e.restarted(t)
				pl, err := pls.Get(e.ctx, e.pl.ID)
				if err != nil {
					t.Fatal(err)
				}
				return pl.ProcessorIDs
			})
	})
	t.Run("connector parent", func(t *testing.T) {
		conn := e.addConnector(t, connector.Config{Name: "parent"})
		f(t, processor.Parent{ID: conn.ID, Type: processor.ParentTypeConnector},
			func() []string { return conn.ProcessorIDs },
			func(t *testing.T) []string {
				_, conns, _ := e.restarted(t)
				c, err := conns.Get(e.ctx, conn.ID)
				if err != nil {
					t.Fatal(err)
				}
				return c.ProcessorIDs
			})
	})
}

func TestProcessorOrchestrator_Create_CommitFailure(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		e := newCommitFailureEnv(t, db)
		processorParents(t, e, func(t *testing.T, parent processor.Parent, memIDs func() []string, storedIDs func(*testing.T) []string) {
			is := is.New(t)
			cfg := processor.Config{Settings: map[string]string{"k": "v"}, Workers: 1}
			existing := e.addProcessor(t, parent, cfg)
			wantIDs := []string{existing.ID}
			procsBefore := len(e.procs.List(e.ctx))

			wantErr := cerrors.New("commit refused")
			db.failNextCommits(wantErr)
			got, err := e.orc.Processors.Create(e.ctx, "builtin:base64.encode", parent, cfg, "")
			requireCommitFailed(t, err, wantErr)
			is.True(got == nil)

			is.Equal(len(e.procs.List(e.ctx)), procsBefore)
			is.Equal(memIDs(), wantIDs)
			is.Equal(storedIDs(t), wantIDs)
			_, _, procs := e.restarted(t)
			is.Equal(len(procs.List(e.ctx)), procsBefore)

			db.heal()
		})
	})
}

func TestProcessorOrchestrator_Delete_CommitFailure(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		e := newCommitFailureEnv(t, db)
		processorParents(t, e, func(t *testing.T, parent processor.Parent, memIDs func() []string, storedIDs func(*testing.T) []string) {
			is := is.New(t)
			cfg := processor.Config{Settings: map[string]string{"k": "v"}, Workers: 1}
			first := e.addProcessor(t, parent, cfg)
			second := e.addProcessor(t, parent, cfg)
			wantIDs := []string{first.ID, second.ID}

			wantErr := cerrors.New("commit refused")
			db.failNextCommits(wantErr)
			err := e.orc.Processors.Delete(e.ctx, first.ID)
			requireCommitFailed(t, err, wantErr)

			got, err := e.procs.Get(e.ctx, first.ID)
			is.NoErr(err)
			is.True(got == first)
			is.Equal(memIDs(), wantIDs) // order included
			is.Equal(storedIDs(t), wantIDs)
			_, _, procs := e.restarted(t)
			_, err = procs.Get(e.ctx, first.ID)
			is.NoErr(err)

			db.heal()
		})
	})
}
