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
// returns, if it ever does. On the stop path that leak is bounded because the
// callers fail closed afterwards (see [CodeProcessorTeardownAbandoned]): the
// instance cannot be restarted, updated or deleted while the Teardown is stuck.
// A live reconfigure does not reserve the instance (it stays running through
// the new processor): the node refuses further reconfigures, but after a normal
// stop the pipeline can be restarted beside the stuck Teardown, and each such
// restart that hangs again leaks one more goroutine. A late result is discarded (the channel is buffered, so the goroutine never
// blocks on delivery and exits as soon as fn does).
//
// fn returns its result instead of writing a variable of the caller's: the
// result travels only through CallBounded's internal channel, so an abandoned
// fn that returns late cannot race with the caller (#3479 review).
func CallBounded(ctx context.Context, logger log.CtxLogger, procID, phase string, timeout time.Duration, fn func() error) error {
	if timeout <= 0 {
		timeout = DefaultTeardownTimeout
	}
	if dl, ok := ctx.Deadline(); ok {
		if until := time.Until(dl); until < timeout {
			timeout = max(until, 0)
		}
	}

	done := make(chan error, 1)
	go func() {
		var fnErr error
		if pErr := Call(ctx, logger, procID, phase, func() { fnErr = fn() }); pErr != nil {
			fnErr = pErr
		}
		done <- fnErr
	}()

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

// IsTeardownTimeout reports whether err is a [CodeProcessorTeardownTimeout]
// error, i.e. a Teardown was abandoned and may still be running.
func IsTeardownTimeout(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == CodeProcessorTeardownTimeout.Reason()
}

// CodeProcessorTeardownAbandoned is returned when an operation needs a
// processor whose earlier Teardown was abandoned (see
// [CodeProcessorTeardownTimeout]) and has not returned: starting, updating or
// deleting it, or live-reconfiguring its node. Conduit fails closed because a
// second plugin instance would run beside the stuck one, and a late Teardown
// would run concurrently with its replacement. The only remedy is to restart
// the Conduit process. If the stuck Teardown ever returns, the processor is
// released and the refusal ends.
var CodeProcessorTeardownAbandoned = conduiterr.Register("processor.teardown_abandoned", codes.FailedPrecondition)

// TeardownAbandonedError builds the [CodeProcessorTeardownAbandoned] error for
// processor procID and the operation that was refused. cause (may be nil) stays
// reachable through errors.Is.
func TeardownAbandonedError(procID, operation string, cause error) error {
	ce := conduiterr.Wrap(CodeProcessorTeardownAbandoned, fmt.Sprintf(
		"cannot %s processor %q: a previous Teardown of it was abandoned after a timeout and has not returned", operation, procID), cause)
	ce.Suggestion = "restart the Conduit process; the stuck Teardown cannot be stopped from inside it. " +
		"Fix or replace the processor first, or it will get stuck again. See docs/operations/processor-panic.md"
	return ce
}

// IsAbandonedRefusal reports whether err is a [CodeProcessorTeardownAbandoned] error.
func IsAbandonedRefusal(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == CodeProcessorTeardownAbandoned.Reason()
}

// TeardownAbandonMarker is implemented by processors that track an abandoned
// Teardown (processor.RunnableProcessor), so the instance refuses start,
// update and delete with [CodeProcessorTeardownAbandoned].
type TeardownAbandonMarker interface {
	MarkTeardownAbandoned()
}

// MarkTeardownAbandoned tells proc, if it implements [TeardownAbandonMarker],
// that its Teardown was abandoned.
func MarkTeardownAbandoned(proc any) {
	if m, ok := proc.(TeardownAbandonMarker); ok {
		m.MarkTeardownAbandoned()
	}
}
