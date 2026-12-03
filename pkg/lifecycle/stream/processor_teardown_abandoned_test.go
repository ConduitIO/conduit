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
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
)

// slowTeardownProcessor's Teardown blocks until release is closed, then
// returns an error (so a late result is observable by a racy caller).
type slowTeardownProcessor struct {
	release  chan struct{}
	returned chan struct{}
	marked   chan struct{}
}

func (p *slowTeardownProcessor) Open(context.Context) error { return nil }
func (p *slowTeardownProcessor) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out
}

func (p *slowTeardownProcessor) Teardown(context.Context) error {
	<-p.release
	defer close(p.returned)
	return context.Canceled
}

func (p *slowTeardownProcessor) MarkTeardownAbandoned() { close(p.marked) }

func newSlowTeardownProcessor() *slowTeardownProcessor {
	return &slowTeardownProcessor{release: make(chan struct{}), returned: make(chan struct{}), marked: make(chan struct{})}
}

// Teardown returns just after the bound. Run has moved on; the abandoned
// goroutine's late result must not race with Run (run with -race). Before the
// closure-free API, both wrote and read the same tdErr variable (#3479 review).
func TestProcessorNode_TeardownReturnsJustAfterBound_NoRace(t *testing.T) {
	is := is.New(t)
	proc := newSlowTeardownProcessor()
	n := &ProcessorNode{Name: "late", Processor: proc, ProcessorTimer: noop.Timer{}, TeardownTimeout: 30 * time.Millisecond}
	in := make(chan *Message)
	n.Sub(in)
	out := n.Pub()
	close(in)
	go func() {
		for range out {
		}
	}()

	go func() {
		time.Sleep(80 * time.Millisecond) // after the bound
		close(proc.release)
	}()
	is.NoErr(n.Run(context.Background()))
	<-proc.returned
	time.Sleep(30 * time.Millisecond) // let the abandoned goroutine finish its write
}

// A timed-out Teardown marks the processor abandoned, so the instance refuses
// restart with a coded error instead of running a second plugin beside it.
func TestProcessorNode_TeardownTimeout_MarksProcessorAbandoned(t *testing.T) {
	is := is.New(t)
	proc := newSlowTeardownProcessor()
	defer close(proc.release)
	n := &ProcessorNode{Name: "stuck", Processor: proc, ProcessorTimer: noop.Timer{}, TeardownTimeout: 30 * time.Millisecond}
	in := make(chan *Message)
	n.Sub(in)
	out := n.Pub()
	close(in)
	go func() {
		for range out {
		}
	}()
	is.NoErr(n.Run(context.Background()))
	select {
	case <-proc.marked:
	default:
		t.Fatal("processor was not marked abandoned after the Teardown timeout")
	}
}

// After a live swap abandons the old processor's Teardown, a further reconfigure
// is refused with a coded error: each one would leak another goroutine, and the
// late Teardown would run beside the replacement.
func TestProcessorNode_Reconfigure_RefusedAfterAbandonedTeardown(t *testing.T) {
	is := is.New(t)
	old := newSlowTeardownProcessor()
	defer close(old.release)
	n := &ProcessorNode{Name: "swap", Processor: old, ProcessorTimer: noop.Timer{}, TeardownTimeout: 50 * time.Millisecond}
	in := make(chan *Message)
	n.Sub(in)
	out := n.Pub()
	go func() {
		for range out {
		}
	}()
	runDone := make(chan struct{})
	go func() {
		_ = n.Run(context.Background())
		close(runDone)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// First swap succeeds: the new processor is live; the old Teardown is abandoned.
	is.NoErr(n.Reconfigure(ctx, &okProcessor{}))

	err := n.Reconfigure(ctx, &okProcessor{})
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), panicguard.CodeProcessorTeardownAbandoned.Reason())

	close(in)
	<-runDone
}
