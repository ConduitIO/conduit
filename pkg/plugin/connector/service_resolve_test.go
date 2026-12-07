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

package connector_test

import (
	"testing"

	commonsconfig "github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/plugin/connector"
	"github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// TestService_Resolve: a connector plugin name resolves to the specification
// and kind of the plugin the dispenser would start, from the registries' cached
// lists, without dispensing anything and without an auth token (the auth
// manager and the registries' NewDispenser carry no expectations: any call
// fails the test).
func TestService_Resolve(t *testing.T) {
	spec := func(def string) pconnector.Specification {
		return pconnector.Specification{Name: def, DestinationParams: commonsconfig.Parameters{"p": {Default: def}}}
	}
	builtin := map[plugin.FullName]pconnector.Specification{
		"builtin:kafka@v0.18.0":  spec("builtin-kafka"),
		"builtin:shadowed@v1":    spec("builtin-shadowed"),
		"builtin:only-builtin@1": spec("only-builtin"),
	}
	standalone := map[plugin.FullName]pconnector.Specification{
		"standalone:kafka@v0.17.0":  spec("sa-kafka-old"),
		"standalone:kafka@v0.19.0":  spec("sa-kafka-new"),
		"standalone:shadowed@v2":    spec("sa-shadowed"),
		"standalone:only-sa@v0.0.1": spec("only-sa"),
	}
	for name, tc := range map[string]struct {
		in             string
		want           string
		wantStandalone bool
		wantOK         bool
	}{
		"explicit builtin":                      {"builtin:kafka", "builtin-kafka", false, true},
		"explicit standalone picks latest":      {"standalone:kafka", "sa-kafka-new", true, true},
		"explicit standalone version":           {"standalone:kafka@v0.17.0", "sa-kafka-old", true, true},
		"unprefixed prefers standalone":         {"shadowed", "sa-shadowed", true, true},
		"unprefixed falls back to builtin":      {"only-builtin", "only-builtin", false, true},
		"unprefixed standalone only":            {"only-sa", "only-sa", true, true},
		"explicit builtin is not shadowed":      {"builtin:shadowed", "builtin-shadowed", false, true},
		"unknown name":                          {"nope", "", false, false},
		"a version that does not exist":         {"kafka@v9.9.9", "", false, false},
		"explicit builtin of a standalone name": {"builtin:only-sa", "", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ctrl := gomock.NewController(t)
			br := mock.NewBuiltinReg(ctrl)
			br.EXPECT().List().Return(builtin).AnyTimes()
			sr := mock.NewStandaloneReg(ctrl)
			sr.EXPECT().List().Return(standalone).AnyTimes()
			svc := connector.NewPluginService(log.Nop(), br, sr, mock.NewAuthManager(ctrl))

			got, gotStandalone, ok := svc.Resolve(tc.in)
			is.Equal(ok, tc.wantOK)
			if tc.wantOK {
				is.Equal(got.Name, tc.want)
				is.Equal(gotStandalone, tc.wantStandalone)
			}
		})
	}
}
