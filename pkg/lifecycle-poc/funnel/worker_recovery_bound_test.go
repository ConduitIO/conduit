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

	"github.com/matryer/is"
	"go.uber.org/mock/gomock"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle/recoverytrack"
	"github.com/conduitio/conduit/pkg/pipeline"
)

// TestRecoveryBound_V2_DLQTakenIsProgress: records the DLQ takes are acked at
// the source, and that is a progress ack for the recovery tracker (#2997): a
// later nack in the same run is not counted against the source. The service
// level tests cannot reach this on either engine, because a DLQ that takes any
// record (threshold above 0) ends a run it refuses in a fatal error instead of
// a recovery.
func TestRecoveryBound_V2_DLQTakenIsProgress(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	logger := log.Test(t)
	ctrl := gomock.NewController(t)

	sourceMock, _, taskNode := newMockTasks(ctrl, "sourceTask", "task1")
	dlq, dlqDestinationMock := NewMockDLQ(ctrl, logger, 10, 5)

	batch := randomBatch(2)
	nackErr := cerrors.New("record too large")
	batch.Nack(0, nackErr)
	batch.Nack(1, nackErr)
	destinationExpectSuccessfulWrites(is, dlqDestinationMock, batch.records)
	sourceMock.EXPECT().Ack(gomock.Any(), batch.positions).Return(nil)

	worker, err := NewWorker(taskNode, dlq, logger, noop.Timer{})
	is.NoErr(err)
	tracker := recoverytrack.New()
	worker.Progress = tracker.Source("src-1")

	is.NoErr(worker.Nack(ctx, batch, "taskID"))

	nacked := &pipeline.NackedError{Err: nackErr, SourceID: "src-1", Position: batch.positions[0]}
	rec := tracker.RecordRecovery(nacked)
	is.Equal(rec.Cause, pipeline.RecoveryCauseNack) // the DLQ-taken ack was progress
	is.Equal(rec.Count, 0)

	// the next run acks nothing: it is counted
	rec = tracker.RecordRecovery(nacked)
	is.Equal(rec.Cause, pipeline.RecoveryCauseNackNoProgress)
	is.Equal(rec.Count, 1)
}
