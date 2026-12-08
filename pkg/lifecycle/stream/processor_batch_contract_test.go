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

// The classic engine hands a processor one record at a time, so a batch of one.
// A processor that broke its result contract (processor.batch_contract_violation,
// raised by RunnableProcessor) is unusable on this engine exactly as on arch-v2:
// the record is nacked with the code (never acked, never forwarded) and the node
// stops instead of handing the next record to it.
func TestProcessorNode_BatchContractViolation_NacksRecordAndStops(t *testing.T) {
	is := is.New(t)
	p := mock.NewProcessor(gomock.NewController(t))
	p.EXPECT().Open(gomock.Any()).Return(nil)
	p.EXPECT().Process(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, []opencdc.Record) []sdk.ProcessedRecord {
		return []sdk.ProcessedRecord{sdk.ErrorRecord{Error: conduiterr.New(panicguard.CodeProcessorBatchContract, "wrong length")}}
	}).Times(1)
	p.EXPECT().Teardown(gomock.Any()).Return(nil)

	n := &ProcessorNode{Name: "buggy", Processor: p, ProcessorTimer: noop.Timer{}}
	in := make(chan *Message, 2)
	n.Sub(in)
	out := n.Pub()
	var nacks []error
	handler := func(_ *Message, nm NackMetadata) error {
		nacks = append(nacks, nm.Reason)
		return nil
	}
	msg := &Message{Ctx: context.Background(), Record: opencdc.Record{Position: []byte("pos-1")}}
	msg.RegisterNackHandler(handler)
	second := &Message{Ctx: context.Background(), Record: opencdc.Record{Position: []byte("pos-2")}}
	second.RegisterNackHandler(handler)
	in <- msg
	in <- second
	close(in)

	err := n.Run(context.Background())

	is.True(cerrors.IsFatalError(err))
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), panicguard.CodeProcessorBatchContract.Reason())
	is.Equal(MessageStatusNacked, msg.Status())
	is.Equal(len(nacks), 1)
	for range out {
		t.Fatal("a record whose processor broke its contract must not be forwarded downstream")
	}
}
