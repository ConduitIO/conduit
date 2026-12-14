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
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
	"google.golang.org/grpc/codes"
)

// otherCode is registered once per process: conduiterr.Register panics on a
// duplicate, so registering inside the test fails under -count>1.
var otherCode = conduiterr.Register("panicguard_test.other", codes.Internal)

func TestUnusable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", cerrors.New("boom"), false},
		{"other code", conduiterr.New(otherCode, "x"), false},
		{"panic", conduiterr.New(CodeProcessorPanic, "x"), true},
		{"timeout", conduiterr.New(CodeProcessorTimeout, "x"), true},
		{"wrapped timeout", cerrors.Errorf("wrapped: %w", conduiterr.New(CodeProcessorTimeout, "x")), true},
		{"batch contract violation", conduiterr.New(CodeProcessorBatchContract, "x"), true},
		// A processor that failed a batch as a whole may be transient and is called again.
		{"batch failed", conduiterr.New(CodeProcessorBatchFailed, "x"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is.New(t).Equal(Unusable(tc.err), tc.want)
		})
	}
}

func TestUnusableResult(t *testing.T) {
	is := is.New(t)
	timeout := conduiterr.New(CodeProcessorTimeout, "x")

	is.NoErr(UnusableResult(nil))
	is.NoErr(UnusableResult([]sdk.ProcessedRecord{
		sdk.SingleRecord(opencdc.Record{}),
		sdk.ErrorRecord{Error: cerrors.New("a bad record")}, // an ordinary record error stays per record
	}))
	is.Equal(UnusableResult([]sdk.ProcessedRecord{
		sdk.SingleRecord(opencdc.Record{}),
		sdk.ErrorRecord{Error: timeout},
	}), error(timeout))
}

func TestBatchFailure(t *testing.T) {
	is := is.New(t)
	failed := conduiterr.New(CodeProcessorBatchFailed, "x")
	other := conduiterr.New(CodeProcessorBatchContract, "x")

	is.NoErr(BatchFailure(nil))
	is.NoErr(BatchFailure([]sdk.ProcessedRecord{}))
	// A batch failure is the same error at every index.
	is.Equal(BatchFailure([]sdk.ProcessedRecord{sdk.ErrorRecord{Error: failed}, sdk.ErrorRecord{Error: failed}}), error(failed))
	// Anything else is a per-record result, including one batch-failed entry
	// among other outcomes.
	is.NoErr(BatchFailure([]sdk.ProcessedRecord{sdk.ErrorRecord{Error: failed}, sdk.SingleRecord(opencdc.Record{})}))
	is.NoErr(BatchFailure([]sdk.ProcessedRecord{sdk.SingleRecord(opencdc.Record{}), sdk.ErrorRecord{Error: failed}}))
	is.NoErr(BatchFailure([]sdk.ProcessedRecord{sdk.ErrorRecord{Error: failed}, sdk.ErrorRecord{Error: other}}))
	is.NoErr(BatchFailure([]sdk.ProcessedRecord{sdk.ErrorRecord{Error: cerrors.New("a bad record")}}))
}
