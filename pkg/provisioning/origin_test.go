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
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	p1 "github.com/conduitio/conduit/pkg/provisioning/test/pipelines1"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// configPipeline is a pipeline as `conduit pipelines deploy` leaves it:
// tagged ProvisionTypeConfig, with no counterpart in the pipelines directory.
func configPipeline(id string) *pipeline.Instance {
	return &pipeline.Instance{
		ID:            id,
		Config:        pipeline.Config{Name: id},
		ProvisionedBy: pipeline.ProvisionTypeConfig,
		CreatedAt:     time.Unix(1700000000, 123),
	}
}

// TestService_Init_KeepsPipelinesWithoutFileOrigin is the regression test for
// the sev-0 where every restart deleted the pipelines `conduit pipelines
// deploy` had created, with their connectors and positions. The pipelines
// directory is empty and the store holds ProvisionTypeConfig pipelines; with no
// proof of file origin Init must not delete any of them and must say why, with
// a stable code.
func TestService_Init_KeepsPipelinesWithoutFileOrigin(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)

	var logs bytes.Buffer
	logger := log.New(zerolog.New(&logs))
	service, pipelineService, _, _, _, _ := newTestService(ctrl, logger)
	service.pipelinesPath = t.TempDir()

	deployed := configPipeline("deployed")
	stale := configPipeline("stale-marker")
	pipelineService.EXPECT().List(anyCtx).Return(map[string]*pipeline.Instance{
		deployed.ID: deployed,
		stale.ID:    stale,
	})
	// A marker left by an earlier pipeline with the same ID (different
	// CreatedAt) must not authorize deleting this one.
	earlier := configPipeline(stale.ID)
	earlier.CreatedAt = stale.CreatedAt.Add(-time.Hour)
	is.NoErr(service.markFileProvisioned(context.Background(), earlier.ID, earlier))

	// No Delete, Get or connector/processor expectations: any attempt to
	// delete fails the test through the mocks.
	is.NoErr(service.Init(context.Background()))

	out := logs.String()
	is.True(bytes.Contains([]byte(out), []byte(CodePipelineOriginUnknown.Reason())))
	is.True(bytes.Contains([]byte(out), []byte(`"pipeline_id":"deployed"`)))
	is.True(bytes.Contains([]byte(out), []byte(`"pipeline_id":"stale-marker"`)))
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

	fromFile, err := service.isFileProvisioned(context.Background(), pl)
	is.NoErr(err)
	is.True(!fromFile) // the marker goes with the pipeline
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

	fromFile, err := service.isFileProvisioned(context.Background(), created)
	is.NoErr(err)
	is.True(fromFile)
}
