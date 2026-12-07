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

package lifecycle

import (
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/lifecycle-poc/funnel"
	"github.com/matryer/is"
)

// A worker whose error is about a sibling's record (a shared destination hands a
// failed nack to whichever worker touches it next) is reported under the source
// that owns the record, not under the worker that returned it. Without an owner
// the worker's own source is used.
func TestFailedSource_NamesTheOwnerOfTheFailedRecord(t *testing.T) {
	is := is.New(t)
	own := cerrors.New("read failed")
	is.Equal(failedSource("source-a", own), "source-a")

	shared := cerrors.Errorf("destination d failed to flush: %w",
		&funnel.SourceOwnedError{SourceID: "source-b", Err: cerrors.New("nack refused")})
	is.Equal(failedSource("source-a", shared), "source-b")
}
