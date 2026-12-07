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

package orchestrator

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// The API path: the orchestrator hands the connector settings to the real
// connector Service, which refuses the engine's reserved namespace. The
// settings never reach the stored connector, so a user cannot make a
// connector believe the engine's recovery bound is on.
func TestConnectorOrchestrator_RefusesReservedSettings(t *testing.T) {
	reserved := map[string]string{connector.RecoveryBoundSetting: "10"}

	t.Run("create", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		db := &inmemory.DB{}
		plsMock, _, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
		lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).AnyTimes()
		expectMutation(t, lifecycleMock, gomock.Any(), true)
		connService := connector.NewService(log.Nop(), db, connector.NewPersister(log.Nop(), db, connector.DefaultPersisterDelayThreshold, 1))

		pl := &pipeline.Instance{ID: uuid.NewString()}
		pl.SetStatus(pipeline.StatusSystemStopped)
		plsMock.EXPECT().Get(gomock.Any(), pl.ID).Return(pl, nil).MinTimes(1)
		connPluginMock.EXPECT().ValidateDestinationConfig(gomock.Any(), "test-plugin", reserved).Return(nil).AnyTimes()

		orc := NewOrchestrator(db, log.Nop(), plsMock, connService, procsMock, connPluginMock, procPluginMock, lifecycleMock)
		_, err := orc.Connectors.Create(ctx, connector.TypeDestination, "test-plugin", pl.ID,
			connector.Config{Name: "d", Settings: reserved})
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, connector.CodeConnectorReservedSetting)
	})

	t.Run("update", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		db := &inmemory.DB{}
		plsMock, _, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
		lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).AnyTimes()
		expectMutation(t, lifecycleMock, gomock.Any(), true)
		connService := connector.NewService(log.Nop(), db, connector.NewPersister(log.Nop(), db, connector.DefaultPersisterDelayThreshold, 1))

		pl := &pipeline.Instance{ID: uuid.NewString()}
		pl.SetStatus(pipeline.StatusSystemStopped)
		conn, err := connService.Create(ctx, uuid.NewString(), connector.TypeDestination, "test-plugin", pl.ID,
			connector.Config{Name: "d", Settings: map[string]string{"a": "b"}}, connector.ProvisionTypeAPI)
		is.NoErr(err)
		plsMock.EXPECT().Get(gomock.Any(), pl.ID).Return(pl, nil).MinTimes(1)
		connPluginMock.EXPECT().ValidateDestinationConfig(gomock.Any(), "test-plugin", reserved).Return(nil).AnyTimes()

		orc := NewOrchestrator(db, log.Nop(), plsMock, connService, procsMock, connPluginMock, procPluginMock, lifecycleMock)
		_, err = orc.Connectors.Update(ctx, conn.ID, "test-plugin", connector.Config{Name: "d", Settings: reserved})
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, connector.CodeConnectorReservedSetting)
	})

	// Recovery: a connector stored with the key by an older version can be
	// updated through the API to drop it.
	t.Run("update that drops a stored reserved key is accepted", func(t *testing.T) {
		is := is.New(t)
		ctx := context.Background()
		db := &inmemory.DB{}
		plsMock, _, procsMock, connPluginMock, procPluginMock, lifecycleMock := newMockServices(t)
		lifecycleMock.EXPECT().IsActive(gomock.Any()).Return(false).AnyTimes()
		expectMutation(t, lifecycleMock, gomock.Any(), true)
		connService := connector.NewService(log.Nop(), db, connector.NewPersister(log.Nop(), db, connector.DefaultPersisterDelayThreshold, 1))

		pl := &pipeline.Instance{ID: uuid.NewString()}
		pl.SetStatus(pipeline.StatusSystemStopped)
		conn, err := connService.Create(ctx, uuid.NewString(), connector.TypeDestination, "test-plugin", pl.ID,
			connector.Config{Name: "d", Settings: map[string]string{"a": "b"}}, connector.ProvisionTypeAPI)
		is.NoErr(err)
		conn.Config.Settings = map[string]string{"a": "b", connector.RecoveryBoundSetting: "10"} // stored by an older version

		clean := connector.Config{Name: "d", Settings: map[string]string{"a": "b"}}
		plsMock.EXPECT().Get(gomock.Any(), pl.ID).Return(pl, nil).MinTimes(1)
		connPluginMock.EXPECT().ValidateDestinationConfig(gomock.Any(), "test-plugin", clean.Settings).Return(nil)

		orc := NewOrchestrator(db, log.Nop(), plsMock, connService, procsMock, connPluginMock, procPluginMock, lifecycleMock)
		got, err := orc.Connectors.Update(ctx, conn.ID, "test-plugin", clean)
		is.NoErr(err)
		is.Equal(got.Config.Settings, clean.Settings)
	})
}
