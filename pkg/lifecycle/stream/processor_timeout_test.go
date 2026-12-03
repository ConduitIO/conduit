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

func timeoutNode(t *testing.T, nackHandlerErr error) (*ProcessorNode, *Message, *[]error, <-chan *Message) {
	t.Helper()
	p := mock.NewProcessor(gomock.NewController(t))
	p.EXPECT().Open(gomock.Any()).Return(nil)
	p.EXPECT().Process(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, []opencdc.Record) []sdk.ProcessedRecord {
		// What a standalone processor returns when its guest hit the process
		// timeout: an error record carrying the timeout code, not a panic.
		return []sdk.ProcessedRecord{sdk.ErrorRecord{Error: conduiterr.New(panicguard.CodeProcessorTimeout, "guest hung")}}
	}).Times(1) // a second call would mean the node kept using the processor
	p.EXPECT().Teardown(gomock.Any()).Return(nil)

	n := &ProcessorNode{Name: "hung", Processor: p, ProcessorTimer: noop.Timer{}}
	in := make(chan *Message, 2)
	n.Sub(in)
	out := n.Pub()

	var nacks []error
	handler := func(_ *Message, nm NackMetadata) error {
		nacks = append(nacks, nm.Reason)
		return nackHandlerErr
	}
	msg := &Message{Ctx: context.Background(), Record: opencdc.Record{Position: []byte("pos-1")}}
	msg.RegisterNackHandler(handler)
	second := &Message{Ctx: context.Background(), Record: opencdc.Record{Position: []byte("pos-2")}}
	second.RegisterNackHandler(handler)
	in <- msg
	in <- second
	close(in)
	return n, msg, &nacks, out
}

// A guest that timed out is unusable, like a processor that panicked: the record
// is nacked with the timeout code (DLQ policy decides; never acked, never
// forwarded) and the node stops instead of handing the next record to it
// (#2998).
func TestProcessorNode_Timeout_NacksRecordAndStops(t *testing.T) {
	is := is.New(t)
	n, msg, nacks, out := timeoutNode(t, nil)

	err := n.Run(context.Background())

	is.True(cerrors.IsFatalError(err)) // degrade, not recover in a loop
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), panicguard.CodeProcessorTimeout.Reason())
	is.Equal(MessageStatusNacked, msg.Status())
	is.Equal(len(*nacks), 1) // the second record was never given to the processor
	for range out {
		t.Fatal("a record whose processor timed out must not be forwarded downstream")
	}
}

func TestProcessorNode_Timeout_NackFailureIsFatal(t *testing.T) {
	is := is.New(t)
	nackErr := cerrors.New("dlq threshold exceeded")
	n, msg, _, _ := timeoutNode(t, nackErr)

	err := n.Run(context.Background())

	is.True(cerrors.IsFatalError(err))
	is.True(cerrors.Is(err, nackErr))
	is.Equal(MessageStatusNacked, msg.Status())
}
