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

package migrate

import (
	"strings"
	"testing"
)

// The reason text of connection.password says a reserved character in the
// credential must not reach the connection string. For a literal that is
// enforced (RefuseConnectionPart refuses it with a blocking entry); this pins it.
// A config-provider reference is not known until run time and is not covered
// here: see the PR description.
func TestJDBCCredential_ReservedCharacters(t *testing.T) {
	tests := []struct {
		name, key, val string
	}{
		{"password with reserved characters", "connection.password", "p@ss:w/rd?#%"},
		{"user with @", "connection.user", "app@evil.example"},
		{"user with reserved characters", "connection.user", "u:p/x?y#z%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, rc, p := jdbcRun(t, withKeys(jdbcPG, tt.key, tt.val), false)
			e := entryFor(rc, tt.key)
			if !e.Blocking {
				t.Fatalf("%s is not blocking: %+v", tt.key, e)
			}
			if strings.Contains(p, "evil.example") || strings.Contains(p, "p@ss") {
				t.Errorf("the value reached the pipeline:\n%s", p)
			}
			if urlSetting := urlLine.FindString(p); strings.Contains(urlSetting, "${KC_MY_CONNECTION_USER}") {
				t.Errorf("a user variable was substituted into the url: %s", urlSetting)
			}
		})
	}
}
