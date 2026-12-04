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

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	"github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

func isReserved(is *is.I, err error) {
	is.Helper()
	ce, ok := conduiterr.Get(err)
	is.True(ok) // a coded error
	is.Equal(ce.Code, CodeConnectorReservedSetting)
	is.True(ce.Suggestion != "")
}

func TestCheckReservedSettings(t *testing.T) {
	is := is.New(t)
	is.NoErr(CheckReservedSettings(nil))
	is.NoErr(CheckReservedSettings(map[string]string{"url": "x", "sdk.batch.size": "1"}))
	isReserved(is, CheckReservedSettings(map[string]string{RecoveryBoundSetting: "10"}))
	isReserved(is, CheckReservedSettings(map[string]string{"  " + RecoveryBoundSetting + " ": "10"})) // the SDK trims keys
	isReserved(is, CheckReservedSettings(map[string]string{"conduit.anything": "x"}))
}

// A pipeline file, the API and provisioning all create and update connectors
// through the Service, so refusing there refuses all three.
func TestService_Create_RefusesReservedSettings(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	svc := NewService(log.Nop(), &inmemory.DB{}, NewPersister(log.Nop(), &inmemory.DB{}, DefaultPersisterDelayThreshold, 1))

	_, err := svc.Create(ctx, uuid.NewString(), TypeDestination, "test-plugin", uuid.NewString(),
		Config{Name: "d", Settings: map[string]string{RecoveryBoundSetting: "10"}}, ProvisionTypeConfig)
	isReserved(is, err)

	_, err = svc.Create(ctx, uuid.NewString(), TypeDestination, "test-plugin", uuid.NewString(),
		Config{Name: "d", Settings: map[string]string{RecoveryBoundSetting: "10"}}, ProvisionTypeAPI)
	isReserved(is, err)
}

func TestService_Update_RefusesReservedSettings(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	svc := NewService(log.Nop(), &inmemory.DB{}, NewPersister(log.Nop(), &inmemory.DB{}, DefaultPersisterDelayThreshold, 1))

	conn, err := svc.Create(ctx, uuid.NewString(), TypeDestination, "test-plugin", uuid.NewString(),
		Config{Name: "d", Settings: map[string]string{"a": "b"}}, ProvisionTypeAPI)
	is.NoErr(err)

	_, err = svc.Update(ctx, conn.ID, "test-plugin", Config{Name: "d", Settings: map[string]string{RecoveryBoundSetting: "10"}})
	isReserved(is, err)

	got, err := svc.Get(ctx, conn.ID)
	is.NoErr(err)
	is.Equal(got.Config.Settings, map[string]string{"a": "b"}) // the refused update changed nothing
}

// Settings stored by a version that did not refuse the namespace are refused
// when the connector is configured.
func TestInstance_ResolveSettings_RefusesReserved(t *testing.T) {
	is := is.New(t)
	i := &Instance{Plugin: "test-plugin"}

	_, err := i.resolveSettings(map[string]string{RecoveryBoundSetting: "10"})
	isReserved(is, err)

	got, err := i.resolveSettings(map[string]string{"a": "b"})
	is.NoErr(err)
	is.Equal(got, map[string]string{"a": "b"})
}

// specDispenser is a plugin dispenser that carries a specification, as the
// built-in and standalone registries do.
type specDispenser struct {
	*mock.Dispenser
	params config.Parameters
}

func (d specDispenser) Specification() (pconnector.Specification, bool) {
	return pconnector.Specification{DestinationParams: d.params}, true
}

// openDestination opens a destination whose plugin declares params, with the
// engine's recovery bound set, and returns the settings Configure received.
func openDestination(t *testing.T, params config.Parameters, bound *int64, settings map[string]string) (map[string]string, error) {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)

	destinationMock := mock.NewDestinationPlugin(ctrl)
	disp := mock.NewDispenser(ctrl)
	disp.EXPECT().DispenseDestination().Return(destinationMock, nil).AnyTimes()

	persister := NewPersister(log.Nop(), &inmemory.DB{}, DefaultPersisterDelayThreshold, 1)
	instance := &Instance{
		ID: "c", Type: TypeDestination, Plugin: "test-plugin", PipelineID: "p",
		Config: Config{Name: "n", Settings: settings}, ProvisionedBy: ProvisionTypeAPI,
	}
	instance.Init(log.Nop(), persister)
	if bound != nil {
		instance.engineSettings = recoveryBoundSettings(*bound)
	}
	instance.LastActiveConfig = instance.Config

	conn, err := instance.Connector(ctx, fakePluginFetcher{instance.Plugin: specDispenser{Dispenser: disp, params: params}})
	is.NoErr(err)
	dest := conn.(*Destination)

	var seen map[string]string
	destinationMock.EXPECT().Configure(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req pconnector.DestinationConfigureRequest) (pconnector.DestinationConfigureResponse, error) {
			seen = req.Config
			return pconnector.DestinationConfigureResponse{}, nil
		}).AnyTimes()
	destinationMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.DestinationTeardownResponse{}, nil).AnyTimes()
	destinationMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.DestinationOpenResponse{}, nil).AnyTimes()
	stream := &builtin.InMemoryDestinationRunStream{}
	destinationMock.EXPECT().NewStream().Return(stream).AnyTimes()
	destinationMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.DestinationRunStream) error {
		stream.Init(ctx)
		return nil
	}).AnyTimes()

	err = dest.Open(ctx)
	return seen, err
}

func TestDestination_Configure_PassesTheRecoveryBound(t *testing.T) {
	declared := config.Parameters{RecoveryBoundSetting: {}}
	ten, off := int64(10), int64(-1)

	t.Run("declared: the engine value is passed", func(t *testing.T) {
		is := is.New(t)
		got := configureWith(t, declared, &ten, map[string]string{"a": "b"})
		is.Equal(got[RecoveryBoundSetting], "10")
		is.Equal(got["a"], "b")
	})

	// The bound is off: whatever the pipeline YAML holds, the connector gets
	// -1 (and so refuses), or the YAML key is refused before it gets anything.
	t.Run("engine bound off: the connector gets -1", func(t *testing.T) {
		is := is.New(t)
		got := configureWith(t, declared, &off, map[string]string{"a": "b"})
		is.Equal(got[RecoveryBoundSetting], "-1")
	})

	t.Run("engine bound off: a YAML value cannot raise it", func(t *testing.T) {
		is := is.New(t)
		_, err := openDestination(t, declared, &off, map[string]string{RecoveryBoundSetting: "10"})
		isReserved(is, err) // the plugin is never configured
	})

	t.Run("not declared: not passed", func(t *testing.T) {
		is := is.New(t)
		got := configureWith(t, config.Parameters{"x": {}}, &ten, map[string]string{"a": "b"})
		_, present := got[RecoveryBoundSetting]
		is.True(!present)
	})
}

func configureWith(t *testing.T, params config.Parameters, bound *int64, settings map[string]string) map[string]string {
	t.Helper()
	is := is.New(t)
	seen, err := openDestination(t, params, bound, settings)
	is.NoErr(err)
	return seen
}
