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
// the disabled DLQ (threshold 0) and returned (n, nil) before the recovery
// label existed. The label must not turn that into a non-nil error whose
// Error() panics, and a nack that does carry an error must keep its text.
func TestDLQ_Nack_DisabledDLQ_NilError(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	d := NewDLQ("dlq", nil, log.Nop(), NoOpConnectorMetrics{}, 1, 0)

	batch := NewBatch([]opencdc.Record{{}})
	batch.Nack(0, nil)
	n, err := d.Nack(ctx, batch, "task")
	is.NoErr(err) // before the label: (0, nil)
	is.Equal(n, 0)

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
