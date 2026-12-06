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

package provisioning

// Tests of DeleteAPI. The race they pin: a Start between the caller's last look
// at a pipeline's positions and the delete of its sources lets a run ack a
// record, and the delete then drops a position the caller never agreed to
// lose. The mutation mark, held from the guard through the last delete, refuses
// that Start. Each test fires the Start from inside the window.

import (
	"context"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	lifecyclev1 "github.com/conduitio/conduit/pkg/lifecycle"
	lifecyclev2 "github.com/conduitio/conduit/pkg/lifecycle-poc"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

var errPositionHeldTest = cerrors.New("injected: a position is held")

func (m *markLifecycle) note(e string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, e)
}

func TestDeleteAPI_Running_StopsMarksGuardsThenDeletesUnderTheMark(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, _ := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)

	var startInGuard, startInDelete error
	connSrv.EXPECT().Delete(gomock.Any(), "p1:conn:src", gomock.Any()).
		DoAndReturn(func(context.Context, string, connector.PluginDispenserFetcher) error {
			ml.note("delete-source")
			startInDelete = ml.Start(ctx, "p1") // an external Start while the source is deleted
			return nil
		})
	pipSrv.EXPECT().Delete(gomock.Any(), "p1").DoAndReturn(func(context.Context, string) error {
		ml.note("delete-pipeline")
		return nil
	})

	err := srv.DeleteAPI(ctx, "p1", func(context.Context) error {
		ml.note("guard")
		startInGuard = ml.Start(ctx, "p1") // an external Start between the look and the delete
		return nil
	})
	is.NoErr(err)

	// Drained, marked, looked, deleted, unmarked: in that order.
	is.Equal(ml.events, []string{"stop", "mark", "guard", "delete-source", "delete-pipeline", "unmark"})
	is.True(cerrors.Is(startInGuard, pipeline.ErrPipelineConfigChanging))  // refused between the look and the delete
	is.True(cerrors.Is(startInDelete, pipeline.ErrPipelineConfigChanging)) // and during it
	is.Equal(ml.marks, 0)
}

func TestDeleteAPI_GuardRefusal_DeletesNothingAndReleasesTheMark(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, _ := settingsUpdateFixture()
	expectExport(pipSrv, connSrv, procSrv, old)
	// No Delete expectation: any delete call fails the test.

	err := srv.DeleteAPI(ctx, "p1", func(context.Context) error { return errPositionHeldTest })
	is.True(cerrors.Is(err, errPositionHeldTest))
	is.Equal(ml.marks, 0)
	is.Equal(ml.events, []string{"mark", "unmark"})
}

func TestDeleteAPI_NilGuardChecksNothing(t *testing.T) {
	is := is.New(t)
	srv, pipSrv, connSrv, procSrv, _ := newMarkService(t)
	old, _ := settingsUpdateFixture()
	expectExport(pipSrv, connSrv, procSrv, old)
	connSrv.EXPECT().Delete(gomock.Any(), "p1:conn:src", gomock.Any()).Return(nil)
	pipSrv.EXPECT().Delete(gomock.Any(), "p1").Return(nil)
	is.NoErr(srv.DeleteAPI(context.Background(), "p1", nil))
}

// A Start that wins the gap between the stop and the mark: stopped again, a
// bounded number of times, then the call fails, the guard never ran and
// nothing was deleted.
func TestDeleteAPI_RunAdmittedAfterStop_DeletesNothing(t *testing.T) {
	is := is.New(t)
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, _ := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)
	ml.running = true
	guardRan := false

	err := srv.DeleteAPI(context.Background(), "p1", func(context.Context) error { guardRan = true; return nil })
	is.True(cerrors.Is(err, pipeline.ErrPipelineRunning))
	is.True(!guardRan)
	is.Equal(ml.marks, 0)
}

func TestDeleteAPI_RefusesAPipelineThatIsNotAPIProvisioned(t *testing.T) {
	is := is.New(t)
	srv, pipSrv, _, _, ml := newMarkService(t)
	pipSrv.EXPECT().Get(gomock.Any(), "p1").Return(&pipeline.Instance{ID: "p1", ProvisionedBy: pipeline.ProvisionTypeConfig}, nil).AnyTimes()
	err := srv.DeleteAPI(context.Background(), "p1", nil)
	is.True(cerrors.Is(err, ErrNotProvisionedByAPI))
	is.Equal(len(ml.events), 0) // not stopped, not marked
}

func TestDeleteAPI_FailureMidDelete_ReleasesTheMark(t *testing.T) {
	is := is.New(t)
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, _ := settingsUpdateFixture()
	expectExport(pipSrv, connSrv, procSrv, old)
	connSrv.EXPECT().Delete(gomock.Any(), "p1:conn:src", gomock.Any()).Return(cerrors.New("injected: delete failed"))
	err := srv.DeleteAPI(context.Background(), "p1", nil)
	is.True(err != nil)
	is.Equal(ml.marks, 0)
}

// The same race against the real lifecycle services: an external Start fired
// from the guard and from inside the delete is refused.
func TestDeleteAPI_RealLifecycle_StartRefusedFromTheGuardThroughTheDelete(t *testing.T) {
	cfg := &lifecyclev1.ErrRecoveryCfg{MinDelay: time.Millisecond, MaxDelay: time.Millisecond, BackoffFactor: 2, MaxRetriesWindow: time.Minute}
	pls := staticPipelineService{}
	engines := map[string]LifecycleService{
		"v1": lifecyclev1.NewService(log.Nop(), cfg, noopV2ConnectorService{}, noopV1ProcessorService{}, noopV2ConnectorPluginService{}, pls),
		"v2": lifecyclev2.NewService(log.Nop(), cfg, noopV2ConnectorService{}, noopV2ProcessorService{}, noopV2ConnectorPluginService{}, pls, true),
	}
	for name, lc := range engines {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			srv, pipSrv, connSrv, procSrv, _ := newMarkService(t)
			srv.lifecycleService = lc
			old, _ := settingsUpdateFixture()
			expectExport(pipSrv, connSrv, procSrv, old)
			var inGuard, inDelete error
			connSrv.EXPECT().Delete(gomock.Any(), "p1:conn:src", gomock.Any()).
				DoAndReturn(func(context.Context, string, connector.PluginDispenserFetcher) error {
					inDelete = lc.Start(ctx, "p1")
					return nil
				})
			pipSrv.EXPECT().Delete(gomock.Any(), "p1").Return(nil)

			is.NoErr(srv.DeleteAPI(ctx, "p1", func(context.Context) error { inGuard = lc.Start(ctx, "p1"); return nil }))
			is.True(cerrors.Is(inGuard, pipeline.ErrPipelineConfigChanging))
			is.True(cerrors.Is(inDelete, pipeline.ErrPipelineConfigChanging))
			is.True(!cerrors.Is(lc.Start(ctx, "p1"), pipeline.ErrPipelineConfigChanging)) // released
		})
	}
}
