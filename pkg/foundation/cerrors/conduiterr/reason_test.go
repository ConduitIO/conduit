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

package conduiterr_test

import (
	"fmt"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
	"google.golang.org/grpc/codes"
)

// TestReasonOf_PrefixReason pins how an error's code is written out beside its
// text (#3786): the code of a coded error anywhere in the chain is put in
// front, once; text that already starts with "<code>: " is left alone, a code
// only mid-text is not enough; an uncoded error and
// the internal.unknown fallback add nothing.
func TestReasonOf_PrefixReason(t *testing.T) {
	inner := conduiterr.New(conduiterr.CodeInvalidArgument, "the template passed a missing time")
	wrapped := fmt.Errorf("node p:proc stopped with error: %w", cerrors.FatalError(inner))
	tests := []struct {
		name       string
		err        error
		text       string
		wantReason string
		wantText   string
	}{
		{
			"coded, wrapped and fatal", wrapped, wrapped.Error(),
			"common.invalid_argument", "common.invalid_argument: " + wrapped.Error(),
		},
		{
			"text already starts with the code", wrapped, "common.invalid_argument: already there",
			"common.invalid_argument", "common.invalid_argument: already there",
		},
		{
			"code only mid-text still gets the prefix", wrapped, "node x stopped: common.invalid_argument: inner",
			"common.invalid_argument", "common.invalid_argument: node x stopped: common.invalid_argument: inner",
		},
		{
			"code at the start without the separator", wrapped, "common.invalid_argumentation",
			"common.invalid_argument", "common.invalid_argument: common.invalid_argumentation",
		},
		{"uncoded", cerrors.New("lost connection"), "lost connection", "", "lost connection"},
		{"internal.unknown says nothing", conduiterr.WithUnknownReason(cerrors.New("x"), codes.NotFound), "x", "", "x"},
		{"nil", nil, "", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			is.Equal(conduiterr.ReasonOf(tc.err), tc.wantReason)
			is.Equal(conduiterr.PrefixReason(tc.err, tc.text), tc.wantText)
		})
	}
}
