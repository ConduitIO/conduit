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
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/matryer/is"
)

// sourceAcker is a source's acker for the attribution test: it belongs to a
// source and refuses its nacks.
type sourceAcker struct {
	positionAcker
	id      string
	nackErr error
}

func (a *sourceAcker) ownerSourceID() string { return a.id }

func (a *sourceAcker) Nack(context.Context, *Batch, string) error { return a.nackErr }

// Two sources share one destination task. Source B's record is nacked by the
// destination and B's nack is refused (the DLQ halts the pipeline). The write-
// ahead acker reports that as the task's flush error, and source A, whose own
// records are fine, is the worker that next calls into the task. The error A
// gets back, and the one the flush-failure channel carries, must name B as the
// owner of the failed record, so the run's error does not blame A.
func TestDestinationTask_SharedFlushFailure_NamesTheOwningSource(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest := newNackingDestination() // nacks the record at position "0"
	task := newAheadTask(t, dest, 0, time.Minute)
	refused := cerrors.New("nack refused: threshold exceeded")
	a := &sourceAcker{id: "source-a"}
	b := &sourceAcker{id: "source-b", nackErr: refused}

	// B's record is the one the destination nacks.
	recB := opencdc.Record{Position: opencdc.Position("0"), Operation: opencdc.OperationCreate, Payload: opencdc.Change{After: opencdc.RawData("v")}}
	is.True(isBuffered(task.doBuffered(ctx, NewBatch([]opencdc.Record{recB}), newRunAckNacker(b))))

	select {
	case err := <-task.flushFailuresCh():
		owner, ok := OwnerSourceID(err)
		is.True(ok)
		is.Equal(owner, "source-b")
		is.True(cerrors.Is(err, refused))
		is.Equal(err.Error(), refused.Error()) // the mark does not change the message
	case <-time.After(5 * time.Second):
		t.Fatal("no flush failure")
	}

	// A's worker is the next caller and gets the shared flush error back.
	err := task.doBuffered(ctx, NewBatch(numberedRecords(100, 1)), newRunAckNacker(a))
	owner, ok := OwnerSourceID(err)
	is.True(ok)
	is.Equal(owner, "source-b")
	is.Equal(len(a.snapshot()), 0) // nothing of A's was acked past the failure
}

func TestOwnerSourceID_AbsentWithoutTheMark(t *testing.T) {
	is := is.New(t)
	_, ok := OwnerSourceID(cerrors.New("plain"))
	is.True(!ok)
	err := cerrors.Errorf("wrapped: %w", &SourceOwnedError{SourceID: "s", Err: cerrors.New("x")})
	owner, ok := OwnerSourceID(err)
	is.True(ok)
	is.Equal(owner, "s")
}
