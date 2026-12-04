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
	"github.com/conduitio/conduit/pkg/schemaregistry"
	"github.com/matryer/is"
	"google.golang.org/grpc/codes"
)

// The list is closed: processor.panic and processor.timeout. Adding one means changing this
// test, which is where the determinism argument gets reviewed.
func TestFatalCodes_ClosedList(t *testing.T) {
	is := is.New(t)
	var got []string
	for _, c := range Codes() {
		got = append(got, c.Reason())
	}
	sort.Strings(got)
	is.Equal(got, []string{"processor.panic", "processor.timeout"})
}

func TestClassify_ListedCodeIsFatal(t *testing.T) {
	for _, reason := range []string{"processor.panic", "processor.timeout"} {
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

// A transient code must stay non-fatal (#2997 review): a schema registry blip
// keeps recovering, and so does any other Unavailable code.
func TestClassify_OtherCodesStayNonFatal(t *testing.T) {
	synthetic := conduiterr.Register("test.enginefatal.synthetic_unavailable", codes.Unavailable)
	for name, err := range map[string]error{
		"synthetic_unavailable": conduiterr.New(synthetic, "unavailable"),
		"plain":                 cerrors.New("record too large"),
		"nil":                   nil,
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			is.True(!cerrors.IsFatalError(Classify(err)))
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
