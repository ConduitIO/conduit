// Copyright © 2022 Meroxa, Inc.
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
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/orchestrator/mock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

func TestConnectorOrchestrator_Create_Success(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).Times(1)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	want := &connector.Instance{
		ID:   uuid.NewString(),
		Type: connector.TypeSource,
		Config: connector.Config{
			Name:     "test-connector",
			Settings: map[string]string{"foo": "bar"},
		},
		PipelineID:    pl.ID,
		Plugin:        "test-plugin",
		ProcessorIDs:  nil,
		State:         nil,
		ProvisionedBy: connector.ProvisionTypeAPI,
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}

	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	connPluginMock.EXPECT().
		ValidateSourceConfig(
			gomock.AssignableToTypeOf(ctxType),
			want.Plugin,
			want.Config.Settings,
		).Return(nil)
	consMock.EXPECT().
		Create(
			gomock.AssignableToTypeOf(ctxType),
			gomock.AssignableToTypeOf(""),
			connector.TypeSource,
			want.Plugin,
			want.PipelineID,
			want.Config,
			connector.ProvisionTypeAPI,
		).Return(want, nil)
	plsMock.EXPECT().
		AddConnector(gomock.AssignableToTypeOf(ctxType), pl.ID, want.ID).
		Return(pl, nil)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Create(ctx, want.Type, want.Plugin, want.PipelineID, want.Config)
	is.NoErr(err)
	is.Equal(want, got)
}

func TestConnectorOrchestrator_Create_PipelineNotExist(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)

	pipelineID := uuid.NewString()
	wantErr := pipeline.ErrInstanceNotFound
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pipelineID).
		Return(nil, wantErr).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Create(ctx, connector.TypeSource, "test-plugin", pipelineID, connector.Config{})
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
	is.True(got == nil)
}

func TestConnectorOrchestrator_Create_PipelineRunning(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(true).Times(1)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusRecovering) // in recovery backoff: the old status check let this through

	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Create(ctx, connector.TypeSource, "test-plugin", pl.ID, connector.Config{})
	is.True(err != nil)
	is.True(cerrors.Is(err, pipeline.ErrPipelineRunning))
	is.True(got == nil)
}

func TestConnectorOrchestrator_Create_PipelineProvisionByConfig(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)

	pl := &pipeline.Instance{
		ID:            uuid.NewString(),
		ProvisionedBy: pipeline.ProvisionTypeConfig,
	}
	pl.SetStatus(pipeline.StatusRunning)

	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Create(ctx, connector.TypeSource, "test-plugin", pl.ID, connector.Config{})
	is.Equal(got, nil)
	is.True(err != nil)
	is.True(cerrors.Is(err, ErrImmutableProvisionedByConfig)) // expected ErrImmutableProvisionedByConfig
}

func TestConnectorOrchestrator_Create_CreateConnectorError(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).Times(1)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	config := connector.Config{}
	wantErr := cerrors.New("test error")
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	connPluginMock.EXPECT().
		ValidateSourceConfig(
			gomock.AssignableToTypeOf(ctxType),
			"test-plugin",
			config.Settings,
		).Return(nil)
	consMock.EXPECT().
		Create(
			gomock.AssignableToTypeOf(ctxType),
			gomock.AssignableToTypeOf(""),
			connector.TypeSource,
			"test-plugin",
			pl.ID,
			config,
			connector.ProvisionTypeAPI,
		).
		Return(nil, wantErr)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Create(ctx, connector.TypeSource, "test-plugin", pl.ID, config)
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
	is.True(got == nil)
}

func TestConnectorOrchestrator_Create_AddConnectorError(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).Times(1)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	conn := &connector.Instance{
		ID:   uuid.NewString(),
		Type: connector.TypeSource,
		Config: connector.Config{
			Name:     "test-connector",
			Settings: map[string]string{"foo": "bar"},
		},
		PipelineID:    pl.ID,
		Plugin:        "test-plugin",
		ProcessorIDs:  nil,
		State:         nil,
		ProvisionedBy: connector.ProvisionTypeAPI,
		CreatedAt:     time.Now().UTC(),
		UpdatedAt:     time.Now().UTC(),
	}

	wantErr := cerrors.New("test error")
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	connPluginMock.EXPECT().
		ValidateSourceConfig(
			gomock.AssignableToTypeOf(ctxType),
			conn.Plugin,
			conn.Config.Settings,
		).Return(nil)
	consMock.EXPECT().
		Create(
			gomock.AssignableToTypeOf(ctxType),
			gomock.AssignableToTypeOf(""),
			conn.Type,
			conn.Plugin,
			conn.PipelineID,
			conn.Config,
			connector.ProvisionTypeAPI,
		).
		Return(conn, nil)
	plsMock.EXPECT().
		AddConnector(gomock.AssignableToTypeOf(ctxType), pl.ID, conn.ID).
		Return(nil, wantErr)
	// this is called in rollback
	consMock.EXPECT().
		Delete(gomock.AssignableToTypeOf(ctxType), conn.ID, connPluginMock).
		Return(nil)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Create(ctx, connector.TypeSource, conn.Plugin, pl.ID, conn.Config)
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
	is.True(got == nil)
}

func TestConnectorOrchestrator_Delete_Success(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	conn := &connector.Instance{
		ID:         uuid.NewString(),
		PipelineID: pl.ID,
	}

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	consMock.EXPECT().
		Delete(gomock.AssignableToTypeOf(ctxType), conn.ID, connPluginMock).
		Return(nil)
	plsMock.EXPECT().
		RemoveConnector(gomock.AssignableToTypeOf(ctxType), pl.ID, conn.ID).
		Return(pl, nil)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	err := orc.Connectors.Delete(ctx, conn.ID)
	is.NoErr(err)
}

func TestConnectorOrchestrator_Delete_ConnectorNotExist(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)

	id := uuid.NewString()
	wantErr := cerrors.New("connector doesn't exist")
	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), id).
		Return(nil, wantErr).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	err := orc.Connectors.Delete(ctx, id)
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
}

func TestConnectorOrchestrator_Delete_PipelineRunning(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	expectMutation(t, lifecycleMock, gomock.Any(), false)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusRecovering) // in recovery backoff: the old status check let this through

	conn := &connector.Instance{
		ID:         uuid.NewString(),
		PipelineID: pl.ID,
	}

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	err := orc.Connectors.Delete(ctx, conn.ID)
	is.True(err != nil)
	is.True(cerrors.Is(err, pipeline.ErrPipelineRunning)) // sentinel still in the chain

	ce, ok := conduiterr.Get(err)
	is.True(ok) // also carries a machine-actionable ConduitError code
	is.Equal(ce.Code.Reason(), pipeline.CodePipelineRunning.Reason())
	is.True(ce.Suggestion != "") // with a suggested fix
}

func TestConnectorOrchestrator_Delete_ProcessorAttached(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusRunning)

	conn := &connector.Instance{
		ID:           uuid.NewString(),
		PipelineID:   pl.ID,
		ProcessorIDs: []string{uuid.NewString()},
	}

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	err := orc.Connectors.Delete(ctx, conn.ID)
	is.True(err != nil)
	is.True(cerrors.Is(err, ErrConnectorHasProcessorsAttached))
}

func TestConnectorOrchestrator_Delete_Fail(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	conn := &connector.Instance{
		ID:         uuid.NewString(),
		PipelineID: pl.ID,
	}
	wantErr := cerrors.New("connector deletion failed")

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	consMock.EXPECT().
		Delete(gomock.AssignableToTypeOf(ctxType), conn.ID, connPluginMock).
		Return(wantErr)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	err := orc.Connectors.Delete(ctx, conn.ID)
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
}

func TestConnectorOrchestrator_Delete_RemoveConnectorFailed(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	conn := &connector.Instance{
		ID:         uuid.NewString(),
		Plugin:     "test-plugin",
		PipelineID: pl.ID,
	}
	wantErr := cerrors.New("couldn't remove the connector from the pipeline")

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	consMock.EXPECT().
		Delete(gomock.AssignableToTypeOf(ctxType), conn.ID, connPluginMock).
		Return(nil)
	plsMock.EXPECT().
		RemoveConnector(gomock.AssignableToTypeOf(ctxType), pl.ID, conn.ID).
		Return(nil, wantErr)
	// rollback: the same instance is restored, not created again (#3137)
	consMock.EXPECT().
		Restore(gomock.AssignableToTypeOf(ctxType), conn).
		Return(nil)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	err := orc.Connectors.Delete(ctx, conn.ID)
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
}

func TestConnectorOrchestrator_Update_Success(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).Times(1)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	conn := &connector.Instance{
		ID:         uuid.NewString(),
		Plugin:     "test-plugin",
		PipelineID: pl.ID,
		Type:       connector.TypeSource,
		Config: connector.Config{
			Name:     "test-connector",
			Settings: map[string]string{"foo": "bar"},
		},
	}
	newConfig := connector.Config{
		Name:     "updated-connector",
		Settings: map[string]string{"foo": "baz"},
	}
	want := &connector.Instance{
		ID:         uuid.NewString(),
		Plugin:     "test-plugin",
		PipelineID: pl.ID,
		Config:     newConfig,
	}

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	connPluginMock.EXPECT().
		ValidateSourceConfig(gomock.Any(), conn.Plugin, newConfig.Settings).
		Return(nil)
	consMock.EXPECT().
		Update(gomock.AssignableToTypeOf(ctxType), conn.ID, conn.Plugin, newConfig).
		Return(want, nil)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Update(ctx, conn.ID, conn.Plugin, newConfig)
	is.NoErr(err)
	is.Equal(got, want)
}

func TestConnectorOrchestrator_Update_ConnectorNotExist(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)

	id := uuid.NewString()
	wantErr := cerrors.New("connector doesn't exist")
	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), id).
		Return(nil, wantErr).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Update(ctx, id, "test-plugin", connector.Config{})
	is.True(got == nil)
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
}

func TestConnectorOrchestrator_Update_PipelineRunning(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(true).Times(1)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusRecovering) // in recovery backoff: the old status check let this through

	conn := &connector.Instance{
		ID:         uuid.NewString(),
		PipelineID: pl.ID,
	}

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Update(ctx, conn.ID, conn.Plugin, connector.Config{})
	is.True(got == nil)
	is.True(err != nil)
	is.True(cerrors.Is(err, pipeline.ErrPipelineRunning)) // sentinel still in the chain

	ce, ok := conduiterr.Get(err)
	is.True(ok) // also carries a machine-actionable ConduitError code
	is.Equal(ce.Code.Reason(), pipeline.CodePipelineRunning.Reason())
	is.True(ce.Suggestion != "") // with a suggested fix
}

func TestConnectorOrchestrator_Update_Fail(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).Times(1)
	expectMutation(t, lifecycleMock, gomock.Any(), true)

	pl := &pipeline.Instance{
		ID: uuid.NewString(),
	}
	pl.SetStatus(pipeline.StatusSystemStopped)

	conn := &connector.Instance{
		ID:         uuid.NewString(),
		Plugin:     "test-plugin",
		Type:       connector.TypeDestination,
		PipelineID: pl.ID,
	}
	wantErr := cerrors.New("connector update failed")

	consMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), conn.ID).
		Return(conn, nil).MinTimes(1)
	plsMock.EXPECT().
		Get(gomock.AssignableToTypeOf(ctxType), pl.ID).
		Return(pl, nil).MinTimes(1)
	connPluginMock.EXPECT().
		ValidateDestinationConfig(gomock.Any(), conn.Plugin, conn.Config.Settings).
		Return(nil)
	consMock.EXPECT().
		Update(gomock.AssignableToTypeOf(ctxType), conn.ID, conn.Plugin, connector.Config{}).
		Return(nil, wantErr)

	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	got, err := orc.Connectors.Update(ctx, conn.ID, conn.Plugin, connector.Config{})
	is.True(got == nil)
	is.True(err != nil)
	is.True(cerrors.Is(err, wantErr))
}

// The "$$" escape is a literal "$" at runtime, so validation (create and
// update through the API) must see the collapsed text, while the stored
// settings keep the escape.
func TestConnectorOrchestrator_CreateUpdate_ValidateCollapsesDollarEscape(t *testing.T) {
	const stored = `{{ $$x := index .Metadata "t" }}{{ $$x }} ${KEEP} $$${KEEP}`
	const validated = `{{ $x := index .Metadata "t" }}{{ $x }} ${KEEP} $${KEEP}`

	t.Run("create", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
		lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).Times(1)
		expectMutation(t, lifecycleMock, gomock.Any(), true)
		pl := &pipeline.Instance{ID: uuid.NewString()}
		pl.SetStatus(pipeline.StatusSystemStopped)
		cfg := connector.Config{Name: "c", Settings: map[string]string{"topic": stored}}
		want := &connector.Instance{ID: uuid.NewString(), Type: connector.TypeDestination, Plugin: "p", PipelineID: pl.ID, Config: cfg}

		plsMock.EXPECT().Get(gomock.AssignableToTypeOf(ctxType), pl.ID).Return(pl, nil).MinTimes(1)
		connPluginMock.EXPECT().
			ValidateDestinationConfig(gomock.AssignableToTypeOf(ctxType), "p", map[string]string{"topic": validated}).
			Return(nil)
		consMock.EXPECT().
			Create(gomock.AssignableToTypeOf(ctxType), gomock.AssignableToTypeOf(""), connector.TypeDestination, "p", pl.ID, cfg, connector.ProvisionTypeAPI).
			Return(want, nil)
		plsMock.EXPECT().AddConnector(gomock.AssignableToTypeOf(ctxType), pl.ID, want.ID).Return(pl, nil)

		orc := NewOrchestrator(&inmemory.DB{}, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
		_, err := orc.Connectors.Create(ctx, connector.TypeDestination, "p", pl.ID, cfg)
		is.NoErr(err)
		is.Equal(cfg.Settings["topic"], stored) // the caller's settings are not modified
	})

	t.Run("update", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
		lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).Times(1)
		expectMutation(t, lifecycleMock, gomock.Any(), true)
		pl := &pipeline.Instance{ID: uuid.NewString()}
		pl.SetStatus(pipeline.StatusSystemStopped)
		conn := &connector.Instance{
			ID: uuid.NewString(), Plugin: "p", PipelineID: pl.ID, Type: connector.TypeDestination,
			Config: connector.Config{Name: "c", Settings: map[string]string{"topic": "old"}},
		}
		newCfg := connector.Config{Name: "c", Settings: map[string]string{"topic": stored}}

		consMock.EXPECT().Get(gomock.AssignableToTypeOf(ctxType), conn.ID).Return(conn, nil).MinTimes(1)
		plsMock.EXPECT().Get(gomock.AssignableToTypeOf(ctxType), pl.ID).Return(pl, nil).MinTimes(1)
		connPluginMock.EXPECT().
			ValidateDestinationConfig(gomock.Any(), "p", map[string]string{"topic": validated}).
			Return(nil)
		consMock.EXPECT().Update(gomock.AssignableToTypeOf(ctxType), conn.ID, "p", newCfg).Return(conn, nil)

		orc := NewOrchestrator(&inmemory.DB{}, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
		_, err := orc.Connectors.Update(ctx, conn.ID, "p", newCfg)
		is.NoErr(err)
		is.Equal(newCfg.Settings["topic"], stored)
	})
}

// updateFixture arranges the mocks for an update of an API-provisioned source
// connector with the given stored plugin on a stopped pipeline.
func updateFixture(t *testing.T, storedPlugin string, mutates bool) (*Orchestrator, *mock.ConnectorService, *mock.ConnectorPluginService, *connector.Instance) {
	t.Helper()
	db := &inmemory.DB{}
	plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
	lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).AnyTimes()
	if mutates {
		expectMutation(t, lifecycleMock, gomock.Any(), true)
	}

	pl := &pipeline.Instance{ID: uuid.NewString()}
	pl.SetStatus(pipeline.StatusSystemStopped)
	conn := &connector.Instance{
		ID:         uuid.NewString(),
		Plugin:     storedPlugin,
		PipelineID: pl.ID,
		Type:       connector.TypeSource,
		Config: connector.Config{
			Name:     "c",
			Settings: map[string]string{"password": "s3cret", "host": "h"},
		},
	}
	consMock.EXPECT().Get(gomock.Any(), conn.ID).Return(conn, nil).AnyTimes()
	plsMock.EXPECT().Get(gomock.Any(), pl.ID).Return(pl, nil).AnyTimes()
	orc := NewOrchestrator(db, log.Nop(), plsMock, consMock, procsMock, connPluginMock, procPluginMock, lifecycleMock)
	return orc, consMock, connPluginMock, conn
}

// An update that omits "plugin" must keep the stored plugin. Before the fix it
// stored "" and the connector could be neither started nor updated again.
func TestConnectorOrchestrator_Update_OmittedPluginKeepsStored(t *testing.T) {
	is := is.New(t)
	orc, cons, plugins, conn := updateFixture(t, "builtin:generator", true)
	newCfg := connector.Config{Name: "c", Settings: map[string]string{"password": "s3cret", "host": "h2"}}

	plugins.EXPECT().ValidateSourceConfig(gomock.Any(), "builtin:generator", newCfg.Settings).Return(nil)
	cons.EXPECT().
		Update(gomock.Any(), conn.ID, "builtin:generator", newCfg).
		Return(&connector.Instance{ID: conn.ID, Plugin: "builtin:generator", Config: newCfg}, nil)

	got, err := orc.Connectors.Update(context.Background(), conn.ID, "", newCfg)
	is.NoErr(err)
	is.Equal(got.Plugin, "builtin:generator")
}

// The redacted GET -> PUT round trip also works when the client leaves the
// plugin out: before the fix this was refused as a plugin change, a
// misleading error because the plugin was not meant to change.
func TestConnectorOrchestrator_Update_OmittedPluginRedactedRoundTrip(t *testing.T) {
	is := is.New(t)
	orc, cons, plugins, conn := updateFixture(t, "builtin:generator", true)
	sent := connector.Config{Name: "c", Settings: map[string]string{"password": "***", "host": "***"}}
	want := connector.Config{Name: "c", Settings: map[string]string{"password": "s3cret", "host": "h"}}

	plugins.EXPECT().ValidateSourceConfig(gomock.Any(), "builtin:generator", want.Settings).Return(nil)
	cons.EXPECT().
		Update(gomock.Any(), conn.ID, "builtin:generator", want).
		Return(&connector.Instance{ID: conn.ID, Plugin: "builtin:generator", Config: want}, nil)

	_, err := orc.Connectors.Update(context.Background(), conn.ID, "", sent)
	is.NoErr(err)
}

// No plugin in the request and none stored: refuse with a coded error rather
// than storing "" again, and store nothing.
func TestConnectorOrchestrator_Update_NoPluginAnywhere(t *testing.T) {
	is := is.New(t)
	orc, _, _, conn := updateFixture(t, "", false)

	_, err := orc.Connectors.Update(context.Background(), conn.ID, "", connector.Config{Name: "c"})
	is.True(err != nil)
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code, CodePluginRequired)
	is.Equal(ce.ConfigPath, "/plugin")
}

// A connector an earlier version blanked (stored plugin "") is repaired by an
// update that names the plugin. Before the fix the update validated against
// the stored empty plugin and failed with plugin-not-found.
func TestConnectorOrchestrator_Update_RecoversEmptyStoredPlugin(t *testing.T) {
	is := is.New(t)
	orc, cons, plugins, conn := updateFixture(t, "", true)
	newCfg := connector.Config{Name: "c", Settings: map[string]string{"host": "h"}}

	plugins.EXPECT().ValidateSourceConfig(gomock.Any(), "builtin:generator", newCfg.Settings).Return(nil)
	cons.EXPECT().
		Update(gomock.Any(), conn.ID, "builtin:generator", newCfg).
		Return(&connector.Instance{ID: conn.ID, Plugin: "builtin:generator", Config: newCfg}, nil)

	got, err := orc.Connectors.Update(context.Background(), conn.ID, "builtin:generator", newCfg)
	is.NoErr(err)
	is.Equal(got.Plugin, "builtin:generator")
}

// A plugin change is validated against the new plugin, not the one replaced.
func TestConnectorOrchestrator_Update_PluginChangeValidatesNewPlugin(t *testing.T) {
	is := is.New(t)
	orc, _, plugins, conn := updateFixture(t, "builtin:generator", false)
	newCfg := connector.Config{Name: "c", Settings: map[string]string{"host": "h"}}
	wantErr := cerrors.New("no such plugin")

	plugins.EXPECT().ValidateSourceConfig(gomock.Any(), "builtin:nope", newCfg.Settings).Return(wantErr)

	_, err := orc.Connectors.Update(context.Background(), conn.ID, "builtin:nope", newCfg)
	is.True(cerrors.Is(err, wantErr))
}
