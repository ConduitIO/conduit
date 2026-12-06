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

package stream

import (
	"context"
	"sync"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/lifecycle/stream/mock"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/debezium"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/debezium/dbzcodes"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/field"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/flatten"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/conduitio/conduit/pkg/schemaregistry"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
)

// unavailable is registered once per process: conduiterr.Register panics on a
// second registration, which -count>1 would otherwise trigger (#3497).
var unavailable = conduiterr.Register("test.stream.registry_unavailable_like", codes.Unavailable)

// Under the default DLQ (window 1, threshold 0) a nack carrying a code on the
// closed list is fatal on the classic engine (#2997), including when it reaches
// the DLQ through the destination path. A transient code, an uncoded error and
// schema.avro.limit_exceeded (text-derived, not on the list) keep the plain error. Nothing
// is written to the DLQ handler in any case: the message is not acked.
func TestDLQHandlerNode_Nack_EngineFatalCodes(t *testing.T) {
	tests := []struct {
		name      string
		reason    error
		wantFatal bool
	}{
		{"processor.panic", conduiterr.New(panicguard.CodeProcessorPanic, "panicked"), true},
		{"processor.timeout", conduiterr.New(panicguard.CodeProcessorTimeout, "guest timed out"), true},
		// A4 of the SMT pack design: the deterministic SMT chain failures.
		{"flatten.key_collision", conduiterr.New(flatten.CodeKeyCollision, "collision"), true},
		{"flatten.not_structured", conduiterr.New(flatten.CodeNotStructured, "raw"), true},
		{"field.set.from_missing", conduiterr.New(field.CodeSetFromMissing, "missing"), true},
		{"field.set.side_not_structured", conduiterr.New(field.CodeSetSideNotStructured, "raw"), true},
		{"smt.record_rejected", conduiterr.New(impl.CodeSMTRecordRejected, "rejected"), true},
		// listed neighbours of the same processors stay non-fatal
		{"field.set.type_conversion stays non-fatal", conduiterr.New(field.CodeSetTypeConversion, "convert"), false},
		// debezium.encode's deterministic record errors are fatal under the
		// halting DLQ the pipeline-start hook requires for the encoder; its
		// registry and operator-fixable codes are not.
		{"debezium.record_schema_mismatch", conduiterr.New(dbzcodes.RecordSchemaMismatch, "bad record"), true},
		{"debezium.operation_unsupported", conduiterr.New(dbzcodes.OperationUnsupported, "truncate"), true},
		{"debezium.registry_unavailable stays non-fatal", conduiterr.New(debezium.CodeRegistryUnavailable, "registry down"), false},
		{"debezium.latest_schema_mismatch stays non-fatal", conduiterr.New(debezium.CodeLatestSchemaMismatch, "registry has another schema"), false},
		{"schema.avro.limit_exceeded stays non-fatal", schemaregistry.ClassifyDecodeError(cerrors.New("Config.MaxSliceAllocSize")), false},
		{"unavailable (registry_unavailable)", conduiterr.New(unavailable, "registry down"), false},
		{"uncoded", cerrors.New("record rejected"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			ctx := context.Background()
			ctrl := gomock.NewController(t) // no Write expected: any call fails the test

			h := mock.NewDLQHandler(ctrl)
			h.EXPECT().Open(gomock.Any()).Return(nil)
			h.EXPECT().Close(gomock.Any()).Return(nil)
			n := &DLQHandlerNode{Name: "dlq-test", Handler: h, WindowSize: 1, WindowNackThreshold: 0}
			n.Add(1)
			var wg sync.WaitGroup
			wg.Add(1)
			go func() { defer wg.Done(); _ = n.Run(ctx) }()
			defer func() { n.Done(); wg.Wait() }()

			err := n.Nack(&Message{Ctx: ctx}, NackMetadata{Reason: tc.reason})
			is.True(err != nil)
			is.Equal(cerrors.IsFatalError(err), tc.wantFatal)
			is.True(cerrors.Is(err, tc.reason))
		})
	}
}
