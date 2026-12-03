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
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/matryer/is"
)

// TestDLQ_Nack_DisabledDLQ_NilError pins the review finding on #3484: a nack
// that carries no error (a WASM processor's error record without one) reaches
// the disabled DLQ (threshold 0). It used to come back as (0, nil), which the
// worker reads as "nothing to report" and so skipped the record silently. It
// must fail closed: a non-nil, recoverable nack error. A nack that does carry
// an error keeps its text.
func TestDLQ_Nack_DisabledDLQ_NilError(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	d := NewDLQ("dlq", nil, log.Nop(), NoOpConnectorMetrics{}, 1, 0)

	batch := NewBatch([]opencdc.Record{{}})
	batch.Nack(0, nil)
	n, err := d.Nack(ctx, batch, "task")
	is.True(err != nil) // fail closed: a nil here read as handled and the record was skipped
	is.Equal(n, 0)
	is.Equal(pipeline.RecoveryCause(err), pipeline.RecoveryCauseNack)
	is.True(!cerrors.IsFatalError(err)) // recovered, not degraded

	d = NewDLQ("dlq", nil, log.Nop(), NoOpConnectorMetrics{}, 1, 0)
	batch = NewBatch([]opencdc.Record{{}})
	want := cerrors.New("record too large")
	batch.Nack(0, want)
	n, err = d.Nack(ctx, batch, "task")
	is.Equal(n, 0)
	is.True(cerrors.Is(err, want))
	is.Equal(err.Error(), want.Error())
	is.Equal(pipeline.RecoveryCause(err), pipeline.RecoveryCauseNack)
}
