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
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"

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
func TestPluginSettings_RefusesReservedWhenConfiguring(t *testing.T) {
	is := is.New(t)
	i := &Instance{Plugin: "test-plugin"}

	_, err := i.pluginSettings(map[string]string{RecoveryBoundSetting: "10"}, useConfigure, nil)
	isReserved(is, err)

	got, err := i.pluginSettings(map[string]string{"a": "b"}, useConfigure, nil)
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

// Recovery path for a stored reserved key (written by a version that did not
// refuse the namespace): the key cannot be removed if every update is judged
// by what is stored. An update that drops it is accepted, and the connector
// then starts, although its last active settings still hold the key.
func TestService_Update_AcceptsRemovingAStoredReservedKey(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	svc := NewService(log.Nop(), db, NewPersister(log.Nop(), db, DefaultPersisterDelayThreshold, 1))

	conn, err := svc.Create(ctx, uuid.NewString(), TypeDestination, "test-plugin", uuid.NewString(),
		Config{Name: "d", Settings: map[string]string{"a": "b"}}, ProvisionTypeAPI)
	is.NoErr(err)
	// What an older version stored.
	conn.Config.Settings = map[string]string{"a": "b", RecoveryBoundSetting: "10"}

	// Keeping the key is still refused...
	_, err = svc.Update(ctx, conn.ID, "test-plugin", Config{Name: "d", Settings: map[string]string{"a": "b", RecoveryBoundSetting: "10"}})
	isReserved(is, err)

	// ...dropping it is accepted.
	got, err := svc.Update(ctx, conn.ID, "test-plugin", Config{Name: "d", Settings: map[string]string{"a": "b"}})
	is.NoErr(err)
	is.Equal(got.Config.Settings, map[string]string{"a": "b"})
}

func TestPluginSettings_DropsReservedForEvents(t *testing.T) {
	is := is.New(t)
	i := &Instance{Plugin: "test-plugin"}

	got, err := i.pluginSettings(map[string]string{"a": "b", " " + RecoveryBoundSetting: "10", "conduit.x": "y"}, useEvent, nil)
	is.NoErr(err)
	is.Equal(got, map[string]string{"a": "b"})

	got, err = i.pluginSettings(nil, useEvent, nil)
	is.NoErr(err)
	is.True(got == nil) // nil still tells the event kinds apart
}

// A user value never reaches the plugin, whatever the engine does and in
// whatever order the steps run: for every input, in both uses, the reserved
// keys of the result are exactly the engine's own values. The last two cases
// feed a resolver that injects a reserved key itself, which stands for a future
// change that reorders the steps; the final check still refuses it.
func TestPluginSettings_ResultCarriesOnlyEngineValues(t *testing.T) {
	declared := config.Parameters{RecoveryBoundSetting: {}}
	inputs := []map[string]string{
		nil,
		{},
		{"a": "b"},
		{RecoveryBoundSetting: "99"},
		{" " + RecoveryBoundSetting + " ": "99", "conduit.other": "x"},
		{"a": "b", "conduit.": "x"},
	}
	for _, use := range []settingsUse{useConfigure, useEvent} {
		for n, in := range inputs {
			is := is.New(t)
			i := &Instance{Plugin: "test-plugin", engineSettings: recoveryBoundSettings(3)}
			out, err := i.pluginSettings(in, use, declared)
			if err != nil {
				isReserved(is, err) // only the reserved-key refusal is allowed
				continue
			}
			for k, v := range out {
				if len(k) >= len(ReservedSettingPrefix) && k[:len(ReservedSettingPrefix)] == ReservedSettingPrefix {
					is.True(use == useConfigure)      // events never carry one
					is.Equal(k, RecoveryBoundSetting) // only the declared engine key
					is.Equal(v, "3")                  // and only the engine's value
				}
			}
			_ = n
		}
	}

	// Configure: the engine's value overwrites the injected one. Event: an
	// injected reserved key is refused, since events never carry one.
	{
		is := is.New(t)
		i := &Instance{
			Plugin: "test-plugin", engineSettings: recoveryBoundSettings(3),
			settingsResolver: injectingResolver{key: RecoveryBoundSetting, value: "99"},
		}
		out, err := i.pluginSettings(map[string]string{"a": "b"}, useConfigure, declared)
		is.NoErr(err)
		is.Equal(out[RecoveryBoundSetting], "3")

		_, err = i.pluginSettings(map[string]string{"a": "b"}, useEvent, declared)
		isReserved(is, err)

		// An undeclared key injected the same way is refused when configuring.
		_, err = i.pluginSettings(map[string]string{"a": "b"}, useConfigure, nil)
		isReserved(is, err)
	}
}

type injectingResolver struct{ key, value string }

func (r injectingResolver) ResolveSettings(_ string, s map[string]string) (map[string]string, error) {
	out := map[string]string{r.key: r.value}
	for k, v := range s {
		out[k] = v
	}
	return out, nil
}

// The stuck-pipeline case end to end: last active settings hold the stored
// key, the operator replaced the settings without it, and the destination
// opens. The plugin is configured without the reserved key from the user, and
// the update event does not carry it.
func TestDestination_Open_AfterTheStoredReservedKeyWasRemoved(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)

	dest, destinationMock := newTestDestination(ctx, t, ctrl)
	dest.Instance.LastActiveConfig = Config{Name: "n", Settings: map[string]string{"foo": "bar", RecoveryBoundSetting: "10"}}
	dest.Instance.Config = Config{Name: "n", Settings: map[string]string{"foo": "baz"}}

	var event [2]map[string]string
	destinationMock.EXPECT().LifecycleOnUpdated(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req pconnector.DestinationLifecycleOnUpdatedRequest) (pconnector.DestinationLifecycleOnUpdatedResponse, error) {
			event = [2]map[string]string{req.ConfigBefore, req.ConfigAfter}
			return pconnector.DestinationLifecycleOnUpdatedResponse{}, nil
		})
	destinationMock.EXPECT().Configure(gomock.Any(), pconnector.DestinationConfigureRequest{
		Config: map[string]string{"foo": "baz"},
	}).Return(pconnector.DestinationConfigureResponse{}, nil)
	destinationMock.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.DestinationOpenResponse{}, nil)
	stream := &builtin.InMemoryDestinationRunStream{}
	destinationMock.EXPECT().NewStream().Return(stream)
	destinationMock.EXPECT().Run(gomock.Any(), stream).DoAndReturn(func(ctx context.Context, _ pconnector.DestinationRunStream) error {
		stream.Init(ctx)
		return nil
	})

	is.NoErr(dest.Open(ctx))
	is.Equal(event[0], map[string]string{"foo": "bar"})
	is.Equal(event[1], map[string]string{"foo": "baz"})
}

func TestCheckReservedSettings_NamesTheFix(t *testing.T) {
	is := is.New(t)
	ce, ok := conduiterr.Get(CheckReservedSettings(map[string]string{RecoveryBoundSetting: "10"}))
	is.True(ok)
	for _, want := range []string{"PUT /v1/connectors/{id}", "pipeline file", "accepted even though the stored settings"} {
		is.True(strings.Contains(ce.Suggestion, want))
	}
}

// TestPluginSettings_IsTheOnlyRoute pins the structure: no code in this package
// except settings.go may call expandSettings (the raw resolver) or read a
// connector's stored settings into a plugin request without going through
// pluginSettings. A new call site that bypasses the strip, the refusal and the
// result check fails here.
func TestPluginSettings_IsTheOnlyRoute(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = f
	}
	var pluginSettingsCalls int
	for name, f := range files {
		pluginSettingsCalls += checkSettingsCalls(t, fset, name, f)
		checkConfigureRequests(t, fset, f)
	}
	if pluginSettingsCalls < 6 {
		t.Errorf("expected pluginSettings at every configure and event site (source and destination), found %d calls", pluginSettingsCalls)
	}
}

// checkSettingsCalls reports calls that bypass pluginSettings and returns the
// number of pluginSettings calls in f.
func checkSettingsCalls(t *testing.T, fset *token.FileSet, name string, f *ast.File) int {
	t.Helper()
	calls := 0
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "expandSettings", "withEngineSettings":
			if name != "settings.go" {
				t.Errorf("%s: calls %s directly; use pluginSettings", fset.Position(call.Pos()), sel.Sel.Name)
			}
		case "pluginSettings":
			calls++
		}
		return true
	})
	return calls
}

// checkConfigureRequests requires that a configure request carries only the
// settings pluginSettings returned.
func checkConfigureRequests(t *testing.T, fset *token.FileSet, f *ast.File) {
	t.Helper()
	ast.Inspect(f, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		id, ok := cl.Type.(*ast.SelectorExpr)
		if !ok || (id.Sel.Name != "SourceConfigureRequest" && id.Sel.Name != "DestinationConfigureRequest") {
			return true
		}
		for _, e := range cl.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if v, ok := kv.Value.(*ast.Ident); !ok || v.Name != "settings" {
				t.Errorf("%s: a configure request must carry the settings returned by pluginSettings", fset.Position(kv.Pos()))
			}
		}
		return true
	})
}

// Delete of a connector whose last active settings still hold a reserved key
// (stored by an earlier version): the delete-hook check and the deleted event
// drop the key instead of refusing, so the delete goes through.
func TestService_Delete_WithAStoredReservedKey(t *testing.T) {
	for _, typ := range []Type{TypeSource, TypeDestination} {
		t.Run(typ.String(), func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			ctrl := gomock.NewController(t)
			db := &inmemory.DB{}
			svc := NewService(log.Nop(), db, nil)
			conn := startedDeleteTestConnector(t, ctx, svc, typ)
			conn.LastActiveConfig = Config{Name: "conn", Settings: map[string]string{"table": "orders", RecoveryBoundSetting: "10"}}

			is.NoErr(svc.Delete(ctx, conn.ID, fakePluginFetcher{conn.Plugin: hookDispenser(ctrl, typ, true, nil)}))
			_, err := svc.Get(ctx, conn.ID)
			is.True(cerrors.Is(err, ErrInstanceNotFound))
			is.True(!stored(t, ctx, db, conn.ID))
		})
	}
}
