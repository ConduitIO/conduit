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

package funnel

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
)

// timingOutProcessor returns what a standalone processor returns when its guest
// hit the process timeout: one error record per input, carrying the timeout code.
type timingOutProcessor struct{ calls int }

func (p *timingOutProcessor) Open(context.Context) error     { return nil }
func (p *timingOutProcessor) Teardown(context.Context) error { return nil }

func (p *timingOutProcessor) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	p.calls++
	err := conduiterr.New(panicguard.CodeProcessorTimeout, "guest hung")
	out := make([]sdk.ProcessedRecord, len(recs))
	for i := range out {
		out[i] = sdk.ErrorRecord{Error: err}
	}
	return out
}

func isProcessorTimeout(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == panicguard.CodeProcessorTimeout.Reason()
}

// A guest that timed out is unusable, like a processor that panicked: the batch
// is nacked with the timeout code (never acked) and the next Do refuses to call
// the processor again, so the pipeline degrades instead of looping (#2998).
func TestProcessorTask_Do_TimeoutNacksBatchAndRefusesMore(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	proc := &timingOutProcessor{}
	task := NewProcessorTask("proc1", proc, log.Test(t), NoOpProcessorMetrics{})

	batch := randomBatch(3)
	is.NoErr(task.Do(ctx, batch))
	is.Equal(len(batch.recordStatuses), 3)
	for _, st := range batch.recordStatuses {
		is.Equal(st.Flag, RecordFlagNack)
		is.True(isProcessorTimeout(st.Error))
	}

	next := randomBatch(2)
	err := task.Do(ctx, next)
	is.True(isProcessorTimeout(err))
	is.True(cerrors.IsFatalError(err))
	is.Equal(proc.calls, 1)
}

// No current path produces an uncoded error here, but if one did, the processor
// must still be marked unusable (fail closed), not left callable: the next Do
// refuses it. A markUnusable that stored nothing for an uncoded error (the first
// version of this change) fails this test.
func TestProcessorTask_MarkUnusable_UncodedErrorFailsClosed(t *testing.T) {
	is := is.New(t)
	proc := &timingOutProcessor{}
	task := NewProcessorTask("proc1", proc, log.Test(t), NoOpProcessorMetrics{})

	task.markUnusable(cerrors.New("no code"))

	err := task.Do(context.Background(), randomBatch(2))
	is.True(isProcessorPanic(err))
	is.True(cerrors.IsFatalError(err))
	is.Equal(proc.calls, 0) // never called again
}
