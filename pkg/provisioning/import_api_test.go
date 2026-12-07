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

// Tests of ImportAPI, the live import the Kafka Connect REST adapter uses. They
// pin the sequence ApplyPlanLive relies on, with the lifecycle's real admission
// rule modelled by markLifecycle (and the real lifecycle services for the
// race): StopAndWait, then the mutation mark, then one transactional import,
// then the mark released, then Start.

import (
	"context"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	lifecyclev1 "github.com/conduitio/conduit/pkg/lifecycle"
	lifecyclev2 "github.com/conduitio/conduit/pkg/lifecycle-poc"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

func TestImportAPI_Running_StopsAndWaitsThenMarksImportsStarts(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)
	var inside error
	connSrv.EXPECT().Update(gomock.Any(), "p1:conn:src", "builtin:postgres", gomock.Any()).
		DoAndReturn(func(context.Context, string, string, connector.Config) (*connector.Instance, error) {
			inside = ml.Start(ctx, "p1") // an external Start, inside the import
			return &connector.Instance{ID: "p1:conn:src"}, nil
		})

	var sawRunning bool
	err := srv.ImportAPI(ctx, desired, func(wasRunning bool) bool { sawRunning = wasRunning; return wasRunning })
	is.NoErr(err)

	is.True(sawRunning)
	// Waited for the drain, then took the mark, imported, released, started.
	is.Equal(ml.events, []string{"stop", "mark", "unmark", "start"})
	is.True(cerrors.Is(inside, pipeline.ErrPipelineConfigChanging)) // no run can be built from a half-applied config
	is.Equal(ml.marks, 0)
}

func TestImportAPI_NotRunning_DoesNotStopAndStartsOnlyWhenAsked(t *testing.T) {
	for _, start := range []bool{false, true} {
		is := is.New(t)
		ctx := context.Background()
		srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
		old, desired := settingsUpdateFixture()
		expectExport(pipSrv, connSrv, procSrv, old)
		connSrv.EXPECT().Update(gomock.Any(), "p1:conn:src", "builtin:postgres", gomock.Any()).
			Return(&connector.Instance{ID: "p1:conn:src"}, nil)

		sawRunning := true
		err := srv.ImportAPI(ctx, desired, func(wasRunning bool) bool { sawRunning = wasRunning; return start })
		is.NoErr(err)
		is.True(!sawRunning)
		if start {
			is.Equal(ml.events, []string{"mark", "unmark", "start"})
		} else {
			is.Equal(ml.events, []string{"mark", "unmark"})
		}
	}
}

func TestImportAPI_NilStartAfterNeverStarts(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)
	connSrv.EXPECT().Update(gomock.Any(), "p1:conn:src", "builtin:postgres", gomock.Any()).
		Return(&connector.Instance{ID: "p1:conn:src"}, nil)
	is.NoErr(srv.ImportAPI(ctx, desired, nil))
	is.Equal(ml.events, []string{"stop", "mark", "unmark"})
}

// A Start that wins the gap between the stop and the mark: the pipeline is
// stopped again, a bounded number of times, and then the call fails having
// changed nothing (gomock fails the test on any Update).
func TestImportAPI_RunAdmittedAfterStop_RetriesThenChangesNothing(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)
	ml.running = true

	err := srv.ImportAPI(ctx, desired, restoreAll)
	is.True(cerrors.Is(err, pipeline.ErrPipelineRunning))
	is.Equal(len(ml.startLog), 0)
	is.Equal(ml.marks, 0)
	stops := 0
	for _, e := range ml.events {
		if e == "stop" {
			stops++
		}
	}
	is.Equal(stops, importAPIAttempts)
}

func restoreAll(wasRunning bool) bool { return wasRunning }

// The import is one transaction: a failure releases the mark, starts nothing,
// and the pipeline stays stopped.
func TestImportAPI_ImportFails_ReleasesMarkAndStartsNothing(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)
	connSrv.EXPECT().Update(gomock.Any(), "p1:conn:src", "builtin:postgres", gomock.Any()).
		Return(nil, cerrors.New("injected: store write failed"))
	connSrv.EXPECT().Update(gomock.Any(), "p1:conn:src", "builtin:postgres", gomock.Any()).
		Return(&connector.Instance{ID: "p1:conn:src"}, nil).AnyTimes() // the import's own rollback

	err := srv.ImportAPI(ctx, desired, restoreAll)
	is.True(err != nil)
	is.Equal(ml.marks, 0)
	is.Equal(len(ml.startLog), 0)
}

// A start that fails after the commit leaves the new config committed and the
// pipeline stopped, and says so.
func TestImportAPI_StartFailsAfterCommit(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	expectExport(pipSrv, connSrv, procSrv, old)
	connSrv.EXPECT().Update(gomock.Any(), "p1:conn:src", "builtin:postgres", gomock.Any()).
		Return(&connector.Instance{ID: "p1:conn:src"}, nil)
	srv.lifecycleService = &failingStart{markLifecycle: ml}

	err := srv.ImportAPI(ctx, desired, func(bool) bool { return true })
	is.True(err != nil)
	is.True(cerrors.Is(err, errStartFailed))
}

var errStartFailed = cerrors.New("injected: start failed")

type failingStart struct{ *markLifecycle }

func (f *failingStart) Start(context.Context, string) error { return errStartFailed }

// A new pipeline is created tagged as provisioned by the API, so it is an
// ordinary pipeline that a restart does not remove.
func TestImportAPI_CreatesAnAPIPipeline(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, _ := newMarkService(t)
	_, desired := settingsUpdateFixture()
	pipSrv.EXPECT().Get(gomock.Any(), "p1").Return(nil, pipeline.ErrInstanceNotFound).AnyTimes()
	var provisionedBy pipeline.ProvisionType = -1
	pipSrv.EXPECT().Create(gomock.Any(), "p1", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, id string, _ pipeline.Config, p pipeline.ProvisionType) (*pipeline.Instance, error) {
			provisionedBy = p
			return &pipeline.Instance{ID: id}, nil
		})
	pipSrv.EXPECT().UpdateDLQ(gomock.Any(), "p1", gomock.Any()).Return(&pipeline.Instance{ID: "p1"}, nil).AnyTimes()
	pipSrv.EXPECT().AddConnector(gomock.Any(), "p1", gomock.Any()).Return(&pipeline.Instance{ID: "p1"}, nil).AnyTimes()
	connSrv.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&connector.Instance{ID: "p1:conn:src"}, nil).AnyTimes()
	_ = procSrv

	is.NoErr(srv.ImportAPI(ctx, desired, nil))
	is.Equal(provisionedBy, pipeline.ProvisionTypeAPI)
}

// The same race against the real lifecycle services: an external Start fired
// from inside the import is refused with ErrPipelineConfigChanging, and the
// mark is gone afterwards.
func TestImportAPI_RealLifecycle_StartRefusedInsideImport(t *testing.T) {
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
			old, desired := settingsUpdateFixture()
			expectExport(pipSrv, connSrv, procSrv, old)
			var inside error
			connSrv.EXPECT().Update(gomock.Any(), "p1:conn:src", "builtin:postgres", gomock.Any()).
				DoAndReturn(func(context.Context, string, string, connector.Config) (*connector.Instance, error) {
					inside = lc.Start(ctx, "p1")
					return &connector.Instance{ID: "p1:conn:src"}, nil
				})
			is.NoErr(srv.ImportAPI(ctx, desired, nil))
			is.True(cerrors.Is(inside, pipeline.ErrPipelineConfigChanging))
			is.True(!cerrors.Is(lc.Start(ctx, "p1"), pipeline.ErrPipelineConfigChanging)) // released
		})
	}
}

// A change through the Kafka Connect REST adapter that would delete a source
// connector holding a position (a PUT that moves the connector to another id,
// role or class family) is refused with position_reset_refused, before any
// change, like a plan or a startup import is. There is no Delete expectation:
// the strict mocks fail the test if anything is changed.
func TestImportAPI_RefusesPositionDrop(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, _ := newMarkService(t)
	old, desired := settingsUpdateFixture()
	desired.Connectors[0].ID = "p1:conn:src2" // the stored source is deleted
	connSrv.EXPECT().Get(gomock.Any(), "p1:conn:src").Return(&connector.Instance{
		ID: "p1:conn:src", Type: connector.TypeSource, PipelineID: "p1", Plugin: "builtin:postgres",
		State: connector.SourceState{Position: opencdc.Position("10")},
	}, nil).AnyTimes()
	expectExport(pipSrv, connSrv, procSrv, old)

	err := srv.ImportAPI(ctx, desired, nil)
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
}

// A refused change must have no side effects: a running pipeline whose update
// is refused for a position drop is not stopped, and nothing is marked.
func TestImportAPI_RefusedPositionDropLeavesPipelineRunning(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	desired.Connectors[0].ID = "p1:conn:src2"
	connSrv.EXPECT().Get(gomock.Any(), "p1:conn:src").Return(&connector.Instance{
		ID: "p1:conn:src", Type: connector.TypeSource, PipelineID: "p1", Plugin: "builtin:postgres",
		State: connector.SourceState{Position: opencdc.Position("10")},
	}, nil).AnyTimes()
	expectExport(pipSrv, connSrv, procSrv, old)
	inst, _ := pipSrv.Get(ctx, "p1")
	inst.SetStatus(pipeline.StatusRunning)

	err := srv.ImportAPI(ctx, desired, func(bool) bool { return true })
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
	is.Equal(ml.events, []string(nil)) // not stopped, not marked, not started
}

// A position that appears after the preflight (a running source persisting its
// first ack) is caught by the check inside the import. The pipeline has been
// stopped by then, so the refusal must put it back: no position is dropped,
// the PUT is refused, and the pipeline is started again.
func TestImportAPI_PositionAppearsAfterPreflight(t *testing.T) {
	for _, restartFails := range []bool{false, true} {
		name := "restarted"
		if restartFails {
			name = "restart fails"
		}
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
			old, desired := settingsUpdateFixture()
			desired.Connectors[0].ID = "p1:conn:src2"

			var appeared bool
			srv.afterPreflight = func() { appeared = true }
			connSrv.EXPECT().Get(gomock.Any(), "p1:conn:src").DoAndReturn(func(context.Context, string) (*connector.Instance, error) {
				inst := &connector.Instance{ID: "p1:conn:src", Type: connector.TypeSource, PipelineID: "p1", Plugin: "builtin:postgres"}
				if appeared {
					inst.State = connector.SourceState{Position: opencdc.Position("10")}
				}
				return inst, nil
			}).AnyTimes()
			expectExport(pipSrv, connSrv, procSrv, old)
			inst, _ := pipSrv.Get(ctx, "p1")
			inst.SetStatus(pipeline.StatusRunning)
			if restartFails {
				srv.lifecycleService = &failingStart{ml}
			}
			err := srv.ImportAPI(ctx, desired, func(bool) bool { return true })
			var ce *conduiterr.ConduitError
			is.True(cerrors.As(err, &ce))
			if restartFails {
				is.Equal(ce.Code.Reason(), CodeRefusedPipelineNotRestarted.Reason())
				return
			}
			is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
			// stopped for the change, then put back; nothing deleted (the
			// strict ConnectorService mock has no Delete expectation).
			is.Equal(ml.events, []string{"stop", "mark", "unmark", "start"})
		})
	}
}

// The restart after a backstop refusal is only for a pipeline that was
// running: a stopped one stays stopped, and nothing is started.
func TestImportAPI_PositionAppearsAfterPreflight_StoppedPipelineStaysStopped(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	desired.Connectors[0].ID = "p1:conn:src2"
	var appeared bool
	srv.afterPreflight = func() { appeared = true }
	connSrv.EXPECT().Get(gomock.Any(), "p1:conn:src").DoAndReturn(func(context.Context, string) (*connector.Instance, error) {
		inst := &connector.Instance{ID: "p1:conn:src", Type: connector.TypeSource, PipelineID: "p1", Plugin: "builtin:postgres"}
		if appeared {
			inst.State = connector.SourceState{Position: opencdc.Position("10")}
		}
		return inst, nil
	}).AnyTimes()
	expectExport(pipSrv, connSrv, procSrv, old) // stored status: not running

	err := srv.ImportAPI(ctx, desired, func(bool) bool { return true })
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
	is.Equal(ml.events, []string{"mark", "unmark"}) // no stop, no start
}

// A config that never went through config.Enrich has no DLQ window. ImportAPI
// refuses it with a coded error before it stops, marks or writes anything,
// where it used to dereference the unset window half way into the import (the
// Kafka Connect REST adapter panicked there).
func TestImportAPI_RefusesUnenrichedConfig(t *testing.T) {
	for name, mutate := range map[string]func(*config.Pipeline){
		"window size":           func(p *config.Pipeline) { p.DLQ.WindowSize = nil },
		"window nack threshold": func(p *config.Pipeline) { p.DLQ.WindowNackThreshold = nil },
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			// A mock service with no expectations: any call to it fails the test.
			srv, _, _, _, ml := newMarkService(t)
			_, desired := settingsUpdateFixture()
			mutate(&desired)

			var started bool
			err := srv.ImportAPI(context.Background(), desired, func(bool) bool { started = true; return true })

			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code.Reason(), CodeConfigNotEnriched.Reason())
			is.True(ce.ConfigPath != "")
			is.True(ce.Suggestion != "")
			is.True(!started)
			is.Equal(len(ml.events), 0) // not stopped, not marked
		})
	}
}

// failingStop is a lifecycle whose StopAndWait fails the way the engine does
// when the source has just failed (#3733): the stop request is recorded, so the
// run ends stopped, and the call returns the error.
type failingStop struct {
	*markLifecycle
	pl  *pipeline.Instance
	err error
}

func (f *failingStop) StopAndWait(ctx context.Context, id string) error {
	_ = f.markLifecycle.StopAndWait(ctx, id)
	f.pl.SetStatus(pipeline.StatusUserStopped)
	return f.err
}

// A stop that fails because the source just failed must not leave the pipeline
// stopped by a change that reports failure, and must not change anything: the
// answer is coded, carries a suggestion, and the pipeline is started again.
func TestImportAPI_StopFailsWhileSourceFails_PutsPipelineBack(t *testing.T) {
	for _, restartFails := range []bool{false, true} {
		name := "restarted"
		if restartFails {
			name = "restart fails"
		}
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
			old, desired := settingsUpdateFixture()
			expectExportRunning(pipSrv, connSrv, procSrv, old)
			inst, err := pipSrv.Get(ctx, "p1")
			is.NoErr(err)
			srv.lifecycleService = &failingStop{markLifecycle: ml, pl: inst, err: cerrors.New("source node is not running")}
			if restartFails {
				srv.lifecycleService = &failingStartAfterStop{&failingStop{markLifecycle: ml, pl: inst, err: cerrors.New("source node is not running")}}
			}

			err = srv.ImportAPI(ctx, desired, func(bool) bool { return true })
			var ce *conduiterr.ConduitError
			is.True(cerrors.As(err, &ce))
			is.True(ce.Suggestion != "")
			if restartFails {
				is.Equal(ce.Code.Reason(), CodeRefusedPipelineNotRestarted.Reason())
				return
			}
			is.Equal(ce.Code.Reason(), CodePipelineStopFailed.Reason())
			// Stopped, never marked, nothing imported (the strict mocks have
			// no Update expectation), and started again.
			is.Equal(ml.events, []string{"stop", "start"})
		})
	}
}

type failingStartAfterStop struct{ *failingStop }

func (f *failingStartAfterStop) Start(context.Context, string) error { return errStartFailed }

// An error the engine already coded (a stop timeout, say) is returned as it
// was: it names the pipeline's state better than this code could.
func TestImportAPI_StopFailsCoded_ReturnedAsIs(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)
	inst, err := pipSrv.Get(ctx, "p1")
	is.NoErr(err)
	engineCoded := conduiterr.New(lifecyclev2.CodeStopAndWaitTimeout, "engine said so")
	srv.lifecycleService = &failingStop{markLifecycle: ml, pl: inst, err: engineCoded}

	err = srv.ImportAPI(ctx, desired, func(bool) bool { return true })
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), lifecyclev2.CodeStopAndWaitTimeout.Reason())
	is.Equal(ml.events, []string{"stop"})
}

// A coded run error wrapped by the stop ("did not stop gracefully") is not an
// engine refusal: the run ended stopped, so it is put back like any other
// stop failure (#3733).
func TestImportAPI_StopFailsWithWrappedCodedRunError_PutsPipelineBack(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	srv, pipSrv, connSrv, procSrv, ml := newMarkService(t)
	old, desired := settingsUpdateFixture()
	expectExportRunning(pipSrv, connSrv, procSrv, old)
	inst, err := pipSrv.Get(ctx, "p1")
	is.NoErr(err)
	runErr := conduiterr.New(CodePlanStale, "source lost its slot")
	srv.lifecycleService = &failingStop{markLifecycle: ml, pl: inst, err: cerrors.Errorf("pipeline p1 did not stop gracefully: %w", runErr)}

	err = srv.ImportAPI(ctx, desired, func(bool) bool { return true })
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), CodePipelineStopFailed.Reason())
	is.Equal(ml.events, []string{"stop", "start"})
}
