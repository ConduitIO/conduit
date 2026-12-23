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
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	lifecycle_v2 "github.com/conduitio/conduit/pkg/lifecycle-poc"
	"github.com/matryer/is"
)

// newStubHandle returns a Handle whose done channel the test controls.
func newStubHandle(done chan error) (*Handle, *bool) {
	canceled := false
	return &Handle{cancel: func() { canceled = true }, done: done}, &canceled
}

// TestHandleStop_ExpiredContext pins Stop's result for a ctx that is already
// done, whichever of the two channels is ready (Invariant 7: the result says
// what the shutdown did).
func TestHandleStop_ExpiredContext(t *testing.T) {
	drainErr := cerrors.New("drain failed")
	expired, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("drain still running: timeout", func(t *testing.T) {
		is := is.New(t)
		h, canceled := newStubHandle(make(chan error))
		err := h.Stop(expired)
		is.True(err != nil)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, conduiterr.CodeInvalidArgument)
		is.True(cerrors.Is(err, context.Canceled))
		is.True(*canceled) // the engine is told to stop anyway
	})
	t.Run("drain failed first: its error, not a timeout", func(t *testing.T) {
		for i := 0; i < 50; i++ { // a random pick between the channels would fail some
			is := is.New(t)
			done := make(chan error, 1)
			done <- drainErr
			h, _ := newStubHandle(done)
			err := h.Stop(expired)
			is.True(cerrors.Is(err, drainErr))
			is.True(cerrors.Is(h.Stop(context.Background()), drainErr)) // latched
		}
	})
	t.Run("drain finished cleanly first: nil", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			is := is.New(t)
			done := make(chan error, 1)
			done <- nil
			h, _ := newStubHandle(done)
			is.NoErr(h.Stop(expired))
		}
	})
	t.Run("drain canceled first: nil", func(t *testing.T) {
		is := is.New(t)
		done := make(chan error, 1)
		done <- context.Canceled
		h, _ := newStubHandle(done)
		is.NoErr(h.Stop(expired))
	})
}

// codesIn returns the code of every coded error at the top of each branch of
// err, in order, walking a cerrors.Join the way a caller would.
func codesIn(err error) []conduiterr.Code {
	var out []conduiterr.Code
	cerrors.ForEach(err, func(e error) {
		if ce, ok := conduiterr.Get(e); ok {
			out = append(out, ce.Code)
		}
	})
	return out
}

// TestAwaitReady_ProvisioningFailure_ReportsTheDrain pins Run's result when
// provisioning fails and the drain that follows it does not finish cleanly
// (#3836). Before the fix, the runtime's exit error was received and dropped,
// so a forced drain (lifecycle_v2.shutdown_forced) was never reported: the
// caller saw only the provisioning error. Handle.Stop reports the same error
// (Invariant 7: the result says what the shutdown did).
func TestAwaitReady_ProvisioningFailure_ReportsTheDrain(t *testing.T) {
	provErr := cerrors.New("bad.yaml: malformed pipeline")
	forced := conduiterr.New(lifecycle_v2.CodeShutdownForced, "pipelines did not drain gracefully")
	boom := cerrors.New("a pipeline failed while stopping")

	// run starts awaitReady over a runtime that is ready, whose provisioning
	// failed with pErr, and whose drain returns drainErr once it is canceled.
	run := func(t *testing.T, pErr, drainErr error) (*Handle, error, bool) {
		t.Helper()
		ready := make(chan struct{})
		close(ready)
		done := make(chan error, 1)
		canceled := false
		cancel := func() {
			if !canceled {
				canceled = true
				done <- drainErr
			}
		}
		h, err := awaitReady(cancel, done, ready, func() error { return pErr }, "/pipelines")
		return h, err, canceled
	}

	t.Run("forced drain: both codes reach the caller, provisioning first", func(t *testing.T) {
		is := is.New(t)
		h, err, canceled := run(t, provErr, forced)
		is.True(h == nil)
		is.True(canceled) // the runtime was stopped before Run returned
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, conduiterr.CodeInvalidArgument) // the cause to act on stays primary
		is.True(cerrors.Is(err, provErr))
		is.True(cerrors.Is(err, forced))
		is.Equal(codesIn(err), []conduiterr.Code{conduiterr.CodeInvalidArgument, lifecycle_v2.CodeShutdownForced})
		is.True(strings.Contains(err.Error(), "pipelines did not drain gracefully"))
	})
	t.Run("drain failed with an uncoded error: still reported", func(t *testing.T) {
		is := is.New(t)
		_, err, _ := run(t, provErr, boom)
		is.True(cerrors.Is(err, provErr))
		is.True(cerrors.Is(err, boom))
		is.Equal(codesIn(err), []conduiterr.Code{conduiterr.CodeInvalidArgument})
	})
	t.Run("provisioning error with its own code: that code stays primary", func(t *testing.T) {
		is := is.New(t)
		coded := conduiterr.New(conduiterr.CodeConnectorPluginNotFound, "plugin missing")
		_, err, _ := run(t, coded, forced)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, conduiterr.CodeConnectorPluginNotFound)
		is.Equal(codesIn(err), []conduiterr.Code{conduiterr.CodeConnectorPluginNotFound, lifecycle_v2.CodeShutdownForced})
	})
	for name, drainErr := range map[string]error{
		"clean drain, canceled": cerrors.Errorf("tomb: %w", context.Canceled),
		"clean drain, nil":      nil,
	} {
		t.Run(name+": the provisioning error alone, unchanged", func(t *testing.T) {
			is := is.New(t)
			_, err, _ := run(t, provErr, drainErr)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, conduiterr.CodeInvalidArgument)
			is.Equal(err.Error(), ce.Message) // not a join: the same error as before #3836
			is.True(cerrors.Is(err, provErr))
			is.True(!cerrors.Is(err, context.Canceled))
		})
	}
}
