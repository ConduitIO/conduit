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

//go:build !windows

package standalone

import (
	"context"
	"syscall"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	processorv1 "github.com/conduitio/conduit-processor-sdk/proto/processor/v1"
	"github.com/conduitio/conduit-processor-sdk/schema"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/matryer/is"
)

func hangRecords(payload string, n int) []opencdc.Record {
	recs := make([]opencdc.Record, n)
	for i := range recs {
		recs[i] = opencdc.Record{Payload: opencdc.Change{After: opencdc.RawData(payload)}}
	}
	return recs
}

// processWithin runs Process and fails the test, instead of hanging it, if it
// does not return within guard (the assertion is that it returns at all).
func processWithin(t *testing.T, p *wasmProcessor, ctx context.Context, recs []opencdc.Record, guard time.Duration) []sdk.ProcessedRecord {
	t.Helper()
	ch := make(chan []sdk.ProcessedRecord, 1)
	go func() { ch <- p.Process(ctx, recs) }()
	select {
	case out := <-ch:
		return out
	case <-time.After(guard):
		t.Fatalf("Process still blocked after %v: a hung guest stalls the node (#2998)", guard)
		return nil
	}
}

func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func assertTimeoutRecords(t *testing.T, out []sdk.ProcessedRecord, n int) {
	t.Helper()
	is := is.New(t)
	is.Equal(len(out), n) // one error record per input record, so each is nacked
	for _, r := range out {
		er, ok := r.(sdk.ErrorRecord)
		is.True(ok)
		ce, ok := conduiterr.Get(er.Error)
		is.True(ok)
		is.Equal(ce.Code.Reason(), "processor.timeout")
		is.Equal(ce.ConfigPath, "/settings/sdk.process.timeout")
		is.True(ce.Suggestion != "")
		is.True(panicguard.Unusable(er.Error))
		is.True(cerrors.Is(er.Error, ErrCommandTimeout))
	}
}

// TestWASMProcessor_Process_Timeout_Spin is the regression test for #2998 and
// #3001. The guest loops on the CPU inside Process. On main Process never
// returns (no timeout) and, once the caller gives up, the guest keeps a core
// until Conduit exits. Now Process returns after the timeout with one coded error
// record per input, the guest is terminated (its run goroutine is gone and the
// process stops burning CPU), and the processor refuses later commands.
func TestWASMProcessor_Process_Timeout_Spin(t *testing.T) {
	is := is.New(t)
	underTest := newProductionProcessor(t, HangBinary)
	is.NoErr(underTest.Open(context.Background()))
	underTest.processTimeout = 500 * time.Millisecond

	start := time.Now()
	out := processWithin(t, underTest, context.Background(), hangRecords("spin", 3), time.Minute)
	elapsed := time.Since(start)

	assertTimeoutRecords(t, out, 3)
	is.True(elapsed >= 500*time.Millisecond) // it waited the full timeout
	is.True(elapsed < 30*time.Second)

	// The guest is terminated, not merely abandoned.
	select {
	case <-underTest.moduleStopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the spinning guest is still running after Process timed out")
	}
	// ... which is what frees the core: a guest that keeps spinning burns about
	// one core, so a second of wall clock would cost about a second of CPU.
	before := cpuTime(t)
	time.Sleep(time.Second)
	burned := cpuTime(t) - before
	is.True(burned < 400*time.Millisecond)

	// The processor is unusable now: later calls fail fast and are not coded as
	// a new timeout (they never reach the guest).
	out = processWithin(t, underTest, context.Background(), hangRecords("ok", 1), time.Minute)
	er, ok := out[0].(sdk.ErrorRecord)
	is.True(ok)
	is.True(cerrors.Is(er.Error, ErrCommandTimeout))

	err := teardownWithin(t, underTest, 2*time.Minute)
	is.True(cerrors.Is(err, ErrCommandTimeout)) // the skipped teardown command is reported
}

// A guest blocked in a host call (here a one hour sleep) is not running guest
// code, so close-on-context-done cannot reach it; the nanosleep the host gives
// the guest wakes on the kill instead.
func TestWASMProcessor_Process_Timeout_Block(t *testing.T) {
	is := is.New(t)
	underTest := newProductionProcessor(t, HangBinary)
	is.NoErr(underTest.Open(context.Background()))
	underTest.processTimeout = 500 * time.Millisecond

	out := processWithin(t, underTest, context.Background(), hangRecords("block", 2), time.Minute)

	assertTimeoutRecords(t, out, 2)
	select {
	case <-underTest.moduleStopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the blocked guest is still parked in its sleep after Process timed out")
	}
	_ = teardownWithin(t, underTest, 2*time.Minute)
}

// A guest that answers within the limit is untouched by it, and keeps working.
func TestWASMProcessor_Process_WithinTimeout_Unchanged(t *testing.T) {
	is := is.New(t)
	underTest := newProductionProcessor(t, HangBinary)
	is.NoErr(underTest.Open(context.Background()))
	underTest.processTimeout = time.Minute

	for i := 0; i < 2; i++ {
		out := processWithin(t, underTest, context.Background(), hangRecords("ok", 4), time.Minute)
		is.Equal(len(out), 4)
		for _, r := range out {
			_, ok := r.(sdk.SingleRecord)
			is.True(ok)
		}
	}
	is.NoErr(teardownWithin(t, underTest, 2*time.Minute))
}

// The caller's context ending (the pipeline stopping) is not the guest's fault:
// it keeps its plain error, is not coded as a timeout (so the node does not
// degrade for it), and Teardown still stops the guest, which the live runtime
// could not do before.
func TestWASMProcessor_Process_CallerCancel_IsNotATimeout(t *testing.T) {
	is := is.New(t)
	setStopTimeouts(t, 200*time.Millisecond, time.Minute)
	underTest := newProductionProcessor(t, HangBinary)
	is.NoErr(underTest.Open(context.Background()))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelOnceGuestAccepts(underTest, cancel)

	out := processWithin(t, underTest, ctx, hangRecords("spin", 1), time.Minute)
	er, ok := out[0].(sdk.ErrorRecord)
	is.True(ok)
	is.True(cerrors.Is(er.Error, ErrCommandTimeout))
	is.True(cerrors.Is(er.Error, context.Canceled))
	is.True(!panicguard.Unusable(er.Error))

	err := teardownWithin(t, underTest, 2*time.Minute)
	is.True(cerrors.Is(err, ErrCommandTimeout))
	select {
	case <-underTest.moduleStopped:
	default:
		t.Fatal("Teardown left the spinning guest running on the live runtime")
	}
}

func TestWASMProcessor_Configure_ProcessTimeout(t *testing.T) {
	newChaos := func(t *testing.T) (*wasmProcessor, *[]*processorv1.CommandRequest) {
		t.Helper()
		p, err := newWASMProcessor(context.Background(), TestRuntime, ChaosProcessorModule, CompiledHostModule, schema.NewInMemoryService(), egress.DenyAll(), "test-processor", log.Test(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Teardown(context.Background()) })
		// Record what the guest is sent.
		var seen []*processorv1.CommandRequest
		guest := p.commandRequests
		proxy := make(chan *processorv1.CommandRequest)
		p.commandRequests = proxy
		go func() {
			for {
				select {
				case req := <-proxy:
					seen = append(seen, req)
					select {
					case guest <- req:
					case <-p.closed:
						return
					case <-p.moduleStopped:
						return
					}
				case <-p.closed:
					return
				case <-p.moduleStopped:
					return
				}
			}
		}()
		return p, &seen
	}

	t.Run("default", func(t *testing.T) {
		is := is.New(t)
		p, _ := newChaos(t)
		is.Equal(p.processTimeout, DefaultProcessTimeout)
	})

	t.Run("valid value is applied and not forwarded to the guest", func(t *testing.T) {
		is := is.New(t)
		p, seen := newChaos(t)

		is.NoErr(p.Configure(context.Background(), map[string]string{
			"process.prefix":        "x",
			ConfigKeyProcessTimeout: " 7s ",
		}))

		is.Equal(p.processTimeout, 7*time.Second)
		is.Equal(len(*seen), 1)
		params := (*seen)[0].GetConfigure().GetParameters()
		_, forwarded := params[ConfigKeyProcessTimeout]
		is.True(!forwarded) // host-reserved, like sdk.egress.*
		is.Equal(params["process.prefix"], "x")
	})

	for _, bad := range []string{"", "soon", "0", "0s", "-5s", "10"} {
		t.Run("invalid "+bad, func(t *testing.T) {
			is := is.New(t)
			p, seen := newChaos(t)

			err := p.Configure(context.Background(), map[string]string{
				"process.prefix":        "x",
				ConfigKeyProcessTimeout: bad,
			})

			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code.Reason(), "processor.invalid_process_timeout")
			is.Equal(ce.ConfigPath, "/settings/sdk.process.timeout")
			is.True(ce.Suggestion != "")
			is.Equal(p.processTimeout, DefaultProcessTimeout) // unchanged
			is.Equal(len(*seen), 0)                           // nothing reached the guest
		})
	}
}
