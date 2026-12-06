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

import (
	"context"
	"fmt"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/conduitio/conduit/pkg/provisioning/mock"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// sourcePipelines are a stored pipeline with one source connector and its
// renamed counterpart as the desired config.
func sourcePipelines() (old, renamed config.Pipeline) {
	old = config.Pipeline{
		ID:  "p1",
		DLQ: dlqFixture(),
		Connectors: []config.Connector{
			{ID: "p1:src", Type: config.TypeSource, Plugin: "builtin:generator"},
			{ID: "p1:dst", Type: config.TypeDestination, Plugin: "builtin:log"},
		},
	}
	renamed = old
	renamed.Connectors = []config.Connector{
		{ID: "p1:src2", Type: config.TypeSource, Plugin: "builtin:generator"},
		{ID: "p1:dst", Type: config.TypeDestination, Plugin: "builtin:log"},
	}
	return old, renamed
}

func TestPlan_SourceRename_DropsPosition(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	old, renamed := sourcePipelines()
	connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(&connector.Instance{
		ID: "p1:src", Type: connector.TypeSource, PipelineID: "p1",
		State: connector.SourceState{Position: opencdc.Position("5")},
	}, nil).AnyTimes()
	expectExport(pipSrv, connSrv, procSrv, old)

	diff, err := srv.Plan(ctx, renamed)
	is.NoErr(err)

	drops := diff.PositionDrops()
	is.Equal(len(drops), 1)
	is.Equal(drops[0].ID, "p1:src")
	is.Equal(drops[0].Action, ChangeActionDelete)
	is.Equal(drops[0].Code, CodeConnectorDropsPosition)
	for _, c := range diff.Changes {
		if c.ID != "p1:src" {
			is.True(!c.DropsPosition) // the create of the new id, and the untouched destination, drop nothing
		}
	}
}

func TestHasStoredPosition_Classification(t *testing.T) {
	cases := []struct {
		name  string
		inst  func() (*connector.Instance, error)
		drops bool
	}{
		{"source with position", func() (*connector.Instance, error) {
			return &connector.Instance{State: connector.SourceState{Position: opencdc.Position("5")}}, nil
		}, true},
		{"source never started", func() (*connector.Instance, error) {
			return &connector.Instance{}, nil
		}, false},
		{"source with empty position", func() (*connector.Instance, error) {
			return &connector.Instance{State: connector.SourceState{}}, nil
		}, false},
		{"not stored", func() (*connector.Instance, error) {
			return nil, connector.ErrInstanceNotFound
		}, false},
		{"read fails: fail closed", func() (*connector.Instance, error) {
			return nil, cerrors.New("store unavailable")
		}, true},
		{"unknown state shape: fail closed", func() (*connector.Instance, error) {
			return &connector.Instance{State: "?"}, nil
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			ctrl := gomock.NewController(t)
			srv, _, connSrv, _, _, _ := newTestService(ctrl, log.Nop())
			inst, err := tc.inst()
			connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(inst, err)

			is.Equal(srv.hasStoredPosition(context.Background(), "p1:src"), tc.drops)
		})
	}
}

func TestPlan_DestinationDelete_DropsNothing(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	old, _ := sourcePipelines()
	desired := old
	desired.Connectors = old.Connectors[:1] // the destination is removed
	expectExport(pipSrv, connSrv, procSrv, old)

	diff, err := srv.Plan(context.Background(), desired)
	is.NoErr(err)
	is.Equal(len(diff.PositionDrops()), 0)
}

func TestApplyPlan_RefusesPositionDrop(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	old, renamed := sourcePipelines()
	connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(&connector.Instance{
		ID: "p1:src", Type: connector.TypeSource, PipelineID: "p1",
		State: connector.SourceState{Position: opencdc.Position("5")},
	}, nil).AnyTimes()
	expectExport(pipSrv, connSrv, procSrv, old)

	diff, err := srv.Plan(ctx, renamed)
	is.NoErr(err)

	// No Delete/Create expectation: the strict mocks fail the test if the
	// refusal is not before the first mutation.
	_, err = srv.ApplyPlan(ctx, renamed, diff.Hash)
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
	is.True(ce.Suggestion != "")
}

func TestApplyPlan_PositionDrop_AllowedByOption(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	old, renamed := sourcePipelines()
	connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(&connector.Instance{
		ID: "p1:src", Type: connector.TypeSource, PipelineID: "p1",
		State: connector.SourceState{Position: opencdc.Position("5")},
	}, nil).AnyTimes()
	expectExport(pipSrv, connSrv, procSrv, old)

	// With the option the apply reaches the delete (it is forced to fail so the
	// test needs no full import expectations).
	wantErr := cerrors.New("forced delete failure")
	connSrv.EXPECT().Delete(gomock.Any(), "p1:src", gomock.Any()).Return(wantErr)

	diff, err := srv.Plan(ctx, renamed)
	is.NoErr(err)

	_, err = srv.ApplyPlan(ctx, renamed, diff.Hash, WithPositionReset())
	is.True(cerrors.Is(err, wantErr))
}

func TestApplyPlanLive_RefusesPositionDrop(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	old, renamed := sourcePipelines()
	connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(&connector.Instance{
		ID: "p1:src", Type: connector.TypeSource, PipelineID: "p1",
		State: connector.SourceState{Position: opencdc.Position("5")},
	}, nil).AnyTimes()
	expectExport(pipSrv, connSrv, procSrv, old)

	diff, err := srv.Plan(ctx, renamed)
	is.NoErr(err)

	// Even with the live-restart authorization, and before any lifecycle call
	// (the lifecycle mock has no expectations).
	_, err = srv.ApplyPlanLive(ctx, renamed, diff.Hash, true)
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
}

// TestHasStoredPosition_ReadsSnapshot is the regression test for the reader
// #3651 missed at first: hasStoredPosition (through markPositionDrops, from
// Plan and ApplyPlan) read State off the live instance while a running
// source's Ack replaced it. Here the real connector service writes State, the
// way Source.Ack does (through the instance's data lock), while the plan check
// reads it. Run under -race: the detector reports the unordered read of the
// State interface, which can also be torn. The guard's marker sets
// GOFLAGS=-race so guardmut runs it that way.
func TestHasStoredPosition_ReadsSnapshot(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	conns := connector.NewService(log.Nop(), &inmemory.DB{}, nil)
	_, err := conns.Create(ctx, "p1:src", connector.TypeSource, "builtin:generator", "p1",
		connector.Config{Name: "src"}, connector.ProvisionTypeAPI)
	is.NoErr(err)
	srv := NewService(&inmemory.DB{}, log.Nop(), mock.NewPipelineService(ctrl), conns,
		mock.NewProcessorService(ctrl), mock.NewConnectorPluginService(ctrl), mock.NewLifecycleService(ctrl), "")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			if _, err := conns.SetState(ctx, "p1:src", connector.SourceState{Position: opencdc.Position(fmt.Sprint(i + 1))}); err != nil {
				t.Errorf("SetState: %v", err)
				return
			}
		}
	}()
	for i := 0; i < 200; i++ {
		changes := make([]Change, 0, 2)
		changes = append(changes, Change{Resource: ResourceConnector, Action: ChangeActionDelete, ID: "p1:src"})
		srv.markPositionDrops(ctx, config.Pipeline{}, changes)
	}
	<-done
	// the position written last is what the check sees afterwards
	is.True(srv.hasStoredPosition(ctx, "p1:src"))
}
