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

package enginefatal

import (
	"sort"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	_ "github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/debezium" // registers the non-fatal debezium codes the test looks up
	"github.com/conduitio/conduit/pkg/schemaregistry"
	"github.com/matryer/is"
	"google.golang.org/grpc/codes"
)

// wantFatal is the closed list. Adding a code means changing this test, which is
// where the argument for it gets reviewed.
var wantFatal = []string{
	"debezium.descriptor_missing",
	"debezium.invalid_name",
	"debezium.old_key_unavailable",
	"debezium.operation_unsupported",
	"debezium.record_schema_mismatch",
	"debezium.unsupported_type",
	"debezium.value_out_of_range",
	"field.set.from_missing",
	"field.set.side_not_structured",
	"field.set.time_missing",
	"flatten.key_collision",
	"flatten.not_structured",
	"plugin.integer_not_representable",
	"processor.batch_contract_violation",
	"processor.panic",
	"processor.timeout",
	"smt.record_rejected",
}

// The list is closed: Adding a code means changing wantFatal.
func TestFatalCodes_ClosedList(t *testing.T) {
	is := is.New(t)
	var got []string
	for _, c := range Codes() {
		got = append(got, c.Reason())
	}
	sort.Strings(got)
	is.Equal(got, wantFatal)
}

// Every listed code carries its written argument (A4 of
// docs/design-documents/20261110-kafka-connect-smt-pack.md): an entry without
// one is a code added because it usually recurs, which the list forbids. The
// gRPC status is not the criterion (processor.timeout is DeadlineExceeded); the
// argument is.
func TestFatalCodes_EveryCodeHasAnArgument(t *testing.T) {
	for _, c := range Codes() {
		t.Run(c.Reason(), func(t *testing.T) {
			is := is.New(t)
			arg, ok := Argument(c)
			is.True(ok)
			is.True(len(arg) >= 40) // a sentence, not a placeholder
		})
	}
	is := is.New(t)
	_, ok := Argument(unlistedCode)
	is.True(!ok)
}

// The codes the SMT chains rely on are registered under exactly these reasons:
// migrate and the runbook (docs/operations/smt-record-rejected.md) name them.
func TestFatalCodes_SMTReasonsAreStable(t *testing.T) {
	is := is.New(t)
	for _, reason := range []string{
		"flatten.key_collision", "flatten.not_structured",
		"field.set.from_missing", "field.set.side_not_structured", "smt.record_rejected",
	} {
		code, ok := conduiterr.LookupCode(reason)
		is.True(ok)
		is.True(IsFatalCode(conduiterr.New(code, "x")))
	}
}

func TestClassify_ListedCodeIsFatal(t *testing.T) {
	for _, reason := range wantFatal {
		t.Run(reason, func(t *testing.T) {
			is := is.New(t)
			code, ok := conduiterr.LookupCode(reason)
			is.True(ok)
			err := conduiterr.New(code, "boom")
			is.True(cerrors.IsFatalError(Classify(err)))
			// Also when wrapped, as the nack paths wrap the processor error.
			is.True(cerrors.IsFatalError(Classify(cerrors.Errorf("wrapped: %w", err))))
		})
	}
}

// unlistedCode is registered once per process for the same reason.
var unlistedCode = conduiterr.Register("test.enginefatal.unlisted", codes.Internal)

// syntheticUnavailable is registered once per process: conduiterr.Register
// panics on a duplicate, so registering inside the test fails under -count>1.
var syntheticUnavailable = conduiterr.Register("test.enginefatal.synthetic_unavailable", codes.Unavailable)

// A transient code must stay non-fatal (#2997 review): a schema registry blip
// keeps recovering, and so does any other Unavailable code.
func TestClassify_OtherCodesStayNonFatal(t *testing.T) {
	for name, err := range map[string]error{
		"synthetic_unavailable": conduiterr.New(syntheticUnavailable, "unavailable"),
		"plain":                 cerrors.New("record too large"),
		"nil":                   nil,
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			is.True(!cerrors.IsFatalError(Classify(err)))
		})
	}
}

// The external or operator-fixable debezium codes stay non-fatal: a registry
// that is down keeps recovering, and so does a latest schema an operator can
// still fix.
func TestClassify_ExternalDebeziumCodesStayNonFatal(t *testing.T) {
	for _, reason := range []string{"debezium.registry_unavailable", "debezium.latest_schema_mismatch", "debezium.registry_not_confluent", "debezium.config_invalid"} {
		t.Run(reason, func(t *testing.T) {
			is := is.New(t)
			code, ok := conduiterr.LookupCode(reason)
			is.True(ok)
			is.True(!cerrors.IsFatalError(Classify(conduiterr.New(code, "x"))))
		})
	}
}

// limit_exceeded is not on the list: every site derives it from an error-text
// match, so it cannot be told apart from plugin-reported text. It keeps today's
// behaviour until errors carry an engine-origin marker.
func TestClassify_AvroLimitStaysNonFatal(t *testing.T) {
	is := is.New(t)
	err := schemaregistry.ClassifyDecodeError(cerrors.New("avro: Config.MaxSliceAllocSize exceeded"))
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, schemaregistry.CodeAvroLimitExceeded)
	is.True(!cerrors.IsFatalError(Classify(err)))
}
