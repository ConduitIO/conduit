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
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/debezium"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/debezium/dbzcodes"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/field"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/flatten"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/conduitio/conduit/pkg/schemaregistry"
	"github.com/matryer/is"
	"google.golang.org/grpc/codes"
)

// errorRecordProcessor answers every record with an error record carrying err,
// the way avro.decode and avro.encode report a bad record.
type errorRecordProcessor struct{ err error }

func (p errorRecordProcessor) Open(context.Context) error { return nil }
func (p errorRecordProcessor) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(recs))
	for i := range recs {
		out[i] = sdk.ErrorRecord{Error: p.err}
	}
	return out
}
func (p errorRecordProcessor) Teardown(context.Context) error { return nil }

// unavailable is registered once per process: conduiterr.Register panics on a
// second registration, which -count>1 would otherwise trigger.
var unavailable = conduiterr.Register("test.funnel.registry_unavailable_like", codes.Unavailable)

// Under the default DLQ (window 1, threshold 0) a nack carrying a code on the
// closed list is fatal on arch v2 (#2997): the worker returns a fatal error, so
// the pipeline degrades instead of going Recovering. A transient code is
// refused with a plain error as before. In every case nothing is acked at the
// source, delivered to the destination or written to the DLQ (invariants 1, 3).
func TestWorker_DefaultDLQ_EngineFatalCodes(t *testing.T) {
	tests := []struct {
		name      string
		proc      func() Processor
		wantFatal bool
	}{
		{"processor.panic", func() Processor {
			return &panickingProcessor{panicIn: map[string]bool{panicguard.PhaseProcess: true}}
		}, true},
		// #2998: a terminated guest is as unknown as a panicked one, so the
		// default DLQ must degrade the pipeline, not loop it in Recovering.
		{"processor.timeout", func() Processor { return &timingOutProcessor{} }, true},
		{"flatten.key_collision", func() Processor {
			return errorRecordProcessor{conduiterr.New(flatten.CodeKeyCollision, "deterministic SMT failure")}
		}, true},
		{"flatten.not_structured", func() Processor {
			return errorRecordProcessor{conduiterr.New(flatten.CodeNotStructured, "deterministic SMT failure")}
		}, true},
		{"field.set.from_missing", func() Processor {
			return errorRecordProcessor{conduiterr.New(field.CodeSetFromMissing, "deterministic SMT failure")}
		}, true},
		{"field.set.side_not_structured", func() Processor {
			return errorRecordProcessor{conduiterr.New(field.CodeSetSideNotStructured, "deterministic SMT failure")}
		}, true},
		{"smt.record_rejected", func() Processor {
			return errorRecordProcessor{conduiterr.New(impl.CodeSMTRecordRejected, "deterministic SMT failure")}
		}, true},
		// debezium.encode's deterministic record errors: under the halting DLQ the
		// pipeline-start hook requires, the worker degrades the pipeline once
		// instead of looping it in Recovering; its registry code keeps recovering.
		{"debezium.record_schema_mismatch", func() Processor {
			return errorRecordProcessor{conduiterr.New(dbzcodes.RecordSchemaMismatch, "bad record")}
		}, true},
		{"debezium.value_out_of_range", func() Processor {
			return errorRecordProcessor{conduiterr.New(dbzcodes.ValueOutOfRange, "value out of range")}
		}, true},
		{"field.set.type_conversion stays non-fatal", func() Processor {
			return errorRecordProcessor{conduiterr.New(field.CodeSetTypeConversion, "convert")}
		}, false},
		{"debezium.registry_unavailable stays non-fatal", func() Processor {
			return errorRecordProcessor{conduiterr.New(debezium.CodeRegistryUnavailable, "registry down")}
		}, false},
		{"schema.avro.limit_exceeded stays non-fatal", func() Processor {
			return errorRecordProcessor{schemaregistry.ClassifyDecodeError(cerrors.New("Config.MaxSliceAllocSize"))}
		}, false},
		{"unavailable stays non-fatal (registry_unavailable)", func() Processor {
			return errorRecordProcessor{conduiterr.New(unavailable, "registry unreachable")}
		}, false},
		{"uncoded stays non-fatal", func() Processor {
			return errorRecordProcessor{cerrors.New("record rejected")}
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			logger := log.Test(t)
			recs := randomRecords(2)

			src := newFakeSource("src", nil)
			dest := newFakeDestination("dest")
			destNode := &TaskNode{Task: NewDestinationTask("dest", dest, logger, NoOpConnectorMetrics{})}
			procNode := &TaskNode{Task: NewProcessorTask("proc1", tc.proc(), logger, NoOpProcessorMetrics{}), Next: []*TaskNode{destNode}}
			srcNode := &TaskNode{Task: NewSourceTask("src", src, logger, NoOpConnectorMetrics{}), Next: []*TaskNode{procNode}}
			dlqDest := newFakeDestination("dlq")
			w, err := NewWorker(srcNode, NewDLQ("dlq", dlqDest, logger, NoOpConnectorMetrics{}, 1, 0), logger, noop.Timer{})
			is.NoErr(err)

			err = w.doTask(ctx, procNode, NewBatch(recs), newRunAckNacker(w))
			is.True(err != nil)
			is.Equal(cerrors.IsFatalError(err), tc.wantFatal)
			is.Equal(len(src.ackedPositions()), 0)
			is.Equal(len(dest.receivedPositions()), 0)
			is.Equal(len(dlqDest.receivedPositions()), 0)
		})
	}
}
