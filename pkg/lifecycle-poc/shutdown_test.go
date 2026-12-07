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

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	pmock "github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// startWedgedPipeline starts a pipeline whose destination takes the records and
// never acknowledges them (until release is closed), the shape of a non-SDK
// destination that buffers until a flush trigger the engine cannot send. It
// returns once the destination holds the records. The destination is the
// synchronous task: no sdk.batch settings.
func startWedgedPipeline(t *testing.T, ctx context.Context, release <-chan struct{}) (*Service, *pipeline.Instance) {
	t.Helper()
	is := is.New(t)
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	persister := connector.NewPersister(logger, db, time.Second, 3)

	ps := pipeline.NewService(logger, db)
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "test pipeline"}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)

	wantRecords := generateRecords(1)

	ctrl := gomock.NewController(t)
	sourcePlugin := pmock.NewConfigurableSourcePlugin(ctrl,
		pmock.SourcePluginWithConfigure(),
		pmock.SourcePluginWithOpen(),
		pmock.SourcePluginWithRun(),
		pmock.SourcePluginWithRecords(wantRecords, nil),
		pmock.SourcePluginWithAcks(0, false), // invariant 1: nothing may be acked
		pmock.SourcePluginWithTeardown(),
	)
	source := dummySource(persister)
	sourceDispenser := pmock.NewDispenser(ctrl)
	sourceDispenser.EXPECT().DispenseSource().Return(sourcePlugin, nil).Times(1)

	received := make(chan struct{})
	destPlugin := pmock.NewConfigurableDestinationPlugin(ctrl,
		pmock.DestinationPluginWithConfigure(),
		pmock.DestinationPluginWithOpen(),
		pmock.DestinationPluginWithRun(),
		pmock.DestinationPluginWithControlledError(wantRecords, received, release, cerrors.New("released")),
		pmock.DestinationPluginWithTeardown(),
	)
	destination := dummyDestination(persister)
	destDispenser := pmock.NewDispenser(ctrl)
	destDispenser.EXPECT().DispenseDestination().Return(destPlugin, nil).Times(1)

	dlq, dlqDispenser := asserterDestination(ctrl, persister, nil, false)
	pl.DLQ.Plugin = dlq.Plugin

	pl, err = ps.AddConnector(ctx, pl.ID, source.ID)
	is.NoErr(err)
	pl, err = ps.AddConnector(ctx, pl.ID, destination.ID)
	is.NoErr(err)

	cfg := testErrRecoveryCfg()
	cfg.MaxRetries = 0

	ls := NewService(
		logger,
		cfg,
		testConnectorService{
			source.ID:      source,
			destination.ID: destination,
			testDLQID:      dlq,
		},
		testProcessorService{},
		testConnectorPluginService{
			source.Plugin:      sourceDispenser,
			destination.Plugin: destDispenser,
			dlq.Plugin:         dlqDispenser,
		},
		ps,
		false,
	)

	is.NoErr(ls.Start(ctx, pl.ID))
	select {
	case <-received:
	case <-time.After(10 * time.Second):
		t.Fatal("destination never received the records")
	}
	return ls, pl
}

// TestService_Shutdown_WedgedDestination_IsBoundedAndForced is the regression
// test for the SIGTERM hang in #2990. The destination holds the batch and never
// acks it, so the worker's processing lock is held across the write and
// Worker.Stop, which waits for that lock, never returns. The runtime used to
// call StopAll(ctx, false) with a context that has no deadline and start its
// forced-stop escalation only after it returned; with the stop parked, the
// escalation never started and the process had to be SIGKILLed.
//
// Shutdown must return within its budget, the run must have ended, and nothing
// may have been acked upstream (invariant 1; the source mock expects no acks).
func TestService_Shutdown_WedgedDestination_IsBoundedAndForced(t *testing.T) {
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	release := make(chan struct{})
	defer close(release)

	ls, pl := startWedgedPipeline(t, ctx, release)

	const budget = 1200 * time.Millisecond
	var steps atomic.Int32
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- ls.Shutdown(ctx, budget, func(time.Duration) { steps.Add(1) })
	}()

	select {
	case err := <-done:
		elapsed := time.Since(start)
		t.Logf("Shutdown returned after %v: %v", elapsed, err)
		// The pipelines stopped (forced), not "did not stop in time".
		is.True(!cerrors.Is(err, context.DeadlineExceeded))
		// The forced stop is reported, coded, so the process can exit non-zero
		// (#3492): a supervisor must be able to tell it from a clean drain.
		ce, ok := conduiterr.Get(err)
		is.True(ok) // Shutdown returned no coded error after a forced stop
		is.Equal(ce.Code, CodeShutdownForced)
		is.True(elapsed < budget+2*time.Second)
	case <-time.After(budget + 5*time.Second):
		t.Fatal("Shutdown did not return: a graceful stop parked on a wedged destination blocked the forced stop (#2990)")
	}

	is.True(steps.Load() >= 1) // the progress callback ran
	is.True(pl.GetStatus() != pipeline.StatusRunning)
}

// TestService_StopAll_Graceful_WedgedDestination_DoesNotReturn pins the
// premise of the fix, measured rather than assumed: with an acking-never
// destination a graceful StopAll does not return on its own. It is what the
// runtime called, synchronously, before Shutdown existed.
func TestService_StopAll_Graceful_WedgedDestination_DoesNotReturn(t *testing.T) {
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	release := make(chan struct{})
	defer close(release)

	ls, pl := startWedgedPipeline(t, ctx, release)

	returned := make(chan struct{})
	go func() {
		_ = ls.StopAll(ctx, false)
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("graceful StopAll returned while the destination withheld its acks")
	case <-time.After(1500 * time.Millisecond):
	}
	// A forced stop releases it.
	is.NoErr(ls.StopAll(ctx, true))
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("graceful StopAll stayed parked after a forced stop")
	}
	// StopAll returning does not mean the run is over: the run's cleanup
	// goroutine closes the workers and tears the connectors down afterwards.
	// The gomock controller verifies at t.Cleanup that Teardown was called,
	// so without this join the test raced that goroutine (#3514, ~8% of
	// runs failed with "missing call(s) to DestinationPlugin.Teardown").
	// WaitPipeline returns only once every goroutine of the run has returned.
	_ = ls.WaitPipeline(pl.ID)
}

func newEmptyService(t *testing.T) *Service {
	t.Helper()
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	return NewService(logger, testErrRecoveryCfg(), testConnectorService{}, testProcessorService{},
		testConnectorPluginService{}, pipeline.NewService(logger, db), false)
}

// TestService_Shutdown_JoinsGracefulStop: Shutdown must not return while the
// graceful StopAll it started is still running (#3492). The hook holds that
// goroutine open for 300 ms after StopAll returns; with no pipelines Wait
// returns at once, so only a join can make Shutdown late.
func TestService_Shutdown_JoinsGracefulStop(t *testing.T) {
	is := is.New(t)
	ls := newEmptyService(t)
	var returned atomic.Bool
	ls.testGracefulStopReturned = func() {
		time.Sleep(300 * time.Millisecond)
		returned.Store(true)
	}

	is.NoErr(ls.Shutdown(context.Background(), 5*time.Second, nil))
	is.True(returned.Load()) // the graceful stop goroutine outlived Shutdown
}

// TestService_Shutdown_JoinIsBoundedByBudget: a graceful stop goroutine that
// never returns must not hold Shutdown past its budget; the join shares the
// shutdown budget, it does not extend it.
func TestService_Shutdown_JoinIsBoundedByBudget(t *testing.T) {
	is := is.New(t)
	ls := newEmptyService(t)
	release := make(chan struct{})
	defer close(release)
	ls.testGracefulStopReturned = func() { <-release }

	const budget = 600 * time.Millisecond
	start := time.Now()
	err := ls.Shutdown(context.Background(), budget, nil)
	elapsed := time.Since(start)
	t.Logf("Shutdown returned after %v: %v", elapsed, err)
	is.True(err != nil)                            // the unjoined goroutine is reported, not hidden
	is.True(elapsed >= budget-50*time.Millisecond) // it waited out the budget
	is.True(elapsed < budget+time.Second)          // and no longer
}

// TestService_Shutdown_HealthyDrain_IsNotForced: a pipeline that drains inside
// the budget is a clean exit, no forced stop and no error (exit code 0).
func TestService_Shutdown_HealthyDrain_IsNotForced(t *testing.T) {
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	persister := connector.NewPersister(logger, db, time.Second, 3)
	defer stopAndWaitPersister(t, killAll, persister)

	ps := pipeline.NewService(logger, db)
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "test pipeline"}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)

	ctrl := gomock.NewController(t)
	wantRecords := generateRecords(10)
	source, sourceDispenser := generatorSource(ctrl, persister, wantRecords, nil, false)
	destination, destDispenser := asserterDestination(ctrl, persister, wantRecords, false)
	dlq, dlqDispenser := asserterDestination(ctrl, persister, nil, false)
	pl.DLQ.Plugin = dlq.Plugin
	pl, err = ps.AddConnector(ctx, pl.ID, source.ID)
	is.NoErr(err)
	_, err = ps.AddConnector(ctx, pl.ID, destination.ID)
	is.NoErr(err)

	ls := NewService(logger, testErrRecoveryCfg(),
		testConnectorService{source.ID: source, destination.ID: destination, testDLQID: dlq},
		testProcessorService{},
		testConnectorPluginService{source.Plugin: sourceDispenser, destination.Plugin: destDispenser, dlq.Plugin: dlqDispenser},
		ps, false,
	)
	is.NoErr(ls.Start(ctx, pl.ID))
	waitForRecordsAcked(t, source, wantRecords)

	is.NoErr(ls.Shutdown(ctx, 10*time.Second, nil))
	is.Equal(pipeline.StatusSystemStopped, pl.GetStatus())
}
