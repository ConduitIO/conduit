// Copyright © 2022 Meroxa, Inc.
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

package connector

import (
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/matryer/is"
)

// TestClassifySourceError pins the closed list of connector-declared fatal
// codes (#3789). A plugin error arrives as text (the protocol keeps no type),
// as cerrors.New(message).
func TestClassifySourceError(t *testing.T) {
	drift := cerrors.New("failed to fetch records in batch: failed to fetch next batch of records (blocking): " +
		"logrepl handler insert: postgres.schema_drift.halt: table public.orders (relation 16385): column \"amount\" dropped")
	for _, tc := range []struct {
		name      string
		err       error
		wantFatal bool
	}{
		{"postgres drift halt", drift, true},
		{"transient plugin error", cerrors.New("failed to receive message: connection reset by peer"), false},
		{"another postgres code", cerrors.New("postgres.source.slot_replaced: the slot was replaced"), false},
		{"code without its separator", cerrors.New("postgres.schema_drift.halted"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			got := classifySourceError(tc.err)
			is.Equal(cerrors.IsFatalError(got), tc.wantFatal)
			if tc.err != nil {
				is.True(cerrors.Is(got, tc.err)) // the text and chain are kept
			}
		})
	}
}
