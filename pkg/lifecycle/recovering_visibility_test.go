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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	condprom "github.com/conduitio/conduit/pkg/foundation/metrics/prometheus"
	"github.com/conduitio/conduit/pkg/pipeline"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
	pmock "github.com/conduitio/conduit/pkg/plugin/connector/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// TestRecoveringStatusCarriesCause pins #2997 step 1: while a poison record
// sends the pipeline around the recovery loop, the Recovering status carries the
// error that ended the run and its cause class, and every recovery is counted
// with that cause. The recovery behaviour itself is unchanged: the loop still
// has no end (see TestPoisonRecord_DefaultDLQ_RecoversForever).
func TestRecoveringStatusCarriesCause(t *testing.T) {
	is := is.New(t)
	promReg := recoveryMetricsBackend(t)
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
			pmock.DestinationPluginWithRejectAll("record too large"),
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

	rec := &msgRecorder{statusRecorder: newStatusRecorder(ps)}
	ls := NewService(logger, fastRecoveryCfg(),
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

	const restarts = 8
	deadline := time.Now().Add(20 * time.Second)
	for dispenses.Load() < restarts {
		if time.Now().After(deadline) {
			t.Fatalf("only %d runs after 20s; statuses: %v", dispenses.Load(), rec.snap())
		}
		time.Sleep(time.Millisecond)
	}

	for _, s := range rec.snap() {
		is.True(s != pipeline.StatusDegraded) // never degrades: the loop has no end
	}
	t.Logf("runs=%d statuses=%v", dispenses.Load(), rec.snap())

	var recovering []string
	for _, m := range rec.messages() {
		if m.status == pipeline.StatusRecovering {
			recovering = append(recovering, m.msg)
		}
	}
	is.True(len(recovering) >= restarts-1)
	for _, m := range recovering {
		// no record of the source is ever acked: every recovery is counted
		is.True(strings.HasPrefix(m, "recovering after a failed run (cause: nack_no_progress): ")) // cause class
		is.True(strings.Contains(m, "record too large"))                                           // the destination's error
	}
	is.True(recoveryCount(t, promReg, "poison", "nack_no_progress") >= float64(restarts-1))
	is.Equal(recoveryCount(t, promReg, "poison", "nack"), float64(0))
	is.Equal(recoveryCount(t, promReg, "poison", "other"), float64(0))
	_ = ls.Stop(ctx, pl.ID, true)
	_ = ls.WaitPipeline(pl.ID)
}

// msgRecorder records the message of every status write, which statusRecorder
// does not keep.
type msgRecorder struct {
	*statusRecorder
	mm   sync.Mutex
	msgs []statusMsg
}

type statusMsg struct {
	status pipeline.Status
	msg    string
}

func (r *msgRecorder) UpdateStatus(ctx context.Context, id string, status pipeline.Status, errMsg string) error {
	r.mm.Lock()
	r.msgs = append(r.msgs, statusMsg{status, errMsg})
	r.mm.Unlock()
	return r.statusRecorder.UpdateStatus(ctx, id, status, errMsg)
}

func (r *msgRecorder) messages() []statusMsg {
	r.mm.Lock()
	defer r.mm.Unlock()
	return append([]statusMsg(nil), r.msgs...)
}

// recoveryMetricsBackend attaches a fresh metrics backend to the global
// measure specs, as pkg/conduit/runtime.go does at startup, and returns a
// Prometheus registry that scrapes only it.
func recoveryMetricsBackend(t *testing.T) *promclient.Registry {
	t.Helper()
	reg := condprom.NewRegistry(nil)
	metrics.Register(reg)
	promReg := promclient.NewRegistry()
	if err := promReg.Register(reg); err != nil {
		t.Fatalf("register metrics backend: %v", err)
	}
	return promReg
}

// recoveryCount returns conduit_pipeline_recoveries_total for the pipeline
// name and cause (0 when never incremented).
func recoveryCount(t *testing.T, promReg *promclient.Registry, pipelineName, cause string) float64 {
	t.Helper()
	families, err := promReg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != "conduit_pipeline_recoveries_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			if got["pipeline_name"] == pipelineName && got["cause"] == cause {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}
