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
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	"github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
)

// Tests for #3816: every start is recorded, except a config change the plugin
// answers with Unimplemented (#3832), and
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

// TestSource_Open_UnimplementedUpdate_KeepsActiveConfig (#3832): a config
// change the plugin answers with Unimplemented is not recorded. The source
// still opens, with the new config, and the store keeps the config the plugin
// last acknowledged, so a plugin that implements the events later gets
// "updated" for the change. On main (#3818) the new config was recorded.
func TestSource_Open_UnimplementedUpdate_KeepsActiveConfig(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	old := Config{Name: "test-name", Settings: map[string]string{"foo": "old"}}
	src.Instance.LastActiveConfig = old
	is.NoErr(NewStore(db, log.Nop()).Set(ctx, src.Instance.ID, src.Instance))

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
		ConfigBefore: map[string]string{"foo": "old"},
		ConfigAfter:  map[string]string{"foo": "bar"},
	}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, pconnector.ErrUnimplemented)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	src.Instance.persister.Flush(ctx)

	is.Equal(src.Instance.LastActiveConfig, old)                            // memory keeps it
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID), old)          // and so does the store
	is.Equal(src.Instance.Config.Settings, map[string]string{"foo": "bar"}) // the config itself is untouched
}

// TestDestination_Open_UnimplementedUpdate_KeepsActiveConfig is the
// destination twin of TestSource_Open_UnimplementedUpdate_KeepsActiveConfig.
func TestDestination_Open_UnimplementedUpdate_KeepsActiveConfig(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	dest, destMock := newTestDestinationWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	old := Config{Name: "test-name", Settings: map[string]string{"foo": "old"}}
	dest.Instance.LastActiveConfig = old
	is.NoErr(NewStore(db, log.Nop()).Set(ctx, dest.Instance.ID, dest.Instance))

	destMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.DestinationConfigureResponse{}, nil)
	destMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.DestinationLifecycleOnUpdatedRequest{
		ConfigBefore: map[string]string{"foo": "old"},
		ConfigAfter:  map[string]string{"foo": "bar"},
	}).Return(pconnector.DestinationLifecycleOnUpdatedResponse{}, pconnector.ErrUnimplemented)
	destMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.DestinationOpenResponse{}, nil)
	expectDestinationRun(destMock)
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil)

	is.NoErr(dest.Open(ctx))
	is.NoErr(dest.Teardown(ctx))
	dest.Instance.persister.Flush(ctx)

	is.Equal(dest.Instance.LastActiveConfig, old)
	is.Equal(storedActiveConfig(ctx, t, db, dest.Instance.ID), old)
}

// restartSource loads connector id from db as a restarted process would,
// applies change (an API update made while it was stopped) and stores it, and
// returns its source with a fresh plugin mock (the plugin version this start
// runs).
func restartSource(ctx context.Context, t *testing.T, ctrl *gomock.Controller, db database.DB, id string, change func(*Instance)) (*Source, *mock.SourcePlugin) {
	t.Helper()
	is := is.New(t)
	store := NewStore(db, log.Nop())
	inst, err := store.Get(ctx, id)
	is.NoErr(err)
	if change != nil {
		change(inst)
		is.NoErr(store.Set(ctx, id, inst))
	}
	inst.Init(log.Nop(), newLifecycleTestPersister(db))
	srcMock := mock.NewSourcePlugin(ctrl)
	dispenser := mock.NewDispenser(ctrl)
	dispenser.EXPECT().DispenseSource().Return(srcMock, nil).AnyTimes()
	conn, err := inst.Connector(ctx, fakePluginFetcher{inst.Plugin: dispenser})
	is.NoErr(err)
	return conn.(*Source), srcMock
}

// restartDestination is restartSource for a destination.
func restartDestination(ctx context.Context, t *testing.T, ctrl *gomock.Controller, db database.DB, id string, change func(*Instance)) (*Destination, *mock.DestinationPlugin) {
	t.Helper()
	is := is.New(t)
	store := NewStore(db, log.Nop())
	inst, err := store.Get(ctx, id)
	is.NoErr(err)
	if change != nil {
		change(inst)
		is.NoErr(store.Set(ctx, id, inst))
	}
	inst.Init(log.Nop(), newLifecycleTestPersister(db))
	destMock := mock.NewDestinationPlugin(ctrl)
	dispenser := mock.NewDispenser(ctrl)
	dispenser.EXPECT().DispenseDestination().Return(destMock, nil).AnyTimes()
	conn, err := inst.Connector(ctx, fakePluginFetcher{inst.Plugin: dispenser})
	is.NoErr(err)
	return conn.(*Destination), destMock
}

// expectDestinationRun expects the stream setup that follows a successful
// destination plugin Open.
func expectDestinationRun(destMock *mock.DestinationPlugin) {
	stream := &builtin.InMemoryDestinationRunStream{}
	destMock.EXPECT().NewStream().Return(stream)
	destMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.DestinationRunStream) error {
		stream.Init(ctx)
		return nil
	})
}

// TestSource_DowngradeChangeUpgrade_GetsUpdated is the sequence in #3832: a
// source starts with config A on a plugin with lifecycle events, the plugin
// is downgraded to one without them, the config changes to B, and the plugin
// is upgraded again. The upgraded plugin gets "updated A to B" before it
// opens. On main the downgraded start recorded B, so the upgraded plugin got
// no event and never learned of the change.
func TestSource_DowngradeChangeUpgrade_GetsUpdated(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	a := map[string]string{"slot": "a"}
	b := map[string]string{"slot": "b"}

	// 1. First start, lifecycle plugin: "created" A, A recorded.
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.Config.Settings = a
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), pconnector.SourceLifecycleOnCreatedRequest{Config: a}).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID).Settings, a)

	// 2. Plugin downgraded, config changed to B: "updated" answered
	// Unimplemented. The source opens with B; A stays recorded.
	src, srcMock = restartSource(ctx, t, ctrl, db, src.Instance.ID, func(inst *Instance) { inst.Config.Settings = b })
	srcMock.EXPECT().Configure(gomock.Any(), pconnector.SourceConfigureRequest{Config: b}).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnUpdatedResponse{}, pconnector.ErrUnimplemented)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	src.Instance.persister.Flush(ctx)
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID).Settings, a)

	// 3. Plugin upgraded: it gets "updated A to B" before it opens, and B is
	// recorded before Open.
	src, srcMock = restartSource(ctx, t, ctrl, db, src.Instance.ID, nil)
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	updated := srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
		ConfigBefore: a,
		ConfigAfter:  b,
	}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.SourceOpenRequest) (pconnector.SourceOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID).Settings, b) // recorded before Open
			return pconnector.SourceOpenResponse{}, nil
		}).After(updated.Call)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))

	// 4. Next start: nothing owed, no event (the mock fails on any lifecycle
	// call).
	src, srcMock = restartSource(ctx, t, ctrl, db, src.Instance.ID, nil)
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
}

// TestDestination_DowngradeChangeUpgrade_GetsUpdated is the destination twin
// of TestSource_DowngradeChangeUpgrade_GetsUpdated.
func TestDestination_DowngradeChangeUpgrade_GetsUpdated(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	a := map[string]string{"table": "a"}
	b := map[string]string{"table": "b"}

	dest, destMock := newTestDestinationWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	dest.Instance.Config.Settings = a
	destMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.DestinationConfigureResponse{}, nil)
	destMock.EXPECT().LifecycleOnCreated(gomock.Any(), pconnector.DestinationLifecycleOnCreatedRequest{Config: a}).
		Return(pconnector.DestinationLifecycleOnCreatedResponse{}, nil)
	destMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.DestinationOpenResponse{}, nil)
	expectDestinationRun(destMock)
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil)
	is.NoErr(dest.Open(ctx))
	is.NoErr(dest.Teardown(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, dest.Instance.ID).Settings, a)

	dest, destMock = restartDestination(ctx, t, ctrl, db, dest.Instance.ID, func(inst *Instance) { inst.Config.Settings = b })
	destMock.EXPECT().Configure(gomock.Any(), pconnector.DestinationConfigureRequest{Config: b}).Return(pconnector.DestinationConfigureResponse{}, nil)
	destMock.EXPECT().LifecycleOnUpdated(gomock.Any(), gomock.Any()).
		Return(pconnector.DestinationLifecycleOnUpdatedResponse{}, pconnector.ErrUnimplemented)
	destMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.DestinationOpenResponse{}, nil)
	expectDestinationRun(destMock)
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil)
	is.NoErr(dest.Open(ctx))
	is.NoErr(dest.Teardown(ctx))
	dest.Instance.persister.Flush(ctx)
	is.Equal(storedActiveConfig(ctx, t, db, dest.Instance.ID).Settings, a)

	dest, destMock = restartDestination(ctx, t, ctrl, db, dest.Instance.ID, nil)
	destMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.DestinationConfigureResponse{}, nil)
	updated := destMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.DestinationLifecycleOnUpdatedRequest{
		ConfigBefore: a,
		ConfigAfter:  b,
	}).Return(pconnector.DestinationLifecycleOnUpdatedResponse{}, nil)
	destMock.EXPECT().Open(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.DestinationOpenRequest) (pconnector.DestinationOpenResponse, error) {
			is.Equal(storedActiveConfig(ctx, t, db, dest.Instance.ID).Settings, b)
			return pconnector.DestinationOpenResponse{}, nil
		}).After(updated.Call)
	expectDestinationRun(destMock)
	destMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil)
	is.NoErr(dest.Open(ctx))
	is.NoErr(dest.Teardown(ctx))
}

// TestSource_NeverLifecyclePlugin_ChangedConfig_StartsEveryTime: the cost of
// keeping the old LastActiveConfig (#3832) for a plugin that never implements
// lifecycle events is one Unimplemented "updated" per start. It is not
// refused, not stuck behind a pending write, still opens with the current
// config every time, and can still be deleted (its "deleted" is answered
// Unimplemented too).
func TestSource_NeverLifecyclePlugin_ChangedConfig_StartsEveryTime(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	a := map[string]string{"foo": "a"}
	b := map[string]string{"foo": "b"}

	// First start: "created" answered Unimplemented, A recorded (#3816).
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.Config.Settings = a
	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, pconnector.ErrUnimplemented)
	srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
	expectSourceRun(srcMock)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.Open(ctx))
	is.NoErr(src.Teardown(ctx))
	is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID).Settings, a)

	// The config changes to B; three restarts, each in a new process.
	change := func(inst *Instance) { inst.Config.Settings = b }
	for i := 0; i < 3; i++ {
		src, srcMock = restartSource(ctx, t, ctrl, db, src.Instance.ID, change)
		change = nil
		srcMock.EXPECT().Configure(gomock.Any(), pconnector.SourceConfigureRequest{Config: b}).Return(pconnector.SourceConfigureResponse{}, nil)
		srcMock.EXPECT().LifecycleOnUpdated(gomock.Any(), pconnector.SourceLifecycleOnUpdatedRequest{
			ConfigBefore: a,
			ConfigAfter:  b,
		}).Return(pconnector.SourceLifecycleOnUpdatedResponse{}, pconnector.ErrUnimplemented)
		srcMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, nil)
		expectSourceRun(srcMock)
		srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
		is.NoErr(src.Open(ctx))
		is.NoErr(src.Teardown(ctx))
		is.NoErr(src.Instance.checkActiveConfigWrite()) // no write left pending
		src.Instance.persister.Flush(ctx)
		is.Equal(storedActiveConfig(ctx, t, db, src.Instance.ID).Settings, a)
	}

	// Delete: "deleted" with the recorded config, answered Unimplemented.
	srcMock.EXPECT().LifecycleOnDeleted(gomock.Any(), pconnector.SourceLifecycleOnDeletedRequest{Config: a}).
		Return(pconnector.SourceLifecycleOnDeletedResponse{}, pconnector.ErrUnimplemented)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.OnDelete(ctx))
	is.True(!src.Instance.deleteHookRan)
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

// v023Record is what v0.21 to v0.23 read from a connector record to decide
// the lifecycle event (Source.triggerLifecycleEvent with
// LastActiveConfig.Settings and Config.Settings), decoded as their
// Store.decode does (go-json, unknown fields ignored).
type v023Record struct {
	Config           struct{ Settings map[string]string }
	LastActiveConfig struct{ Settings map[string]string }
}

// v023Event is v0.23.0's Source.triggerLifecycleEvent (source.go:1356-1420)
// without the plugin call: it returns the event v0.23.0 would send for
// oldConfig to newConfig ("" for none), or the error that fails the start.
// isEqual is source.go:1475; the settings go through env.ResolveSettings, as
// its pluginSettings does for events (its reserved-key strip does not apply:
// FirstStartPendingSettingKey is outside the reserved namespace). allow is the
// operator's env.allow, which a malformed reference does not depend on.
func v023Event(allow *env.Allowlist, oldConfig, newConfig map[string]string) (string, error) {
	if v023IsEqual(oldConfig, newConfig) {
		return "", nil
	}
	if oldConfig != nil {
		if _, err := env.ResolveSettings(allow, oldConfig); err != nil {
			if newConfig == nil {
				return "", nil // "deleted" skipped with a warning; the delete goes on
			}
			return "", err
		}
	}
	switch {
	case oldConfig == nil && newConfig != nil:
		return "created", nil
	case oldConfig != nil && newConfig != nil:
		return "updated", nil
	case oldConfig != nil && newConfig == nil:
		return "deleted", nil
	}
	return "", nil
}

// v023IsEqual is v0.23.0's Source.isEqual.
func v023IsEqual(cfg1, cfg2 map[string]string) bool {
	if len(cfg1) != len(cfg2) {
		return false
	}
	for k, v := range cfg1 {
		if w, ok := cfg2[k]; !ok || v != w {
			return false
		}
	}
	return (cfg1 != nil) == (cfg2 != nil)
}

// storePending stores a pending connector with settings and returns the store,
// the instance and the record as v0.23 decodes it.
func storePending(ctx context.Context, t *testing.T, settings map[string]string) (*Store, *Instance, v023Record) {
	t.Helper()
	db := &inmemory.DB{}
	store := NewStore(db, log.Nop())
	inst := &Instance{
		ID: "c", Type: TypeSource, PipelineID: "p", Plugin: "test-plugin",
		Config: Config{Name: "c", Settings: settings}, FirstStartPending: true,
	}
	if err := store.Set(ctx, "c", inst); err != nil {
		t.Fatal(err)
	}
	raw, err := db.Get(ctx, "connector:instance:c")
	if err != nil {
		t.Fatal(err)
	}
	var old v023Record
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	return store, inst, old
}

// allowlists are operator env.allow settings a malformed reference must fail
// under: none, and one that allows ordinary variables.
func allowlists(t *testing.T) []*env.Allowlist {
	t.Helper()
	some, err := env.NewAllowlist([]string{"HOME", "PATH", "PGPASSWORD"})
	if err != nil {
		t.Fatal(err)
	}
	return []*env.Allowlist{nil, some}
}

// TestStore_FirstStartPending_RoundTrip: a pending connector reads back as
// pending with no LastActiveConfig, whatever its settings, and the caller's
// instance is not changed by the store's encoding.
func TestStore_FirstStartPending_RoundTrip(t *testing.T) {
	for _, settings := range []map[string]string{{"foo": "bar"}, {}, nil} {
		is := is.New(t)
		ctx := context.Background()
		store, inst, _ := storePending(ctx, t, settings)
		got, err := store.Get(ctx, "c")
		is.NoErr(err)
		is.True(got.FirstStartPending)
		is.Equal(got.LastActiveConfig, Config{})
		is.Equal(got.Config.Settings, settings)
		is.Equal(inst.LastActiveConfig, Config{})
	}
}

// TestStore_FirstStartPending_OlderVersionRefusesStart: v0.21 to v0.23,
// starting a pending connector after a downgrade, fail to resolve the stored
// LastActiveConfig and refuse the start before any "created" (#3816, #3818).
// They write LastActiveConfig asynchronously, so a "created" from them could
// be lost by a crash and sent again by this version after the source read.
func TestStore_FirstStartPending_OlderVersionRefusesStart(t *testing.T) {
	for _, settings := range []map[string]string{{"foo": "bar"}, {}} {
		for _, allow := range allowlists(t) {
			is := is.New(t)
			_, _, old := storePending(context.Background(), t, settings)
			event, err := v023Event(allow, old.LastActiveConfig.Settings, old.Config.Settings)
			is.Equal(event, "")
			is.Equal(conduiterr.ReasonOf(err), env.CodeEnvRefMalformed.String())
		}
	}
}

// v023Delete is v0.23.0's Service.Delete up to the plugin call
// (service.go:343, delete_force.go:80-112, then Instance.Close sending the
// event through triggerLifecycleEvent at source.go:1267): it returns the error
// that refuses the delete, or the event the plugin gets ("" for none). v0.21.0
// and v0.22.0 have the same checkDeleteHook. A refused delete keeps the
// connector; a forced one deletes it.
func v023Delete(allow *env.Allowlist, lastActive map[string]string, force bool) (string, error) {
	if lastActive != nil {
		// checkDeleteHook: pluginSettings(LastActiveConfig, useEvent)
		if _, err := env.ResolveSettings(allow, lastActive); err != nil {
			if !force {
				ce := conduiterr.New(v023CodeDeleteHookUnresolvable, "connector cannot be deleted: "+err.Error())
				return "", ce
			}
		}
	}
	return v023Event(allow, lastActive, nil)
}

// v023CodeDeleteHookUnresolvable is v0.23.0's
// connector.delete_hook_unresolvable (codes.go:71), registered here under a
// test-only name because this version does not have it.
var v023CodeDeleteHookUnresolvable = conduiterr.Register("test.v023.connector.delete_hook_unresolvable", codes.FailedPrecondition)

// TestStore_FirstStartPending_OlderVersionDeleteNeedsForce: on v0.21 to v0.23
// a plain delete of a pending connector is refused (its stored settings do
// not resolve, so the deletion hook cannot run), and a forced delete
// (DELETE /v1/connectors/{id}?force=true) deletes it and sends no "deleted".
// A "deleted" would make a Postgres source drop the slot named in its
// settings, which, with the default name, can be another connector's slot.
func TestStore_FirstStartPending_OlderVersionDeleteNeedsForce(t *testing.T) {
	for _, allow := range allowlists(t) {
		is := is.New(t)
		_, _, old := storePending(context.Background(), t, map[string]string{"foo": "bar"})

		event, err := v023Delete(allow, old.LastActiveConfig.Settings, false)
		is.Equal(conduiterr.ReasonOf(err), v023CodeDeleteHookUnresolvable.String())
		is.Equal(event, "")

		event, err = v023Delete(allow, old.LastActiveConfig.Settings, true)
		is.NoErr(err) // deleted
		is.Equal(event, "")
	}
}

// TestStore_FirstStartPending_FlagDroppedByOlderVersion_StillPending: an
// older version that rewrites a pending connector's record (an update) drops
// FirstStartPending but keeps the stored LastActiveConfig with the pending
// key. It cannot have started the connector (the key fails its start), so the
// connector still reads as pending and its first start here gets "created".
func TestStore_FirstStartPending_FlagDroppedByOlderVersion_StillPending(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	raw, err := json.Marshal(map[string]any{
		"ID": "c", "Type": TypeSource, "Plugin": "test-plugin",
		"Config": map[string]any{"Name": "c", "Settings": map[string]string{"foo": "baz"}},
		"LastActiveConfig": map[string]any{"Name": "c", "Settings": map[string]string{
			"foo": "bar", FirstStartPendingSettingKey: firstStartPendingSettingValue,
		}},
	})
	is.NoErr(err)
	is.NoErr(db.Set(ctx, "connector:instance:c", raw))
	got, err := NewStore(db, log.Nop()).Get(ctx, "c")
	is.NoErr(err)
	is.True(got.FirstStartPending)
	is.Equal(got.LastActiveConfig, Config{})
}

// TestPluginSettings_StripsFirstStartPendingKey: the pending key never
// reaches a plugin. In lifecycle-event settings (where a pending
// LastActiveConfig could appear) it is stripped and its malformed reference
// fails nothing; in the settings a plugin is configured with it is refused.
func TestPluginSettings_StripsFirstStartPendingKey(t *testing.T) {
	is := is.New(t)
	inst := &Instance{ID: "c", Plugin: "test-plugin"}
	settings := pendingActiveConfig(Config{Settings: map[string]string{"foo": "bar"}}).Settings
	got, err := inst.pluginSettings(settings, useEvent, nil)
	is.NoErr(err)
	is.Equal(got, map[string]string{"foo": "bar"})
	got, err = inst.pluginSettings(settings, useConfigure, nil)
	is.Equal(conduiterr.ReasonOf(err), CodeConnectorReservedSetting.String())
	is.Equal(got, nil)
	is.Equal(len(settings), 2) // the input is not changed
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

// TestCheckReservedSettings_RefusesFirstStartPendingKey: a user cannot set the
// pending key, at create, update or configure. Set on a started connector it
// would be stored in LastActiveConfig and read back as pending, and the next
// start would send "created" again (#3816).
func TestCheckReservedSettings_RefusesFirstStartPendingKey(t *testing.T) {
	for _, k := range []string{FirstStartPendingSettingKey, " " + FirstStartPendingSettingKey} {
		is := is.New(t)
		err := CheckReservedSettings(map[string]string{"foo": "bar", k: "x"})
		is.Equal(conduiterr.ReasonOf(err), CodeConnectorReservedSetting.String())
	}
}
