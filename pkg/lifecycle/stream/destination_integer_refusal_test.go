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

package stream

import (
	"context"
	"sync"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle/stream/mock"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// refusalFromWrite is what connector.Destination.Write returns for a record a
// protocol v2 peer would round: the coded error, wrapped fatal (#3668).
func refusalFromWrite() (coded *conduiterr.ConduitError, fromWrite error) {
	coded = conduiterr.New(plugin.CodeIntegerNotRepresentable, "field \"key.id\" (int64) is outside the safe integer range")
	coded.ConfigPath = "key.id"
	return coded, cerrors.FatalError(coded)
}

// runRefusalNode runs a DestinationNode over two records whose Write results
// are given, with nackHandler on every message, and returns Run's result and
// the positions Write saw. The mock destination is open, stops and tears down.
func runRefusalNode(t *testing.T, writeErrs []error, nackHandler NackHandler) (wrote []string, forwarded int, runErr error) {
	t.Helper()
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	dest := mock.NewDestination(ctrl)
	dest.EXPECT().Errors().Return(make(chan error)).AnyTimes()
	dest.EXPECT().Open(gomock.Any()).Return(nil)
	dest.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(nil)
	dest.EXPECT().Teardown(gomock.Any()).Return(nil)
	var mu sync.Mutex
	i := 0
	dest.EXPECT().Write(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, recs []opencdc.Record) error {
		mu.Lock()
		defer mu.Unlock()
		wrote = append(wrote, string(recs[0].Position))
		err := writeErrs[i]
		i++
		return err
	}).AnyTimes()

	node := &DestinationNode{Name: "destination", Destination: dest, ConnectorTimer: noop.Timer{}}
	in := make(chan *Message, len(writeErrs))
	node.Sub(in)
	out := node.Pub()
	for n := range writeErrs {
		msg := &Message{Ctx: ctx, Record: opencdc.Record{Position: opencdc.Position{byte('1' + n)}}}
		msg.RegisterNackHandler(nackHandler)
		in <- msg
	}
	close(in)
	go func() {
		for m := range out {
			forwarded++
			_ = m.Ack() // downstream done, so the node's open-message wait ends
		}
	}()
	runErr = node.Run(ctx)
	return wrote, forwarded, runErr
}

// DLQ that accepts: the refused record is nacked with the coded reason (no
// fatal prefix), the DLQ takes it, and the next record is still written, in
// order. Before #3668 the node nacked and then returned the fatal error, so
// the second record was never written and the pipeline degraded.
func TestDestinationNode_IntegerRefusal_DLQAccepts(t *testing.T) {
	is := is.New(t)
	coded, fromWrite := refusalFromWrite()
	var reasons []error
	wrote, _, runErr := runRefusalNode(t, []error{fromWrite, nil}, func(_ *Message, nm NackMetadata) error {
		reasons = append(reasons, nm.Reason)
		return nil // the DLQ wrote the record
	})
	is.NoErr(runErr)
	is.Equal(wrote, []string{"1", "2"}) // the next record is written, in order
	is.Equal(len(reasons), 1)
	is.True(!cerrors.IsFatalError(reasons[0])) // DLQ metadata carries the message only
	is.Equal(reasons[0].Error(), coded.Error())
	ce, ok := conduiterr.Get(reasons[0])
	is.True(ok)
	is.Equal(ce.Code, plugin.CodeIntegerNotRepresentable)
	is.Equal(ce.ConfigPath, "key.id")
}

func newRefusalDLQ(t *testing.T, ctrl *gomock.Controller, window, threshold int, writes int) (*DLQHandlerNode, func()) {
	t.Helper()
	ctx := context.Background()
	h := mock.NewDLQHandler(ctrl)
	h.EXPECT().Open(gomock.Any()).Return(nil)
	h.EXPECT().Close(gomock.Any()).Return(nil)
	h.EXPECT().Write(gomock.Any(), gomock.Any()).Return(nil).Times(writes)
	n := &DLQHandlerNode{Name: "dlq-test", Handler: h, WindowSize: window, WindowNackThreshold: threshold, Timer: noop.Timer{}, Histogram: metrics.NewRecordBytesHistogram(noop.Histogram{})}
	n.Add(1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = n.Run(ctx) }()
	return n, func() { n.Done(); wg.Wait() }
}

// No DLQ (the default, threshold 0): the refusal is fatal, the pipeline stops
// at the refused record, which is not acked and replays. Nothing is written to
// the DLQ and the next record is not written.
func TestDestinationNode_IntegerRefusal_NoDLQ_HaltsAndReplays(t *testing.T) {
	is := is.New(t)
	_, fromWrite := refusalFromWrite()
	dlq, done := newRefusalDLQ(t, gomock.NewController(t), 1, 0, 0)
	defer done()
	var reason error
	wrote, _, runErr := runRefusalNode(t, []error{fromWrite, nil}, func(m *Message, nm NackMetadata) error {
		reason = nm.Reason
		return dlq.Nack(m, nm)
	})
	is.True(reason != nil && !cerrors.IsFatalError(reason)) // the DLQ sees the coded reason, unwrapped
	is.True(runErr != nil)
	is.True(cerrors.IsFatalError(runErr))
	ce, ok := conduiterr.Get(runErr)
	is.True(ok)
	is.Equal(ce.Code, plugin.CodeIntegerNotRepresentable)
	is.Equal(wrote, []string{"1"}) // the record after it is not written
}

// A DLQ whose threshold is exceeded: the first refusal goes to the DLQ, the
// second exceeds it and stops the pipeline with the record unacked.
func TestDestinationNode_IntegerRefusal_DLQThresholdExceeded(t *testing.T) {
	is := is.New(t)
	_, fromWrite := refusalFromWrite()
	dlq, done := newRefusalDLQ(t, gomock.NewController(t), 10, 1, 1) // exactly one DLQ write
	defer done()
	wrote, _, runErr := runRefusalNode(t, []error{fromWrite, fromWrite, nil}, func(m *Message, nm NackMetadata) error {
		return dlq.Nack(m, nm)
	})
	is.True(runErr != nil)
	is.True(cerrors.IsFatalError(runErr))
	is.Equal(wrote, []string{"1", "2"}) // the third record is not written
}
