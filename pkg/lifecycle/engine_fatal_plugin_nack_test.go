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
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
	pmock "github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

func runPluginReportedNackRecovers(t *testing.T, ackText string) {
	is := is.New(t)
	ctx, killAll := context.WithCancel(context.Background())
	defer killAll()
	logger := log.New(zerolog.Nop())
	db := &inmemory.DB{}
	persister := connector.NewPersister(logger, db, time.Second, 3)
	defer stopAndWaitPersister(t, killAll, persister)

	ps := pipeline.NewService(logger, db)
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "poison"}, pipeline.ProvisionTypeAPI)
	is.NoErr(err)
	is.Equal(pl.DLQ.WindowSize, 1)
	is.Equal(pl.DLQ.WindowNackThreshold, 0)

	poison := []opencdc.Record{generateRecords(1)[0]}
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
			pmock.SourcePluginWithRecords(poison, nil),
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
			pmock.DestinationPluginWithRejectAll(ackText),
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
	ls := NewService(logger, engineFatalFastRecoveryCfg(),
		testConnectorService{source.ID: source, destination.ID: destination, testDLQID: dlq},
		testProcessorService{},
		testConnectorPluginService{
			source.Plugin:      srcDispenser,
			destination.Plugin: destDispenser,
			dlq.Plugin:         dlqDispenser,
		},
		rec,
	)
	is.NoErr(ls.Start(ctx, pl.ID))

	const restarts = 5
	deadline := time.Now().Add(20 * time.Second)
	for dispenses.Load() < restarts {
		if time.Now().After(deadline) {
			t.Fatalf("only %d runs after 20s; statuses: %v", dispenses.Load(), rec.statusesEngineFatal())
		}
		time.Sleep(time.Millisecond)
	}

	for _, s := range rec.statusesEngineFatal() {
		is.True(s != pipeline.StatusDegraded) // never degrades: the loop has no end
	}
	t.Logf("runs=%d statuses=%v", dispenses.Load(), rec.statusesEngineFatal())
	_ = ls.Stop(ctx, pl.ID, true)
	_ = ls.WaitPipeline(pl.ID)
}

func engineFatalFastRecoveryCfg() *ErrRecoveryCfg {
	return &ErrRecoveryCfg{
		MinDelay:         time.Millisecond,
		MaxDelay:         10 * time.Millisecond,
		BackoffFactor:    2,
		MaxRetries:       InfiniteRetriesErrRecovery,
		MaxRetriesWindow: 5 * time.Minute,
	}
}

func (r *statusRecorder) statusesEngineFatal() []pipeline.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]pipeline.Status(nil), r.statuses...)
}

// Not every nack is engine-owned. A destination ack error is text a plugin
// sent: even text that names an Avro element limit is classified from that
// text, so it is not on the engine's fatal-code list (#2997) and keeps today's
// behaviour, the recovery loop. These pin that the closed list does not widen
// to plugin-supplied strings.
func TestEngineFatalCodes_PluginReportedNackStaysNonFatal(t *testing.T) {
	for name, ackText := range map[string]string{
		"plain":           "record too large",
		"avro limit text": "failed decoding: Config.MaxSliceAllocSize exceeded",
	} {
		t.Run(name, func(t *testing.T) { runPluginReportedNackRecovers(t, ackText) })
	}
}
