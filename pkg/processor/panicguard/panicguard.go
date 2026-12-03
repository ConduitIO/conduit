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
	"runtime/debug"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"google.golang.org/grpc/codes"
)

// Phases a processor can panic in, used in the error message and the log.
const (
	PhaseOpen     = "open"
	PhaseProcess  = "process"
	PhaseTeardown = "teardown"
)

// CodeProcessorPanic is returned when a processor panicked in Configure, Open,
// Process or Teardown and the engine recovered. A panic is a bug in the
// processor, not a bad record: the error names the processor and the panic
// value, and the stack is in the debug log. Internal: the engine, not the
// pipeline configuration, is at fault.
//
// During Process the records of the call are nacked with this error, so the
// configured DLQ policy applies, and the pipeline then stops (Degraded) because
// the processor's state is unknown. During Open or Teardown the error fails the
// pipeline start or stop like any other open or teardown error.
var CodeProcessorPanic = conduiterr.Register("processor.panic", codes.Internal)

// Call runs fn and converts a panic in it into a [CodeProcessorPanic] error. It
// returns nil if fn returns normally.
//
// procID identifies the processor and phase is one of the Phase constants; both
// end up in the error and the log. logger may be a zero CtxLogger.
func Call(ctx context.Context, logger log.CtxLogger, procID, phase string, fn func()) (err error) {
	defer func() {
		// Invariant 1/3: a panic must become a returned error, not an unwind
		// that skips the nack of the records in flight, and not a silent nil.
		// guard: processor-panic-recovered tests=^TestCall_
		if r := recover(); r != nil {
			err = recovered(ctx, logger, procID, phase, r, debug.Stack())
		}
	}()
	fn()
	return nil
}

func recovered(ctx context.Context, logger log.CtxLogger, procID, phase string, v any, stack []byte) error {
	ce := conduiterr.New(CodeProcessorPanic, fmt.Sprintf(
		"processor %q panicked during %s: %v", procID, phase, v))
	ce.Suggestion = "this is a bug in the processor, not in the record or the pipeline configuration. " +
		"Report it to the processor's maintainers with the pipeline and processor configuration; the " +
		"stack trace is in the Conduit debug log. See docs/operations/processor-panic.md"

	logger.Error(ctx).
		Str(log.ProcessorIDField, procID).
		Str("phase", phase).
		Str("panic", fmt.Sprint(v)).
		Str("code", CodeProcessorPanic.Reason()).
		Msg("processor panicked, recovered at the processor node boundary")
	logger.Debug(ctx).
		Str(log.ProcessorIDField, procID).
		Str("phase", phase).
		Bytes("stack", stack).
		Msg("processor panic stack")
	return ce
}
