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

package plugin

import (
	"testing"

	"github.com/matryer/is"
)

func TestFullName_Resolve(t *testing.T) {
	cands := []FullName{
		"standalone:kafka@v0.1.0",
		"standalone:kafka@v0.2.0",
		"standalone:pg@v1.0.0",
		"builtin:file@v0.5.0",
	}
	for name, tc := range map[string]struct {
		in   FullName
		want FullName
		ok   bool
	}{
		"plain name picks the greatest":   {"kafka", "standalone:kafka@v0.2.0", true},
		"explicit latest":                 {"kafka@latest", "standalone:kafka@v0.2.0", true},
		"typed prefix is not consulted":   {"builtin:kafka", "standalone:kafka@v0.2.0", true},
		"named version matches exactly":   {"standalone:kafka@v0.1.0", "standalone:kafka@v0.1.0", true},
		"missing version does not match":  {"kafka@v9.9.9", "", false},
		"unknown name":                    {"nope", "", false},
		"name is not a prefix match":      {"kaf", "", false},
		"only one candidate":              {"pg", "standalone:pg@v1.0.0", true},
		"builtin names resolve in a list": {"file", "builtin:file@v0.5.0", true},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			got, ok := tc.in.Resolve(cands)
			is.Equal(ok, tc.ok)
			is.Equal(got, tc.want)
		})
	}
}
