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
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	pmock "github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// teardownOrder records the order in which destination plugins are torn down.
type teardownOrder struct {
	mu    sync.Mutex
	names []string
}

func (o *teardownOrder) add(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.names = append(o.names, name)
}

func (o *teardownOrder) get() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.names...)
}

// teardownRecordingDestination returns a destination whose plugin records name
// in order when it is torn down, and otherwise behaves like a plain
// asserterDestination expecting no records.
func teardownRecordingDestination(
	ctrl *gomock.Controller,
	persister *connector.Persister,
	name string,
	records []opencdc.Record,
	order *teardownOrder,
) (*connector.Instance, *pmock.Dispenser) {
	plugin := pmock.NewConfigurableDestinationPlugin(ctrl,
		pmock.DestinationPluginWithConfigure(),
		pmock.DestinationPluginWithOpen(),
		pmock.DestinationPluginWithRun(),
		pmock.DestinationPluginWithRecords(records),
	)
	plugin.EXPECT().Teardown(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, pconnector.DestinationTeardownRequest) (pconnector.DestinationTeardownResponse, error) {
			order.add(name)
			return pconnector.DestinationTeardownResponse{}, nil
		})
	dest := dummyDestination(persister)
	dispenser := pmock.NewDispenser(ctrl)
	dispenser.EXPECT().DispenseDestination().Return(plugin, nil)
	return dest, dispenser
}

// TestStop_DLQClosedAfterSharedSink (#3515, invariants 1, 3, 7): the shared
// sink's Close flushes what its destinations still buffer, and a nack from that
// last flush is routed to the DLQ, so the DLQ connector must be torn down after
// the sink's. Before the fix the last worker's Close tore the DLQ down ahead of
// the sink: the nack had nowhere to go and failed closed (the record replays),
// and a stop nobody failed could end Degraded.
func TestStop_DLQClosedAfterSharedSink(t *testing.T) {
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	persister := connector.NewPersister(logger, db, time.Second, 3)
	defer stopAndWaitPersister(t, killAll, persister)

	ps := pipeline.NewService(logger, db)
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "dlq-after-sink"}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)
	ctrl := gomock.NewController(t)

	records := generateRecords(2)
	source, srcDispenser := oneRecordSource(ctrl, persister, records)
	order := &teardownOrder{}
	dest, destDispenser := teardownRecordingDestination(ctrl, persister, "destination", records, order)
	dlq, dlqDispenser := teardownRecordingDestination(ctrl, persister, "dlq", nil, order)
	pl.DLQ.Plugin = dlq.Plugin
	pl.DLQ.WindowSize = 10
	pl.DLQ.WindowNackThreshold = 10

	_, err = ps.AddConnector(ctx, pl.ID, source.ID)
	is.NoErr(err)
	_, err = ps.AddConnector(ctx, pl.ID, dest.ID)
	is.NoErr(err)

	ls := NewService(logger, testErrRecoveryCfg(),
		testConnectorService{source.ID: source, dest.ID: dest, testDLQID: dlq},
		testProcessorService{},
		testConnectorPluginService{
			source.Plugin: srcDispenser,
			dest.Plugin:   destDispenser,
			dlq.Plugin:    dlqDispenser,
		},
		ps, false)

	is.NoErr(ls.Start(ctx, pl.ID))
	is.NoErr(ls.Stop(ctx, pl.ID, false))
	is.NoErr(ls.WaitPipeline(pl.ID))

	is.Equal(pl.GetStatus(), pipeline.StatusUserStopped)
	is.Equal(order.get(), []string{"destination", "dlq"}) // the DLQ outlives the sink
}

// TestStart_WorkerOpenFailure_ReleasesDLQ (#3515): the run holds the DLQ from
// before its workers open. A source that fails Open must not leave that hold
// behind: the DLQ connector is torn down exactly once.
func TestStart_WorkerOpenFailure_ReleasesDLQ(t *testing.T) {
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	persister := connector.NewPersister(logger, db, time.Second, 3)
	defer stopAndWaitPersister(t, killAll, persister)

	ps := pipeline.NewService(logger, db)
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "open-fails"}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)
	ctrl := gomock.NewController(t)

	srcPlugin := pmock.NewSourcePlugin(ctrl)
	srcPlugin.EXPECT().Configure(gomock.Any(), gomock.Any()).Return(pconnector.SourceConfigureResponse{}, nil).AnyTimes()
	srcPlugin.EXPECT().Open(gomock.Any(), gomock.Any()).Return(pconnector.SourceOpenResponse{}, cerrors.New("open refused")).AnyTimes()
	srcPlugin.EXPECT().Teardown(gomock.Any(), gomock.Any()).Return(pconnector.SourceTeardownResponse{}, nil).AnyTimes()
	source := dummySource(persister)
	srcDispenser := pmock.NewDispenser(ctrl)
	srcDispenser.EXPECT().DispenseSource().Return(srcPlugin, nil)

	order := &teardownOrder{}
	dest, destDispenser := teardownRecordingDestination(ctrl, persister, "destination", nil, order)
	dlq, dlqDispenser := teardownRecordingDestination(ctrl, persister, "dlq", nil, order)
	pl.DLQ.Plugin = dlq.Plugin
	pl.DLQ.WindowSize = 10
	pl.DLQ.WindowNackThreshold = 10

	_, err = ps.AddConnector(ctx, pl.ID, source.ID)
	is.NoErr(err)
	_, err = ps.AddConnector(ctx, pl.ID, dest.ID)
	is.NoErr(err)

	ls := NewService(logger, testErrRecoveryCfg(),
		testConnectorService{source.ID: source, dest.ID: dest, testDLQID: dlq},
		testProcessorService{},
		testConnectorPluginService{
			source.Plugin: srcDispenser,
			dest.Plugin:   destDispenser,
			dlq.Plugin:    dlqDispenser,
		},
		ps, false)

	is.True(ls.Start(ctx, pl.ID) != nil)                  // the source refused to open
	is.Equal(order.get(), []string{"destination", "dlq"}) // the DLQ is torn down once, after the sink
}
