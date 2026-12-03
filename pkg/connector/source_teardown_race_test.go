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
	"time"

	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// TestSource_Teardown_RefusesPluginCallsWhileDraining pins the fix for the race
// between Teardown's wg.Wait and a Read that starts at the same time (the
// source node's fetch goroutine keeps calling Read until it sees the stop).
// Before, such a Read passed preparePluginCall and wg.Add(1) while Teardown was
// waiting, so it reached the plugin as it was torn down, and the race detector
// flagged the WaitGroup (about 1 in 300 runs of the poison-record recovery
// test). The hook runs in exactly that window, so the outcome does not depend
// on scheduling: the Read must be refused, not admitted.
func TestSource_Teardown_RefusesPluginCallsWhileDraining(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)

	src, sourceMock := newTestSource(ctx, t, ctrl)
	expectSourceOpen(src, sourceMock)
	sourceMock.EXPECT().LifecycleOnCreated(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceLifecycleOnCreatedResponse{}, nil)
	sourceMock.EXPECT().Teardown(gomock.Any(), gomock.Any()).
		Return(pconnector.SourceTeardownResponse{}, nil)
	is.NoErr(src.Open(ctx))

	var readErr error
	hookRan := false
	src.testBeforePluginWait = func() {
		hookRan = true
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, readErr = src.Read(rctx)
	}

	is.NoErr(src.Teardown(ctx))
	is.True(hookRan)
	is.True(cerrors.Is(readErr, plugin.ErrPluginNotRunning)) // admitted before the fix
}
