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

package processor

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/plugin/processor/mock"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
	"pgregory.net/rapid"
)

// fakeBatchProcessor is a processor with the batch surface. process is what the
// plain Process method does, batch is ProcessBatch; either may be nil when the
// test must not reach it.
type fakeBatchProcessor struct {
	sdk.UnimplementedProcessor

	batch   func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error)
	process func(context.Context, []opencdc.Record) []sdk.ProcessedRecord

	spec    sdk.Specification
	specErr error

	batchCalls   atomic.Int32
	processCalls atomic.Int32
	specCalls    atomic.Int32
}

func (p *fakeBatchProcessor) Specification() (sdk.Specification, error) {
	p.specCalls.Add(1)
	return p.spec, p.specErr
}

func (p *fakeBatchProcessor) Configure(context.Context, config.Config) error { return nil }

func (p *fakeBatchProcessor) Process(ctx context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	p.processCalls.Add(1)
	return p.process(ctx, recs)
}

func (p *fakeBatchProcessor) ProcessBatch(ctx context.Context, recs []opencdc.Record) ([]sdk.ProcessedRecord, error) {
	p.batchCalls.Add(1)
	return p.batch(ctx, recs)
}

// plainProcessor has no batch surface.
type plainProcessor struct {
	sdk.UnimplementedProcessor
	process func(context.Context, []opencdc.Record) []sdk.ProcessedRecord
}

func (p *plainProcessor) Process(ctx context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	return p.process(ctx, recs)
}

func echo(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out
}

func numberedRecords(n int) []opencdc.Record {
	recs := make([]opencdc.Record, n)
	for i := range recs {
		recs[i] = opencdc.Record{Metadata: opencdc.Metadata{"idx": strconv.Itoa(i), "keep": "true"}}
	}
	return recs
}

func batchInstance() *Instance {
	inst := newTestInstance()
	inst.ID = "proc-under-test"
	return inst
}

// requireAllRejected asserts that out answers each of n records with an error
// record carrying code, and no record continues.
func requireAllRejected(t *testing.T, out []sdk.ProcessedRecord, n int, code conduiterr.Code) {
	t.Helper()
	is := is.New(t)
	is.Equal(len(out), n)
	for i, o := range out {
		er, ok := o.(sdk.ErrorRecord)
		if !ok {
			t.Fatalf("entry %d is %T, want sdk.ErrorRecord: a rejected call must not let a record continue", i, o)
		}
		ce, ok := conduiterr.Get(er.Error)
		is.True(ok)
		is.Equal(ce.Code.Reason(), code.Reason())
	}
}

func TestRunnableProcessor_ProcessBatch_Dispatch(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	proc := &fakeBatchProcessor{batch: func(ctx context.Context, recs []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return echo(ctx, recs), nil
	}}
	underTest := newRunnableProcessor(proc, nil, batchInstance())

	recs := numberedRecords(5)
	out := underTest.Process(ctx, recs)

	is.Equal(len(out), 5)
	for i, o := range out {
		is.Equal(opencdc.Record(o.(sdk.SingleRecord)), recs[i])
	}
	is.Equal(proc.batchCalls.Load(), int32(1))   // the whole batch in one call
	is.Equal(proc.processCalls.Load(), int32(0)) // and not through Process
}

// A processor without the batch surface keeps today's path, byte for byte.
func TestRunnableProcessor_ProcessBatch_FallbackToProcess(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	recs := numberedRecords(3)

	proc := mock.NewProcessor(gomock.NewController(t))
	proc.EXPECT().Process(ctx, recs).DoAndReturn(echo)
	underTest := newRunnableProcessor(proc, nil, batchInstance())

	out := underTest.Process(ctx, recs)
	is.Equal(len(out), 3)
}

// A wrapper that cannot reach a batch surface answers sdk.ErrNotBatchProcessor
// and the engine falls back to Process on the same records.
func TestRunnableProcessor_ProcessBatch_ErrNotBatchProcessorFallsBack(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	proc := &fakeBatchProcessor{
		batch: func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error) {
			return nil, sdk.ErrNotBatchProcessor
		},
		process: echo,
	}
	underTest := newRunnableProcessor(proc, nil, batchInstance())

	out := underTest.Process(ctx, numberedRecords(4))

	is.Equal(len(out), 4)
	is.Equal(proc.batchCalls.Load(), int32(1))
	is.Equal(proc.processCalls.Load(), int32(1))
}

// Invariant 3: a result that does not have one entry per record is not used at
// all. Every record is answered with the coded error, none continues, and the
// error makes the processor unusable.
func TestRunnableProcessor_ProcessBatch_WrongLength(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		out  func(in []opencdc.Record) []sdk.ProcessedRecord
	}{
		{"short", func(in []opencdc.Record) []sdk.ProcessedRecord { return echo(ctx, in[:len(in)-1]) }},
		{"long", func(in []opencdc.Record) []sdk.ProcessedRecord { return append(echo(ctx, in), sdk.SingleRecord{}) }},
		{"empty", func([]opencdc.Record) []sdk.ProcessedRecord { return []sdk.ProcessedRecord{} }},
		{"nil", func([]opencdc.Record) []sdk.ProcessedRecord { return nil }},
		{"double", func(in []opencdc.Record) []sdk.ProcessedRecord { return append(echo(ctx, in), echo(ctx, in)...) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			proc := &fakeBatchProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
				return tc.out(in), nil
			}}
			underTest := newRunnableProcessor(proc, nil, batchInstance())

			out := underTest.Process(ctx, numberedRecords(4))

			requireAllRejected(t, out, 4, panicguard.CodeProcessorBatchContract)
			is.True(panicguard.Unusable(out[0].(sdk.ErrorRecord).Error))
			is.NoErr(nilIfNot(panicguard.BatchFailure(out))) // a violation is not a replayable failure
		})
	}
}

func nilIfNot(err error) error {
	if err != nil {
		return cerrors.Errorf("unexpected batch failure: %w", err)
	}
	return nil
}

// A plain Process result longer than its input is rejected the same way: no
// processor has a reading of the surplus.
func TestRunnableProcessor_Process_LongResult(t *testing.T) {
	ctx := context.Background()

	t.Run("no condition", func(t *testing.T) {
		proc := &plainProcessor{process: func(ctx context.Context, in []opencdc.Record) []sdk.ProcessedRecord {
			return append(echo(ctx, in), sdk.SingleRecord{})
		}}
		underTest := newRunnableProcessor(proc, nil, batchInstance())
		requireAllRejected(t, underTest.Process(ctx, numberedRecords(3)), 3, panicguard.CodeProcessorBatchContract)
	})

	t.Run("condition rejects the passthrough records too", func(t *testing.T) {
		proc := &plainProcessor{process: func(ctx context.Context, in []opencdc.Record) []sdk.ProcessedRecord {
			return append(echo(ctx, in), sdk.SingleRecord{})
		}}
		condition, err := newProcessorCondition(`{{ eq .Metadata.keep "true" }}`)
		is.New(t).NoErr(err)
		underTest := newRunnableProcessor(proc, condition, batchInstance())
		recs := numberedRecords(4)
		recs[1].Metadata["keep"] = "false"
		requireAllRejected(t, underTest.Process(ctx, recs), 4, panicguard.CodeProcessorBatchContract)
	})

	t.Run("a short result is left to the engines", func(t *testing.T) {
		is := is.New(t)
		proc := &plainProcessor{process: func(ctx context.Context, in []opencdc.Record) []sdk.ProcessedRecord {
			return echo(ctx, in[:1])
		}}
		underTest := newRunnableProcessor(proc, nil, batchInstance())
		is.Equal(len(underTest.Process(ctx, numberedRecords(3))), 1)
	})
}

// A short Process result under a condition must not index out of range: the
// unanswered kept records are nil entries, which the engines retry.
func TestRunnableProcessor_Process_ConditionShortResult(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	proc := &plainProcessor{process: func(ctx context.Context, in []opencdc.Record) []sdk.ProcessedRecord {
		return echo(ctx, in[:1])
	}}
	condition, err := newProcessorCondition(`{{ eq .Metadata.keep "true" }}`)
	is.NoErr(err)
	underTest := newRunnableProcessor(proc, condition, batchInstance())
	recs := numberedRecords(5)
	recs[0].Metadata["keep"] = "false"
	recs[3].Metadata["keep"] = "false"

	out := underTest.Process(ctx, recs) // kept: 1, 2, 4; the processor answers 1 only

	is.Equal(len(out), 5)
	is.Equal(out[0], sdk.ProcessedRecord(sdk.SingleRecord(recs[0]))) // skipped by the condition, in place
	is.Equal(out[1], sdk.ProcessedRecord(sdk.SingleRecord(recs[1]))) // the one answer
	is.True(out[2] == nil)                                           // kept, unanswered
	is.Equal(out[3], sdk.ProcessedRecord(sdk.SingleRecord(recs[3])))
	is.True(out[4] == nil)
}

// A failure of the whole batch is not a verdict on any record: every record is
// answered with the replayable code, none continues, and it is not unusable.
func TestRunnableProcessor_ProcessBatch_WholeBatchError(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	cause := cerrors.New("embedding service unavailable")
	proc := &fakeBatchProcessor{batch: func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		return []sdk.ProcessedRecord{sdk.SingleRecord{}}, cause // a partial result next to an error is not used
	}}
	underTest := newRunnableProcessor(proc, nil, batchInstance())

	out := underTest.Process(ctx, numberedRecords(6))

	requireAllRejected(t, out, 6, panicguard.CodeProcessorBatchFailed)
	er := out[0].(sdk.ErrorRecord)
	is.True(cerrors.Is(er.Error, cause))
	is.True(!panicguard.Unusable(er.Error))
	is.True(panicguard.BatchFailure(out) != nil)
}

// A cancelled context is the processor's error like any other: every record is
// answered with an error and none continues, so nothing is acked for it.
func TestRunnableProcessor_ProcessBatch_ContextCancelledMidBatch(t *testing.T) {
	is := is.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	proc := &fakeBatchProcessor{batch: func(ctx context.Context, _ []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		cancel() // the pipeline stops while the batch is in the processor
		return nil, ctx.Err()
	}}
	underTest := newRunnableProcessor(proc, nil, batchInstance())

	out := underTest.Process(ctx, numberedRecords(3))

	requireAllRejected(t, out, 3, panicguard.CodeProcessorBatchFailed)
	is.True(cerrors.Is(out[0].(sdk.ErrorRecord).Error, context.Canceled))
}

// An error record at one index nacks that record only; the neighbours stand.
func TestRunnableProcessor_ProcessBatch_PerRecordErrorsStayPerRecord(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	bad := cerrors.New("bad record 2")
	proc := &fakeBatchProcessor{batch: func(ctx context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		out := echo(ctx, in)
		out[2] = sdk.ErrorRecord{Error: bad}
		out[4] = sdk.FilterRecord{}
		return out, nil
	}}
	underTest := newRunnableProcessor(proc, nil, batchInstance())
	recs := numberedRecords(6)

	out := underTest.Process(ctx, recs)

	is.Equal(len(out), 6)
	for i, o := range out {
		switch i {
		case 2:
			is.Equal(o.(sdk.ErrorRecord).Error, bad)
		case 4:
			_, ok := o.(sdk.FilterRecord)
			is.True(ok)
		default:
			is.Equal(opencdc.Record(o.(sdk.SingleRecord)), recs[i])
		}
	}
	is.NoErr(nilIfNot(panicguard.BatchFailure(out))) // one bad record is not a batch failure
}

// With a condition the kept records are one batch, in order, and the skipped
// records stay where they were (invariant 4).
func TestRunnableProcessor_Process_ConditionBatchKeepsOrder(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	var seen []string
	proc := &fakeBatchProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		out := make([]sdk.ProcessedRecord, len(in))
		for i, r := range in {
			seen = append(seen, r.Metadata["idx"])
			r.Metadata["processed"] = "true"
			out[i] = sdk.SingleRecord(r)
		}
		return out, nil
	}}
	condition, err := newProcessorCondition(`{{ eq .Metadata.keep "true" }}`)
	is.NoErr(err)
	underTest := newRunnableProcessor(proc, condition, batchInstance())
	recs := numberedRecords(7)
	for _, i := range []int{0, 3, 4} {
		recs[i].Metadata["keep"] = "false"
	}

	out := underTest.Process(ctx, recs)

	is.Equal(proc.batchCalls.Load(), int32(1))
	is.Equal(seen, []string{"1", "2", "5", "6"})
	is.Equal(len(out), 7)
	for i, o := range out {
		rec := opencdc.Record(o.(sdk.SingleRecord))
		is.Equal(rec.Metadata["idx"], strconv.Itoa(i)) // position i answers record i
		_, processed := rec.Metadata["processed"]
		is.Equal(processed, recs[i].Metadata["keep"] == "true")
	}
}

// The call is rejected as a whole, passthrough records included, when the
// batch processor breaks its contract or fails as a whole under a condition.
func TestRunnableProcessor_ProcessBatch_ConditionRejectsWholeInput(t *testing.T) {
	ctx := context.Background()
	condition, err := newProcessorCondition(`{{ eq .Metadata.keep "true" }}`)
	is.New(t).NoErr(err)
	recs := numberedRecords(5)
	recs[0].Metadata["keep"] = "false"

	t.Run("wrong length", func(t *testing.T) {
		proc := &fakeBatchProcessor{batch: func(ctx context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
			return echo(ctx, in)[1:], nil
		}}
		underTest := newRunnableProcessor(proc, condition, batchInstance())
		requireAllRejected(t, underTest.Process(ctx, recs), 5, panicguard.CodeProcessorBatchContract)
	})
	t.Run("whole batch error", func(t *testing.T) {
		proc := &fakeBatchProcessor{batch: func(context.Context, []opencdc.Record) ([]sdk.ProcessedRecord, error) {
			return nil, cerrors.New("boom")
		}}
		underTest := newRunnableProcessor(proc, condition, batchInstance())
		requireAllRejected(t, underTest.Process(ctx, recs), 5, panicguard.CodeProcessorBatchFailed)
	})
}

func TestRunnableProcessor_Stateless(t *testing.T) {
	tests := []struct {
		name string
		spec sdk.Specification
		err  error
		want bool
	}{
		{"declared", sdk.Specification{Stateless: true}, nil, true},
		{"not declared", sdk.Specification{}, nil, false},
		{"specification unreadable", sdk.Specification{Stateless: true}, cerrors.New("no spec"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			proc := &fakeBatchProcessor{spec: tc.spec, specErr: tc.err}
			underTest := newRunnableProcessor(proc, nil, batchInstance())

			is.Equal(underTest.Stateless(), tc.want)
			is.Equal(underTest.Stateless(), tc.want)
			is.Equal(proc.specCalls.Load(), int32(1)) // read once, then cached
		})
	}
}

// batchPlan is what a property test's processor answers for one record.
type batchOutcome int

const (
	outSingle batchOutcome = iota
	outFilter
	outError
	outMultiZero
	outMultiOne
	outMultiTwo
)

// planProcessor answers each record by the outcome planned for its "idx".
func planProcessor(plan []batchOutcome) *fakeBatchProcessor {
	return &fakeBatchProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
		out := make([]sdk.ProcessedRecord, len(in))
		for i, r := range in {
			idx, _ := strconv.Atoi(r.Metadata["idx"])
			switch plan[idx] {
			case outSingle:
				out[i] = sdk.SingleRecord(r)
			case outFilter:
				out[i] = sdk.FilterRecord{}
			case outError:
				out[i] = sdk.ErrorRecord{Error: cerrors.New("bad record " + r.Metadata["idx"])}
			case outMultiZero:
				out[i] = sdk.MultiRecord{}
			case outMultiOne:
				out[i] = sdk.MultiRecord{r}
			case outMultiTwo:
				out[i] = sdk.MultiRecord{r, r}
			}
		}
		return out, nil
	}}
}

// checkPlanned asserts the properties of a valid batch result: one entry per
// record, entry i answers record i with the planned outcome, and a record the
// condition skipped passes through unchanged.
func checkPlanned(t *rapid.T, recs []opencdc.Record, plan []batchOutcome, out []sdk.ProcessedRecord) {
	if len(out) != len(recs) {
		t.Fatalf("got %d entries for %d records", len(out), len(recs))
	}
	for i, o := range out {
		idx, _ := strconv.Atoi(recs[i].Metadata["idx"])
		want := plan[idx]
		if recs[i].Metadata["keep"] == "false" {
			want = outSingle // skipped by the condition: passes through
		}
		switch want {
		case outSingle:
			s, ok := o.(sdk.SingleRecord)
			if !ok || s.Metadata["idx"] != recs[i].Metadata["idx"] {
				t.Fatalf("entry %d: %T %+v, want the single record %d", i, o, o, idx)
			}
		case outFilter:
			if _, ok := o.(sdk.FilterRecord); !ok {
				t.Fatalf("entry %d: %T, want a filter", i, o)
			}
		case outError:
			er, ok := o.(sdk.ErrorRecord)
			if !ok || er.Error.Error() != "bad record "+recs[i].Metadata["idx"] {
				t.Fatalf("entry %d: %T %+v, want the error of record %d", i, o, o, idx)
			}
		case outMultiZero, outMultiOne, outMultiTwo:
			m, ok := o.(sdk.MultiRecord)
			wantLen := map[batchOutcome]int{outMultiZero: 0, outMultiOne: 1, outMultiTwo: 2}[want]
			if !ok || len(m) != wantLen {
				t.Fatalf("entry %d: %T %+v, want a fan-out of %d", i, o, o, wantLen)
			}
			for _, r := range m {
				if r.Metadata["idx"] != recs[i].Metadata["idx"] {
					t.Fatalf("entry %d: fan-out of the wrong record", i)
				}
			}
		}
	}
}

func drawBatch(t *rapid.T, weights []batchOutcome) ([]opencdc.Record, []batchOutcome) {
	n := rapid.IntRange(0, 64).Draw(t, "batch size")
	recs := numberedRecords(n)
	plan := make([]batchOutcome, n)
	for i := range plan {
		plan[i] = rapid.SampledFrom(weights).Draw(t, "outcome")
		if rapid.IntRange(0, 3).Draw(t, "skipped by condition") == 0 {
			recs[i].Metadata["keep"] = "false"
		}
	}
	return recs, plan
}

// TestRunnableProcessor_ProcessBatch_PropertyCountAndOrder: whatever the batch
// size and whatever mix of outcomes, with or without a condition, the result has
// one entry per record, in input order, and entry i answers record i.
func TestRunnableProcessor_ProcessBatch_PropertyCountAndOrder(t *testing.T) {
	ctx := context.Background()
	all := []batchOutcome{outSingle, outFilter, outError, outMultiZero, outMultiOne, outMultiTwo}
	rapid.Check(t, func(t *rapid.T) {
		recs, plan := drawBatch(t, all)
		var cond *processorCondition
		if rapid.Bool().Draw(t, "with condition") {
			var err error
			cond, err = newProcessorCondition(`{{ eq .Metadata.keep "true" }}`)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			for i := range recs {
				recs[i].Metadata["keep"] = "true"
			}
		}
		underTest := newRunnableProcessor(planProcessor(plan), cond, batchInstance())

		checkPlanned(t, recs, plan, underTest.Process(ctx, recs))
	})
}

// TestRunnableProcessor_ProcessBatch_PropertyMixedErrors: with most of the batch
// failing, an error at one index still never changes another index's outcome and
// the batch is never reported as a whole-batch failure.
func TestRunnableProcessor_ProcessBatch_PropertyMixedErrors(t *testing.T) {
	ctx := context.Background()
	mostlyErrors := []batchOutcome{outError, outError, outError, outSingle, outFilter}
	rapid.Check(t, func(t *rapid.T) {
		recs, plan := drawBatch(t, mostlyErrors)
		underTest := newRunnableProcessor(planProcessor(plan), nil, batchInstance())
		for i := range recs {
			recs[i].Metadata["keep"] = "true"
		}

		out := underTest.Process(ctx, recs)

		checkPlanned(t, recs, plan, out)
		if panicguard.BatchFailure(out) != nil || panicguard.UnusableResult(out) != nil {
			t.Fatalf("per-record errors were reported as a batch-level failure")
		}
	})
}

// TestRunnableProcessor_ProcessBatch_PropertyWrongLengthFailsClosed: a result of
// any length other than the input's answers every record with the coded error
// and never lets one continue, for any batch, with or without a condition.
func TestRunnableProcessor_ProcessBatch_PropertyWrongLengthFailsClosed(t *testing.T) {
	ctx := context.Background()
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 64).Draw(t, "batch size")
		bad := rapid.IntRange(0, 2*n).Filter(func(l int) bool { return l != n }).Draw(t, "result length")
		recs := numberedRecords(n)
		proc := &fakeBatchProcessor{batch: func(_ context.Context, in []opencdc.Record) ([]sdk.ProcessedRecord, error) {
			out := make([]sdk.ProcessedRecord, bad)
			for i := range out {
				out[i] = sdk.SingleRecord(in[0])
			}
			return out, nil
		}}
		underTest := newRunnableProcessor(proc, nil, batchInstance())

		out := underTest.Process(ctx, recs)

		if len(out) != n {
			t.Fatalf("got %d entries for %d records", len(out), n)
		}
		for i, o := range out {
			er, ok := o.(sdk.ErrorRecord)
			if !ok {
				t.Fatalf("entry %d is %T: a record continued past a broken contract", i, o)
			}
			if ce, ok := conduiterr.Get(er.Error); !ok || ce.Code.Reason() != panicguard.CodeProcessorBatchContract.Reason() {
				t.Fatalf("entry %d has the wrong error: %v", i, er.Error)
			}
		}
	})
}
