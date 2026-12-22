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
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	"github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// Tests for #3813: the "created" lifecycle event is delivered at most once per
// connector, because LastActiveConfig is durable before the plugin opens, and
// a source that already holds a position never gets it.

// newLifecycleTestPersister returns a persister over db that flushes only on
// an explicit Flush: its timer never fires (fake clock) and the count
// threshold is out of reach. Without the synchronous write nothing would
// reach db before the plugin opens.
func newLifecycleTestPersister(db database.DB) *Persister {
	p := NewPersister(log.Nop(), db, DefaultPersisterDelayThreshold, 1_000_000)
	p.clock = newFakeClock()
	return p
}

// storedActiveConfig reads the connector's LastActiveConfig from db, as a
// restarted process would load it.
func storedActiveConfig(ctx context.Context, t *testing.T, db database.DB, id string) Config {
	t.Helper()
	inst, err := NewStore(db, log.Nop()).Get(ctx, id)
	if cerrors.Is(err, database.ErrKeyNotExist) {
		return Config{}
	}
	if err != nil {
		t.Fatalf("read stored connector: %v", err)
	}
	return inst.LastActiveConfig
}

// expectSourceRun expects the stream setup that follows a successful plugin
// Open.
func expectSourceRun(sourceMock *mock.SourcePlugin) {
	stream := &builtin.InMemorySourceRunStream{}
	sourceMock.EXPECT().NewStream().Return(stream)
	sourceMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.SourceRunStream) error {
		stream.Init(ctx)
		return nil
	})
}

// TestSource_Open_ActiveConfigDurableBeforePluginOpen is the unit form of the
// crash in #3813: when the plugin's Open runs, the LastActiveConfig of the
// "created" event it just got is already in the store. A crash from here on
// (the plugin may read records) loads a connector that is not new.
func TestSource_Open_ActiveConfigDurableBeforePluginOpen(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config) // durable before Open
			return pconnector.SourceOpenResponse{}, nil
		})
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_UpdatedConfigDurableBeforePluginOpen: the same holds for
// "updated", so a crash cannot deliver the same update twice either.
func TestSource_Open_UpdatedConfigDurableBeforePluginOpen(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	before := Config{Name: "test-name", Settings: map[string]string{"foo": "old"}}
	src.Instance.LastActiveConfig = before
	src.Instance.State = SourceState{Position: opencdc.Position("p1")}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
		ConfigBefore: before.Settings,
		ConfigAfter:  src.Instance.Config.Settings,
	}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{Position: opencdc.Position("p1")}).DoAndReturn(
		func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
			return pconnector.SourceOpenResponse{}, nil
		})
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_ActiveConfigPersistFails_RetriesOnNextOpen: a failed write
// fails Open before the plugin opens and leaves memory as the store is, so
// the next Open in the same process delivers "created" again and writes it.
// If memory kept the unstored LastActiveConfig, the second Open would deliver
// nothing and write nothing, and a crash after it would deliver "created"
// with records already read.
func TestSource_Open_ActiveConfigPersistFails_RetriesOnNextOpen(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &faultyStoreDB{DB: &inmemory.DB{}, failID: "test-connector-id", setErr: cerrors.New("injected store failure")}
	db.setArmed.Store(true)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).Times(2)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).Times(2)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).Times(2)

	err := src.Open(ctx)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())
	is.Equal(src.Instance.LastActiveConfig, Config{})

	db.setArmed.Store(false)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	is.NoErr(src.Open(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_StoredPositionWithoutLastActiveConfig_Backfills: a source
// with a stored position and no LastActiveConfig (created before lifecycle
// events, run by a plugin that did not implement them, or imported) already
// ran. It must not get "created"; its LastActiveConfig is backfilled and
// durable before the plugin opens at the stored position.
func TestSource_Open_StoredPositionWithoutLastActiveConfig_Backfills(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.State = SourceState{Position: opencdc.Position("p1")}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	// No LifecycleOnCreated (gomock fails an unexpected call).
	srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{Position: opencdc.Position("p1")}).DoAndReturn(
		func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
			return pconnector.SourceOpenResponse{}, nil
		})
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_EmptyPositionWithoutLastActiveConfig_DeliversCreated: no
// position means the plugin opens with none, as a new connector does, so
// "created" is consistent with what it does next and is delivered.
func TestSource_Open_EmptyPositionWithoutLastActiveConfig_DeliversCreated(t *testing.T) {
	for name, state := range map[string]any{
		"nil state":      nil,
		"empty position": SourceState{},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			ctrl := gomock.NewController(t)
			db := &inmemory.DB{}
			src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
			src.Instance.State = state

			srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
			srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
				Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil)
			srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{}).Return(pconnector.SourceOpenResponse{}, nil)
			expectSourceRun(srcMock)
			srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

			is.NoErr(src.Open(ctx))
			is.NoErr(src.Teardown(ctx))
		})
	}
}

// TestSource_Open_UnknownStateTypeWithoutLastActiveConfig_Refuses: state
// Open cannot read as a position cannot tell new from existing, so the start
// is refused with a coded error and the plugin gets neither "created" nor
// Open.
func TestSource_Open_UnknownStateTypeWithoutLastActiveConfig_Refuses(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(&inmemory.DB{}))
	src.Instance.State = DestinationState{}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	err := src.Open(ctx)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorLifecycleStateUnknown.String())
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.True(ce.Suggestion != "")
	is.Equal(src.Instance.LastActiveConfig, Config{})
}

// TestSourceHasStoredProgress pins the rule that decides "existing".
func TestSourceHasStoredProgress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   any
		want    bool
		wantErr bool
	}{
		{name: "nil", state: nil, want: false},
		{name: "empty position", state: SourceState{}, want: false},
		{name: "zero-length position", state: SourceState{Position: opencdc.Position{}}, want: false},
		{name: "position", state: SourceState{Position: opencdc.Position("x")}, want: true},
		{name: "nil pointer", state: (*SourceState)(nil), want: false},
		{name: "pointer with position", state: &SourceState{Position: opencdc.Position("x")}, want: true},
		{name: "unknown type", state: "x", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			got, err := sourceHasStoredProgress(&Instance{ID: "id", State: tc.state})
			is.Equal(err != nil, tc.wantErr)
			is.Equal(got, tc.want)
		})
	}
}

// TestSource_Open_Pre041ConnectorWithPosition_Backfills is the upgrade path:
// a source stored by a Conduit that predates lifecycle events (the pre-v0.4.1
// record format, which has no LastActiveConfig) with a position. After the
// store migration loads it, the first start must not deliver "created", must
// open the plugin at the stored position and must store LastActiveConfig;
// the start after that delivers nothing.
func TestSource_Open_Pre041ConnectorWithPosition_Backfills(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}

	// "cDE=" is base64 for "p1".
	const old = `{"Type":"Source","Data":{"XID":"old-src","XConfig":{"Name":"old-src","Settings":{"path":"./example.in"},` +
		`"Plugin":"test-plugin","PipelineID":"p","ProcessorIDs":null},"XState":{"Position":"cDE="},"XProvisionedBy":0,` +
		`"XCreatedAt":"2022-12-21T16:53:52.159532+01:00","XUpdatedAt":"2022-12-21T16:53:52.159532+01:00"}}`
	is.NoErr(db.Set(ctx, "connector:connector:old-src", []byte(old)))

	inst, err := NewStore(db, log.Nop()).Get(ctx, "old-src")
	is.NoErr(err)
	is.Equal(inst.LastActiveConfig, Config{})
	is.Equal(inst.State, SourceState{Position: opencdc.Position("p1")})

	inst.Init(log.Nop(), newLifecycleTestPersister(db))
	srcMock := mock.NewSourcePlugin(ctrl)
	dispenser := mock.NewDispenser(ctrl)
	dispenser.EXPECT().DispenseSource().Return(srcMock, nil).AnyTimes()
	start := func() *Source {
		conn, cerr := inst.Connector(ctx, fakePluginFetcher{inst.Plugin: dispenser})
		is.NoErr(cerr)
		src, ok := conn.(*Source)
		is.True(ok)
		return src
	}

	// Both starts: Configure, Open at p1, Run, Teardown; never a lifecycle event.
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).Times(2)
	srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{Position: opencdc.Position("p1")}).
		Return(pconnector.SourceOpenResponse{}, nil).Times(2)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).Times(2)

	expectSourceRun(srcMock)
	src := start()
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, "old-src"), inst.Config)

	// A process restart: reload from the store and start again.
	inst, err = NewStore(db, log.Nop()).Get(ctx, "old-src")
	is.NoErr(err)
	is.Equal(inst.LastActiveConfig, inst.Config)
	inst.Init(log.Nop(), newLifecycleTestPersister(db))
	expectSourceRun(srcMock)
	src = start()
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestDestination_Open_ActiveConfigDurableBeforePluginOpen is the destination
// side of #3813: "created" is not delivered again after the plugin may have
// written anything.
func TestDestination_Open_ActiveConfigDurableBeforePluginOpen(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	dest, destMock := newTestDestinationWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))

	stream := &builtin.InMemoryDestinationRunStream{}
	destMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.DestinationConfigureResponse{}, nil)
	destMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.DestinationLifecycleOnCreatedResponse{}, nil)
	destMock.EXPECT().Open(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.DestinationOpenRequest) (pconnector.DestinationOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, dest.Instance.ID), dest.Instance.Config)
			return pconnector.DestinationOpenResponse{}, nil
		})
	destMock.EXPECT().NewStream().Return(stream)
	destMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.DestinationRunStream) error {
		stream.Init(ctx)
		return nil
	})
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil)

	is.NoErr(dest.Open(ctx))
	is.NoErr(dest.Teardown(ctx))
}

// TestInstance_PersistActiveConfig_ConcurrentWriter runs persistActiveConfig,
// on both its success and its failure (put back) paths, while another
// goroutine writes LastActiveConfig through mutate and reads it through
// Snapshot. Under -race (the test job's default) it fails if
// persistActiveConfig reads or writes LastActiveConfig outside dataMu.
func TestInstance_PersistActiveConfig_ConcurrentWriter(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &faultyStoreDB{DB: &inmemory.DB{}, failID: "race-conn", setErr: cerrors.New("injected store failure")}
	inst := &Instance{
		ID:     "race-conn",
		Type:   TypeSource,
		Config: Config{Name: "race-conn", Settings: map[string]string{"k": "v"}},
	}
	inst.Init(log.Nop(), newLifecycleTestPersister(db))

	stop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			inst.mutate(func() { inst.LastActiveConfig = Config{Name: "other", Settings: map[string]string{"k": "w"}} })
			_ = inst.Snapshot()
		}
	}()

	for n := range 20 {
		db.setArmed.Store(n%2 == 0) // alternate the failure (put back) and success paths
		err := inst.persistActiveConfig(ctx)
		is.Equal(err != nil, n%2 == 0)
	}
	close(stop)
	<-writerDone
}

// TestSource_Open_NoSettingsWithPosition_WritesNothing: a source whose Config
// has no settings map never gets a lifecycle event, so Open has no event to
// replace with a backfill and writes nothing. Writing here would commit the
// in-memory state at every start, including a position whose own write failed
// in an earlier run of this process.
func TestSource_Open_NoSettingsWithPosition_WritesNothing(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.Config.Settings = nil
	src.Instance.State = SourceState{Position: opencdc.Position("p1")}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{Position: opencdc.Position("p1")}).DoAndReturn(
		func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
			_, err := NewStore(db, log.Nop()).Get(ctx, src.Instance.ID)
			is.True(cerrors.Is(err, database.ErrKeyNotExist)) // nothing written by Open
			return pconnector.SourceOpenResponse{}, nil
		})
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_NilSettingsUnknownStateType_Refuses: the stored state is
// checked even for a source whose Config has no settings map (which gets no
// lifecycle event and no backfill). Open refuses with a coded error before
// the plugin opens.
func TestSource_Open_NilSettingsUnknownStateType_Refuses(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(&inmemory.DB{}))
	src.Instance.Config.Settings = nil
	src.Instance.State = DestinationState{}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Open panicked on an unknown stored state type: %v", r)
			}
		}()
		err = src.Open(ctx)
	}()
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorLifecycleStateUnknown.String())
}

// TestSource_Open_UnknownStateType_DoesNotPanic: a source that already has a
// LastActiveConfig (so no lifecycle decision is made) but stored state of an
// unknown type. Open must refuse with a coded error before the plugin opens;
// it used to panic on the type assertion in state().
func TestSource_Open_UnknownStateType_DoesNotPanic(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(&inmemory.DB{}))
	src.Instance.LastActiveConfig = src.Instance.Config
	src.Instance.State = DestinationState{}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	// No Open: the plugin must not start from a position that was not read.
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Open panicked on an unknown stored state type: %v", r)
			}
		}()
		err = src.Open(ctx)
	}()
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorLifecycleStateUnknown.String())
}

// hungTxDB blocks every NewTransaction until release is closed, and makes the
// ones after failArmed is set fail.
type hungTxDB struct {
	database.DB
	release   chan struct{}
	failArmed atomic.Bool
}

func (h *hungTxDB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	<-h.release
	if h.failArmed.Load() {
		return nil, ctx, cerrors.New("injected store failure")
	}
	return h.DB.NewTransaction(ctx, update)
}

// newHungSource builds a source over persister whose Open bound is 100 ms. Its
// plugin accepts any number of Configure, lifecycle and Teardown calls and
// must never be opened.
func newHungSource(ctx context.Context, t *testing.T, ctrl *gomock.Controller, persister *Persister, id string) (*Source, *mock.SourcePlugin) {
	t.Helper()
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, persister)
	src.Instance.ID = id
	src.Instance.activeConfigPersistTimeout = 100 * time.Millisecond
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).AnyTimes()
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
	return src, srcMock
}

// openWithin runs src.Open with no deadline on its context and fails the test
// if it does not return within d.
func openWithin(t *testing.T, src *Source, d time.Duration) error {
	t.Helper()
	res := make(chan error, 1)
	go func() { res <- src.Open(context.Background()) }()
	select {
	case err := <-res:
		return err
	case <-time.After(d):
		t.Fatalf("Open of %s did not return within %s (its bound is 100ms): the active config wait is unbounded", src.Instance.ID, d)
		return nil
	}
}

// TestSource_Open_ActiveConfigWaitBoundedBehindHungFlush is the review's probe
// (#3814): the store hangs, so the first flush never ends and every later
// Flush holds the persister's lock while it waits behind it. Three sources
// share the persister and their Opens have no deadline. Each Open must still
// return within its bound with a coded error and without opening the plugin:
// the bound covers Persist (which takes that lock), not only the commit.
// Before, the third Open blocked in Persist, holding the instance lock.
func TestSource_Open_ActiveConfigWaitBoundedBehindHungFlush(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &hungTxDB{DB: &inmemory.DB{}, release: make(chan struct{})}
	t.Cleanup(func() { close(db.release) })
	persister := newLifecycleTestPersister(db)

	for n := range 3 {
		src, _ := newHungSource(ctx, t, gomock.NewController(t), persister, fmt.Sprintf("hung-%d", n))
		err := openWithin(t, src, 3*time.Second)
		is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())
		is.True(cerrors.Is(err, context.DeadlineExceeded))
	}
}

// TestSource_Open_RefusedWhileActiveConfigWritePending: after an Open gave up
// on a write that is still in flight, memory holds the new LastActiveConfig
// (the value the write will store if it lands). A second Open must not decide
// from it, which would deliver no event and open the plugin with nothing
// durable: it refuses at once. Once the write lands, the next Open delivers
// no event (the store has the record) and opens the plugin.
func TestSource_Open_RefusedWhileActiveConfigWritePending(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &hungTxDB{DB: &inmemory.DB{}, release: make(chan struct{})}
	persister := newLifecycleTestPersister(db)
	ctrl := gomock.NewController(t)
	src, srcMock := newHungSource(ctx, t, ctrl, persister, "pending")

	err := openWithin(t, src, 3*time.Second)
	is.True(cerrors.Is(err, context.DeadlineExceeded))
	is.Equal(src.Instance.LastActiveConfig, src.Instance.Config) // what the write will store

	err = openWithin(t, src, 3*time.Second)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())
	is.True(!cerrors.Is(err, context.DeadlineExceeded)) // refused, not waited

	close(db.release)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 5*time.Second))
	is.Equal(storedActiveConfig(ctx, t, db, "pending"), src.Instance.Config)

	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	src.Instance.activeConfigPersistTimeout = 0
	is.NoErr(openWithin(t, src, 3*time.Second))
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_LateWriteFailurePutsMemoryBack: the write outlives Open and
// then fails. Memory goes back to the previous LastActiveConfig, so the next
// Open delivers "created" again and writes it.
func TestSource_Open_LateWriteFailurePutsMemoryBack(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &hungTxDB{DB: &inmemory.DB{}, release: make(chan struct{})}
	db.failArmed.Store(true)
	persister := newLifecycleTestPersister(db)
	src, _ := newHungSource(ctx, t, gomock.NewController(t), persister, "late-fail")

	err := openWithin(t, src, 3*time.Second)
	is.True(cerrors.Is(err, context.DeadlineExceeded))
	close(db.release)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 5*time.Second))
	src.Instance.Lock()
	<-src.Instance.activeConfigWrite
	src.Instance.Unlock()
	is.Equal(src.Instance.Snapshot().LastActiveConfig, Config{})
}

// TestDestination_Open_RefusedWhileActiveConfigWritePending is the
// destination side of TestSource_Open_RefusedWhileActiveConfigWritePending.
func TestDestination_Open_RefusedWhileActiveConfigWritePending(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &hungTxDB{DB: &inmemory.DB{}, release: make(chan struct{})}
	t.Cleanup(func() { close(db.release) })
	dest, destMock := newTestDestinationWithPersister(ctx, t, gomock.NewController(t), newLifecycleTestPersister(db))
	dest.Instance.activeConfigPersistTimeout = 100 * time.Millisecond
	destMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.DestinationConfigureResponse{}, nil).AnyTimes()
	destMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.DestinationLifecycleOnCreatedResponse{}, nil).AnyTimes()
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil).AnyTimes()
	// No Open, ever.

	err := dest.Open(ctx)
	is.True(cerrors.Is(err, context.DeadlineExceeded))
	err = dest.Open(ctx)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())
	is.True(!cerrors.Is(err, context.DeadlineExceeded))
}

// TestInstance_Close_RefusedWhileActiveConfigWritePending: a delete while the
// write is in flight is refused (the late write would put the record back),
// even with force. Once the write has landed, the delete delivers "deleted":
// memory kept the LastActiveConfig of the "created" the plugin got, so the
// plugin's cleanup is not skipped.
func TestInstance_Close_RefusedWhileActiveConfigWritePending(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &hungTxDB{DB: &inmemory.DB{}, release: make(chan struct{})}
	persister := newLifecycleTestPersister(db)
	ctrl := gomock.NewController(t)
	src, srcMock := newHungSource(ctx, t, ctrl, persister, "test-connector-id")
	fetcher := fakePluginFetcher{src.Instance.Plugin: func() *mock.Dispenser {
		d := mock.NewDispenser(ctrl)
		d.EXPECT().DispenseSource().Return(srcMock, nil).AnyTimes()
		return d
	}()}

	err := openWithin(t, src, 3*time.Second)
	is.True(cerrors.Is(err, context.DeadlineExceeded))

	err = src.Instance.Close(WithForceDelete(ctx), fetcher)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())

	close(db.release)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 5*time.Second))
	srcMock.EXPECT().LifecycleOnDeleted(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnDeletedResponse{}, nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = src.Instance.Close(ctx, fetcher)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond) // the write's goroutine ends just after its callback
	}
	is.NoErr(err)
}

// TestSource_Open_ActiveConfigWaitCanceled: Open's ctx ends while the write
// hangs. Open fails with the ctx error and does not open the plugin.
func TestSource_Open_ActiveConfigWaitCanceled(t *testing.T) {
	is := is.New(t)
	db := &hungTxDB{DB: &inmemory.DB{}, release: make(chan struct{})}
	t.Cleanup(func() { close(db.release) })
	src, _ := newHungSource(context.Background(), t, gomock.NewController(t), newLifecycleTestPersister(db), "canceled")
	src.Instance.activeConfigPersistTimeout = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := src.Open(ctx)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())
	is.True(cerrors.Is(err, context.DeadlineExceeded))
}

// TestInstance_Close_ThenOpen_RefusedAndNothingStored covers the window
// between Instance.Close and Service.Delete removing the record: a start in
// that window must not write the connector's LastActiveConfig (with its
// settings) back to the store. Without the deleting mark the start delivers
// "created", opens the plugin and stores the record.
func TestInstance_Close_ThenOpen_RefusedAndNothingStored(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	ctrl := gomock.NewController(t)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).AnyTimes()
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil).AnyTimes()
	stream := &builtin.InMemorySourceRunStream{}
	srcMock.EXPECT().NewStream().Return(stream).AnyTimes()
	srcMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.SourceRunStream) error {
		stream.Init(ctx)
		return nil
	}).AnyTimes()
	srcMock.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(pconnector.SourceStopResponse{}, nil).AnyTimes()
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()

	// The delete passed its check; the record is not removed yet.
	is.NoErr(src.Instance.Close(ctx, fakePluginFetcher{}))

	err := src.Open(ctx)
	if err == nil {
		_ = src.Teardown(ctx)
	}
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorDeleting.String())
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), Config{})
}

// TestService_Delete_FailedOrRolledBackLeavesConnectorStartable: the deleting
// mark must not outlive a delete that failed (the connector stays) or one that
// was rolled back (Restore), or the connector could never start again.
func TestService_Delete_FailedOrRolledBackLeavesConnectorStartable(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	svc := NewService(log.Nop(), &inmemory.DB{}, nil)
	conn := startedDeleteTestConnector(t, ctx, svc, TypeSource)
	deleting := func() bool {
		conn.Lock()
		defer conn.Unlock()
		return conn.deleting
	}

	err := svc.Delete(ctx, conn.ID, fakePluginFetcher{conn.Plugin: hookDispenser(ctrl, TypeSource, true, cerrors.New("hook failed"))})
	is.True(err != nil)
	is.True(!deleting())

	is.NoErr(svc.Delete(ctx, conn.ID, fakePluginFetcher{conn.Plugin: hookDispenser(ctrl, TypeSource, true, nil)}))
	is.True(deleting())
	is.NoErr(svc.Restore(ctx, conn))
	is.True(!deleting())
}

// gatedTxDB blocks the first NewTransaction after armed is set until release
// is closed. Only the persister opens transactions here; the store's Set,
// Get and Delete go straight to the DB, so they are not held.
type gatedTxDB struct {
	*inmemory.DB
	armed   atomic.Bool
	release chan struct{}
}

func (g *gatedTxDB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	if g.armed.CompareAndSwap(true, false) {
		<-g.release
	}
	return g.DB.NewTransaction(ctx, update)
}

// TestService_Delete_ForcedWhileActiveConfigWritePending_Refused: a start's
// LastActiveConfig write outlived its bound. A forced delete must still be
// refused: force skips the plugin's hook, but removing the record now would
// let the late write put it back, settings included. Once the write has
// landed, the forced delete goes through and the record stays gone.
func TestService_Delete_ForcedWhileActiveConfigWritePending_Refused(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &gatedTxDB{DB: &inmemory.DB{}, release: make(chan struct{})}
	persister := newLifecycleTestPersister(db)
	svc := NewService(log.Nop(), db, persister)
	ctrl := gomock.NewController(t)

	cfg := Config{Name: "conn", Settings: map[string]string{"password": "s3cret"}}
	conn, err := svc.Create(ctx, "forced-delete", TypeSource, "test-plugin", "pipeline", cfg, ProvisionTypeAPI)
	is.NoErr(err)
	conn.activeConfigPersistTimeout = 100 * time.Millisecond

	srcMock := mock.NewSourcePlugin(ctrl)
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).AnyTimes()
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).AnyTimes()
	srcMock.EXPECT().LifecycleOnDeleted(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnDeletedResponse{}, nil).AnyTimes()
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
	dispenser := mock.NewDispenser(ctrl)
	dispenser.EXPECT().DispenseSource().Return(srcMock, nil).AnyTimes()
	fetcher := fakePluginFetcher{conn.Plugin: dispenser}

	c, err := conn.Connector(ctx, fetcher)
	is.NoErr(err)
	db.armed.Store(true)
	err = c.(*Source).Open(ctx)
	is.True(cerrors.Is(err, context.DeadlineExceeded)) // the write is still in flight

	err = svc.Delete(WithForceDelete(ctx), conn.ID, fetcher)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())
	got, err := svc.Get(ctx, conn.ID)
	is.NoErr(err)
	is.True(got == conn)

	close(db.release)
	is.NoErr(persister.WaitPendingWritesContext(ctx, 5*time.Second))
	is.Equal(storedActiveConfig(ctx, t, db, conn.ID), cfg)

	deadline := time.Now().Add(5 * time.Second)
	for {
		err = svc.Delete(WithForceDelete(ctx), conn.ID, fetcher)
		if !cerrors.Is(err, errActiveConfigBusy) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond) // the write's goroutine ends just after its callback
	}
	is.NoErr(err)
	_, err = NewStore(db, log.Nop()).Get(ctx, conn.ID)
	is.True(cerrors.Is(err, database.ErrKeyNotExist))
}

// TestService_Delete_RefusedByOtherDeleteKeepsItsMark: a delete refused
// because another delete is under way must not clear that delete's mark, or
// a start could slip in before the other delete removes the record.
func TestService_Delete_RefusedByOtherDeleteKeepsItsMark(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	svc := NewService(log.Nop(), &inmemory.DB{}, nil)
	conn := startedDeleteTestConnector(t, ctx, svc, TypeSource)
	conn.Lock()
	conn.deleting = true // another delete passed Close and is removing the record
	conn.Unlock()

	err := svc.Delete(WithForceDelete(ctx), conn.ID, fakePluginFetcher{})
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorDeleting.String())
	conn.Lock()
	defer conn.Unlock()
	is.True(conn.deleting)
}

// TestSource_Open_UnimplementedLifecycle_PersistsActiveConfig covers #3816:
// a source whose plugin returns pconnector.ErrUnimplemented for lifecycle
// events has still started. LastActiveConfig must be durable before plugin
// Open even with no stored position, so after a restart onto a plugin that
// implements lifecycle events it never receives a second "created".
func TestSource_Open_UnimplementedLifecycle_PersistsActiveConfig(t *testing.T) {
	t.Run("created unimplemented then restart with upgraded plugin sends no event", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		ctrl := gomock.NewController(t)
		db := &inmemory.DB{}
		src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))

		srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
		srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
			Return(pconnector.SourceLifecycleOnCreatedResponse{}, pconnector.ErrUnimplemented)
		srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{}).DoAndReturn(
			func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
				is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
				return pconnector.SourceOpenResponse{}, nil
			})
		expectSourceRun(srcMock)
		srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

		is.NoErr(src.Open(ctx))
		is.NoErr(src.Teardown(ctx))

		// Reload with no stored position and restart on an upgraded plugin.
		inst, err := NewStore(db, log.Nop()).Get(ctx, src.Instance.ID)
		is.NoErr(err)
		is.Equal(inst.State, nil)
		is.Equal(inst.LastActiveConfig, src.Instance.Config)
		inst.Init(log.Nop(), newLifecycleTestPersister(db))

		upgradedMock := mock.NewSourcePlugin(ctrl)
		dispenser := mock.NewDispenser(ctrl)
		dispenser.EXPECT().DispenseSource().Return(upgradedMock, nil)
		conn, err := inst.Connector(ctx, fakePluginFetcher{inst.Plugin: dispenser})
		is.NoErr(err)
		upgraded := conn.(*Source)

		// No LifecycleOnCreated (gomock fails an unexpected call).
		upgradedMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
		upgradedMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{}).Return(pconnector.SourceOpenResponse{}, nil)
		expectSourceRun(upgradedMock)
		upgradedMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

		is.NoErr(upgraded.Open(ctx))
		is.NoErr(upgraded.Teardown(ctx))
	})

	t.Run("updated unimplemented persists new active config before open", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		ctrl := gomock.NewController(t)
		db := &inmemory.DB{}
		src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
		before := Config{Name: "test-name", Settings: map[string]string{"foo": "old"}}
		src.Instance.LastActiveConfig = before

		srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
		srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
			ConfigBefore: before.Settings,
			ConfigAfter:  src.Instance.Config.Settings,
		}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, pconnector.ErrUnimplemented)
		srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{}).DoAndReturn(
			func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
				is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
				return pconnector.SourceOpenResponse{}, nil
			})
		expectSourceRun(srcMock)
		srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

		is.NoErr(src.Open(ctx))
		is.NoErr(src.Teardown(ctx))
	})

	t.Run("created unimplemented with config change on upgraded plugin sends updated not created", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		ctrl := gomock.NewController(t)
		db := &inmemory.DB{}
		src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
		initial := src.Instance.Config

		srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
		srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
			Return(pconnector.SourceLifecycleOnCreatedResponse{}, pconnector.ErrUnimplemented)
		srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{}).Return(pconnector.SourceOpenResponse{}, nil)
		expectSourceRun(srcMock)
		srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

		is.NoErr(src.Open(ctx))
		is.NoErr(src.Teardown(ctx))

		inst, err := NewStore(db, log.Nop()).Get(ctx, src.Instance.ID)
		is.NoErr(err)
		inst.Config.Settings = map[string]string{"foo": "updated"}
		inst.Init(log.Nop(), newLifecycleTestPersister(db))

		upgradedMock := mock.NewSourcePlugin(ctrl)
		dispenser := mock.NewDispenser(ctrl)
		dispenser.EXPECT().DispenseSource().Return(upgradedMock, nil)
		conn, err := inst.Connector(ctx, fakePluginFetcher{inst.Plugin: dispenser})
		is.NoErr(err)
		upgraded := conn.(*Source)

		// Upgraded plugin receives "updated", never a second "created".
		upgradedMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
		upgradedMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
			ConfigBefore: initial.Settings,
			ConfigAfter:  inst.Config.Settings,
		}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, nil)
		upgradedMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{}).Return(pconnector.SourceOpenResponse{}, nil)
		expectSourceRun(upgradedMock)
		upgradedMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

		is.NoErr(upgraded.Open(ctx))
		is.NoErr(upgraded.Teardown(ctx))
	})
}
