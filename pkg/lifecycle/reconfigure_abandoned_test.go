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

package lifecycle

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle/stream"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
)

type stubProc struct{ stuckTeardown chan struct{} }

func (p *stubProc) Open(context.Context) error { return nil }
func (p *stubProc) Process(context.Context, []opencdc.Record) []sdk.ProcessedRecord {
	return nil
}

func (p *stubProc) Teardown(context.Context) error {
	if p.stuckTeardown != nil {
		<-p.stuckTeardown
	}
	return nil
}

// countingProcessorService counts the runnables built for a reconfigure.
type countingProcessorService struct {
	testProcessorService
	built atomic.Int32
}

func (s *countingProcessorService) MakeRunnableProcessorForReconfigure(context.Context, *processor.Instance) (*processor.RunnableProcessor, error) {
	s.built.Add(1)
	return nil, nil
}

// Once a swap abandoned a Teardown, ReconfigureProcessor refuses with the coded
// error BEFORE building a runnable, so nothing is built that would never be
// opened or torn down (#3479).
func TestReconfigureProcessor_RefusedAfterAbandonedTeardown_BuildsNothing(t *testing.T) {
	is := is.New(t)
	stuck := &stubProc{stuckTeardown: make(chan struct{})}
	defer close(stuck.stuckTeardown)
	n := &stream.ProcessorNode{Name: "proc1", Processor: stuck, ProcessorTimer: noop.Timer{}, TeardownTimeout: 50 * time.Millisecond}
	in := make(chan *stream.Message)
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
	// The swap succeeds; the old processor's Teardown is abandoned.
	is.NoErr(n.Reconfigure(ctx, &stubProc{}))
	is.True(n.TeardownAbandoned())

	procs := &countingProcessorService{testProcessorService: testProcessorService{"proc1": &processor.Instance{ID: "proc1"}}}
	s := newReconfigureTestService()
	s.processors = procs
	s.runningPipelines.Set("pl1", &runnablePipeline{pipeline: &pipeline.Instance{ID: "pl1"}, n: []stream.Node{n}})

	err := s.ReconfigureProcessor(ctx, "pl1", "proc1")
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), panicguard.CodeProcessorTeardownAbandoned.Reason())
	is.Equal(procs.built.Load(), int32(0))

	close(in)
	<-runDone
}
