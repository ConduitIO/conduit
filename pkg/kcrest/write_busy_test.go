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

package kcrest

import (
	"net/http"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/matryer/is"
)

// #2992: a write refused because another write of the pipeline (through the
// main API, or another REST request) holds its write lock is the adapter's
// retryable 409, not an internal error.
func TestPipelineRefusal_WriteLockBusyIsRetryableConflict(t *testing.T) {
	is := is.New(t)
	err := writelock.RefusedErr(&writelock.BusyError{Key: "p1", HeldBy: "connectors.Delete"}, "provisioning.ImportAPI")

	r := pipelineRefusal(err)
	is.Equal(r.status, http.StatusConflict)
	ce, ok := conduiterr.Get(r.err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), CodeConflictRetry.Reason())
}
