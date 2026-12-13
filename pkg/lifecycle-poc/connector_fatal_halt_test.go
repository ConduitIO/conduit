// Copyright © 2022 Meroxa, Inc.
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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	lifecyclev1 "github.com/conduitio/conduit/pkg/lifecycle"
	"github.com/conduitio/conduit/pkg/pipeline"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
	pmock "github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// errDriftHaltPlugin is a Postgres source's schema-drift halt as Conduit
// receives it: the plugin's message text, without a type
// (pconnector/internal.UnwrapGRPCError).
var errDriftHaltPluginV2 = cerrors.New("failed to fetch records in batch: failed to fetch next batch of records (blocking): " +
	"logrepl handler insert: postgres.schema_drift.halt: table public.orders (relation 16385): column \"amount\" dropped (was type 23); " +
	"observed at LSN 0/19DAF68. Restart this pipeline to approve the change, or revert the DDL")

// TestServiceLifecycle_ConnectorFatalCodeIsNotRecovered is the arch-v2 half
// of pkg/lifecycle's #3789 regression test. A source that halted with postgres.schema_drift.halt used
// to be restarted by the error recovery about 2 s later, and that restart is
// what the connector counts as the operator's approval of the schema change.
// Now the pipeline degrades and stays degraded with recovery set to retry
// forever; an operator's Start runs it again.
func TestServiceLifecycle_ConnectorFatalCodeIsNotRecovered(t *testing.T) {
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	persister := connector.NewPersister(logger, db, time.Second, 3)
	defer stopAndWaitPersister(t, killAll, persister)

	ps := pipeline.NewService(logger, db)
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "drift"}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)

	ctrl := gomock.NewController(t)
	var dispenses atomic.Int64
	source := dummySource(persister)
	srcDispenser := pmock.NewDispenser(ctrl)
	srcDispenser.EXPECT().DispenseSource().DoAndReturn(func() (connectorPlugin.SourcePlugin, error) {
		dispenses.Add(1)
		p := pmock.NewConfigurableSourcePlugin(ctrl,
			pmock.SourcePluginWithConfigure(),
			pmock.SourcePluginWithOpen(),
			pmock.SourcePluginWithRun(),
			pmock.SourcePluginWithRecords(nil, errDriftHaltPluginV2),
			pmock.SourcePluginWithAcks(0, false),
			pmock.SourcePluginWithTeardown(),
		)
		p.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(pconnector.SourceStopResponse{}, nil).AnyTimes()
		return p, nil
	}).AnyTimes()
	destination := dummyDestination(persister)
	destDispenser := pmock.NewDispenser(ctrl)
	destDispenser.EXPECT().DispenseDestination().DoAndReturn(func() (connectorPlugin.DestinationPlugin, error) {
		p := pmock.NewConfigurableDestinationPlugin(ctrl,
			pmock.DestinationPluginWithConfigure(),
			pmock.DestinationPluginWithOpen(),
			pmock.DestinationPluginWithRun(),
			pmock.DestinationPluginWithTeardown(),
		)
		p.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(pconnector.DestinationStopResponse{}, nil).AnyTimes()
		return p, nil
	}).AnyTimes()
	dlq := dummyDestination(persister)
	dlqDispenser := pmock.NewDispenser(ctrl)
	dlqDispenser.EXPECT().DispenseDestination().DoAndReturn(func() (connectorPlugin.DestinationPlugin, error) {
		p := pmock.NewConfigurableDestinationPlugin(ctrl,
			pmock.DestinationPluginWithConfigure(),
			pmock.DestinationPluginWithOpen(),
			pmock.DestinationPluginWithRun(),
			pmock.DestinationPluginWithTeardown(),
		)
		p.EXPECT().Stop(gomock.Any(), gomock.Any()).Return(pconnector.DestinationStopResponse{}, nil).AnyTimes()
		return p, nil
	}).AnyTimes()
	pl.DLQ.Plugin = dlq.Plugin
	pl, err = ps.AddConnector(ctx, pl.ID, source.ID)
	is.NoErr(err)
	pl, err = ps.AddConnector(ctx, pl.ID, destination.ID)
	is.NoErr(err)

	rec := newStatusRecorder(ps)
	ls := NewService(logger, &lifecyclev1.ErrRecoveryCfg{ // infinite retries, 1-10 ms backoff
		MinDelay:         time.Millisecond,
		MaxDelay:         10 * time.Millisecond,
		BackoffFactor:    2,
		MaxRetries:       lifecyclev1.InfiniteRetriesErrRecovery,
		MaxRetriesWindow: 5 * time.Minute,
	},
		testConnectorService{source.ID: source, destination.ID: destination, testDLQID: dlq},
		testProcessorService{},
		testConnectorPluginService{source.Plugin: srcDispenser, destination.Plugin: destDispenser, dlq.Plugin: dlqDispenser},
		rec, false,
	)

	for run := int64(1); run <= 2; run++ {
		is.NoErr(ls.Start(ctx, pl.ID)) // run 1: the pipeline starts; run 2: the operator restarts it
		err = ls.WaitPipeline(pl.ID)
		is.True(err != nil)
		is.True(strings.Contains(err.Error(), "postgres.schema_drift.halt"))
		is.Equal(pl.GetStatus(), pipeline.StatusDegraded)

		// With 1-10 ms backoff the recovery would have restarted it many times.
		time.Sleep(300 * time.Millisecond)
		is.Equal(dispenses.Load(), run) // no automatic restart
		is.Equal(pl.GetStatus(), pipeline.StatusDegraded)
		for _, s := range rec.snapshot() {
			is.True(s != pipeline.StatusRecovering)
		}
	}
}
