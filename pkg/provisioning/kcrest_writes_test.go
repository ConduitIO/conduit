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

package provisioning

// The Kafka Connect REST adapter writes API-provisioned pipelines through
// ImportAPI and DeleteAPI, and the orchestrator writes the same pipelines for
// the HTTP and gRPC APIs. #2992: those writes must exclude each other, or a
// delete that checked an empty pipeline runs under a connector another path
// has just added, and leaves a connector whose pipeline is gone.
//
// The tests build the orchestrator and the provisioning service over the REAL
// pipeline, connector and processor services and one shared set of write
// locks (what runtime.go does), park one write between its checks and its act
// and run a write of the other kind on the same pipeline. No sleep: each step
// waits on a channel or on observable state.

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/orchestrator"
	omock "github.com/conduitio/conduit/pkg/orchestrator/mock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// kcHooks parks one chosen service call and tracks how many hooked writes are
// inside a service call at once.
type kcHooks struct {
	mu                    sync.Mutex
	inflight, maxInflight int

	pauseOn string
	paused  bool
	parked  chan struct{}
	release chan struct{}

	// armed gates the park of "connectors.Get": it is set once a position has
	// appeared, so only the Gets of the import itself park.
	armed bool
}

func newKCHooks() *kcHooks {
	return &kcHooks{parked: make(chan struct{}), release: make(chan struct{})}
}

func (h *kcHooks) arm() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.armed = true
}

func (h *kcHooks) write(op string) func() {
	h.mu.Lock()
	h.inflight++
	if h.inflight > h.maxInflight {
		h.maxInflight = h.inflight
	}
	h.mu.Unlock()
	h.park(op)
	return func() {
		h.mu.Lock()
		h.inflight--
		h.mu.Unlock()
	}
}

// park parks the first caller of the call named by pauseOn until release.
func (h *kcHooks) park(op string) {
	h.mu.Lock()
	park := op == h.pauseOn && !h.paused && (op != "connectors.Get" || h.armed)
	if park {
		h.paused = true
	}
	h.mu.Unlock()
	if park {
		close(h.parked)
		<-h.release
	}
}

func (h *kcHooks) max() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxInflight
}

type kcPipelines struct {
	*pipeline.Service
	h *kcHooks
}

func (p *kcPipelines) Delete(ctx context.Context, id string) error {
	defer p.h.write("pipelines.Delete")()
	return p.Service.Delete(ctx, id)
}

func (p *kcPipelines) Update(ctx context.Context, id string, cfg pipeline.Config) (*pipeline.Instance, error) {
	defer p.h.write("pipelines.Update")()
	return p.Service.Update(ctx, id, cfg)
}

type kcConnectors struct {
	*connector.Service
	h *kcHooks
}

func (c *kcConnectors) Create(ctx context.Context, id string, t connector.Type, plugin, pipelineID string, cfg connector.Config, p connector.ProvisionType) (*connector.Instance, error) {
	defer c.h.write("connectors.Create")()
	return c.Service.Create(ctx, id, t, plugin, pipelineID, cfg, p)
}

func (c *kcConnectors) Get(ctx context.Context, id string) (*connector.Instance, error) {
	c.h.park("connectors.Get") // not counted as a write
	return c.Service.Get(ctx, id)
}

type kcNoopProcessors struct{}

func (kcNoopProcessors) NewProcessor(context.Context, string, string, egress.Policy) (sdk.Processor, error) {
	return sdk.NewProcessorFunc(sdk.Specification{Name: "noop"}, func(_ context.Context, r opencdc.Record) (opencdc.Record, error) {
		return r, nil
	}), nil
}

// kcLife is a lifecycle with the admission semantics both engines share: the
// mark refuses Start and stacks, and is refused while a run exists.
type kcLife struct {
	pls *pipeline.Service

	mu      sync.Mutex
	marks   int
	running bool
	starts  int
	stops   int
}

func (l *kcLife) Start(_ context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.marks > 0 {
		return pipeline.ErrPipelineConfigChanging
	}
	l.running = true
	l.starts++
	if pl, err := l.pls.Get(context.Background(), id); err == nil {
		pl.SetStatus(pipeline.StatusRunning)
	}
	return nil
}

func (l *kcLife) Stop(context.Context, string, bool) error { return nil }

func (l *kcLife) StopAndWait(_ context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running = false
	l.stops++
	if pl, err := l.pls.Get(context.Background(), id); err == nil {
		pl.SetStatus(pipeline.StatusUserStopped)
	}
	return nil
}

func (l *kcLife) ReconfigureProcessor(context.Context, string, string) error { return nil }

func (l *kcLife) IsActive(string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.running
}

func (l *kcLife) TryLockForMutation(string) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running {
		return nil, false
	}
	l.marks++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.marks--
		})
	}, true
}

func (l *kcLife) state() (marks int, running bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.marks, l.running
}

// kcStack is the orchestrator and the provisioning service over real services
// and one shared set of write locks.
type kcStack struct {
	t   *testing.T
	is  *is.I
	ctx context.Context

	h     *kcHooks
	life  *kcLife
	pls   *kcPipelines
	conns *kcConnectors
	procs *processor.Service
	orc   *orchestrator.Orchestrator
	prov  *Service
}

func newKCStack(t *testing.T, lockOpts ...writelock.Option) *kcStack {
	t.Helper()
	logger := log.Nop()
	db := &inmemory.DB{}
	h := newKCHooks()
	pls := &kcPipelines{Service: pipeline.NewService(logger, db), h: h}
	conns := &kcConnectors{Service: connector.NewService(logger, db, nil), h: h}
	procs := processor.NewService(logger, db, kcNoopProcessors{})
	life := &kcLife{pls: pls.Service}

	ctrl := gomock.NewController(t)
	plugins := omock.NewConnectorPluginService(ctrl)
	plugins.EXPECT().ValidateSourceConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	plugins.EXPECT().ValidateDestinationConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	shared := writelock.New(lockOpts...)
	prov := NewService(db, logger, pls, conns, procs, plugins, life, t.TempDir(), WithWriteLocks(shared))
	orc := orchestrator.NewOrchestrator(db, logger, pls, conns, procs, plugins, omock.NewProcessorPluginService(ctrl), life,
		orchestrator.WithWriteLocks(shared))
	return &kcStack{t: t, is: is.New(t), ctx: context.Background(), h: h, life: life, pls: pls, conns: conns, procs: procs, orc: orc, prov: prov}
}

func (s *kcStack) newPipeline() *pipeline.Instance {
	s.t.Helper()
	created, err := s.orc.Pipelines.Create(s.ctx, pipeline.Config{Name: "p-" + s.t.Name()})
	s.is.NoErr(err)
	// The live instance, not the orchestrator's snapshot (#3666): the tests
	// set its status the way the lifecycle does.
	pl, err := s.pls.Service.Get(s.ctx, created.ID)
	s.is.NoErr(err)
	return pl
}

func (s *kcStack) newSource(pipelineID string) *connector.Instance {
	s.t.Helper()
	c, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "builtin:generator", pipelineID,
		connector.Config{Name: "src", Settings: map[string]string{"k": "v"}})
	s.is.NoErr(err)
	return c
}

// desiredWith is the pipeline pl with one source connector of the given id.
func desiredWith(pl *pipeline.Instance, connID string) config.Pipeline {
	return config.Pipeline{
		ID:     pl.ID,
		Name:   pl.Config.Name,
		Status: config.StatusStopped,
		DLQ:    dlqFixture(),
		Connectors: []config.Connector{
			{ID: connID, Type: config.TypeSource, Plugin: "builtin:generator", Name: "src", Settings: map[string]string{"k": "v"}},
		},
	}
}

// interleave runs holder until it parks in the service call pauseOn, then runs
// contender until it has returned or is queued behind the holder's write lock; then lets the holder go on.
func (s *kcStack) interleave(pauseOn, pipelineID string, holder, contender func() error) (herr, cerr error) {
	s.t.Helper()
	s.h.mu.Lock()
	s.h.pauseOn = pauseOn
	s.h.mu.Unlock()

	hdone := make(chan error, 1)
	go func() { hdone <- holder() }()
	select {
	case <-s.h.parked:
	case err := <-hdone:
		s.t.Fatalf("the holder returned %v before it reached %s", err, pauseOn)
	}

	var finished atomic.Bool
	cdone := make(chan error, 1)
	go func() {
		err := contender()
		finished.Store(true)
		cdone <- err
	}()
	for !finished.Load() && s.prov.WriteLocks().Waiters(pipelineID) == 0 {
		runtime.Gosched()
	}
	close(s.h.release)
	return <-hdone, <-cdone
}

// assertConsistent fails for every record whose parent does not exist and every
// list that names a child that does not exist.
func (s *kcStack) assertConsistent() {
	s.t.Helper()
	for id, c := range s.conns.List(s.ctx) {
		pl, err := s.pls.Get(s.ctx, c.PipelineID)
		if err != nil {
			s.t.Errorf("ORPHAN: connector %s points at pipeline %s, which does not exist", id, c.PipelineID)
			continue
		}
		found := false
		for _, cid := range pl.ConnectorIDs {
			found = found || cid == id
		}
		if !found {
			s.t.Errorf("connector %s is not listed by its pipeline %s", id, pl.ID)
		}
	}
	for _, pl := range s.pls.List(s.ctx) {
		for _, id := range pl.ConnectorIDs {
			if _, err := s.conns.Get(s.ctx, id); err != nil {
				s.t.Errorf("pipeline %s lists connector %s, which does not exist", pl.ID, id)
			}
		}
	}
}

// TestKCRESTWrites_Exclusion: a write through the Kafka Connect REST adapter
// (ImportAPI, DeleteAPI) and a write through the orchestrator, on the same
// pipeline, never run at once. Guards provisioning-importapi-write-lock and
// provisioning-deleteapi-write-lock name it.
func TestKCRESTWrites_Exclusion(t *testing.T) {
	t.Run("DeleteAPI checked an empty pipeline, Connectors.Create runs meanwhile", func(t *testing.T) {
		s := newKCStack(t)
		pl := s.newPipeline()

		herr, cerr := s.interleave("pipelines.Delete", pl.ID,
			func() error { return s.prov.DeleteAPI(s.ctx, pl.ID, nil) },
			func() error {
				_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "builtin:generator", pl.ID,
					connector.Config{Name: "c", Settings: map[string]string{"k": "v"}})
				return err
			})

		s.is.NoErr(herr)
		if cerr == nil {
			t.Error("Connectors.Create succeeded on a pipeline DeleteAPI deleted")
		}
		if got := s.h.max(); got != 1 {
			t.Errorf("%d writes to one pipeline were inside a service call at once, want 1", got)
		}
		s.assertConsistent()
		s.is.Equal(s.prov.WriteLocks().Len(), 0)
	})

	t.Run("Pipelines.Delete checked an empty pipeline, ImportAPI adds a connector meanwhile", func(t *testing.T) {
		s := newKCStack(t)
		pl := s.newPipeline()

		herr, cerr := s.interleave("pipelines.Delete", pl.ID,
			func() error { return s.orc.Pipelines.Delete(s.ctx, pl.ID) },
			func() error { return s.prov.ImportAPI(s.ctx, desiredWith(pl, pl.ID+":conn:src"), nil) })

		s.is.NoErr(herr)
		s.is.NoErr(cerr) // it ran after the delete and created the pipeline again
		if got := s.h.max(); got != 1 {
			t.Errorf("%d writes to one pipeline were inside a service call at once, want 1", got)
		}
		s.assertConsistent()
		s.is.Equal(s.prov.WriteLocks().Len(), 0)
	})

	t.Run("ImportAPI is adding a connector, Pipelines.Delete checks the pipeline meanwhile", func(t *testing.T) {
		s := newKCStack(t)
		pl := s.newPipeline()

		herr, cerr := s.interleave("pipelines.Update", pl.ID,
			func() error { return s.prov.ImportAPI(s.ctx, desiredWith(pl, pl.ID+":conn:src"), nil) },
			func() error { return s.orc.Pipelines.Delete(s.ctx, pl.ID) })

		s.is.NoErr(herr)
		if !cerrors.Is(cerr, orchestrator.ErrPipelineHasConnectorsAttached) {
			t.Errorf("Pipelines.Delete returned %v, want ErrPipelineHasConnectorsAttached: it did not see the connector ImportAPI was adding", cerr)
		}
		if got := s.h.max(); got != 1 {
			t.Errorf("%d writes to one pipeline were inside a service call at once, want 1", got)
		}
		s.assertConsistent()
		s.is.Equal(s.prov.WriteLocks().Len(), 0)
	})
}

// A write through the main API is refused by the shared lock, not deadlocked,
// when an ImportAPI that holds it never lets go: the contender returns the
// retryable busy code, which the REST adapter answers as a 409 with
// conflict_retry.
func TestKCRESTWrites_ContenderRefusedBusyWhileImportHolds(t *testing.T) {
	// A short bound so the test does not wait 5 s.
	s := newKCStack(t, writelock.WithWait(20*time.Millisecond))
	shared := s.prov.WriteLocks()
	pl := s.newPipeline()

	release := make(chan struct{})
	hold := make(chan struct{})
	go func() {
		unlock, err := shared.Lock(s.ctx, pl.ID, "provisioning.ImportAPI")
		if err != nil {
			t.Error(err)
		}
		close(hold)
		<-release
		unlock()
	}()
	<-hold
	_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "builtin:generator", pl.ID,
		connector.Config{Name: "c", Settings: map[string]string{"k": "v"}})
	close(release)
	s.is.True(cerrors.Is(err, writelock.ErrBusy))
	ce, ok := conduiterr.Get(err)
	s.is.True(ok)
	s.is.Equal(ce.Code.Reason(), "orchestrator.pipeline_config_busy")
}

// TestKCRESTWrites_RefusedPUTRestartDoesNotDeadlock: a PUT that the backstop
// refuses with position_reset_refused (a position appeared after the preflight)
// stops the pipeline, refuses, releases the mark and the write lock, and
// restarts it. A write through the orchestrator that queued on the same
// pipeline while the PUT held the lock must neither deadlock with that restart
// nor leak a lock or a mark. Both outcomes of the race for the restart are
// coded and fail closed: the restart wins (the write is then refused because a
// run exists), or the write wins and the restart is refused while its mark is
// held (provisioning.refused_pipeline_not_restarted).
func TestKCRESTWrites_RefusedPUTRestartDoesNotDeadlock(t *testing.T) {
	s := newKCStack(t)
	pl := s.newPipeline()
	src := s.newSource(pl.ID)
	pl.SetStatus(pipeline.StatusRunning) // wasRunning: the PUT stops it and must restart it
	s.life.mu.Lock()
	s.life.running = true
	s.life.mu.Unlock()

	// The PUT moves the source to another id, which drops its position.
	desired := desiredWith(pl, pl.ID+":conn:src2")
	s.prov.afterPreflight = func() {
		_, err := s.conns.Service.SetState(s.ctx, src.ID, connector.SourceState{Position: opencdc.Position("10")})
		s.is.NoErr(err)
		s.h.arm()
	}

	herr, cerr := s.interleave("connectors.Get", pl.ID,
		func() error { return s.prov.ImportAPI(s.ctx, desired, func(bool) bool { return true }) },
		func() error {
			_, err := s.orc.Processors.Create(s.ctx, "noop",
				processor.Parent{ID: pl.ID, Type: processor.ParentTypePipeline},
				processor.Config{Settings: map[string]string{"k": "v"}}, "")
			return err
		})

	marks, running := s.life.state()
	s.is.Equal(marks, 0)                     // no mark leaked
	s.is.Equal(s.prov.WriteLocks().Len(), 0) // no lock leaked
	ce, ok := conduiterr.Get(herr)
	s.is.True(ok)
	switch ce.Code.Reason() {
	case CodePositionResetRefused.Reason():
		// The restart won: the pipeline runs, and the write was refused for it.
		s.is.True(running)
		s.is.True(cerrors.Is(cerr, pipeline.ErrPipelineRunning))
	case CodeRefusedPipelineNotRestarted.Reason():
		// The write won the gap between the release and the restart: it holds
		// the mark, so Start was refused. Nothing was lost; the pipeline is
		// stopped and the error says so.
		s.is.NoErr(cerr)
		s.is.True(!running)
	default:
		t.Fatalf("ImportAPI returned %v (%s)", herr, ce.Code.Reason())
	}
	// The refused PUT changed nothing.
	s.assertConsistent()
	if _, err := s.conns.Get(s.ctx, src.ID); err != nil {
		t.Errorf("the source connector is gone after a refused PUT: %v", err)
	}
}

// holdWriteLock holds the pipeline's shared write lock until the returned
// function is called, as a slow write of the main API would.
func (s *kcStack) holdWriteLock(pipelineID string) (release func()) {
	s.t.Helper()
	unlock, err := s.prov.WriteLocks().Lock(s.ctx, pipelineID, "connectors.Delete")
	s.is.NoErr(err)
	return unlock
}

// runningPipeline makes pl a pipeline with a live run.
func (s *kcStack) runningPipeline(pl *pipeline.Instance) {
	pl.SetStatus(pipeline.StatusRunning)
	s.life.mu.Lock()
	s.life.running = true
	s.life.mu.Unlock()
}

func (s *kcStack) isRunning() bool {
	_, running := s.life.state()
	return running
}

func (s *kcStack) stopCount() int {
	s.life.mu.Lock()
	defer s.life.mu.Unlock()
	return s.life.stops
}

// A PUT refused because the pipeline's write lock stays held must change
// nothing: the kcrest adapter answers it 409 conflict_retry ("retry"), and a
// retry must then behave as a fresh call. If the refusal came after the pipeline
// was stopped, the retry would see a stopped pipeline, restart nothing, and
// answer 200 with the connector stopped.
func TestImportAPI_BusyRefusalLeavesARunningPipelineRunning(t *testing.T) {
	s := newKCStack(t, writelock.WithWait(20*time.Millisecond))
	pl := s.newPipeline()
	src := s.newSource(pl.ID)
	s.runningPipeline(pl)
	desired := desiredWith(pl, src.ID)
	desired.Connectors[0].Settings = map[string]string{"k": "v2"}
	restart := func(wasRunning bool) bool { return wasRunning }

	release := s.holdWriteLock(pl.ID)
	err := s.prov.ImportAPI(s.ctx, desired, restart)
	s.is.True(cerrors.Is(err, writelock.ErrBusy))
	s.is.True(s.isRunning())                           // still running: the refusal stopped nothing
	s.is.Equal(pl.GetStatus(), pipeline.StatusRunning) // status untouched
	s.is.Equal(s.stopCount(), 0)

	release()
	// The retry is a fresh call: the pipeline was running, so it is changed and
	// restarted.
	s.is.NoErr(s.prov.ImportAPI(s.ctx, desired, restart))
	s.is.Equal(s.stopCount(), 1)
	s.is.True(s.isRunning())
	got, err := s.conns.Get(s.ctx, src.ID)
	s.is.NoErr(err)
	s.is.Equal(got.Config.Settings["k"], "v2")
}

// The same for DELETE: a refused delete must not leave the pipeline stopped.
func TestDeleteAPI_BusyRefusalLeavesARunningPipelineRunning(t *testing.T) {
	s := newKCStack(t, writelock.WithWait(20*time.Millisecond))
	pl := s.newPipeline()
	s.newSource(pl.ID)
	s.runningPipeline(pl)

	release := s.holdWriteLock(pl.ID)
	err := s.prov.DeleteAPI(s.ctx, pl.ID, nil)
	s.is.True(cerrors.Is(err, writelock.ErrBusy))
	s.is.True(s.isRunning())
	s.is.Equal(pl.GetStatus(), pipeline.StatusRunning)
	s.is.Equal(s.stopCount(), 0)
	if _, err := s.pls.Get(s.ctx, pl.ID); err != nil {
		t.Errorf("the pipeline is gone after a refused delete: %v", err)
	}

	release()
	s.is.NoErr(s.prov.DeleteAPI(s.ctx, pl.ID, nil)) // the retry deletes it
	s.is.Equal(s.stopCount(), 1)
	_, err = s.pls.Get(s.ctx, pl.ID)
	s.is.True(cerrors.Is(err, pipeline.ErrInstanceNotFound))
}
