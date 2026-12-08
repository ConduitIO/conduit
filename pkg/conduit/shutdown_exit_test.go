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

package conduit

import (
	"context"
	"testing"

	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	lifecycle_v2 "github.com/conduitio/conduit/pkg/lifecycle-poc"
	"github.com/matryer/is"
)

// TestExitError pins what `conduit run` exits with after a shutdown (#3492): a
// forced stop must not be swallowed by the tomb's context.Canceled, and must
// not hide a real error that already killed the tomb.
func TestExitError(t *testing.T) {
	forced := conduiterr.New(lifecycle_v2.CodeShutdownForced, "forced")
	boom := cerrors.New("boom")

	tests := []struct {
		name         string
		tomb, forced error
		want         error
		wantExit     int
	}{
		{"clean drain, signal", context.Canceled, nil, context.Canceled, exitcode.OK},
		{"clean drain, nil tomb", nil, nil, nil, exitcode.OK},
		{"forced stop after signal", context.Canceled, forced, forced, exitcode.Runtime},
		{"forced stop, nil tomb", nil, forced, forced, exitcode.Runtime},
		{"forced stop, wrapped cancel", cerrors.Errorf("run: %w", context.Canceled), forced, forced, exitcode.Runtime},
		{"real error wins", boom, forced, boom, exitcode.Runtime},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			got := exitError(tc.tomb, tc.forced)
			is.Equal(got, tc.want)
			// The entrypoint exits 0 on context.Canceled and otherwise through
			// exitcode.ExitCode.
			if tc.wantExit != exitcode.OK {
				is.Equal(exitcode.ExitCode(got), tc.wantExit)
			}
		})
	}
}

func TestIsShutdownForced(t *testing.T) {
	is := is.New(t)
	is.True(isShutdownForced(cerrors.Errorf("wrapped: %w", conduiterr.New(lifecycle_v2.CodeShutdownForced, "x"))))
	is.True(!isShutdownForced(cerrors.New("plain")))
	is.True(!isShutdownForced(nil))
}
