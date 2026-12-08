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

package pipeline

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/measure"
)

var idRegex = regexp.MustCompile(`^[A-Za-z0-9-_:.]*$`)

const (
	IDLengthLimit          = 128
	NameLengthLimit        = 128
	DescriptionLengthLimit = 8192
)

// Service manages pipelines.
type Service struct {
	logger log.CtxLogger

	store *Store

	// mu guards instances and instanceNames. A pipeline that fails while the
	// provisioner is still creating the next one reads the map (UpdateStatus ->
	// Get) from the lifecycle goroutine while Create writes it.
	mu            sync.RWMutex
	instances     map[string]*Instance
	instanceNames map[string]bool

	// configWriteTimeout overrides configWriteTimeout when set (tests).
	configWriteTimeout time.Duration
}

// NewService initializes and returns a pipeline Service.
func NewService(logger log.CtxLogger, db database.DB) *Service {
	return &Service{
		logger:        logger.WithComponent("pipeline.Service"),
		store:         NewStore(db),
		instances:     make(map[string]*Instance),
		instanceNames: make(map[string]bool),
	}
}

func (s *Service) Check(ctx context.Context) error {
	return s.store.db.Ping(ctx)
}

// Init fetches instances from the store without running any. Connectors and processors should be initialized
// before calling this function.
func (s *Service) Init(ctx context.Context) error {
	s.logger.Debug(ctx).Msg("initializing pipelines")
	instances, err := s.store.GetAll(ctx)
	if err != nil {
		return cerrors.Errorf("could not retrieve pipeline instances from store: %w", err)
	}

	s.mu.Lock()
	s.instances = instances
	for _, instance := range instances {
		s.instanceNames[instance.Snapshot().Config.Name] = true
	}
	s.mu.Unlock()

	// some instances may be in a running state, put them in StatusSystemStopped state for now
	for _, instance := range instances {
		if instance.GetStatus() == StatusRunning {
			// change status to "systemStopped" to mark which pipeline was running
			instance.SetStatus(StatusSystemStopped)
		}

		s.updateNewStatusMetrics(instance)
	}

	s.logger.Info(ctx).Int("count", len(instances)).Msg("pipelines initialized")

	return err
}

// List returns all pipeline instances in the Service.
func (s *Service) List(context.Context) map[string]*Instance {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.instances) == 0 {
		return nil
	}

	// make a copy of the map
	tmp := make(map[string]*Instance, len(s.instances))
	for k, v := range s.instances {
		tmp[k] = v
	}

	return tmp
}

// Get will return a single pipeline instance or an error.
func (s *Service) Get(_ context.Context, id string) (*Instance, error) {
	s.mu.RLock()
	p, ok := s.instances[id]
	s.mu.RUnlock()
	if !ok {
		// Invariant: errors.Is(err, ErrInstanceNotFound) still holds — the sentinel
		// is wrapped, and the ConduitError adds the machine-actionable code.
		err := conduiterr.Wrap(
			CodePipelineNotFound,
			fmt.Sprintf("pipeline %q not found", id),
			ErrInstanceNotFound,
		)
		err.Suggestion = "run `conduit pipelines list` to see existing pipelines"
		return nil, err
	}
	return p, nil
}

// Create will create a new pipeline instance with the given config and return
// if it was successfully saved to the database.
func (s *Service) Create(ctx context.Context, id string, cfg Config, p ProvisionType) (*Instance, error) {
	err := s.validatePipeline(cfg, id)
	if err != nil {
		return nil, cerrors.Errorf("pipeline is invalid: %w", err)
	}

	t := time.Now()
	pl := &Instance{
		ID:            id,
		Config:        cfg,
		status:        StatusUserStopped,
		CreatedAt:     t,
		UpdatedAt:     t,
		ProvisionedBy: p,
		DLQ:           DefaultDLQ,
	}

	err = s.persist(ctx, pl)
	if err != nil {
		return nil, cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}

	s.mu.Lock()
	s.instances[pl.ID] = pl
	s.instanceNames[cfg.Name] = true
	s.mu.Unlock()

	s.updateNewStatusMetrics(pl)

	return pl, nil
}

// Update will update a pipeline instance config.
func (s *Service) Update(ctx context.Context, pipelineID string, cfg Config) (*Instance, error) {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return nil, err
	}
	if cfg.Name == "" {
		// Invariant: errors.Is(err, ErrNameMissing) still holds — sentinel
		// wrapped, ConduitError adds the code.
		err := conduiterr.Wrap(CodePipelineNameMissing, "must provide a pipeline name", ErrNameMissing)
		err.Suggestion = "provide a non-empty pipeline name"
		return nil, err
	}

	// delete the old name from the names set
	exists := s.nameTaken(cfg.Name)
	if exists && pl.Snapshot().Config.Name != cfg.Name {
		// Invariant: errors.Is(err, ErrNameAlreadyExists) still holds — sentinel
		// wrapped, ConduitError adds the code.
		err := conduiterr.Wrap(CodePipelineNameAlreadyExists, "pipeline name already exists", ErrNameAlreadyExists)
		err.Suggestion = "choose a different pipeline name"
		return nil, err
	}

	s.mu.Lock()
	// Service.mu is held across mutate so the name set and the Config change
	// together; dataMu is a leaf (instance_data.go).
	pl.mutate(func() {
		delete(s.instanceNames, pl.Config.Name) // delete the old name
		pl.Config = cfg
		pl.UpdatedAt = time.Now()
	})
	// update the name in the names set
	s.instanceNames[cfg.Name] = true
	s.mu.Unlock()
	err = s.persist(ctx, pl)
	if err != nil {
		return nil, cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}

	return pl, err
}

// UpdateDLQ will update a pipeline DLQ config.
func (s *Service) UpdateDLQ(ctx context.Context, pipelineID string, cfg DLQ) (*Instance, error) {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return nil, err
	}

	if cfg.Plugin == "" {
		return nil, cerrors.Errorf("DLQ plugin must be provided: %w", ErrInvalidDLQConfig)
	}
	if cfg.WindowSize < 0 {
		return nil, cerrors.Errorf("DLQ window size must be non-negative: %w", ErrInvalidDLQConfig)
	}
	if cfg.WindowNackThreshold < 0 {
		return nil, cerrors.Errorf("DLQ window nack threshold must be non-negative: %w", ErrInvalidDLQConfig)
	}
	if cfg.WindowSize > 0 && cfg.WindowSize <= cfg.WindowNackThreshold {
		return nil, cerrors.Errorf("DLQ window nack threshold must be lower than window size: %w", ErrInvalidDLQConfig)
	}

	cfg.Settings = maps.Clone(cfg.Settings) // the caller's map is not shared with the instance
	pl.mutate(func() {
		pl.DLQ = cfg
		pl.UpdatedAt = time.Now()
	})
	err = s.persist(ctx, pl)
	if err != nil {
		return nil, cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}

	return pl, err
}

// AddConnector adds a connector to a pipeline.
func (s *Service) AddConnector(ctx context.Context, pipelineID string, connectorID string) (*Instance, error) {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return nil, err
	}
	pl.mutate(func() {
		pl.ConnectorIDs = append(slices.Clone(pl.ConnectorIDs), connectorID)
		pl.UpdatedAt = time.Now()
	})
	err = s.persist(ctx, pl)
	if err != nil {
		return nil, cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}

	return pl, err
}

// RemoveConnector removes a connector from a pipeline.
func (s *Service) RemoveConnector(ctx context.Context, pipelineID string, connectorID string) (*Instance, error) {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return nil, err
	}
	found := false
	pl.mutate(func() {
		// Replace, never shift in place: a reader holding the old slice must
		// keep seeing it (instance_data.go).
		if i := slices.Index(pl.ConnectorIDs, connectorID); i != -1 {
			found = true
			pl.ConnectorIDs = slices.Delete(slices.Clone(pl.ConnectorIDs), i, i+1)
			pl.UpdatedAt = time.Now()
		}
	})
	if !found {
		return nil, cerrors.Errorf("%w (ID: %s)", ErrConnectorIDNotFound, connectorID)
	}

	err = s.persist(ctx, pl)
	if err != nil {
		return nil, cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}

	return pl, err
}

// RestoreConnectorIDs puts a pipeline's connector list back to what it was
// before a failed operation changed it. It is the rollback counterpart of
// AddConnector and RemoveConnector, and exists because neither of those is
// safe to call from a rollback callback: both write to the store, and a
// rollback runs after the caller's transaction is already gone.
//
// ids replaces the whole list rather than adding or removing one entry, so the
// order is restored exactly. RemoveConnector shifts the elements of the
// instance's slice in place, so the caller must pass a copy taken before the
// mutation, not the slice it read from the instance. updatedAt restores the
// timestamp the mutation overwrote.
//
// Like connector.Service.Restore, it writes to the store only when ctx carries
// no transaction. Inside one the caller is rolling back and will discard it:
// the discard is what reverts the store, and a write issued here would be
// rejected outright (badger returns ErrDiscardedTxn once Commit has run, even
// a Commit that failed) or, on a backend that rejects statements in an aborted
// transaction (Postgres, 25P02), fail there. Either way the rollback callback
// would return an error and rollback.R.MustExecute would panic. Without a
// transaction the mutation reached the store, so this writes the old list back.
//
// It is safe for concurrent use with the other Service methods; it takes no
// lock itself, matching AddConnector and RemoveConnector, which mutate the
// instance the same way.
func (s *Service) RestoreConnectorIDs(ctx context.Context, pipelineID string, ids []string, updatedAt time.Time) error {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return err
	}
	pl.mutate(func() {
		pl.ConnectorIDs = slices.Clone(ids)
		pl.UpdatedAt = updatedAt
	})

	// Invariant 5: the store side of a rolled-back mutation is reverted by
	// discarding the transaction, never by a second write through it.
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	err = s.persist(ctx, pl)
	if err != nil {
		return cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}
	return nil
}

// AddProcessor adds a processor to a pipeline.
func (s *Service) AddProcessor(ctx context.Context, pipelineID string, processorID string) (*Instance, error) {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return nil, err
	}
	pl.mutate(func() {
		pl.ProcessorIDs = append(slices.Clone(pl.ProcessorIDs), processorID)
		pl.UpdatedAt = time.Now()
	})
	err = s.persist(ctx, pl)
	if err != nil {
		return nil, cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}

	return pl, err
}

// RestoreProcessorIDs puts a pipeline's processor list back to what it was
// before a failed AddProcessor or RemoveProcessor (#3643). It is the processor
// counterpart of RestoreConnectorIDs and exists for the same reason: neither
// AddProcessor nor RemoveProcessor is safe to call from a rollback callback,
// because both write to the store after the caller's transaction is gone.
//
// ids replaces the whole list, so the order is restored exactly; the caller
// passes a copy taken before the mutation, since RemoveProcessor shifts the
// elements of the instance's slice in place. updatedAt restores the timestamp
// the mutation overwrote. The store is written only without a transaction in
// ctx, for the reason given on RestoreConnectorIDs.
func (s *Service) RestoreProcessorIDs(ctx context.Context, pipelineID string, ids []string, updatedAt time.Time) error {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return err
	}
	pl.mutate(func() {
		pl.ProcessorIDs = slices.Clone(ids)
		pl.UpdatedAt = updatedAt
	})

	// Invariant 5: the store side of a rolled-back mutation is reverted by
	// discarding the transaction, never by a second write through it.
	// guard: pipeline-restore-processor-ids-no-store-write-in-txn tests=^TestService_RestoreProcessorIDs_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	err = s.persist(ctx, pl)
	if err != nil {
		return cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}
	return nil
}

// RemoveProcessor removes a processor from a pipeline.
func (s *Service) RemoveProcessor(ctx context.Context, pipelineID string, processorID string) (*Instance, error) {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return nil, err
	}
	found := false
	pl.mutate(func() {
		if i := slices.Index(pl.ProcessorIDs, processorID); i != -1 {
			found = true
			pl.ProcessorIDs = slices.Delete(slices.Clone(pl.ProcessorIDs), i, i+1)
			pl.UpdatedAt = time.Now()
		}
	})
	if !found {
		return nil, cerrors.Errorf("%w (ID: %s)", ErrProcessorIDNotFound, processorID)
	}

	err = s.persist(ctx, pl)
	if err != nil {
		return nil, cerrors.Errorf("failed to save pipeline with ID %q: %w", pl.ID, err)
	}

	return pl, err
}

// Delete removes a pipeline instance from the Service.
func (s *Service) Delete(ctx context.Context, pipelineID string) error {
	pl, err := s.Get(ctx, pipelineID)
	if err != nil {
		return err
	}
	err = s.persistDelete(ctx, pl.ID)
	if err != nil {
		return cerrors.Errorf("could not delete pipeline instance from store: %w", err)
	}

	s.mu.Lock()
	delete(s.instances, pl.ID)
	delete(s.instanceNames, pl.Snapshot().Config.Name)
	s.mu.Unlock()

	s.updateOldStatusMetrics(pl)

	return nil
}

// nameTaken reports whether a pipeline with this name exists.
func (s *Service) nameTaken(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.instanceNames[name]
}

func (s *Service) validatePipeline(cfg Config, id string) error {
	// contains all the errors occurred while provisioning configuration files.
	var errs []error

	if cfg.Name == "" {
		// Invariant: errors.Is(err, ErrNameMissing) still holds — sentinel
		// wrapped, ConduitError adds the code.
		nameMissingErr := conduiterr.Wrap(CodePipelineNameMissing, "must provide a pipeline name", ErrNameMissing)
		nameMissingErr.Suggestion = "provide a non-empty pipeline name"
		errs = append(errs, nameMissingErr)
	}
	if s.nameTaken(cfg.Name) {
		// Invariant: errors.Is(err, ErrNameAlreadyExists) still holds — sentinel
		// wrapped, ConduitError adds the code.
		nameExistsErr := conduiterr.Wrap(CodePipelineNameAlreadyExists, "pipeline name already exists", ErrNameAlreadyExists)
		nameExistsErr.Suggestion = "choose a different pipeline name"
		errs = append(errs, nameExistsErr)
	}
	if len(cfg.Name) > NameLengthLimit {
		errs = append(errs, ErrNameOverLimit)
	}
	if len(cfg.Description) > DescriptionLengthLimit {
		errs = append(errs, ErrDescriptionOverLimit)
	}
	if id == "" {
		errs = append(errs, ErrIDMissing)
	}
	matched := idRegex.MatchString(id)
	if !matched {
		errs = append(errs, ErrInvalidCharacters)
	}
	if len(id) > IDLengthLimit {
		errs = append(errs, ErrIDOverLimit)
	}

	return cerrors.Join(errs...)
}

// UpdateStatus updates the status of a pipeline by the ID.
//
// The in-memory instance is updated first and is not rolled back if the store
// write fails: the process keeps reporting the status it intends, and the
// store keeps the last status that landed. A failed store write is counted in
// conduit_pipeline_status_persist_failures_total and returned with code
// CodeStatusPersistFailed.
func (s *Service) UpdateStatus(ctx context.Context, id string, status Status, errMsg string) error {
	pipeline, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	s.updateOldStatusMetrics(pipeline)
	pipeline.SetStatus(status)

	pipeline.setError(errMsg)
	s.updateNewStatusMetrics(pipeline)

	err = s.store.Set(ctx, pipeline.ID, pipeline)
	if err != nil {
		measure.PipelineStatusPersistFailures.WithValues(pipeline.name()).Inc()
		cerr := conduiterr.Wrap(CodeStatusPersistFailed, fmt.Sprintf("pipeline not updated: %v", err), err)
		cerr.Suggestion = "check the database (/healthz, free disk); the stored status lags the live one until a later write lands"
		return cerr
	}
	return nil
}

func (s *Service) updateOldStatusMetrics(pl *Instance) {
	status := strings.ToLower(pl.GetStatus().String())
	measure.PipelinesGauge.WithValues(status).Dec()
}

func (s *Service) updateNewStatusMetrics(pl *Instance) {
	status := strings.ToLower(pl.GetStatus().String())
	measure.PipelinesGauge.WithValues(status).Inc()
	measure.PipelineStatusGauge.WithValues(pl.name()).Set(float64(pl.GetStatus()))
}

// configWriteTimeout bounds one attempt of a pipeline config write (create,
// update, delete) made outside a transaction. Same value as the lifecycle's
// statusWriteTimeout.
const configWriteTimeout = 30 * time.Second

func (s *Service) writeTimeout() time.Duration {
	if s.configWriteTimeout > 0 {
		return s.configWriteTimeout
	}
	return configWriteTimeout
}

// persist writes pl to the store. See writeConfig.
func (s *Service) persist(ctx context.Context, pl *Instance) error {
	return s.writeConfig(ctx, pl.ID, func(ctx context.Context) error {
		return s.store.Set(ctx, pl.ID, pl)
	})
}

// persistDelete deletes pipeline id from the store. See writeConfig.
func (s *Service) persistDelete(ctx context.Context, id string) error {
	return s.writeConfig(ctx, id, func(ctx context.Context) error {
		return s.store.Delete(ctx, id)
	})
}

// writeConfig runs a pipeline config write so that its error means what it
// says (#2964).
//
// Inside a transaction (orchestrator, provisioning) the write is only staged
// and the transaction's Commit decides; it runs on ctx unchanged.
//
// Outside one, the write is detached from ctx's cancellation and bounded by
// configWriteTimeout instead. A backend that honours the context can return
// an error after the write was handed over and may still apply it (badger:
// ErrWriteAbandoned). For Create and Delete that would leave the store and
// memory disagreeing: the API reports a failure, memory is unchanged, and the
// next boot loads the pipeline the store did (or did not) keep. So:
//
//   - An API client that disconnects no longer cancels the write.
//   - If the write runs out of time, it is retried once. The write is
//     idempotent, and badger orders it behind the abandoned one for the same
//     key, so a successful retry means the store holds exactly this write.
//   - If the retry runs out of time too, the outcome is unknown and the
//     error carries CodeConfigPersistUnknown. Create and Delete leave memory
//     unchanged; the update methods have already changed it, as they do on
//     any failed write.
func (s *Service) writeConfig(ctx context.Context, id string, write func(context.Context) error) error {
	if database.TransactionFromContext(ctx) != nil {
		return write(ctx)
	}
	// WithoutCancel keeps ctx's values (logger fields, and a transaction if
	// one is added later) but not its deadline or cancellation.
	base := context.WithoutCancel(ctx)
	attempt := func() error {
		wctx, cancel := context.WithTimeout(base, s.writeTimeout())
		defer cancel()
		return write(wctx)
	}

	err := attempt()
	if !cerrors.Is(err, context.DeadlineExceeded) {
		return err
	}
	s.logger.Warn(ctx).Err(err).Str(log.PipelineIDField, id).
		Dur(log.DurationField, s.writeTimeout()).
		Msg("pipeline config write timed out, retrying once so the outcome is known")
	err = attempt()
	if !cerrors.Is(err, context.DeadlineExceeded) {
		return err
	}
	cerr := conduiterr.Wrap(CodeConfigPersistUnknown,
		fmt.Sprintf("pipeline %q: config write timed out twice, it may or may not have been stored: %v", id, err), err)
	cerr.Suggestion = "check the database (/healthz, free disk). Until the next start this instance's view of the pipeline " +
		"may differ from the store; the next start loads what the store holds, so get the pipeline then and repeat the change if needed"
	return cerr
}
