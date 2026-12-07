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

//go:generate mockgen -typed -destination=mock/orchestrator.go -package=mock -mock_names=PipelineService=PipelineService,ConnectorService=ConnectorService,ProcessorService=ProcessorService,ConnectorPluginService=ConnectorPluginService,ProcessorPluginService=ProcessorPluginService,LifecycleService=LifecycleService . PipelineService,ConnectorService,ProcessorService,ConnectorPluginService,ProcessorPluginService,LifecycleService
package orchestrator

import (
	"context"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	processorSdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/pipeline"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
	"github.com/conduitio/conduit/pkg/processor"
)

type options struct {
	writes *writelock.Locks
}

// Option configures NewOrchestrator.
type Option func(*options)

// WithWriteLocks sets the per-pipeline write locks (#2992). Every writer of an
// API-provisioned pipeline's config must share one set, or two writers of the
// same pipeline do not exclude each other: the runtime passes the same set to
// provisioning.WithWriteLocks. Without it the orchestrator has a private set.
func WithWriteLocks(l *writelock.Locks) Option {
	return func(o *options) { o.writes = l }
}

type Orchestrator struct {
	Processors       *ProcessorOrchestrator
	Pipelines        *PipelineOrchestrator
	Connectors       *ConnectorOrchestrator
	ConnectorPlugins *ConnectorPluginOrchestrator
	ProcessorPlugins *ProcessorPluginOrchestrator
}

// WriteLocks returns the per-pipeline write locks the orchestrator's config
// writes take, so a test can check that another writer shares them.
func (o *Orchestrator) WriteLocks() *writelock.Locks { return (*base)(o.Pipelines).writes }

func NewOrchestrator(
	db database.DB,
	logger log.CtxLogger,
	pipelines PipelineService,
	connectors ConnectorService,
	processors ProcessorService,
	connectorPlugins ConnectorPluginService,
	processorPlugins ProcessorPluginService,
	lifecycle LifecycleService,
	opts ...Option,
) *Orchestrator {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if o.writes == nil {
		o.writes = writelock.New()
	}
	b := base{
		db:               db,
		logger:           logger.WithComponent("orchestrator"),
		pipelines:        pipelines,
		connectors:       connectors,
		processors:       processors,
		connectorPlugins: connectorPlugins,
		processorPlugins: processorPlugins,
		lifecycle:        lifecycle,
		writes:           o.writes,
	}

	return &Orchestrator{
		Processors:       (*ProcessorOrchestrator)(&b),
		Pipelines:        (*PipelineOrchestrator)(&b),
		Connectors:       (*ConnectorOrchestrator)(&b),
		ConnectorPlugins: (*ConnectorPluginOrchestrator)(&b),
		ProcessorPlugins: (*ProcessorPluginOrchestrator)(&b),
	}
}

type base struct {
	db     database.DB
	logger log.CtxLogger

	pipelines        PipelineService
	connectors       ConnectorService
	processors       ProcessorService
	connectorPlugins ConnectorPluginService
	processorPlugins ProcessorPluginService
	lifecycle        LifecycleService

	// writes serializes config writes per pipeline ID (#2992). See writeHold.
	writes *writelock.Locks
}

type PipelineService interface {
	List(ctx context.Context) map[string]*pipeline.Instance
	Get(ctx context.Context, id string) (*pipeline.Instance, error)
	Create(ctx context.Context, id string, cfg pipeline.Config, p pipeline.ProvisionType) (*pipeline.Instance, error)
	Update(ctx context.Context, pipelineID string, cfg pipeline.Config) (*pipeline.Instance, error)
	Delete(ctx context.Context, pipelineID string) error
	UpdateDLQ(ctx context.Context, id string, dlq pipeline.DLQ) (*pipeline.Instance, error)

	AddConnector(ctx context.Context, pipelineID string, connectorID string) (*pipeline.Instance, error)
	RemoveConnector(ctx context.Context, pipelineID string, connectorID string) (*pipeline.Instance, error)
	// RestoreConnectorIDs puts the pipeline's connector list back after a
	// failed mutation; see pipeline.Service.RestoreConnectorIDs for why a
	// rollback may not call AddConnector or RemoveConnector.
	RestoreConnectorIDs(ctx context.Context, pipelineID string, ids []string, updatedAt time.Time) error
	AddProcessor(ctx context.Context, pipelineID string, processorID string) (*pipeline.Instance, error)
	RemoveProcessor(ctx context.Context, pipelineID string, processorID string) (*pipeline.Instance, error)
	// RestoreProcessorIDs puts the pipeline's processor list back after a
	// failed mutation; see pipeline.Service.RestoreProcessorIDs.
	RestoreProcessorIDs(ctx context.Context, pipelineID string, ids []string, updatedAt time.Time) error
}

type ConnectorService interface {
	List(ctx context.Context) map[string]*connector.Instance
	Get(ctx context.Context, id string) (*connector.Instance, error)
	Create(ctx context.Context, id string, t connector.Type, plugin string, pipelineID string, c connector.Config, p connector.ProvisionType) (*connector.Instance, error)
	Delete(ctx context.Context, id string, dispenserFetcher connector.PluginDispenserFetcher) error
	// Restore puts back an instance Delete removed (#3137); see
	// connector.Service.Restore for what it keeps.
	Restore(ctx context.Context, instance *connector.Instance) error
	Update(ctx context.Context, id string, plugin string, c connector.Config) (*connector.Instance, error)
	// RestoreConfig, RestoreProcessorIDs and Forget are the rollback
	// counterparts of Update, AddProcessor/RemoveProcessor and Create (#3643);
	// they never write through a transaction a failed commit discarded. See
	// the methods on connector.Service.
	RestoreConfig(ctx context.Context, id string, plugin string, c connector.Config, updatedAt time.Time) error
	RestoreProcessorIDs(ctx context.Context, id string, ids []string, updatedAt time.Time) error
	Forget(ctx context.Context, id string) error

	AddProcessor(ctx context.Context, connectorID string, processorID string) (*connector.Instance, error)
	RemoveProcessor(ctx context.Context, connectorID string, processorID string) (*connector.Instance, error)
}

type ProcessorService interface {
	List(ctx context.Context) map[string]*processor.Instance
	Get(ctx context.Context, id string) (*processor.Instance, error)
	Create(ctx context.Context, id string, plugin string, parent processor.Parent, cfg processor.Config, p processor.ProvisionType, condition string) (*processor.Instance, error)
	MakeRunnableProcessor(ctx context.Context, i *processor.Instance) (*processor.RunnableProcessor, error)
	Update(ctx context.Context, id string, plugin string, cfg processor.Config) (*processor.Instance, error)
	Delete(ctx context.Context, id string) error
	Restore(ctx context.Context, instance *processor.Instance) error
	// RestoreConfig and Forget are the rollback counterparts of Update and
	// Create (#3643); see the methods on processor.Service.
	RestoreConfig(ctx context.Context, id string, plugin string, cfg processor.Config, updatedAt time.Time) error
	Forget(ctx context.Context, id string) error
}

type ConnectorPluginService interface {
	List(ctx context.Context) (map[string]pconnector.Specification, error)
	NewDispenser(logger log.CtxLogger, name string, connectorID string) (connectorPlugin.Dispenser, error)
	ValidateSourceConfig(ctx context.Context, name string, settings map[string]string) error
	ValidateDestinationConfig(ctx context.Context, name string, settings map[string]string) error
}

type ProcessorPluginService interface {
	List(ctx context.Context) (map[string]processorSdk.Specification, error)
	RegisterStandalonePlugin(ctx context.Context, path string) (string, error)
}

type LifecycleService interface {
	// Start initiates a start of the given pipeline.
	Start(ctx context.Context, pipelineID string) error
	// Stop initiates a stop of the given pipeline. The method does not wait for
	// the pipeline (and its nodes) to actually stop.
	// When force is false the pipeline will try to stop gracefully and drain
	// any in-flight messages that have not yet reached the destination. When
	// force is true the pipeline will stop without draining in-flight messages.
	// It is allowed to execute a force stop even after a graceful stop was
	// requested.
	Stop(ctx context.Context, pipelineID string, force bool) error
	// IsActive reports whether the pipeline has a run that is starting,
	// live, or waiting out a recovery backoff, regardless of its status.
	IsActive(pipelineID string) bool
	// TryLockForMutation atomically checks that the pipeline has no run (the
	// IsActive test) and, if so, refuses every Start of it until unlock is
	// called, so a run cannot be admitted between the check and a config
	// write (#2961). It reports false, holding nothing, when the pipeline has
	// a run. unlock is idempotent. Hold it only across store writes.
	TryLockForMutation(pipelineID string) (unlock func(), ok bool)
}

// writeHold holds the pipeline's write lock for one orchestrator call (#2992).
//
// Every config write is a sequence: read the entities, check them, write. Two
// writes to one pipeline whose sequences overlap act on checks that the other
// has made false: a Pipelines.Delete that saw no connectors deletes the
// pipeline under a Connectors.Create that has since added one, and leaves a
// connector whose pipeline is gone. The write lock makes the whole sequence one
// step with respect to every other write of the same pipeline.
//
// Usage, in this order, at the top of a write:
//
//	var hold writeHold
//	defer hold.release()   // declared first, so it runs last
//	var mark mutationMark
//	defer mark.release()
//	var r rollback.R
//	defer r.MustExecute()
//
// then acquire before the call's transaction is opened and before any entity
// it acts on is read, and read and check every entity again under the lock:
// anything read before the lock is only a hint to find the key and to refuse
// early. The lock is released after the transaction, the rollback and the
// mutation mark: the compensating writes of a failed call are config writes
// and must stay excluded from the next writer.
//
// Lock order, outermost first: this lock; the DB transaction (opened after the
// lock, because a store transaction may read a snapshot taken when it begins,
// and one begun before the wait would act on the state from before it); the
// lifecycle's mutation mark (a leaf under its publishMu, never held while
// waiting for this lock); the services' own mutexes (leaves). A call holds one
// pipeline's lock, never two, and never calls the lifecycle's Start, Stop or
// StopAndWait while holding it. Nothing below the orchestrator calls back into
// it. The wait is bounded and ends with the request context, so a cycle that
// slipped through ends in a coded refusal and not in a hang.
type writeHold struct {
	writelock.Hold
}

// acquire takes the write lock of pipelineID for the write named op: see
// writelock.Hold.Acquire. It returns CodePipelineConfigBusy (nothing was
// written, retry) when another write did not finish in time.
func (h *writeHold) acquire(ctx context.Context, b *base, pipelineID, op string) error {
	return h.Acquire(ctx, b.writes, pipelineID, op)
}

func (h *writeHold) release() { h.Release() }

// mutationMark holds the lifecycle's mutation mark for one orchestrator call
// (#2961). Declare it BEFORE the call's rollback.R and defer release before
// r.MustExecute, so deferred calls run rollback first and release the mark
// last: the compensating writes of a failed call are still config writes and
// must stay excluded from Start.
//
// Lock ordering: the mark is a counter under the lifecycle's publishMu, not a
// mutex the orchestrator holds. publishMu is taken only inside
// TryLockForMutation/unlock, as a leaf; the orchestrator never calls the
// lifecycle (Start, Stop, StopAndWait) while marked, and never waits for the
// per-pipeline write lock (writeHold) while holding a mark. So there is no
// orchestrator-to-lifecycle lock cycle to form.
type mutationMark struct {
	unlock func()
}

// acquire marks pipelineID as being mutated, or returns the pipeline-running
// error msg describes when the pipeline has a run. A second acquire on the
// same mark is a programming error and keeps the first.
func (m *mutationMark) acquire(l LifecycleService, pipelineID, msg string) error {
	if m.unlock != nil {
		return nil
	}
	unlock, ok := l.TryLockForMutation(pipelineID)
	if !ok {
		// Invariant: errors.Is(err, ErrPipelineRunning) still holds — sentinel
		// wrapped, ConduitError adds the code.
		return pipelineRunningErr(msg)
	}
	m.unlock = unlock
	return nil
}

func (m *mutationMark) release() {
	if m.unlock != nil {
		m.unlock()
		m.unlock = nil
	}
}
