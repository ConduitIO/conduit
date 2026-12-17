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

package kcrest

import (
	"runtime/debug"
	"testing"
)

// TestRevisionFromBuildInfo pins what GET / reports as the commit. The v0.23.0
// release binary was built from a .go file, carried no vcs.* settings and
// reported "unknown"; that stays the answer whenever the build does not prove
// a commit, and a modified tree is never reported as the commit it started
// from.
func TestRevisionFromBuildInfo(t *testing.T) {
	const rev = "ba73858124d1fd85c1d557c96921e738719712e5"
	settings := func(kv ...string) *debug.BuildInfo {
		info := &debug.BuildInfo{}
		for i := 0; i < len(kv); i += 2 {
			info.Settings = append(info.Settings, debug.BuildSetting{Key: kv[i], Value: kv[i+1]})
		}
		return info
	}
	tests := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{"no build info", nil, false, unknownCommit},
		{"built from a file list: no vcs settings", settings("-trimpath", "true", "CGO_ENABLED", "0"), true, unknownCommit},
		{"clean checkout", settings("vcs", "git", "vcs.revision", rev, "vcs.modified", "false"), true, rev},
		{"modified tree", settings("vcs", "git", "vcs.revision", rev, "vcs.modified", "true"), true, unknownCommit},
		{"revision without vcs.modified", settings("vcs.revision", rev), true, unknownCommit},
		{"empty revision", settings("vcs.revision", "", "vcs.modified", "false"), true, unknownCommit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := revisionFromBuildInfo(tt.info, tt.ok); got != tt.want {
				t.Errorf("revisionFromBuildInfo() = %q, want %q", got, tt.want)
			}
		})
	}
}
