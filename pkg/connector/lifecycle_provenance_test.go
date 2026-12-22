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
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	"github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// Tests for #3816: every start is recorded, whatever the plugin answers, and
// a source created before Conduit began recording starts that has no position
// and no recorded start is refused instead of getting "created".

// trackSince attaches a lifecycle tracking that began at since, as
// Service.Init would.
func trackSince(inst *Instance, since time.Time, confirmed ...string) {
	t := &lifecycleTracking{since: since, confirmed: map[string]bool{}}
	for _, id := range confirmed {
		t.confirmed[id] = true
	}
	inst.lifecycleTracking = t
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

// TestSource_Open_PreTrackingWithoutPositionOrStart_Refuses is the "existing
// connectors" half of #3816: a source created before tracking began, with no
// position and no recorded start, may have run under an older version.
// "created" is not sent, the plugin is not opened, nothing is written, and the
// error is coded, fatal and names both remedies.
func TestSource_Open_PreTrackingWithoutPositionOrStart_Refuses(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.CreatedAt = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	trackSince(src.Instance, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))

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
	src.Instance.CreatedAt = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	trackSince(src.Instance, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), src.Instance.ID)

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
	src.Instance.CreatedAt = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	trackSince(src.Instance, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), "some-other-connector")

	srcMock.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil)
	srcMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil)

	is.Equal(conduiterr.ReasonOf(src.Open(ctx)), CodeConnectorLifecycleProvenanceUnknown.String())
}

// TestSource_Open_PostTracking_DeliversCreated: a source created after
// tracking began, with nothing recorded, has never started: it gets
// "created", as every new pipeline's first start must.
func TestSource_Open_PostTracking_DeliversCreated(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	since := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	src.Instance.CreatedAt = since.Add(time.Nanosecond)
	trackSince(src.Instance, since)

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
// evidence of a run, so the #3814 backfill still applies before tracking.
func TestSource_Open_PreTrackingWithPosition_Backfills(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	src, srcMock := newTestSourceWithPersister(ctx, t, ctrl, newLifecycleTestPersister(db))
	src.Instance.CreatedAt = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	src.Instance.State = SourceState{Position: opencdc.Position("p1")}
	trackSince(src.Instance, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))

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
	src.Instance.CreatedAt = time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	trackSince(src.Instance, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))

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

// newTrackingService returns a Service over db whose clock reads now.
func newTrackingService(db database.DB, now time.Time, opts ...ServiceOption) *Service {
	s := NewService(log.Nop(), db, newLifecycleTestPersister(db), opts...)
	s.now = func() time.Time { return now }
	return s
}

// readMarker returns the stored tracking record.
func readMarker(ctx context.Context, t *testing.T, db database.DB) trackingRecord {
	t.Helper()
	raw, err := db.Get(ctx, lifecycleTrackingKey)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	var rec trackingRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("decode marker: %v", err)
	}
	return rec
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

// TestLifecycleTracking_FirstBootWritesMarker: the first Init writes the
// marker; later Inits read it and never move it, so a connector created
// between two boots stays post-tracking.
func TestLifecycleTracking_FirstBootWritesMarker(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	boot1 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	seedConnector(ctx, t, db, "old", "p", boot1.Add(-time.Hour))

	is.NoErr(newTrackingService(db, boot1).Init(ctx))
	rec := readMarker(ctx, t, db)
	is.Equal(rec.Since, boot1)
	is.Equal(rec.Reason, trackingReasonFirstBoot)
	is.Equal(rec.Version, 1)

	s2 := newTrackingService(db, boot1.Add(48*time.Hour))
	is.NoErr(s2.Init(ctx))
	is.Equal(readMarker(ctx, t, db).Since, boot1)
	inst, err := s2.Get(ctx, "old")
	is.NoErr(err)
	is.True(inst.lifecycleTracking.provenanceUnknown(inst))
}

// TestLifecycleTracking_SinceCoversFutureCreatedAt: a connector whose
// CreatedAt is ahead of the clock at the first boot (the clock was ahead when
// it was created) is still pre-tracking.
func TestLifecycleTracking_SinceCoversFutureCreatedAt(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	boot := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	seedConnector(ctx, t, db, "ahead", "p", boot.Add(3*time.Hour))

	s := newTrackingService(db, boot)
	is.NoErr(s.Init(ctx))
	is.Equal(readMarker(ctx, t, db).Since, boot.Add(3*time.Hour))
	inst, err := s.Get(ctx, "ahead")
	is.NoErr(err)
	is.True(inst.lifecycleTracking.provenanceUnknown(inst))
}

// TestLifecycleTracking_UnreadableMarkerRebases: a marker that cannot be
// decoded is replaced by one at now, so every existing connector is
// pre-tracking (it can only refuse more, never send "created" wrongly).
func TestLifecycleTracking_UnreadableMarkerRebases(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	boot := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	seedConnector(ctx, t, db, "c", "p", boot.Add(-time.Minute))
	is.NoErr(db.Set(ctx, lifecycleTrackingKey, []byte("\x00not json")))

	s := newTrackingService(db, boot)
	is.NoErr(s.Init(ctx))
	rec := readMarker(ctx, t, db)
	is.Equal(rec.Since, boot)
	is.Equal(rec.Reason, trackingReasonUnreadable)
	inst, err := s.Get(ctx, "c")
	is.NoErr(err)
	is.True(inst.lifecycleTracking.provenanceUnknown(inst))
}

// TestLifecycleTracking_DowngradeRebases: a source created after the marker,
// with no position and no recorded start, whose pipeline record lacks the
// stamp this version writes, was touched by a version that does not record
// starts (a downgrade and re-upgrade): that version may have started it. The
// marker moves to now and the source is refused like any pre-tracking one.
func TestLifecycleTracking_DowngradeRebases(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	boot1 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	is.NoErr(newTrackingService(db, boot1).Init(ctx))

	// While downgraded: an older version created a pipeline and a source in
	// it (no stamp on its pipeline record) and may have run it.
	created := boot1.Add(time.Hour)
	seedConnector(ctx, t, db, "during-downgrade", "old-pipeline", created)
	is.NoErr(db.Set(ctx, pipelineStoreKeyPrefix+"old-pipeline", []byte(`{"ID":"old-pipeline","Status":2}`)))

	boot2 := boot1.Add(2 * time.Hour)
	s := newTrackingService(db, boot2)
	is.NoErr(s.Init(ctx))
	rec := readMarker(ctx, t, db)
	is.Equal(rec.Since, boot2)
	is.Equal(rec.Reason, trackingReasonDowngrade)
	inst, err := s.Get(ctx, "during-downgrade")
	is.NoErr(err)
	is.True(inst.lifecycleTracking.provenanceUnknown(inst))
}

// TestLifecycleTracking_StampedPipelineDoesNotRebase: the same source, with a
// pipeline record this version wrote, is a genuinely new connector: no rebase,
// and its first start gets "created".
func TestLifecycleTracking_StampedPipelineDoesNotRebase(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	boot1 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	is.NoErr(newTrackingService(db, boot1).Init(ctx))

	created := boot1.Add(time.Hour)
	seedConnector(ctx, t, db, "new", "new-pipeline", created)
	ps := pipeline.NewStore(db)
	is.NoErr(ps.Set(ctx, "new-pipeline", &pipeline.Instance{ID: "new-pipeline", ConnectorIDs: []string{"new"}}))

	s := newTrackingService(db, boot1.Add(2*time.Hour))
	is.NoErr(s.Init(ctx))
	rec := readMarker(ctx, t, db)
	is.Equal(rec.Since, boot1)
	is.Equal(rec.Reason, trackingReasonFirstBoot)
	inst, err := s.Get(ctx, "new")
	is.NoErr(err)
	is.True(!inst.lifecycleTracking.provenanceUnknown(inst))
}

// TestLifecycleTracking_PipelineStamp ties the two packages together: a
// record written by pipeline.Store carries StartsTrackedField, and one
// without it reads as unstamped.
func TestLifecycleTracking_PipelineStamp(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	is.NoErr(pipeline.NewStore(db).Set(ctx, "p", &pipeline.Instance{ID: "p"}))
	ok, err := pipelineRecordStamped(ctx, db, "p")
	is.NoErr(err)
	is.True(ok)

	is.NoErr(db.Set(ctx, pipelineStoreKeyPrefix+"q", []byte(`{"ID":"q"}`)))
	ok, err = pipelineRecordStamped(ctx, db, "q")
	is.NoErr(err)
	is.True(!ok)

	ok, err = pipelineRecordStamped(ctx, db, "missing")
	is.NoErr(err)
	is.True(!ok)
}

// TestLifecycleTracking_MarkerReadErrorFailsInit: a store error reading the
// marker fails Init; no connector is handed out without its provenance.
func TestLifecycleTracking_MarkerReadErrorFailsInit(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &markerGetFailDB{DB: &inmemory.DB{}}
	err := newTrackingService(db, time.Now()).Init(ctx)
	is.True(err != nil)
}

type markerGetFailDB struct{ database.DB }

func (d *markerGetFailDB) Get(ctx context.Context, key string) ([]byte, error) {
	if key == lifecycleTrackingKey {
		return nil, cerrors.New("injected read failure")
	}
	return d.DB.Get(ctx, key)
}

// TestService_AttachesLifecycleTracking: instances loaded by Init and made by
// Create carry the tracking; without it a pre-tracking source would get
// "created".
func TestService_AttachesLifecycleTracking(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	boot := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	seedConnector(ctx, t, db, "old", "p", boot.Add(-time.Hour))

	s := newTrackingService(db, boot)
	is.NoErr(s.Init(ctx))
	loaded, err := s.Get(ctx, "old")
	is.NoErr(err)
	is.True(loaded.lifecycleTracking != nil)
	is.True(loaded.lifecycleTracking.provenanceUnknown(loaded))

	created, err := s.Create(ctx, "new", TypeSource, "test-plugin", "p",
		Config{Name: "new", Settings: map[string]string{"foo": "bar"}}, ProvisionTypeAPI)
	is.NoErr(err)
	is.True(created.lifecycleTracking != nil)
}

// TestService_PreTrackingSource_RecreateGetsCreated is the recreate remedy at
// the service level: the pre-tracking source is refused; deleted and created
// again under the same ID, it is post-tracking and gets "created" once.
func TestService_PreTrackingSource_RecreateGetsCreated(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	db := &inmemory.DB{}
	boot := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	seedConnector(ctx, t, db, "old", "p", boot.Add(-time.Hour))

	s := newTrackingService(db, boot)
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
