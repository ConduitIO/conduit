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

// TestServiceLifecycle_StopAndWait_PipelinedWedgedWrite pins how Stop behaves
// for a single destination since the write-ahead (#2990): the destination's
// write no longer holds the worker's processing lock, so Stop does not park on
// it. StopAndWait with a tight deadline still returns CodeStopAndWaitTimeout
// promptly, the pipeline is left running, and the stop request that was armed
// stands. The synchronous path, which fan-out keeps, is covered by
// TestServiceLifecycle_StopAndWait_Timeout.
func TestServiceLifecycle_StopAndWait_PipelinedWedgedWrite(t *testing.T) {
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

	wantRecords := generateRecords(1)

	ctrl := gomock.NewController(t)
	sourcePlugin := pmock.NewConfigurableSourcePlugin(ctrl,
		pmock.SourcePluginWithConfigure(),
		pmock.SourcePluginWithOpen(),
		pmock.SourcePluginWithRun(),
		pmock.SourcePluginWithRecords(wantRecords, nil),
		pmock.SourcePluginWithAcks(0, false), // never acked - the wedge means the batch never completes
		pmock.SourcePluginWithTeardown(),
	)
	source := dummySource(persister)
	sourceDispenser := pmock.NewDispenser(ctrl)
	sourceDispenser.EXPECT().DispenseSource().Return(sourcePlugin, nil).Times(1)

	received := make(chan struct{})
	release := make(chan struct{})
	wedgeErr := cerrors.New("simulated wedged destination write")
	destPlugin := pmock.NewConfigurableDestinationPlugin(ctrl,
		pmock.DestinationPluginWithConfigure(),
		pmock.DestinationPluginWithOpen(),
		pmock.DestinationPluginWithRun(),
		pmock.DestinationPluginWithControlledError(wantRecords, received, release, wedgeErr),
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

	// MaxRetries=0: once the wedge is released below and the batch's now-real
	// transient error surfaces, recovery must exhaust on the very first
	// attempt (fatal, degrade) rather than redispensing the source/destination
	// a second time — keeping the Times(1) expectations above valid.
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

	err = ls.Start(ctx, pl.ID)
	is.NoErr(err)

	<-received // the record is in flight at the destination, processingLock held indefinitely

	stopCtx, stopCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stopCancel()

	start := time.Now()
	err = ls.StopAndWait(stopCtx, pl.ID)
	elapsed := time.Since(start)

	is.True(err != nil)
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), CodeStopAndWaitTimeout.Reason())
	is.True(ce.Suggestion != "")
	// Bounded: returned promptly, not after actually waiting out the wedge.
	is.True(elapsed < 5*time.Second)

	// A single destination's write is on the flusher, not under the worker's
	// processing lock, so Stop got the lock and armed the stop: nothing waits on
	// the wedged write for the lock any more. Stop's drain is what waits, and it
	// gave up at the caller's deadline. Nothing was force-killed and nothing was
	// acked: the pipeline is still running, its write still wedged.
	is.Equal(pipeline.StatusRunning, pl.GetStatus())

	// The stop request stands (it is never taken back), so when the write
	// finally returns the run ends as a stop, not as a failure.
	close(release)
	_ = ls.WaitPipeline(pl.ID) // ends with the released write's error as the close error
	is.Equal(pipeline.StatusUserStopped, pl.GetStatus())
}
