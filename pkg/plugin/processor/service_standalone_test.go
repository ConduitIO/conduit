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

package processor

import (
	"testing"

	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/plugin/processor/mock"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// TestPluginService_IsStandalone: a processor name is classified from the
// registries' cached lists without creating a processor. Standalone plugins
// shadow built-in ones of the same unprefixed name, as in NewProcessor.
func TestPluginService_IsStandalone(t *testing.T) {
	builtin := map[plugin.FullName]sdk.Specification{
		"builtin:field.set@v1.0.0":   {},
		"builtin:shadowed@v1.0.0":    {},
		"builtin:debezium.encode@v1": {},
	}
	standalone := map[plugin.FullName]sdk.Specification{
		"standalone:wasm-thing@v0.1.0": {},
		"standalone:shadowed@v0.2.0":   {},
	}
	for name, tc := range map[string]struct {
		in             string
		wantStandalone bool
		wantOK         bool
	}{
		"explicit builtin":                         {"builtin:field.set", false, true},
		"explicit standalone":                      {"standalone:wasm-thing", true, true},
		"unprefixed builtin":                       {"field.set", false, true},
		"unprefixed standalone":                    {"wasm-thing", true, true},
		"unprefixed standalone shadows builtin":    {"shadowed", true, true},
		"explicit builtin is not shadowed":         {"builtin:shadowed", false, true},
		"version is honored":                       {"wasm-thing@v0.1.0", true, true},
		"a version nobody has":                     {"wasm-thing@v9", false, false},
		"unknown name":                             {"nope", false, false},
		"explicit standalone that is only builtin": {"standalone:field.set", true, false},
		"invalid type prefix":                      {"weird:field.set", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ctrl := gomock.NewController(t)
			br := mock.NewRegistry(ctrl)
			br.EXPECT().List().Return(builtin).AnyTimes()
			sr := mock.NewStandaloneRegistry(ctrl)
			sr.EXPECT().List().Return(standalone).AnyTimes()
			svc := NewPluginService(log.Nop(), br, sr)

			gotStandalone, gotOK := svc.IsStandalone(tc.in)
			is.Equal(gotOK, tc.wantOK)
			if tc.wantOK {
				is.Equal(gotStandalone, tc.wantStandalone)
			}
		})
	}
}
