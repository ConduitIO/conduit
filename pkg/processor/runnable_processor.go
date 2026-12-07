// Copyright © 2024 Meroxa, Inc.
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

package processor

import (
	"context"
	"fmt"
	"sync"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
)

// RunnableProcessor is a stream.Processor which has been
// initialized and is ready to be used in a pipeline.
type RunnableProcessor struct {
	*Instance
	proc sdk.Processor
	cond *processorCondition
	// gen is the Instance run generation this runnable was built for.
	gen uint64

	// envAllow is the operator's env.allow list: the only environment
	// variables a ${VAR} reference in the processor settings may expand. nil
	// allows none.
	envAllow *env.Allowlist

	// stateless resolves and caches the processor's Specification.Stateless
	// declaration (see Stateless).
	statelessOnce sync.Once
	stateless     bool
}

func newRunnableProcessor(
	proc sdk.Processor,
	cond *processorCondition,
	i *Instance,
) *RunnableProcessor {
	return &RunnableProcessor{
		Instance: i,
		proc:     proc,
		cond:     cond,
		gen:      i.runGen.Load(),
	}
}

func (p *RunnableProcessor) Open(ctx context.Context) error {
	// Host-reserved sdk.egress.* keys are consumed host-side by
	// Service.resolveEgressPolicy (from the instance's own Settings); strip them
	// from the clone handed to the guest so a processor that strictly validates
	// its declared parameters does not reject the operator's egress opt-in as an
	// "unrecognized parameter". The guest must never see host-reserved config
	// (design: 20260726-wasm-host-egress-capability.md).
	settings, err := env.ResolveSettings(p.envAllow, p.Config.Settings)
	if err != nil {
		return cerrors.Errorf("could not resolve processor settings: %w", err)
	}
	// What the processor says about its settings reaches whoever wrote them:
	// the expanded values of environment variables stay out of it.
	exps := env.Expansions(p.envAllow, p.Config.Settings)
	egress.StripReservedKeys(settings)

	err = p.proc.Configure(ctx, settings)
	if err != nil {
		return cerrors.Errorf("failed configuring processor: %w", env.RedactError(err, exps))
	}

	err = p.proc.Open(ctx)
	if err != nil {
		return cerrors.Errorf("failed opening processor: %w", env.RedactError(err, exps))
	}

	return nil
}

func (p *RunnableProcessor) Process(ctx context.Context, records []opencdc.Record) []sdk.ProcessedRecord {
	// Invariant 6: isolate the engine's records from the processor. A processor
	// that mutates its input in place and then errors (custom.javascript, and any
	// built-in that edits before failing) must not be able to corrupt the record
	// the engine holds — that record is what the engine nacks and writes to the
	// DLQ, and what sibling branches still see (#3153). Hand every processor a
	// deep copy so a mutating-then-failing processor leaves the engine's record
	// untouched by construction. Cost: one deep copy per record per invocation;
	// raw payloads are a memcpy, and WASM processors already serialize, so they
	// pay a redundant copy (see
	// docs/design-documents/20261015-processor-input-isolation-for-dlq.md).
	inputs := make([]opencdc.Record, len(records))
	for i, rec := range records {
		inputs[i] = rec.Clone()
	}
	records = inputs

	p.inInsp.Send(ctx, records)

	var outRecs []sdk.ProcessedRecord
	if p.cond == nil {
		var rejected error
		outRecs, rejected = p.invoke(ctx, records)
		if rejected != nil {
			outRecs = rejectAll(len(records), rejected)
		}
	} else {
		// We need to first evaluate condition for each record.

		// TODO reuse these slices or at least use a pool
		// keptRecords are records that will be sent to the processor, keptIndexes
		// are their indexes in records.
		keptRecords := make([]opencdc.Record, 0, len(records))
		keptIndexes := make([]int, 0, len(records))
		// passthroughRecordIndexes are indexes of records that are just passed
		// through to the other side.
		passthroughRecordIndexes := make([]int, 0, len(records))

		var err error
		// evaluated is the number of records whose condition was evaluated. A
		// condition error stops the evaluation there: the error is reported at
		// that index and the records after it are not answered, so the engines
		// retry them.
		evaluated := len(records)

		for i, rec := range records {
			var keep bool
			keep, err = p.cond.Evaluate(rec)
			if err != nil {
				err = cerrors.Errorf("failed evaluating condition: %w", err)
				evaluated = i
				break
			}

			if keep {
				keptRecords = append(keptRecords, rec)
				keptIndexes = append(keptIndexes, i)
			} else {
				passthroughRecordIndexes = append(passthroughRecordIndexes, i)
			}
		}

		var processed []sdk.ProcessedRecord
		if len(keptRecords) > 0 {
			var rejected error
			processed, rejected = p.invoke(ctx, keptRecords)
			if rejected != nil {
				// The call as a whole is rejected, so the whole input is: the
				// passthrough records are not delivered past a stage that failed.
				return rejectAll(len(records), rejected)
			}
		}

		// Put every answer at the index of the record it answers, so the stage
		// keeps the input order. A nil entry is a record the processor did not
		// answer (a short result): the engines retry it.
		outRecs = make([]sdk.ProcessedRecord, evaluated, evaluated+1)
		for _, index := range passthroughRecordIndexes {
			// Invariant 4: a record the condition skipped stays where it was.
			// guard: processor-condition-passthrough-in-place tests=^TestRunnableProcessor_Process_Condition
			outRecs[index] = sdk.SingleRecord(records[index])
		}
		for j, res := range processed {
			// Invariant 4: the answer for kept record j goes to the index of
			// kept record j (len(processed) <= len(keptRecords), see invoke).
			// guard: processor-condition-result-in-place tests=^TestRunnableProcessor_Process_Condition
			outRecs[keptIndexes[j]] = res
		}
		if err != nil {
			outRecs = append(outRecs, sdk.ErrorRecord{Error: err})
		}
	}

	inspectorRecs := make([]opencdc.Record, 0, len(outRecs))
	for _, outRec := range outRecs {
		singleRec, ok := outRec.(sdk.SingleRecord)
		if ok {
			inspectorRecs = append(inspectorRecs, opencdc.Record(singleRec))
		}
	}
	p.outInsp.Send(ctx, inspectorRecs)

	return outRecs
}

// invoke calls the processor on records and returns its result, or an error that
// rejects the call as a whole (the caller turns it into one error record per
// record of the call, see rejectAll).
//
// A processor with the batch surface (sdk.BatchProcessor) is called through
// ProcessBatch, every other processor, and a processor whose wrapper answers
// sdk.ErrNotBatchProcessor, through Process. The two checks below are the
// engine's half of the result contract in
// docs/design-documents/20261016-processor-batch-api.md: the result is
// positional, so a result that does not have one entry per record cannot be
// mapped onto the records and none of it is used.
//
// sdk.ProcessBatchOrProcess is not used because it folds a processor's own
// failure and a contract violation into one error, and the engine treats them
// differently: the first is replayed, the second stops the pipeline.
func (p *RunnableProcessor) invoke(ctx context.Context, records []opencdc.Record) ([]sdk.ProcessedRecord, error) {
	if bp, ok := p.proc.(sdk.BatchProcessor); ok {
		out, err := bp.ProcessBatch(ctx, records)
		switch {
		case cerrors.Is(err, sdk.ErrNotBatchProcessor):
			// A wrapper that cannot reach a batch surface underneath: fall back.
		case err != nil:
			return nil, p.batchFailed(len(records), err)
		default:
			// Invariant 3: a result of the wrong length is neither used nor
			// partly used, so no record is dropped, duplicated or half-applied.
			// guard: processor-batch-result-length tests=^TestRunnableProcessor_ProcessBatch_WrongLength
			if len(out) != len(records) {
				return nil, p.contractViolation("ProcessBatch", len(records), len(out))
			}
			return out, nil
		}
	}

	out := p.proc.Process(ctx, records)
	// Invariant 3: no processor returns more entries than it was given records (a
	// fan-out is one MultiRecord entry), and the engines have no safe reading of
	// the surplus. A shorter result stays as it is: the engines retry the records
	// past it, which the SDK middleware and the standalone host rely on.
	// guard: processor-result-longer-than-input tests=^TestRunnableProcessor_Process_LongResult
	if len(out) > len(records) {
		return nil, p.contractViolation("Process", len(records), len(out))
	}
	return out, nil
}

// contractViolation is the error for a result of the wrong length.
func (p *RunnableProcessor) contractViolation(call string, in, out int) error {
	ce := conduiterr.New(panicguard.CodeProcessorBatchContract, fmt.Sprintf(
		"processor %q returned %d result(s) from %s for %d record(s)", p.ID, out, call, in))
	ce.Suggestion = "this is a bug in the processor: a call must return exactly one outcome per record " +
		"(a processed, filtered or error record each; a fan-out is one entry). No result of the call was " +
		"used and no record was acked. Report it to the processor's maintainers. " +
		"See docs/operations/processor-batch-contract.md"
	return ce
}

// batchFailed is the error for a batch processor that failed as a whole.
func (p *RunnableProcessor) batchFailed(records int, err error) error {
	ce := conduiterr.Wrap(panicguard.CodeProcessorBatchFailed, fmt.Sprintf(
		"processor %q failed to process a batch of %d record(s): %v", p.ID, records, err), err)
	ce.Suggestion = "the processor reported a failure of the whole batch, not of one record, so no record " +
		"was acked or marked bad. The pipeline retries the batch under its error recovery; see the cause " +
		"for what the processor reported. See docs/operations/processor-batch-contract.md"
	return ce
}

// rejectAll is the result for a rejected call: the same error at every index, so
// every record is accounted for and none continues.
func rejectAll(n int, err error) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, n)
	for i := range out {
		out[i] = sdk.ErrorRecord{Error: err}
	}
	return out
}

// Stateless reports whether the processor's specification declares that it
// keeps no state between calls (sdk.Specification.Stateless). The declaration is
// an assertion by the processor's author. In this release the engine reads and
// carries it but does not act on it: every stage still runs serially, and what a
// stateless stage may later do is the subject of a separate design (see
// docs/design-documents/20261016-processor-batch-api.md). A processor that does
// not declare it, or whose specification cannot be read, is stateful.
func (p *RunnableProcessor) Stateless() bool {
	p.statelessOnce.Do(func() {
		spec, err := p.proc.Specification()
		if err != nil {
			// The safe reading: without a specification the processor is stateful.
			return
		}
		p.stateless = spec.Stateless
	})
	return p.stateless
}

func (p *RunnableProcessor) Teardown(ctx context.Context) error {
	err := p.proc.Teardown(ctx)
	// Released only when Teardown returns: a Teardown abandoned by the engine
	// (#3479) keeps the instance running, so a restart cannot run a second
	// plugin beside it. If it does return late, the refusal ends here.
	p.abandonedGen.CompareAndSwap(p.gen, 0)
	p.running.Store(false)
	return err
}

// MarkTeardownAbandoned records that the engine gave up waiting for this
// processor's Teardown (panicguard.CodeProcessorTeardownTimeout). Until
// Teardown returns, MakeRunnableProcessor, Update and Delete fail with
// panicguard.CodeProcessorTeardownAbandoned instead of the plain
// ErrProcessorRunning.
func (p *RunnableProcessor) MarkTeardownAbandoned() {
	// Stamped with the generation of the run this runnable belongs to (captured
	// when it was built, before any Teardown of it started). If the instance
	// was restarted since, runGen has moved and this mark is void: it must not
	// taint the new run. If the generation still matches, it is the real
	// abandon and stands.
	p.abandonedGen.Store(p.gen)
}

// TeardownForReconfigure tears down the processor plugin WITHOUT clearing the
// shared Instance.running flag. It exists for the live in-place reconfigure swap
// (ProcessorNode.applyPendingSwap), where a RunnableProcessor is torn down but
// the underlying Instance stays running via the other runnable in the swap: on
// success the new runnable takes over; on a failed open the old runnable keeps
// running. Because both runnables embed the SAME *Instance, the plain Teardown's
// `running = false` would wrongly mark the still-running instance stopped —
// disarming the Update/Delete running-guards (service.go) for the rest of the
// pipeline's life. Only a real pipeline stop, which tears down the node's
// current processor via the plain Teardown, may clear running.
func (p *RunnableProcessor) TeardownForReconfigure(ctx context.Context) error {
	return p.proc.Teardown(ctx)
}
