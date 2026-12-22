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
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// Tests for #3816: every start is recorded, whatever the plugin answers, and
// a source that this version did not create, with no position and no
// recorded start, is refused instead of getting "created".

// track attaches the confirmations a Service would, and sets
// FirstStartPending as Service.Create does (pending) or as an older version
// leaves it (not pending).
func track(inst *Instance, pending bool, confirmed ...string) {
	t := &lifecycleTracking{confirmed: map[string]bool{}}
	for _, id := range confirmed {
		t.confirmed[id] = true
	}
	inst.lifecycleTracking = t
	inst.FirstStartPending = pending
}

// TestSource_Open_UnimplementedLifecycle_RecordsStart is the "going forward"
// half of #3816. A plugin that answers Unimplemented to "created" still has
// its start recorded before it opens, so a later plugin that implements the
// events gets no "created" (on main the first start recorded nothing and the
// second got "created", after the first had read records).
func TestSource_Open_UnimplementedLifecycle_RecordsStart(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).Times(2)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, pconnector.ErrUnimplemented).Times(1)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config) // recorded before Open
			return pconnector.SourceOpenResponse{}, nil
		}).Times(2)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).Times(2)

	expectSourceRun(srcMock)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))

	// A restart with a plugin that implements the events: the instance is
	// read back from the store, and gets no lifecycle call at all (the mock
	// fails the test on an unexpected LifecycleOnCreated).
	inst, err := NewStore(db, log.Nop()).Get(ctx, src.Instance.ID)
	is.NoErr(err)
	is.Equal(inst.LastActiveConfig, src.Instance.Config)
	inst.Init(log.Nop(), newLifecycleTestPersister(db))
	dispenser := mock.NewDispenser(ctrl)
	dispenser.EXPECT().DispenseSource().Return(srcMock, nil).AnyTimes()
	conn, err := inst.Connector(ctx, fakePluginFetcher{inst.Plugin: dispenser})
	is.NoErr(err)
	expectSourceRun(srcMock)
	is.NoErr(conn.(*Source).Open(ctx))
	is.NoErr(conn.(*Source).Teardown(ctx))
}

// TestSource_Open_UnimplementedUpdate_RecordsConfig: an Unimplemented
// "updated" records the new config too, so a later plugin gets no stale
// "updated" for a change it already started with.
func TestSource_Open_UnimplementedUpdate_RecordsConfig(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.LastActiveConfig = Config{Name: "test-name", Settings: map[string]string{"foo": "old"}}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnUpdatedResponse{}, pconnector.ErrUnimplemented)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
			return pconnector.SourceOpenResponse{}, nil
		})
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestDestination_Open_UnimplementedLifecycle_RecordsStart is the destination
// side of the "going forward" half of #3816.
func TestDestination_Open_UnimplementedLifecycle_RecordsStart(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	dest, destMock := newTestDestinationWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))

	destMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.DestinationConfigureResponse{}, nil)
	destMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.DestinationLifecycleOnCreatedResponse{}, pconnector.ErrUnimplemented)
	destMock.EXPECT().Open(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.DestinationOpenRequest) (pconnector.DestinationOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, dest.Instance.ID), dest.Instance.Config) // recorded before Open
			return pconnector.DestinationOpenResponse{}, nil
		})
	stream := &builtin.InMemoryDestinationRunStream{}
	destMock.EXPECT().NewStream().Return(stream)
	destMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.DestinationRunStream) error {
		stream.Init(ctx)
		return nil
	})
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil)

	is.NoErr(dest.Open(ctx))
	is.NoErr(dest.Teardown(ctx))
}

// TestDestination_Open_SettingsRemoved_NoDeletedAtStart is the destination
// twin of TestSource_Open_SettingsRemoved_NoDeletedAtStart.
func TestDestination_Open_SettingsRemoved_NoDeletedAtStart(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	dest, destMock := newTestDestinationWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	dest.Instance.LastActiveConfig = Config{Name: "test-name", Settings: map[string]string{"foo": "bar"}}
	dest.Instance.Config.Settings = nil

	destMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.DestinationConfigureResponse{}, nil)
	destMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.DestinationLifecycleOnUpdatedRequest{
		ConfigBefore: map[string]string{"foo": "bar"},
		ConfigAfter:  map[string]string{},
	}).Return(pconnector.DestinationLifecycleOnUpdatedResponse{}, nil)
	destMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.DestinationOpenResponse{}, nil)
	stream := &builtin.InMemoryDestinationRunStream{}
	destMock.EXPECT().NewStream().Return(stream)
	destMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.DestinationRunStream) error {
		stream.Init(ctx)
		return nil
	})
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil)

	is.NoErr(dest.Open(ctx))
	is.NoErr(dest.Teardown(ctx))
}

// TestSource_Open_PreTrackingWithoutPositionOrStart_Refuses is the "existing
// connectors" half of #3816: a source this version did not create, with no
// position and no recorded start, may have run under an older version.
// "created" is not sent, the plugin is not opened, nothing is written, and the
// error is coded, fatal and names both remedies.
func TestSource_Open_PreTrackingWithoutPositionOrStart_Refuses(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	track(src.Instance, false)

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	err := src.Open(ctx)
	is.True(err != nil)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorLifecycleProvenanceUnknown.String())
	is.True(cerrors.IsFatalError(err)) // the pipeline degrades, the recovery does not retry it
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.ConfigPath, ConfirmFirstStartConfigPath)
	is.True(len(ce.Suggestion) > 0)
	is.Equal(src.Instance.LastActiveConfig, Config{})
	_, err = NewStore(db, log.Nop()).Get(ctx, src.Instance.ID)
	is.True(cerrors.Is(err, database.ErrKeyNotExist)) // nothing written
}

// TestSource_Open_PreTrackingConfirmed_DeliversCreatedOnce: the operator's
// confirmation lets the pre-tracking source get "created" once; the start is
// recorded, so the next start gets nothing even with the confirmation still
// configured.
func TestSource_Open_PreTrackingConfirmed_DeliversCreatedOnce(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	track(src.Instance, false, src.Instance.ID)

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).Times(2)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).Times(1)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil).Times(2)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).Times(2)

	expectSourceRun(srcMock)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)

	expectSourceRun(srcMock)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_ConfirmationOfAnotherConnector_StillRefuses: a confirmation
// is per connector.
func TestSource_Open_ConfirmationOfAnotherConnector_StillRefuses(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(&inmemory.DB{}))
	track(src.Instance, false, "some-other-connector")

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.Equal(conduiterr.ReasonOf(src.Open(ctx)), CodeConnectorLifecycleProvenanceUnknown.String())
}

// TestSource_Open_PostTracking_DeliversCreated: a source this version created
// (FirstStartPending), with nothing recorded, has never started: it gets
// "created", as every new pipeline's first start must.
func TestSource_Open_PostTracking_DeliversCreated(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	track(src.Instance, true)

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
}

// TestSource_Open_PreTrackingWithPosition_Backfills: a stored position is
// evidence of a run, so the #3814 backfill still applies to a source this
// version did not create.
func TestSource_Open_PreTrackingWithPosition_Backfills(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.State = SourceState{Position: opencdc.Position("p1")}
	track(src.Instance, false)

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), pconnector.SourceOpenRequest{Position: opencdc.Position("p1")}).
		Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), src.Instance.Config)
}

// TestSource_Open_PreTrackingNoSettings_NotRefused: a source with no settings
// gets no lifecycle event at all, so there is no "created" to withhold; its
// start is recorded and it runs.
func TestSource_Open_PreTrackingNoSettings_NotRefused(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.Config.Settings = nil
	track(src.Instance, false)

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	stored := storedActiveConfig(ctx, t, db, src.Instance.ID)
	is.True(stored.Settings != nil)
}

// TestSource_NoSettingsThenSettings_GetsUpdatedNotCreated: a source that ran
// with no settings and later gets some is told "updated", never "created"
// (#3816: its start was recorded as an empty settings map).
func TestSource_NoSettingsThenSettings_GetsUpdatedNotCreated(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.Config.Settings = nil

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).Times(2)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil).Times(2)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).Times(2)

	expectSourceRun(srcMock)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))

	src.Instance.Config = Config{Name: "test-name", Settings: map[string]string{"foo": "bar"}}
	srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
		ConfigBefore: map[string]string{},
		ConfigAfter:  map[string]string{"foo": "bar"},
	}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, nil)
	expectSourceRun(srcMock)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// newTrackingService returns a Service over db.
func newTrackingService(db database.DB, opts ...ServiceOption) *Service {
	return NewService(log.Nop(), db, newLifecycleTestPersister(db), opts...)
}

// seedConnector stores a source connector as an older version would have
// written it: no LastActiveConfig, no state.
func seedConnector(ctx context.Context, t *testing.T, db database.DB, id, pipelineID string, createdAt time.Time) {
	t.Helper()
	inst := &Instance{
		ID: id, Type: TypeSource, PipelineID: pipelineID, Plugin: "test-plugin",
		Config:    Config{Name: id, Settings: map[string]string{"foo": "bar"}},
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	if err := NewStore(db, log.Nop()).Set(ctx, id, inst); err != nil {
		t.Fatalf("seed connector: %v", err)
	}
}

// v023Record is what v0.23.0 reads from a connector record to decide the
// lifecycle event at a start (Source.Open: triggerLifecycleEvent with
// LastActiveConfig.Settings and Config.Settings), decoded with encoding/json
// as its Store.decode does (unknown fields ignored).
type v023Record struct {
	Config           struct{ Settings map[string]string }
	LastActiveConfig struct{ Settings map[string]string }
}

// v023SendsEvent is v0.23.0's decision: an event is sent when its isEqual
// (source.go:1475) says the two settings maps differ.
func v023SendsEvent(r v023Record) bool {
	a, b := r.LastActiveConfig.Settings, r.Config.Settings
	if len(a) != len(b) || (a != nil) != (b != nil) {
		return true
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			return true
		}
	}
	return false
}

// TestStore_FirstStartPending_OlderVersionSendsNoEvent: a connector this
// version created and has not started is stored so that v0.23.0, opening the
// store after a downgrade, sends it no lifecycle event at all. v0.23.0 writes
// LastActiveConfig asynchronously, so a "created" it sent could be lost by a
// SIGKILL and sent again by this version after the source had read (#3816).
// This version still reads the connector as pending, with no LastActiveConfig.
func TestStore_FirstStartPending_OlderVersionSendsNoEvent(t *testing.T) {
	for _, settings := range []map[string]string{{"foo": "bar"}, {}, nil} {
		is := is.New(t)
		ctx := context.Background()
		db := &inmemory.DB{}
		store := NewStore(db, log.Nop())
		inst := &Instance{
			ID: "c", Type: TypeSource, PipelineID: "p", Plugin: "test-plugin",
			Config: Config{Name: "c", Settings: settings}, FirstStartPending: true,
		}
		is.NoErr(store.Set(ctx, "c", inst))

		raw, err := db.Get(ctx, "connector:instance:c")
		is.NoErr(err)
		var old v023Record
		is.NoErr(json.Unmarshal(raw, &old))
		is.True(!v023SendsEvent(old)) // no "created" from v0.23.0

		got, err := store.Get(ctx, "c")
		is.NoErr(err)
		is.True(got.FirstStartPending)
		is.Equal(got.LastActiveConfig, Config{})
		is.Equal(inst.LastActiveConfig, Config{}) // the caller's instance is not changed
	}
}

// TestStore_FirstStartPendingDropped_ReadsAsStarted: an older version that
// rewrites a pending connector's record drops FirstStartPending and keeps the
// LastActiveConfig copy. This version then reads a recorded start: the source
// may have run under the older version, so it never gets "created".
func TestStore_FirstStartPendingDropped_ReadsAsStarted(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	is.NoErr(db.Set(ctx, "connector:instance:test-connector-id", []byte(
		`{"ID":"test-connector-id","Type":1,"Config":{"Name":"test-name","Settings":{"foo":"bar"}},`+
			`"Plugin":"test-plugin","LastActiveConfig":{"Name":"test-name","Settings":{"foo":"bar"}}}`)))
	stored, err := NewStore(db, log.Nop()).Get(ctx, "test-connector-id")
	is.NoErr(err)
	is.True(!stored.FirstStartPending)

	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.LastActiveConfig = stored.LastActiveConfig
	src.Instance.Config = stored.Config
	track(src.Instance, false)
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.Open(ctx)) // no lifecycle call expected
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_PendingWriteFails_StaysPending: when the record of a
// pending connector's first start cannot be written, it stays pending, so
// the retry is still a first start and not a refusal.
func TestSource_Open_PendingWriteFails_StaysPending(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &faultyStoreDB{DB: &inmemory.DB{}, failID: "test-connector-id", setErr: cerrors.New("injected store failure")}
	db.setArmed.Store(true)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	track(src.Instance, true)

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).Times(2)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).Times(2)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).Times(2)

	is.Equal(conduiterr.ReasonOf(src.Open(ctx)), CodeConnectorStatePersistFailed.String())
	is.True(src.Instance.FirstStartPending)

	db.setArmed.Store(false)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	is.NoErr(src.Open(ctx))
	is.True(!src.Instance.FirstStartPending)
	stored, err := NewStore(db, log.Nop()).Get(ctx, src.Instance.ID)
	is.NoErr(err)
	is.True(!stored.FirstStartPending)
	is.Equal(stored.LastActiveConfig, src.Instance.Config)
	is.NoErr(src.Teardown(ctx))
}

// TestService_AttachesLifecycleTracking: instances loaded by Init and made by
// Create carry the tracking (without it the check is skipped and a source an
// older version created would get "created"), and Create marks its connector
// FirstStartPending.
func TestService_AttachesLifecycleTracking(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	seedConnector(ctx, t, db, "old", "p", time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC))

	s := newTrackingService(db)
	is.NoErr(s.Init(ctx))
	loaded, err := s.Get(ctx, "old")
	is.NoErr(err)
	is.True(loaded.lifecycleTracking != nil)
	is.True(loaded.lifecycleTracking.provenanceUnknown(loaded))

	created, err := s.Create(ctx, "new", TypeSource, "test-plugin", "p",
		Config{Name: "new", Settings: map[string]string{"foo": "bar"}}, ProvisionTypeAPI)
	is.NoErr(err)
	is.True(created.lifecycleTracking != nil)
	is.True(created.FirstStartPending)
	is.True(!created.lifecycleTracking.provenanceUnknown(created))
}

// TestService_PreTrackingSource_RecreateGetsCreated is the recreate remedy at
// the service level: the pre-tracking source is refused; deleted and created
// again under the same ID, it is post-tracking and gets "created" once.
func TestService_PreTrackingSource_RecreateGetsCreated(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	seedConnector(ctx, t, db, "old", "p", time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC))

	s := newTrackingService(db)
	is.NoErr(s.Init(ctx))
	srcMock := mock.NewSourcePlugin(ctrl)
	dispenser := mock.NewDispenser(ctrl)
	dispenser.EXPECT().DispenseSource().Return(srcMock, nil).AnyTimes()
	fetcher := fakePluginFetcher{"test-plugin": dispenser}
	var src *Source
	open := func() error {
		inst, err := s.Get(ctx, "old")
		is.NoErr(err)
		conn, err := inst.Connector(ctx, fetcher)
		is.NoErr(err)
		src = conn.(*Source)
		return src.Open(ctx)
	}

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).Times(2)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).Times(2)
	is.Equal(conduiterr.ReasonOf(open()), CodeConnectorLifecycleProvenanceUnknown.String())

	// Never started: the delete has no "deleted" event to send.
	is.NoErr(s.Delete(ctx, "old", fetcher))
	_, err := s.Create(ctx, "old", TypeSource, "test-plugin", "p",
		Config{Name: "old", Settings: map[string]string{"foo": "bar"}}, ProvisionTypeAPI)
	is.NoErr(err)

	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil).Times(1)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	is.NoErr(open())
	is.NoErr(src.Teardown(ctx))
}

// TestSource_Open_NoSettings_WriteFails_PutsMemoryBack: when the record of a
// start with no settings cannot be written, memory goes back to what the
// store holds, nil settings included, so the source is still a connector with
// no settings (no event, no provenance check) on its next Open.
func TestSource_Open_NoSettings_WriteFails_PutsMemoryBack(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &faultyStoreDB{DB: &inmemory.DB{}, failID: "test-connector-id", setErr: cerrors.New("injected store failure")}
	db.setArmed.Store(true)
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.Config.Settings = nil

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	err := src.Open(ctx)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorStatePersistFailed.String())
	is.Equal(src.Instance.LastActiveConfig, Config{})
	is.True(src.Instance.Config.Settings == nil)
}

// TestSource_Open_SettingsRemoved_NoDeletedAtStart: a source that started with
// settings whose settings are later removed (an update with none) gets
// "updated" with an empty after-config at its next start, never "deleted",
// which would tell the plugin to release what its position depends on.
func TestSource_Open_SettingsRemoved_NoDeletedAtStart(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.LastActiveConfig = Config{Name: "test-name", Settings: map[string]string{"foo": "bar"}}
	src.Instance.Config.Settings = nil

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
		ConfigBefore: map[string]string{"foo": "bar"},
		ConfigAfter:  map[string]string{},
	}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}
