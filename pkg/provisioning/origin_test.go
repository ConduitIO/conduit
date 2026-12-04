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
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	p1 "github.com/conduitio/conduit/pkg/provisioning/test/pipelines1"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// configPipeline is a pipeline as `conduit pipelines deploy` leaves it:
// tagged ProvisionTypeConfig, with no counterpart in the pipelines directory.
func pipelineConfigFor(id string) config.Pipeline {
	return config.Pipeline{ID: id, Name: id, DLQ: dlqFixture()}
}

func configPipeline(id string) *pipeline.Instance {
	return &pipeline.Instance{
		ID:            id,
		Config:        pipeline.Config{Name: id},
		ProvisionedBy: pipeline.ProvisionTypeConfig,
		CreatedAt:     time.Unix(1700000000, 123),
	}
}

// TestService_Init_KeepsDeployedPipeline is the regression test for the sev-0
// where every restart deleted the pipelines `conduit pipelines deploy` had
// created, with their connectors and positions. The pipelines directory is
// empty and the store holds a deploy-owned ProvisionTypeConfig pipeline: Init
// must not delete it, must not stop it (it resumes normally: strict mocks fail
// on any UpdateStatus), and must not warn about it on this normal path.
func TestService_Init_KeepsDeployedPipeline(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)

	var logs bytes.Buffer
	service, pipelineService, _, _, _, _ := newTestService(ctrl, log.New(zerolog.New(&logs)))
	service.pipelinesPath = t.TempDir()

	deployed := configPipeline("deployed")
	is.NoErr(service.markDeployed(context.Background(), deployed.ID, deployed))
	pipelineService.EXPECT().List(anyCtx).Return(map[string]*pipeline.Instance{deployed.ID: deployed})

	is.NoErr(service.Init(context.Background()))
	is.True(!bytes.Contains(logs.Bytes(), []byte(CodePipelineOriginUnknown.Reason())))
}

// TestService_Init_StopsPipelineWithoutOriginProof: a pipeline that is not in
// the directory and has no proof of origin (a pre-record file pipeline whose
// file was removed, a deployed pipeline from an older version, a crash before
// the record, a record left by an earlier pipeline with the same id, or both
// records at once) is kept with its connectors and positions but NOT resumed:
// it is marked user-stopped with the coded error. Resuming it would keep data
// flowing that the operator may have removed the file to stop (fail closed).
func TestService_Init_StopsPipelineWithoutOriginProof(t *testing.T) {
	cases := map[string]func(t *testing.T, s *Service, pl *pipeline.Instance){
		"no record": func(*testing.T, *Service, *pipeline.Instance) {},
		"record of an earlier pipeline with the same id": func(t *testing.T, s *Service, pl *pipeline.Instance) {
			earlier := configPipeline(pl.ID)
			earlier.CreatedAt = pl.CreatedAt.Add(-time.Hour)
			is.New(t).NoErr(s.markFileProvisioned(context.Background(), pl.ID, earlier))
		},
		"both records": func(t *testing.T, s *Service, pl *pipeline.Instance) {
			is.New(t).NoErr(s.db.Set(context.Background(), originKey(fileOriginKeyPrefix, pl.ID), originValue(pl)))
			is.New(t).NoErr(s.db.Set(context.Background(), originKey(deployOriginKeyPrefix, pl.ID), originValue(pl)))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ctrl := gomock.NewController(t)

			var logs bytes.Buffer
			service, pipelineService, _, _, _, _ := newTestService(ctrl, log.New(zerolog.New(&logs)))
			service.pipelinesPath = t.TempDir()

			orphan := configPipeline("orphan")
			orphan.SetStatus(pipeline.StatusSystemStopped) // what Init's predecessor leaves a pipeline that was running
			setup(t, service, orphan)
			pipelineService.EXPECT().List(anyCtx).Return(map[string]*pipeline.Instance{orphan.ID: orphan})
			// The stop is the whole point: this call is what keeps the lifecycle
			// service from resuming it. Delete is not expected: strict mocks.
			pipelineService.EXPECT().UpdateStatus(anyCtx, orphan.ID, pipeline.StatusUserStopped, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, _ pipeline.Status, msg string) error {
					is.True(strings.Contains(msg, CodePipelineOriginUnknown.Reason()))
					is.True(strings.Contains(msg, "pipelines apply")) // says how to resume it
					is.True(strings.Contains(msg, "delete"))          // and how to delete it
					return nil
				})

			is.NoErr(service.Init(context.Background()))
			is.True(bytes.Contains(logs.Bytes(), []byte(CodePipelineOriginUnknown.Reason())))
		})
	}
}

// TestService_Init_FailedStopIsReported: if marking the orphan stopped fails,
// the pipeline is still not deleted and Init returns the coded error instead of
// logging "it may resume" and carrying on.
func TestService_Init_FailedStopIsReported(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)

	service, pipelineService, _, _, _, _ := newTestService(ctrl, log.Nop())
	service.pipelinesPath = t.TempDir()

	orphan := configPipeline("orphan")
	pipelineService.EXPECT().List(anyCtx).Return(map[string]*pipeline.Instance{orphan.ID: orphan})
	pipelineService.EXPECT().UpdateStatus(anyCtx, orphan.ID, pipeline.StatusUserStopped, gomock.Any()).Return(cerrors.New("disk full"))

	err := service.Init(context.Background())
	is.True(err != nil)
	is.True(strings.Contains(err.Error(), CodePipelineOriginUnknown.Reason()))
	is.True(strings.Contains(err.Error(), "disk full"))
}

// TestApplyPlan_FileOriginIsRecordedAsFile: an apply made on behalf of a file in
// the pipelines directory (the --dev watcher) is recorded as file-owned, not
// deploy-owned. Otherwise removing the file and restarting resumes the pipeline
// silently, where v0.22.0 removed it (postmortem 20261204, dev-watcher gap).
func TestApplyPlan_FileOriginIsRecordedAsFile(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	cfg := pipelineConfigFor("devfile")
	expectExport(pipSrv, connSrv, procSrv, cfg)
	diff, err := srv.Plan(ctx, cfg)
	is.NoErr(err)

	_, err = srv.ApplyPlan(WithFileOrigin(ctx), cfg, diff.Hash)
	is.NoErr(err)

	inst, _ := pipSrv.Get(ctx, cfg.ID)
	o, err := srv.originOf(ctx, inst)
	is.NoErr(err)
	is.Equal(o, originFile)
}

// TestApplyPlan_RecordsDeployOrigin: an apply (new pipeline, or an empty plan
// against an existing one) records that a deploy owns the pipeline, which is
// what lets Init keep it and resume it, and lets an operator claim an orphan.
func TestApplyPlan_EmptyPlanClaimsOrphan(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	desired := configPipeline("orphan")
	cfg := pipelineConfigFor(desired.ID)
	expectExport(pipSrv, connSrv, procSrv, cfg)
	// expectExport's pipeline Get returns an instance with a zero CreatedAt.
	diff, err := srv.Plan(ctx, cfg)
	is.NoErr(err)
	is.True(diff.Empty())

	_, err = srv.ApplyPlan(ctx, cfg, diff.Hash)
	is.NoErr(err)

	inst, _ := pipSrv.Get(ctx, cfg.ID)
	o, err := srv.originOf(ctx, inst)
	is.NoErr(err)
	is.Equal(o, originDeploy)
}

// TestService_Init_DeletesFileProvisionedPipelineWhenFileRemoved keeps the
// feature the origin record exists to protect: a pipeline Init created from a
// file is removed when its file is removed.
func TestService_Init_DeletesFileProvisionedPipelineWhenFileRemoved(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)

	service, pipelineService, connService, procService, plugService, _ := newTestService(ctrl, log.Nop())
	service.pipelinesPath = t.TempDir()

	pl := oldPipelineInstance
	is.NoErr(service.markFileProvisioned(context.Background(), pl.ID, pl))

	pipelineService.EXPECT().List(anyCtx).Return(map[string]*pipeline.Instance{pl.ID: pl})
	pipelineService.EXPECT().Get(anyCtx, pl.ID).Return(pl, nil).Times(2)
	connService.EXPECT().Get(anyCtx, oldConnector1Instance.ID).Return(oldConnector1Instance, nil).Times(2)
	connService.EXPECT().Get(anyCtx, oldConnector2Instance.ID).Return(oldConnector2Instance, nil).Times(2)
	procService.EXPECT().Get(anyCtx, oldConnectorProcessorInstance.ID).Return(oldConnectorProcessorInstance, nil).Times(2)
	procService.EXPECT().Get(anyCtx, oldPipelineProcessorInstance.ID).Return(oldPipelineProcessorInstance, nil).Times(2)
	pipelineService.EXPECT().Delete(anyCtx, pl.ID).Return(nil)
	connService.EXPECT().Delete(anyCtx, oldConnector1Instance.ID, plugService).Return(nil)
	connService.EXPECT().Delete(anyCtx, oldConnector2Instance.ID, plugService).Return(nil)
	procService.EXPECT().Delete(anyCtx, oldConnectorProcessorInstance.ID).Return(nil)
	procService.EXPECT().Delete(anyCtx, oldPipelineProcessorInstance.ID).Return(nil)

	is.NoErr(service.Init(context.Background()))

	o, err := service.originOf(context.Background(), pl)
	is.NoErr(err)
	is.Equal(o, originUnknown) // the marker goes with the pipeline
}

// TestService_Init_StampsFileOrigin checks the write side: a pipeline Init
// creates from a file is recorded as file-provisioned, which is what later
// lets Init delete it.
func TestService_Init_StampsFileOrigin(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)

	service, pipelineService, connService, procService, _, lifecycleService := newTestService(ctrl, log.Nop())
	service.pipelinesPath = "./test/pipelines1"

	created := &pipeline.Instance{ID: p1.P1.ID, CreatedAt: time.Unix(1700000000, 7)}
	pipelineService.EXPECT().Get(anyCtx, p1.P1.ID).Return(nil, pipeline.ErrInstanceNotFound).Times(2)
	pipelineService.EXPECT().Get(anyCtx, p1.P1.ID).Return(created, nil)
	pipelineService.EXPECT().List(anyCtx)
	pipelineService.EXPECT().CreateWithInstance(anyCtx, p1.P1)
	pipelineService.EXPECT().UpdateDLQ(anyCtx, p1.P1.ID, p1.P1.DLQ)
	pipelineService.EXPECT().AddConnector(anyCtx, p1.P1.ID, p1.P1.ConnectorIDs[0])
	pipelineService.EXPECT().AddConnector(anyCtx, p1.P1.ID, p1.P1.ConnectorIDs[1])
	pipelineService.EXPECT().AddProcessor(anyCtx, p1.P1.ID, p1.P1.ProcessorIDs[0])
	connService.EXPECT().CreateWithInstance(anyCtx, p1.P1C1)
	connService.EXPECT().CreateWithInstance(anyCtx, p1.P1C2)
	connService.EXPECT().AddProcessor(anyCtx, p1.P1C2.ID, p1.P1C2.ProcessorIDs[0])
	procService.EXPECT().CreateWithInstance(anyCtx, p1.P1C2P1)
	procService.EXPECT().CreateWithInstance(anyCtx, p1.P1P1)
	lifecycleService.EXPECT().Start(anyCtx, p1.P1.ID)

	is.NoErr(service.Init(context.Background()))

	o, err := service.originOf(context.Background(), created)
	is.NoErr(err)
	is.Equal(o, originFile)
}
