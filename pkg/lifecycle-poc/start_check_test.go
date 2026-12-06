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

	commonsconfig "github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/lifecycle/startcheck"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// startCheckPlugins is a connector plugin service that counts dispenses and
// resolves plugin names the way the real PluginService does: a destination
// named kafka declares the message-plan capability, anything else does not.
type startCheckPlugins struct{ dispensed atomic.Int32 }

func (s *startCheckPlugins) NewDispenser(log.CtxLogger, string, string) (connectorPlugin.Dispenser, error) {
	s.dispensed.Add(1)
	return nil, plugin.ErrPluginNotFound
}

func (s *startCheckPlugins) Resolve(name string) (pconnector.Specification, bool, bool) {
	if name == "builtin:kafka" {
		return pconnector.Specification{DestinationParams: commonsconfig.Parameters{"conduit.capability.messages.version": {Default: "1"}}}, false, true
	}
	return pconnector.Specification{}, false, true
}

// startCheckService builds a service over a one-source, one-destination
// pipeline whose processors are given by id and plugin; destProcs are attached
// to the destination.
func startCheckService(t *testing.T, procs map[string]string, pipelineProcs, destProcs []string) (*Service, *pipeline.Instance, *startCheckPlugins) {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	logger := log.New(zerolog.Nop())
	ps := pipeline.NewService(logger, &inmemory.DB{})
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "start-check"}, pipeline.ProvisionTypeConfig)
	is.NoErr(err)

	pi := testProcessorService{}
	for id, plug := range procs {
		pi[id] = &processor.Instance{ID: id, Plugin: plug}
	}
	src := &connector.Instance{ID: "src", Type: connector.TypeSource, Plugin: "builtin:postgres", Config: connector.Config{Settings: map[string]string{"debezium.enabled": "true"}}}
	dst := &connector.Instance{ID: "dst", Type: connector.TypeDestination, Plugin: "builtin:kafka", ProcessorIDs: destProcs}
	for _, id := range []string{"src", "dst"} {
		_, err = ps.AddConnector(ctx, pl.ID, id)
		is.NoErr(err)
	}
	for _, id := range pipelineProcs {
		_, err = ps.AddProcessor(ctx, pl.ID, id)
		is.NoErr(err)
	}
	plugins := &startCheckPlugins{}
	return NewService(logger, testErrRecoveryCfg(), testConnectorService{"src": src, "dst": dst}, pi, plugins, ps, false), pl, plugins
}

// TestStart_RefusesMisplacedDebeziumEncode: a pipeline whose processors break a
// placement rule is refused by Start with the rule's code, before any plugin
// is dispensed (nothing is built, so nothing is read or acked: invariants 1
// and 3).
func TestStart_RefusesMisplacedDebeziumEncode(t *testing.T) {
	for name, tc := range map[string]struct {
		procs         map[string]string
		pipelineProcs []string
		destProcs     []string
		mutate        func(*pipeline.Instance)
		want          string
	}{
		"a processor after the encoder": {
			procs:     map[string]string{"enc": "builtin:debezium.encode", "mask": "builtin:field.set"},
			destProcs: []string{"enc", "mask"},
			want:      "debezium.encode_not_last",
		},
		"a standalone processor before the encoder": {
			procs:         map[string]string{"enc": "builtin:debezium.encode", "sa": "standalone:thing"},
			pipelineProcs: []string{"sa"},
			destProcs:     []string{"enc"},
			want:          "debezium.standalone_before_encode",
		},
		"a dead-letter queue that does not halt": {
			procs:     map[string]string{"enc": "builtin:debezium.encode"},
			destProcs: []string{"enc"},
			mutate:    func(pl *pipeline.Instance) { pl.DLQ.WindowSize = 0 },
			want:      "debezium.dlq_not_halting",
		},
		"a source in debezium mode with no encoder": {
			procs: map[string]string{"mask": "builtin:field.set"},
			want:  "debezium.encode_missing",
		},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ls, pl, plugins := startCheckService(t, tc.procs, tc.pipelineProcs, tc.destProcs)
			if tc.mutate != nil {
				tc.mutate(pl)
			}
			err := ls.Start(context.Background(), pl.ID)
			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code.Reason(), tc.want)
			is.Equal(plugins.dispensed.Load(), int32(0)) // nothing was built or opened
			is.True(!cerrors.IsFatalError(err))          // a plain Start refusal is not fatal
		})
	}
}

// TestCheckStart_WiresTheRegistries: a correctly placed pipeline passes with the
// plugin service's Resolve and the processor service's kind lookup in use, and
// the same refusal on a recovery restart is fatal so the pipeline degrades
// instead of looping through backoff.
func TestCheckStart_WiresTheRegistries(t *testing.T) {
	is := is.New(t)
	ls, pl, _ := startCheckService(t,
		map[string]string{"enc": "builtin:debezium.encode"}, nil, []string{"enc"})
	is.NoErr(ls.checkStart(context.Background(), pl, false))

	// break it
	pl.DLQ.WindowSize = 0
	err := ls.checkStart(context.Background(), pl, false)
	is.True(err != nil)
	is.True(!cerrors.IsFatalError(err))
	err = ls.checkStart(context.Background(), pl, true)
	is.True(err != nil)
	is.True(cerrors.IsFatalError(err))
	ce, ok := conduiterr.Get(err)
	is.True(ok) // the code survives the fatal wrapping
	is.Equal(ce.Code.Reason(), startcheck.CodeDLQNotHalting.Reason())

	// a lookup failure is not a placement refusal and stays retriable
	ls2, pl2, _ := startCheckService(t, map[string]string{"enc": "builtin:debezium.encode"}, nil, []string{"enc"})
	ls2.processors = testProcessorService{} // the processors vanished
	err = ls2.checkStart(context.Background(), pl2, true)
	is.True(err != nil)
	is.True(!cerrors.IsFatalError(err))
}

// mutationProbe is a processor service that, each time the start check reads a
// processor, asks whether a config write could take the pipeline's mutation
// mark at that moment.
type mutationProbe struct {
	testProcessorService
	ls         *Service
	pipelineID string
	attempts   []bool
}

func (p *mutationProbe) Get(ctx context.Context, id string) (*processor.Instance, error) {
	unlock, ok := p.ls.TryLockForMutation(p.pipelineID)
	if ok {
		unlock()
	}
	p.attempts = append(p.attempts, ok)
	// Fail the lookup: Start returns here, before it builds anything, which is
	// all the test needs from it.
	return nil, cerrors.New("probe: stop the start here")
}

// TestStart_ConfigCannotChangeBetweenTheCheckAndTheBuild pins the guard that
// makes checking the stored pipeline and then building it from the stored
// pipeline one atomic step: the check runs while the Start holds its
// reservation, and a reservation refuses every config write (the orchestrator's
// and the provisioner's mutation mark, TryLockForMutation). So the topology the
// check read is the one the build reads.
func TestStart_ConfigCannotChangeBetweenTheCheckAndTheBuild(t *testing.T) {
	is := is.New(t)
	ls, pl, _ := startCheckService(t, map[string]string{"enc": "builtin:debezium.encode"}, nil, []string{"enc"})
	probe := &mutationProbe{testProcessorService: ls.processors.(testProcessorService), ls: ls, pipelineID: pl.ID}
	ls.processors = probe

	// Outside a Start a write is admitted: the probe would see true.
	unlock, ok := ls.TryLockForMutation(pl.ID)
	is.True(ok)
	unlock()

	// Start reserves, then the check reads the processors through the probe,
	// which records whether a config write would be admitted and stops the start.
	is.True(ls.Start(context.Background(), pl.ID) != nil)
	is.True(len(probe.attempts) > 0) // the check read the processors
	for _, admitted := range probe.attempts {
		is.True(!admitted) // a config write is refused for the whole check
	}

	// And the reservation is released, so a write is admitted again.
	unlock, ok = ls.TryLockForMutation(pl.ID)
	is.True(ok)
	unlock()
}

// startCheckTopologyService builds a service over a pipeline with the given
// connectors (attached in order) and processors.
func startCheckTopologyService(t *testing.T, procs map[string]string, conns ...*connector.Instance) (*Service, *pipeline.Instance, *startCheckPlugins) {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	logger := log.New(zerolog.Nop())
	ps := pipeline.NewService(logger, &inmemory.DB{})
	pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "start-check"}, pipeline.ProvisionTypeConfig)
	is.NoErr(err)
	pi := testProcessorService{}
	for id, plug := range procs {
		pi[id] = &processor.Instance{ID: id, Plugin: plug}
	}
	cs := testConnectorService{}
	for _, c := range conns {
		cs[c.ID] = c
		_, err = ps.AddConnector(ctx, pl.ID, c.ID)
		is.NoErr(err)
	}
	plugins := &startCheckPlugins{}
	return NewService(logger, testErrRecoveryCfg(), cs, pi, plugins, ps, false), pl, plugins
}

func dbzSource(id string, procs ...string) *connector.Instance {
	return &connector.Instance{ID: id, Type: connector.TypeSource, Plugin: "builtin:postgres", Config: connector.Config{Settings: map[string]string{"debezium.enabled": "true"}}, ProcessorIDs: procs}
}

func destOf(id, plug string, procs ...string) *connector.Instance {
	return &connector.Instance{ID: id, Type: connector.TypeDestination, Plugin: plug, ProcessorIDs: procs}
}

// TestStart_RefusesDebeziumSourceWithAnUnencodedPath: an encoder somewhere in
// the pipeline is not enough; every path from a Debezium-mode source to every
// destination needs one, or typed records reach that destination unencoded
// (invariant 6). Nothing is built, so nothing is read or acked.
func TestStart_RefusesDebeziumSourceWithAnUnencodedPath(t *testing.T) {
	procs := map[string]string{"enc": "builtin:debezium.encode"}
	for name, conns := range map[string][]*connector.Instance{
		"encoder on kafka, a second destination without one": {
			dbzSource("src"), destOf("dst", "builtin:kafka", "enc"), destOf("file", "builtin:file"),
		},
		"two debezium sources, encoder on only one source": {
			dbzSource("src", "enc"), dbzSource("src2"), destOf("dst", "builtin:kafka"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			ls, pl, plugins := startCheckTopologyService(t, procs, conns...)
			err := ls.Start(context.Background(), pl.ID)
			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code.Reason(), "debezium.encode_missing")
			is.Equal(plugins.dispensed.Load(), int32(0))
		})
	}
}
