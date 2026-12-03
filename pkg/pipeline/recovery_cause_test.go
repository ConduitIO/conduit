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

package pipeline

import (
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
)

func TestRecoveryCause(t *testing.T) {
	is := is.New(t)
	base := cerrors.New("record too large")
	nacked := &NackedError{Err: base}

	is.Equal(RecoveryCause(nacked), RecoveryCauseNack)
	is.Equal(RecoveryCause(cerrors.Errorf("node failed: %w", nacked)), RecoveryCauseNack)
	is.Equal(RecoveryCause(base), RecoveryCauseOther)
	is.Equal(RecoveryCause(nil), RecoveryCauseOther)

	// The marker only labels: text, Is and fatal classification are unchanged.
	is.Equal(nacked.Error(), base.Error())
	is.True(cerrors.Is(nacked, base))
	is.True(!cerrors.IsFatalError(nacked))
	is.True(cerrors.IsFatalError(&NackedError{Err: cerrors.FatalError(base)}))

	is.Equal(RecoveryMessage(nil), "")
	is.Equal(RecoveryMessage(nacked), "recovering after a failed run (cause: nack): record too large")
	is.Equal(RecoveryMessage(base), "recovering after a failed run (cause: other): record too large")
}

// TestNackedError_NilError pins the review findings on #3484: a nack without an
// error (a WASM processor's error record with no Error) must not panic in
// Error() and must NOT turn into "no error" (fail closed): it becomes a coded
// nack error, so the nack still reaches recovery.
func TestNackedError_NilError(t *testing.T) {
	is := is.New(t)

	err := NewNackedError(nil)
	is.True(err != nil) // a nil return would read as handled
	is.Equal(err.Error(), "record nacked without an error")
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), "pipeline.nack_without_reason")
	is.True(ce.Suggestion != "")
	is.Equal(RecoveryCause(err), RecoveryCauseNack)
	is.True(!cerrors.IsFatalError(err)) // recovered, not degraded

	// the second line of defence
	is.Equal((&NackedError{}).Error(), "record nacked without an error")
}
