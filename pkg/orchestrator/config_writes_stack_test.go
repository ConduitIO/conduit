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

package orchestrator

// A real-service stack for the config-write serialization tests (#2992).
//
// The orchestrator runs over the REAL pipeline, connector and processor
// services, the REAL lifecycle service (for its mutation mark) and a real
// store. Only the plugins are fakes. Each service is wrapped so a test can park
// one call at an exact point (just before the service performs its write) and
// observe, without any sleep, whether a second orchestrator call is let into
// its own write while the first is parked. That is the interleaving the issue
// describes: a writer that passed its checks and has not yet acted, and a
// second writer that runs completely in between.

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/badger"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/lifecycle"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// callHooks parks one chosen call and counts how many orchestrator writes are
// inside a service write at once.
type callHooks struct {
	mu sync.Mutex

	// inflight is the number of write calls currently inside a service write;
	// maxInflight is the most there ever were at the same time. Two writes to
	// one pipeline inside at once is the thing the lock must make impossible.
	inflight, maxInflight int
	calls                 map[string]int

	// pauseOn names the write call that parks (the first one only). parked is
	// closed when it has; release lets it go on.
	pauseOn string
	paused  bool
	parked  chan struct{}
	release chan struct{}

	// progressOn names a call whose return means "the contender got through
	// its write", closed into progressed.
	progressOn string
	progressed chan struct{}
	progressN  int

	// onEnter, if set for an op, runs when a write call to it starts, before it
	// can park. failRemove makes pipelines.RemoveConnector park (as pauseOn
	// asks) and then fail, so a connector delete has to roll back.
	onEnter    map[string]func()
	failRemove bool
}

func newCallHooks() *callHooks {
	return &callHooks{
		calls:      map[string]int{},
		parked:     make(chan struct{}),
		release:    make(chan struct{}),
		progressed: make(chan struct{}),
	}
}

// write brackets one service write. The first call to op == pauseOn parks
// before the write is performed.
func (h *callHooks) write(op string) (done func()) {
	h.mu.Lock()
	h.calls[op]++
	h.inflight++
	if h.inflight > h.maxInflight {
		h.maxInflight = h.inflight
	}
	enter := h.onEnter[op]
	h.mu.Unlock()

	if enter != nil {
		enter()
	}
	h.park(op)
	return func() {
		h.mu.Lock()
		h.inflight--
		h.mu.Unlock()
	}
}

// park parks the first caller of the op named by pauseOn until release.
func (h *callHooks) park(op string) {
	h.mu.Lock()
	park := op == h.pauseOn && !h.paused
	if park {
		h.paused = true
	}
	h.mu.Unlock()
	if park {
		close(h.parked)
		<-h.release
	}
}

// returned records that op returned; it closes progressed when op is the
// awaited call and has returned progressN times.
func (h *callHooks) returned(op string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if op != h.progressOn {
		return
	}
	h.progressN--
	if h.progressN == 0 {
		close(h.progressed)
	}
}

func (h *callHooks) count(op string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[op]
}

func (h *callHooks) max() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxInflight
}

// awaitProgress arms progressed for the n-th return of op.
func (h *callHooks) awaitProgress(op string, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.progressOn, h.progressN = op, n
}

type hookedPipelines struct {
	*pipeline.Service
	h *callHooks
}

func (p *hookedPipelines) Update(ctx context.Context, id string, cfg pipeline.Config) (*pipeline.Instance, error) {
	defer p.h.write("pipelines.Update")()
	defer p.h.returned("pipelines.Update")
	return p.Service.Update(ctx, id, cfg)
}

func (p *hookedPipelines) UpdateDLQ(ctx context.Context, id string, dlq pipeline.DLQ) (*pipeline.Instance, error) {
	defer p.h.write("pipelines.UpdateDLQ")()
	return p.Service.UpdateDLQ(ctx, id, dlq)
}

func (p *hookedPipelines) Delete(ctx context.Context, id string) error {
	defer p.h.write("pipelines.Delete")()
	return p.Service.Delete(ctx, id)
}

func (p *hookedPipelines) RemoveConnector(ctx context.Context, id, connID string) (*pipeline.Instance, error) {
	p.h.park("pipelines.RemoveConnector")
	p.h.mu.Lock()
	fail := p.h.failRemove
	p.h.mu.Unlock()
	if fail {
		return nil, errRemoveFailed
	}
	return p.Service.RemoveConnector(ctx, id, connID)
}

func (p *hookedPipelines) AddConnector(ctx context.Context, id, connID string) (*pipeline.Instance, error) {
	defer p.h.returned("pipelines.AddConnector")
	return p.Service.AddConnector(ctx, id, connID)
}

func (p *hookedPipelines) AddProcessor(ctx context.Context, id, procID string) (*pipeline.Instance, error) {
	defer p.h.returned("pipelines.AddProcessor")
	return p.Service.AddProcessor(ctx, id, procID)
}

type hookedConnectors struct {
	*connector.Service
	h *callHooks
}

func (c *hookedConnectors) Create(ctx context.Context, id string, t connector.Type, plugin, pipelineID string, cfg connector.Config, p connector.ProvisionType) (*connector.Instance, error) {
	defer c.h.write("connectors.Create")()
	return c.Service.Create(ctx, id, t, plugin, pipelineID, cfg, p)
}

func (c *hookedConnectors) Update(ctx context.Context, id, plugin string, cfg connector.Config) (*connector.Instance, error) {
	defer c.h.write("connectors.Update")()
	defer c.h.returned("connectors.Update")
	return c.Service.Update(ctx, id, plugin, cfg)
}

func (c *hookedConnectors) Delete(ctx context.Context, id string, f connector.PluginDispenserFetcher) error {
	defer c.h.write("connectors.Delete")()
	return c.Service.Delete(ctx, id, f)
}

func (c *hookedConnectors) AddProcessor(ctx context.Context, id, procID string) (*connector.Instance, error) {
	defer c.h.returned("connectors.AddProcessor")
	return c.Service.AddProcessor(ctx, id, procID)
}

type hookedProcessors struct {
	*processor.Service
	h *callHooks
}

func (p *hookedProcessors) Create(ctx context.Context, id, plugin string, parent processor.Parent, cfg processor.Config, pt processor.ProvisionType, cond string) (*processor.Instance, error) {
	defer p.h.write("processors.Create")()
	return p.Service.Create(ctx, id, plugin, parent, cfg, pt, cond)
}

func (p *hookedProcessors) Update(ctx context.Context, id, plugin string, cfg processor.Config) (*processor.Instance, error) {
	defer p.h.write("processors.Update")()
	return p.Service.Update(ctx, id, plugin, cfg)
}

func (p *hookedProcessors) Delete(ctx context.Context, id string) error {
	defer p.h.write("processors.Delete")()
	return p.Service.Delete(ctx, id)
}

// noopProcessors is the processor plugin registry: every plugin name builds a
// processor that does nothing.
type noopProcessors struct{}

func (noopProcessors) NewProcessor(context.Context, string, string, egress.Policy) (sdk.Processor, error) {
	return sdk.NewProcessorFunc(sdk.Specification{Name: "noop"}, func(_ context.Context, r opencdc.Record) (opencdc.Record, error) {
		return r, nil
	}), nil
}

// firstCommitFailsDB makes the Commit of the first transaction opened after
// arm fail, the way a store write can fail after the orchestrator's writes
// were made.
type firstCommitFailsDB struct {
	database.DB
	opened atomic.Int32
	armed  atomic.Bool
	err    error
}

func (d *firstCommitFailsDB) arm() {
	d.opened.Store(0)
	d.armed.Store(true)
}

func (d *firstCommitFailsDB) NewTransaction(ctx context.Context, update bool) (database.Transaction, context.Context, error) {
	txn, ctx, err := d.DB.NewTransaction(ctx, update)
	if err != nil {
		return nil, nil, err
	}
	if d.opened.Add(1) == 1 && d.armed.Load() {
		txn = failingCommitTxn{Transaction: txn, err: d.err}
	}
	return txn, ctx, nil
}

type failingCommitTxn struct {
	database.Transaction
	err error
}

func (t failingCommitTxn) Commit() error {
	t.Discard()
	return t.err
}

// stackOpt configures newWriteStack.
type stackOpt func(*writeStackCfg)

type writeStackCfg struct {
	badger    bool
	failable  bool
	commitErr error
}

func withBadger() stackOpt { return func(c *writeStackCfg) { c.badger = true } }

// withFailableCommit lets the test make one commit fail later (failNextCommit).
func withFailableCommit(err error) stackOpt {
	return func(c *writeStackCfg) { c.failable, c.commitErr = true, err }
}

// writeStack is an orchestrator over real services with parkable writes.
type writeStack struct {
	t   *testing.T
	ctx context.Context
	is  *is.I

	orc   *Orchestrator
	h     *callHooks
	pls   *hookedPipelines
	conns *hookedConnectors
	procs *hookedProcessors
	lc    *lifecycle.Service
	db    database.DB

	failDB *firstCommitFailsDB
}

func newWriteStack(t *testing.T, opts ...stackOpt) *writeStack {
	t.Helper()
	var cfg writeStackCfg
	for _, o := range opts {
		o(&cfg)
	}
	is := is.New(t)
	ctx := context.Background()
	logger := log.Nop()

	var db database.DB = &inmemory.DB{}
	if cfg.badger {
		b, err := badger.New(logger.Logger, t.TempDir()+"/test.db")
		is.NoErr(err)
		t.Cleanup(func() { _ = b.Close() })
		db = b
	}
	var failDB *firstCommitFailsDB
	if cfg.failable {
		failDB = &firstCommitFailsDB{DB: db, err: cfg.commitErr}
		db = failDB
	}

	h := newCallHooks()
	pls := &hookedPipelines{Service: pipeline.NewService(logger, db), h: h}
	conns := &hookedConnectors{Service: connector.NewService(logger, db, nil), h: h}
	procs := &hookedProcessors{Service: processor.NewService(logger, db, noopProcessors{}), h: h}

	_, _, _, connPlugins, procPlugins, _ := newMockServices(t)
	connPlugins.EXPECT().ValidateSourceConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	connPlugins.EXPECT().ValidateDestinationConfig(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	lc := lifecycle.NewService(logger, &lifecycle.ErrRecoveryCfg{
		MinDelay: time.Second, MaxDelay: time.Minute, BackoffFactor: 2, MaxRetriesWindow: time.Minute,
	}, conns, procs, connPlugins, pls)

	return &writeStack{
		t: t, ctx: ctx, is: is,
		orc: NewOrchestrator(db, logger, pls, conns, procs, connPlugins, procPlugins, lc),
		h:   h, pls: pls, conns: conns, procs: procs, lc: lc, db: db, failDB: failDB,
	}
}

// failNextCommit makes the Commit of the next transaction an orchestrator call
// opens fail.
func (s *writeStack) failNextCommit() {
	s.t.Helper()
	if s.failDB == nil {
		s.t.Fatal("the stack was built without withFailableCommit")
	}
	s.failDB.arm()
}

// pipelineID returns a stopped, API-provisioned pipeline with a unique name.
func (s *writeStack) newPipeline(name string) *pipeline.Instance {
	s.t.Helper()
	pl, err := s.orc.Pipelines.Create(s.ctx, pipeline.Config{Name: name})
	s.is.NoErr(err)
	return pl
}

func (s *writeStack) newConnector(pipelineID, name string) *connector.Instance {
	s.t.Helper()
	conn, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", pipelineID,
		connector.Config{Name: name, Settings: map[string]string{"k": "initial"}})
	s.is.NoErr(err)
	return conn
}

func (s *writeStack) newProcessor(parent processor.Parent) *processor.Instance {
	s.t.Helper()
	proc, err := s.orc.Processors.Create(s.ctx, "noop", parent,
		processor.Config{Settings: map[string]string{"k": "initial"}}, "")
	s.is.NoErr(err)
	return proc
}

// interleave runs holder until it parks inside its service write (the point
// between its checks and its act), then runs contender on the same pipeline
// until it has either got through its own write or is waiting behind the
// holder, and then lets the holder go on. It returns both errors.
//
// There is no sleep: each step waits on a channel or on an observable state
// that is true in the code under test or not at all.
func (s *writeStack) interleave(pauseOn, progressOn string, progressN int, pipelineID string, holder, contender func() error) (herr, cerr error) {
	s.t.Helper()
	s.h.mu.Lock()
	s.h.pauseOn = pauseOn
	s.h.mu.Unlock()
	if progressOn != "" {
		s.h.awaitProgress(progressOn, progressN)
	}

	hdone := make(chan error, 1)
	go func() { hdone <- holder() }()
	select {
	case <-s.h.parked:
	case herr := <-hdone:
		s.t.Fatalf("the holder returned %v before it reached %s", herr, pauseOn)
	}

	var cFinished atomic.Bool
	cdone := make(chan error, 1)
	go func() {
		err := contender()
		cFinished.Store(true)
		cdone <- err
	}()
	// The contender is settled when it got through its write (progressed), it
	// returned, or it is queued behind the holder. Spinning on Gosched keeps
	// this a wait on state, not on the clock.
	for !s.contenderSettled(pipelineID, &cFinished) {
		runtime.Gosched()
	}
	close(s.h.release)
	return <-hdone, <-cdone
}

func (s *writeStack) contenderSettled(pipelineID string, finished *atomic.Bool) bool {
	if finished.Load() {
		return true
	}
	select {
	case <-s.h.progressed:
		return true
	default:
	}
	return s.contenderQueued(pipelineID)
}

// assertConsistent fails for every record whose parent does not exist and
// every list that names a child that does not exist.
func (s *writeStack) assertConsistent() {
	s.t.Helper()
	ctx := s.ctx
	for id, c := range s.conns.List(ctx) {
		pl, err := s.pls.Get(ctx, c.PipelineID)
		if err != nil {
			s.t.Errorf("ORPHAN: connector %s points at pipeline %s, which does not exist", id, c.PipelineID)
			continue
		}
		if !contains(pl.ConnectorIDs, id) {
			s.t.Errorf("connector %s is not listed by its pipeline %s", id, pl.ID)
		}
	}
	for id, p := range s.procs.List(ctx) {
		switch p.Parent.Type {
		case processor.ParentTypePipeline:
			pl, err := s.pls.Get(ctx, p.Parent.ID)
			if err != nil {
				s.t.Errorf("ORPHAN: processor %s points at pipeline %s, which does not exist", id, p.Parent.ID)
			} else if !contains(pl.ProcessorIDs, id) {
				s.t.Errorf("processor %s is not listed by its pipeline %s", id, pl.ID)
			}
		case processor.ParentTypeConnector:
			c, err := s.conns.Get(ctx, p.Parent.ID)
			if err != nil {
				s.t.Errorf("ORPHAN: processor %s points at connector %s, which does not exist", id, p.Parent.ID)
			} else if !contains(c.ProcessorIDs, id) {
				s.t.Errorf("processor %s is not listed by its connector %s", id, c.ID)
			}
		}
	}
	for _, pl := range s.pls.List(ctx) {
		for _, id := range pl.ConnectorIDs {
			if _, err := s.conns.Get(ctx, id); err != nil {
				s.t.Errorf("pipeline %s lists connector %s, which does not exist", pl.ID, id)
			}
		}
		for _, id := range pl.ProcessorIDs {
			if _, err := s.procs.Get(ctx, id); err != nil {
				s.t.Errorf("pipeline %s lists processor %s, which does not exist", pl.ID, id)
			}
		}
	}
}

func contains(ids []string, id string) bool {
	for _, i := range ids {
		if i == id {
			return true
		}
	}
	return false
}

var errRemoveFailed = cerrors.New("injected: could not remove the connector from the pipeline")

var errCommitFailed = cerrors.New("injected: the store refused the commit")
