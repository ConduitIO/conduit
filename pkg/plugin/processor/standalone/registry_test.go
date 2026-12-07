// Copyright © 2023 Meroxa, Inc.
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

package standalone

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/csync"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit-processor-sdk/schema"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/google/go-cmp/cmp"
	"github.com/google/uuid"
	"github.com/matryer/is"
)

func TestRegistry_MalformedProcessor(t *testing.T) {
	is := is.New(t)

	underTest, err := NewRegistry(log.Test(t), testPluginMalformedDir, schema.NewInMemoryService())
	is.NoErr(err)
	list := underTest.List()
	is.Equal(0, len(list))
}

func TestRegistry_SpecifyError(t *testing.T) {
	is := is.New(t)

	underTest, err := NewRegistry(log.Test(t), testPluginSpecifyErrorDir, schema.NewInMemoryService())
	is.NoErr(err)
	list := underTest.List()
	is.Equal(0, len(list))
}

func TestRegistry_ChaosProcessor(t *testing.T) {
	ctx := context.Background()
	is := is.New(t)

	// reuse this registry for multiple tests, because it's expensive to create
	underTest, err := NewRegistry(log.Nop(), testPluginChaosDir, schema.NewInMemoryService())
	is.NoErr(err)

	const standaloneProcessorName = plugin.FullName("standalone:chaos-processor@v1.3.5")

	t.Run("List", func(t *testing.T) {
		is := is.New(t)

		list := underTest.List()
		is.Equal(1, len(list))

		got, ok := list[standaloneProcessorName]
		is.True(ok)

		want := ChaosProcessorSpecifications()
		is.Equal("", cmp.Diff(got, want))
	})

	t.Run("NewProcessor", func(t *testing.T) {
		is := is.New(t)

		p, err := underTest.NewProcessor(ctx, standaloneProcessorName, "test-processor", egress.DenyAll())
		is.NoErr(err)

		got, err := p.Specification()
		is.NoErr(err)

		want := ChaosProcessorSpecifications()
		is.Equal("", cmp.Diff(got, want))

		is.NoErr(p.Teardown(ctx))
	})

	t.Run("ConcurrentProcessors", func(t *testing.T) {
		const (
			// Spawn enough processors to exercise the shared registry's
			// concurrency safety, but not so many that the WASM runtime
			// instantiation cost (about a second per processor, cold) blows
			// the 2-minute WaitTimeout on loaded CI runners (#3159). A race is
			// caught by -race regardless of the count; 10 is plenty.
			processorCount = 10
			recordCount    = 25
		)

		var wg csync.WaitGroup
		for i := 0; i < processorCount; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				p, err := underTest.NewProcessor(ctx, "standalone:chaos-processor@v1.3.5", fmt.Sprintf("test-processor-%d", i), egress.DenyAll())
				is.NoErr(err)

				err = p.Configure(ctx, map[string]string{"process.prefix": fmt.Sprintf("%d", i)})
				is.NoErr(err)

				rec := opencdc.Record{
					Payload: opencdc.Change{
						After: opencdc.RawData(uuid.NewString()),
					},
				}
				want := rec.Clone()
				want.Payload.After = opencdc.RawData(fmt.Sprintf("%d", i) + string(want.Payload.After.Bytes()))

				for i := 0; i < recordCount; i++ {
					got := p.Process(ctx, []opencdc.Record{rec})
					is.Equal(len(got), 1)
					is.Equal(opencdc.Record(got[0].(sdk.SingleRecord)), want)
				}

				is.NoErr(p.Teardown(ctx))
			}(i + 1)
		}
		err = wg.WaitTimeout(ctx, 2*time.Minute)
		is.NoErr(err)
	})

	t.Run("RegisterDuplicate", func(t *testing.T) {
		fn, err := underTest.Register(ctx, testPluginChaosDir+"processor.wasm")
		is.True(cerrors.Is(err, plugin.ErrPluginAlreadyRegistered))
		is.Equal("standalone:chaos-processor@v1.3.5", string(fn))
	})
}

// TestRegistry_LiveRuntime_TerminatesSpinningGuest pins the runtime the live
// Registry builds: close-on-context-done must be on, or a guest in a CPU loop
// cannot be stopped and blocks Go's stop-the-world for every pipeline (#3001).
// It goes through NewRegistry on purpose; the other timeout tests build their own
// runtime and would stay green if the Registry's were switched off.
func TestRegistry_LiveRuntime_TerminatesSpinningGuest(t *testing.T) {
	ctx := context.Background()
	is := is.New(t)

	reg, err := NewRegistry(log.Nop(), testPluginHangDir, schema.NewInMemoryService())
	is.NoErr(err)

	p, err := reg.NewProcessor(ctx, plugin.FullName("standalone:hang-processor@v1.0.0"), "test-processor", egress.DenyAll())
	is.NoErr(err)
	wp := p.(*wasmProcessor)
	is.NoErr(wp.Open(ctx))
	wp.processTimeout = 300 * time.Millisecond

	done := make(chan struct{})
	go func() { defer close(done); _ = wp.Process(ctx, hangRecords("spin", 1)) }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("Process did not return after its timeout")
	}
	select {
	case <-wp.moduleStopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the spinning guest is still running: the live runtime has no close-on-context-done")
	}
}
