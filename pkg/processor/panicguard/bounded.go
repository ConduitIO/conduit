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
	"fmt"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"google.golang.org/grpc/codes"
)

// DefaultTeardownTimeout bounds a processor's Teardown. It is below the arch-v2
// StopAndWait deadline (30s, lifecycle-poc.DefaultStopAndWaitTimeout) so a
// stuck Teardown is abandoned, and the rest of the pipeline torn down, before
// the stop deadline expires.
const DefaultTeardownTimeout = 10 * time.Second

// CodeProcessorTeardownTimeout is logged and returned when a processor's
// Teardown did not return within its bound. The usual cause is a processor that
// panicked (and was recovered, see [CodeProcessorPanic]) while holding a lock
// its own Teardown needs, so Teardown can never return. The engine abandons the
// Teardown call and tears down the rest of the pipeline, so the source still
// checkpoints (invariant 7). Internal: the processor, not the configuration, is
// at fault.
var CodeProcessorTeardownTimeout = conduiterr.Register("processor.teardown_timeout", codes.DeadlineExceeded)

// CallBounded is [Call] with a deadline: it runs fn in its own goroutine and
// returns when fn returns or after timeout (zero means
// [DefaultTeardownTimeout]), whichever is first. A ctx deadline earlier than
// that shortens the bound; ctx cancellation does not, because teardown commonly
// runs on an already-cancelled context.
//
// On timeout it logs and returns a [CodeProcessorTeardownTimeout] error naming
// procID. fn is NOT stopped (Go cannot): the goroutine stays blocked until fn
// returns, if it ever does. That leak is bounded: one goroutine per hung
// Teardown call, and Teardown is called once per processor per pipeline run. A
// late result is discarded (the channel is buffered, so the goroutine never
// blocks on delivery and exits as soon as fn does).
func CallBounded(ctx context.Context, logger log.CtxLogger, procID, phase string, timeout time.Duration, fn func()) error {
	if timeout <= 0 {
		timeout = DefaultTeardownTimeout
	}
	if dl, ok := ctx.Deadline(); ok {
		if until := time.Until(dl); until < timeout {
			timeout = max(until, 0)
		}
	}

	done := make(chan error, 1)
	go func() { done <- Call(ctx, logger, procID, phase, fn) }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var res error
	finished := false
	select {
	case res = <-done:
		finished = true
	case <-timer.C:
	}

	// Invariant 7: shutdown must finish. A call that never returns is abandoned
	// and reported, so the caller goes on tearing down the rest of the pipeline.
	// guard: processor-teardown-bounded tests=^TestCallBounded_
	if !finished {
		ce := conduiterr.New(CodeProcessorTeardownTimeout, fmt.Sprintf(
			"processor %q did not return from %s within %s; abandoned and teardown continued", procID, phase, timeout))
		ce.Suggestion = "the processor is stuck, most likely because it panicked while holding a lock its Teardown needs. " +
			"Report it to the processor's maintainers; the abandoned goroutine lives until the process restarts. " +
			"See docs/operations/processor-panic.md"
		logger.Error(ctx).
			Str(log.ProcessorIDField, procID).
			Str("phase", phase).
			Dur(log.DurationField, timeout).
			Str("code", CodeProcessorTeardownTimeout.Reason()).
			Msg("processor did not return in time, abandoning the call and continuing teardown")
		return ce
	}
	return res
}
