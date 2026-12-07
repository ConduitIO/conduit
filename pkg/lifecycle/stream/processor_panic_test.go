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
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle/stream/mock"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

func isProcessorPanic(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == panicguard.CodeProcessorPanic.Reason()
}

// panicNode returns a node whose processor panics in the given phase, plus a
// drained output channel and a message with a recording nack handler.
func panicNode(t *testing.T, phase string, nackHandlerErr error) (*ProcessorNode, *mock.Processor, *Message, *[]error, <-chan *Message) {
	t.Helper()
	ctx := context.Background()
	p := mock.NewProcessor(gomock.NewController(t))
	p.EXPECT().Open(gomock.Any()).DoAndReturn(func(context.Context) error {
		if phase == panicguard.PhaseOpen {
			panic("open boom")
		}
		return nil
	})
	p.EXPECT().Process(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, []opencdc.Record) []sdk.ProcessedRecord {
		panic("process boom")
	}).AnyTimes()
	p.EXPECT().Teardown(gomock.Any()).DoAndReturn(func(context.Context) error {
		if phase == panicguard.PhaseTeardown {
			panic("teardown boom")
		}
		return nil
	})

	n := &ProcessorNode{Name: "panicky", Processor: p, ProcessorTimer: noop.Timer{}}
	in := make(chan *Message, 1)
	n.Sub(in)
	out := n.Pub()

	var nacks []error
	msg := &Message{Ctx: ctx, Record: opencdc.Record{Position: []byte("pos-1")}}
	msg.RegisterNackHandler(func(_ *Message, nm NackMetadata) error {
		nacks = append(nacks, nm.Reason)
		return nackHandlerErr
	})
	if phase != panicguard.PhaseTeardown {
		in <- msg // the teardown case has no records, so only Teardown can panic
	}
	close(in)
	return n, p, msg, &nacks, out
}

// Without the recovery a panic in Process escapes Run and ends the process
// (#3474). With it, the record is nacked with the coded error (never acked,
// never forwarded to the destination) and the node stops, because the
// processor's state is unknown.
func TestProcessorNode_PanicInProcess_NacksRecordAndStops(t *testing.T) {
	is := is.New(t)
	n, _, msg, nacks, out := panicNode(t, panicguard.PhaseProcess, nil)

	err := n.Run(context.Background())

	is.True(isProcessorPanic(err))
	is.True(cerrors.IsFatalError(err)) // degrade, not recover in a loop
	is.Equal(MessageStatusNacked, msg.Status())
	is.Equal(len(*nacks), 1)
	is.True(isProcessorPanic((*nacks)[0]))
	for range out {
		t.Fatal("a record whose processor panicked must not be forwarded downstream")
	}
}

// With the default DLQ the nack handler fails; the record is still not acked.
func TestProcessorNode_PanicInProcess_NackFailureIsFatal(t *testing.T) {
	is := is.New(t)
	nackErr := cerrors.New("dlq threshold exceeded")
	n, _, msg, _, out := panicNode(t, panicguard.PhaseProcess, nackErr)

	err := n.Run(context.Background())

	is.True(cerrors.IsFatalError(err))
	is.True(cerrors.Is(err, nackErr))
	is.Equal(MessageStatusNacked, msg.Status())
	for range out {
		t.Fatal("a record whose processor panicked must not be forwarded downstream")
	}
}

func TestProcessorNode_PanicInOpen_ReturnsCodedError(t *testing.T) {
	is := is.New(t)
	n, _, msg, _, _ := panicNode(t, panicguard.PhaseOpen, nil)

	err := n.Run(context.Background())

	is.True(isProcessorPanic(err))
	is.Equal(MessageStatusOpen, msg.Status()) // never read, so it replays
}

func TestProcessorNode_PanicInTeardown_DoesNotEscape(t *testing.T) {
	is := is.New(t)
	n, _, _, _, out := panicNode(t, panicguard.PhaseTeardown, nil)

	// Run does not surface teardown errors today (its deferred teardown assigns to
	// a local, not a named result); the point is that the panic does not escape
	// and end the process. The error is logged at error level by panicguard.
	is.NoErr(n.Run(context.Background()))
	for range out {
	}
}
