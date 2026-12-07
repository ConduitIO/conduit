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
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// lockPanicProcessor panics in Process while holding mu, which its own
// Teardown needs: after the recovery (#3478) Teardown can never return (#3479).
type lockPanicProcessor struct{ mu sync.Mutex }

func (p *lockPanicProcessor) Open(context.Context) error { return nil }

func (p *lockPanicProcessor) Process(context.Context, []opencdc.Record) []sdk.ProcessedRecord {
	p.mu.Lock() // never released
	panic("boom while holding the lock")
}

func (p *lockPanicProcessor) Teardown(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return nil
}

// lockedBuffer is a bytes.Buffer safe for a logger written from another goroutine.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A processor that panicked holding a lock its Teardown takes must not hang the
// node: Run returns within the teardown bound, the record that panicked is
// nacked (never acked), and the coded error naming the processor is logged.
// Fails on main (#3479): Run never returns.
func TestProcessorNode_TeardownHungAfterPanic_RunReturnsWithCodedError(t *testing.T) {
	is := is.New(t)
	var logs lockedBuffer
	n := &ProcessorNode{
		Name:            "locky",
		Processor:       &lockPanicProcessor{},
		ProcessorTimer:  noop.Timer{},
		TeardownTimeout: 100 * time.Millisecond,
		logger:          log.New(zerolog.New(&logs)),
	}
	in := make(chan *Message, 1)
	n.Sub(in)
	out := n.Pub()
	msg := &Message{Ctx: context.Background(), Record: opencdc.Record{Position: []byte("pos-1")}}
	msg.RegisterNackHandler(func(*Message, NackMetadata) error { return nil })
	in <- msg
	close(in)
	go func() {
		for range out {
		}
	}()

	done := make(chan struct{})
	go func() {
		_ = n.Run(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ProcessorNode.Run hung on a processor Teardown that cannot return")
	}

	is.Equal(MessageStatusNacked, msg.Status())
	is.True(bytes.Contains([]byte(logs.String()), []byte(panicguard.CodeProcessorTeardownTimeout.Reason())))
	is.True(bytes.Contains([]byte(logs.String()), []byte(`"processor_id":"locky"`)))
}

// A Teardown that returns promptly is unaffected by the bound.
func TestProcessorNode_TeardownReturnsPromptly_NoTimeoutLogged(t *testing.T) {
	is := is.New(t)
	var logs lockedBuffer
	n := &ProcessorNode{
		Name:            "fine",
		Processor:       &okProcessor{},
		ProcessorTimer:  noop.Timer{},
		TeardownTimeout: time.Second,
		logger:          log.New(zerolog.New(&logs)),
	}
	in := make(chan *Message)
	n.Sub(in)
	out := n.Pub()
	close(in)
	go func() {
		for range out {
		}
	}()
	is.NoErr(n.Run(context.Background()))
	is.True(!bytes.Contains([]byte(logs.String()), []byte(panicguard.CodeProcessorTeardownTimeout.Reason())))
}

type okProcessor struct{}

func (okProcessor) Open(context.Context) error { return nil }
func (okProcessor) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out
}
func (okProcessor) Teardown(context.Context) error { return nil }
