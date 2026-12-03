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

package stream

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/csync"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle/recoverytrack"
	"github.com/conduitio/conduit/pkg/lifecycle/stream/mock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// recoveryBoundAcker wires a SourceAckerNode that reports into a fresh recovery
// tracker (#2997) to a DLQ handler node with the given nack threshold. A
// positive threshold takes the nack and writes it to a DLQ that accepts it.
type recoveryBoundAcker struct {
	tracker *recoverytrack.Tracker
	node    *SourceAckerNode
	in      chan *Message
	out     <-chan *Message
	wait    func()
}

func newRecoveryBoundAcker(ctx context.Context, t *testing.T, src Source, threshold int) recoveryBoundAcker {
	t.Helper()
	is := is.New(t)
	ctrl := gomock.NewController(t)

	handler := mock.NewDLQHandler(ctrl)
	handler.EXPECT().Open(gomock.Any()).Return(nil)
	handler.EXPECT().Close(gomock.Any())
	if threshold > 0 {
		handler.EXPECT().Write(gomock.Any(), gomock.Any()).Return(nil)
	}
	var dlqWg sync.WaitGroup
	dlqWg.Add(1)
	dlq := &DLQHandlerNode{
		Name:                "dlq-handler-node",
		Handler:             handler,
		WindowSize:          1,
		WindowNackThreshold: threshold,
		Timer:               noop.Timer{},
		Histogram:           metrics.NewRecordBytesHistogram(noop.Histogram{}),
	}
	dlq.Add(1)
	go func() {
		defer dlqWg.Done()
		is.NoErr(dlq.Run(ctx))
	}()

	tracker := recoverytrack.New()
	node := &SourceAckerNode{
		Name:           "acker-node",
		Source:         src,
		DLQHandlerNode: dlq,
		Progress:       tracker.Source("src-1"),
	}
	in := make(chan *Message)
	out := node.Pub()
	node.Sub(in)
	var nodeWg sync.WaitGroup
	nodeWg.Add(1)
	go func() {
		defer nodeWg.Done()
		is.NoErr(node.Run(ctx))
	}()
	return recoveryBoundAcker{
		tracker: tracker, node: node, in: in, out: out,
		wait: func() {
			close(in)
			is.NoErr((*csync.WaitGroup)(&nodeWg).WaitTimeout(ctx, time.Second))
			is.NoErr((*csync.WaitGroup)(&dlqWg).WaitTimeout(ctx, time.Second))
		},
	}
}

// TestRecoveryBound_Classic_DLQTakenIsProgress: a record the DLQ takes is acked
// at the source, and that is a progress ack: the run that ends in a nack after
// it is not counted against the source. Without the observation in the nack
// handler it would be.
func TestRecoveryBound_Classic_DLQTakenIsProgress(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src := mock.NewSource(gomock.NewController(t))
	h := newRecoveryBoundAcker(ctx, t, src, 100)

	msg := &Message{Ctx: ctx, Record: opencdc.Record{Position: []byte("p1")}}
	src.EXPECT().Ack(msg.Ctx, []opencdc.Position{msg.Record.Position}).Return(nil)
	h.in <- msg
	got := <-h.out
	is.NoErr(got.Nack(cerrors.New("record too large"), "test-node"))
	h.wait()

	nacked := &pipeline.NackedError{Err: cerrors.New("record too large"), SourceID: "src-1", Position: opencdc.Position("p2")}
	rec := h.tracker.RecordRecovery(nacked)
	is.Equal(rec.Cause, pipeline.RecoveryCauseNack) // the DLQ-taken ack was progress
	is.Equal(rec.Count, 0)

	// The next run acks nothing: now it is counted.
	rec = h.tracker.RecordRecovery(nacked)
	is.Equal(rec.Cause, pipeline.RecoveryCauseNackNoProgress)
	is.Equal(rec.Count, 1)
}

// TestRecoveryBound_Classic_NackCarriesOrigin: the error the nack path returns
// when the DLQ does not take the record carries the source and the position, so
// the recovery arm can count the run against that source.
func TestRecoveryBound_Classic_NackCarriesOrigin(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	src := mock.NewSource(gomock.NewController(t))
	h := newRecoveryBoundAcker(ctx, t, src, 0)

	msg := &Message{Ctx: ctx, Record: opencdc.Record{Position: []byte("p1")}}
	h.in <- msg
	got := <-h.out
	err := got.Nack(cerrors.New("record too large"), "test-node")
	is.True(err != nil)
	h.wait()

	var nacked *pipeline.NackedError
	is.True(cerrors.As(err, &nacked))
	is.Equal(nacked.SourceID, "src-1")
	is.Equal(nacked.Position, opencdc.Position("p1"))
	is.Equal(h.tracker.RecordRecovery(err).Cause, pipeline.RecoveryCauseNackNoProgress)
}
