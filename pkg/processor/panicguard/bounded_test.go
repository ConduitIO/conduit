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

package panicguard

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

func TestCallBounded_ReturnsFnResult(t *testing.T) {
	is := is.New(t)
	ran := false
	err := CallBounded(context.Background(), log.Nop(), "p", PhaseTeardown, time.Second, func() { ran = true })
	is.NoErr(err)
	is.True(ran)
}

func TestCallBounded_PanicStillBecomesPanicError(t *testing.T) {
	is := is.New(t)
	err := CallBounded(context.Background(), log.Nop(), "p", PhaseTeardown, time.Second, func() { panic("boom") })
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), CodeProcessorPanic.Reason())
}

// A call that never returns is abandoned after the timeout with a coded error
// that names the processor (#3479).
func TestCallBounded_TimeoutReturnsCodedError(t *testing.T) {
	is := is.New(t)
	block := make(chan struct{})
	defer close(block) // release the abandoned goroutine

	start := time.Now()
	err := CallBounded(context.Background(), log.Nop(), "stuck-proc", PhaseTeardown, 50*time.Millisecond, func() { <-block })

	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), CodeProcessorTeardownTimeout.Reason())
	is.True(strings.Contains(ce.Error(), `"stuck-proc"`))
	is.True(time.Since(start) < 5*time.Second)
}

// An already-cancelled ctx (teardown after a fatal error) must not cut a
// Teardown that returns promptly short.
func TestCallBounded_CancelledCtxStillRunsFn(t *testing.T) {
	is := is.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := CallBounded(ctx, log.Nop(), "p", PhaseTeardown, time.Second, func() { time.Sleep(20 * time.Millisecond) })
	is.NoErr(err)
}

// A ctx deadline earlier than the timeout shortens the bound.
func TestCallBounded_CtxDeadlineShortensBound(t *testing.T) {
	is := is.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	block := make(chan struct{})
	defer close(block)

	start := time.Now()
	err := CallBounded(ctx, log.Nop(), "p", PhaseTeardown, time.Minute, func() { <-block })
	is.True(err != nil)
	is.True(time.Since(start) < 5*time.Second)
}
