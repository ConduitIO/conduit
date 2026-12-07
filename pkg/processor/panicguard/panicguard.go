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

	sdk "github.com/conduitio/conduit-processor-sdk"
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

// CodeProcessorTimeout is returned when a processor did not finish a Process
// call within its time limit and the engine gave up on it (#2998). Today only
// standalone (WASM) processors raise it: their guest runs on a separate
// goroutine that the host can stop waiting for and, on a runtime built with
// close-on-context-done, can terminate.
//
// Like [CodeProcessorPanic], the records of the call are nacked with this
// error, so the configured DLQ policy applies, and the pipeline then stops
// (Degraded): a guest that did not answer is in an unknown state and was
// terminated, so the processor is not called again. Deadline exceeded: the
// limit is a processor setting, not a bug in the engine.
//
// The limit is the host-reserved processor setting sdk.process.timeout, a Go
// duration greater than zero (default 5m, read by Conduit and not sent to the
// guest; zero, negative or unparsable fails with processor.invalid_process_timeout).
// It applies to standalone processors only. To stop a hung guest, Conduit runs
// guests on a wazero runtime with close-on-context-done, which makes guest code
// about 3x to 5x slower per Process call (waived by the maintainer in #3487).
// Remedy for a slow but working guest: raise sdk.process.timeout. See
// docs/operations/processor-timeout.md.
var CodeProcessorTimeout = conduiterr.Register("processor.timeout", codes.DeadlineExceeded)

// CodeProcessorBatchContract is returned when a processor broke the result
// contract of a call: the result had more entries than the call had records, or,
// for a processor with the batch surface (sdk.BatchProcessor), a different
// number of entries (#3016). The result is positional (entry i is the outcome of
// input record i), so a result of the wrong length cannot be mapped onto the
// input and none of it is used.
//
// A wrong length is a bug in the processor, deterministic for the same input,
// and the processor's state is unknown. Like [CodeProcessorPanic], the records of
// the call are nacked with this error, so the configured DLQ policy applies, and
// the pipeline then stops (Degraded): the code is on the engine-fatal list
// (pkg/lifecycle/enginefatal) and [Unusable] is true for it. Internal: the
// processor, not the configuration, is at fault. See
// docs/operations/processor-batch-contract.md.
var CodeProcessorBatchContract = conduiterr.Register("processor.batch_contract_violation", codes.Internal)

// CodeProcessorBatchFailed is the code on the error records of a call whose
// batch processor failed as a whole: ProcessBatch returned an error instead of
// one outcome per record (#3016). The records did not cause the failure, so the
// engine must not treat it as a verdict on any of them. The arch-v2 processor
// task does not nack them: it returns the error, which leaves the batch neither
// acked nor nacked, so the source replays it under the pipeline's error
// recovery (and its no-progress bound). The classic engine passes one record at a
// time, so for it the batch is the record, and the error is a nack of that record
// like any other processor error. Unavailable: a retry may succeed.
var CodeProcessorBatchFailed = conduiterr.Register("processor.batch_failed", codes.Unavailable)

// CodeProcessorBatchReplayExhausted is the fatal error that ends a pipeline whose
// batch processor failed as a whole ([CodeProcessorBatchFailed]) on every
// attempt of a bounded number of replays. It names the processor and the last
// error. Nothing was acked or dropped: the batch is read again when the pipeline
// is started. See pkg/lifecycle/recoverytrack.BatchReplayLimit and
// docs/operations/processor-batch-contract.md.
var CodeProcessorBatchReplayExhausted = conduiterr.Register("processor.batch_replay_exhausted", codes.Aborted)

// Unusable reports whether err says the processor that returned it must not be
// called again: it panicked ([CodeProcessorPanic]), it was abandoned after a
// timeout ([CodeProcessorTimeout]) or it broke the result contract of a call
// ([CodeProcessorBatchContract]). Both engines use it at the processor node
// boundary so a processor that fails this way is handled the same however the
// failure reached the node, as a recovered panic or as an error record.
func Unusable(err error) bool {
	ce, ok := conduiterr.Get(err)
	if !ok {
		return false
	}
	return ce.Code == CodeProcessorPanic || ce.Code == CodeProcessorTimeout ||
		ce.Code == CodeProcessorBatchContract
}

// UnusableResult returns the first error in the error records of recs for which
// [Unusable] is true, or nil. A processor reports a timeout as error records, not
// as a panic, so the node boundary looks for it in what Process returned.
func UnusableResult(recs []sdk.ProcessedRecord) error {
	for _, r := range recs {
		if er, ok := r.(sdk.ErrorRecord); ok && Unusable(er.Error) {
			return er.Error
		}
	}
	return nil
}

// BatchFailure returns the error of a call whose batch processor failed as a
// whole ([CodeProcessorBatchFailed]), or nil. Such a call reports it as an error
// record at every index, all carrying that code; a result in which any entry is
// something else is a per-record result and is not a batch failure. The arch-v2
// processor task uses it to replay the batch instead of nacking records that did
// not cause the failure.
func BatchFailure(recs []sdk.ProcessedRecord) error {
	var first error
	for _, r := range recs {
		er, ok := r.(sdk.ErrorRecord)
		if !ok {
			return nil
		}
		ce, ok := conduiterr.Get(er.Error)
		if !ok || ce.Code != CodeProcessorBatchFailed {
			return nil
		}
		if first == nil {
			first = er.Error
		}
	}
	return first
}
