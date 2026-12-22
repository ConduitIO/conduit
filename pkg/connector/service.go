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

package connector

import (
	"context"
	"fmt"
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
	IDLengthLimit   = 256
	NameLengthLimit = 256
)

// Service manages connectors.
type Service struct {
	logger log.CtxLogger

	// mu guards the connectors map itself, and nothing else: not the
	// instances in it (each belongs to one pipeline, whose writers the
	// orchestrator serializes), not the store, not the plugin. It is a leaf
	// lock: no code holds it while calling the store, a plugin, an Instance
	// method, the persister or the logger, so it cannot take part in a
	// lock-order cycle with the orchestrator's per-pipeline lock, the
	// lifecycle service or provisioning (#3642).
	mu         sync.RWMutex
	connectors map[string]*Instance
	store      *Store
	persister  *Persister

	settingsResolver SettingsResolver
	engineSettings   map[string]string

	// confirmedFirstStarts are the connector IDs listed in
	// connectors.lifecycle.confirm-first-start (WithFirstStartConfirmations).
	confirmedFirstStarts []string
	// tracking is built by Init and attached to every instance (wire). nil
	// until Init ran.
	tracking *lifecycleTracking
	// now is time.Now, replaceable in tests.
	now func() time.Time
}

// ServiceOption configures a Service at construction.
type ServiceOption func(*Service)

// WithSettingsResolver sets the resolver every instance uses to vet and expand
// its settings before the plugin is configured. Without it no ${VAR} reference
// is expanded (DefaultSettingsResolver).
func WithSettingsResolver(r SettingsResolver) ServiceOption {
	return func(s *Service) { s.settingsResolver = r }
}

// WithRecoveryBound sets the effective pipelines.error-recovery.max-same-record-retries
// the engine passes to every destination whose specification declares
// RecoveryBoundSetting (-1 is off). Without it nothing is passed, which a
// connector that requires a bound treats as unbounded.
func WithRecoveryBound(bound int64) ServiceOption {
	return func(s *Service) { s.engineSettings = recoveryBoundSettings(bound) }
}

// WithFirstStartConfirmations sets the connector IDs an operator confirms
// have never started (Conduit config connectors.lifecycle.confirm-first-start).
// Such a source gets the "created" lifecycle event on its next start even
// though it was created before Conduit began recording connector starts,
// instead of being refused with CodeConnectorLifecycleProvenanceUnknown. An ID
// has no effect on any other connector. See lifecycle_provenance.go (#3816).
func WithFirstStartConfirmations(ids []string) ServiceOption {
	return func(s *Service) { s.confirmedFirstStarts = slices.Clone(ids) }
}

// NewService creates a Store-backed implementation of Service.
func NewService(logger log.CtxLogger, db database.DB, persister *Persister, opts ...ServiceOption) *Service {
	s := &Service{
		logger:     logger.WithComponent("connector.Service"),
		store:      NewStore(db, logger),
		connectors: make(map[string]*Instance),
		persister:  persister,
		now:        time.Now,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Init fetches connectors from the store.
func (s *Service) Init(ctx context.Context) error {
	s.logger.Debug(ctx).Msg("initializing connectors")
	connectors, err := s.store.GetAll(ctx)
	if err != nil {
		return cerrors.Errorf("could not retrieve connectors from store: %w", err)
	}

	for id, c := range connectors {
		if c.ProvisionedBy == ProvisionTypeDLQ {
			// Older versions of Conduit erroneously persisted DLQ connectors,
			// which caused them to be retrieved from the DB after a restart.
			// We clean it up now. More info: https://github.com/ConduitIO/conduit/issues/1016
			s.logger.Warn(ctx).Str(log.ConnectorIDField, c.ID).Msg("found a persisted DLQ connector, ignoring it and deleting it from the store, for more info see issue #1016")
			delete(connectors, id)
			err := s.store.Delete(ctx, c.ID)
			if err != nil {
				s.logger.Err(ctx, err).Str(log.ConnectorIDField, c.ID).Msg("deletion of DLQ connector failed")
			}
		}
	}

	// Invariant 3 (#3816): the marker is read (or written, on the first boot
	// of this version) before any connector can start, and a store error
	// fails Init: without it a start cannot tell whether "created" is safe.
	since, trackErr := loadLifecycleTracking(ctx, s.logger, s.store.db, connectors, s.now())
	if trackErr != nil {
		return trackErr
	}
	s.tracking = &lifecycleTracking{since: since, confirmed: make(map[string]bool, len(s.confirmedFirstStarts))}
	for _, id := range s.confirmedFirstStarts {
		s.tracking.confirmed[id] = true
	}
	reportConfirmations(ctx, s.logger, s.tracking, connectors)

	// The instances are set up before the map is published, so nobody sees a
	// half-initialized one and the loop never iterates a map others write.
	for _, conn := range connectors {
		measure.ConnectorsGauge.WithValues(strings.ToLower(conn.Type.String())).Inc()
		conn.Init(s.logger, s.persister)
		s.wire(conn)
	}

	s.replaceAll(connectors)
	s.logger.Info(ctx).Int("count", len(connectors)).Msg("connectors initialized")

	return nil
}

// wire attaches the service-wide settings to an instance it hands out.
func (s *Service) wire(conn *Instance) {
	conn.settingsResolver = s.settingsResolver
	conn.engineSettings = s.engineSettings
	// Invariant 3 (#3816): every instance the service hands out can tell
	// whether it was created before Conduit began recording starts.
	// guard: connector-service-attaches-lifecycle-tracking tests=^TestService_AttachesLifecycleTracking$
	conn.lifecycleTracking = s.tracking
}

func (s *Service) Check(ctx context.Context) error {
	return s.store.db.Ping(ctx)
}

// WaitPersisted blocks until every connector position/state write already
// queued for persistence (via a connector's Ack -> Persister.Persist, or the
// final flush a connector's Teardown triggers via Persister.ConnectorStopped)
// has been durably committed to the store.
//
// It deliberately does not take a pipeline or connector ID: the persister
// batches writes across every connector in the process, so there is no
// narrower durability signal to observe than "the batch(es) already in
// flight have landed" — see Persister.WaitPendingWrites's doc for why that is
// still a precise, non-deadlocking signal for a caller that already knows
// (e.g. via lifecycle.Service.WaitPipeline) that the connector it cares about
// has stopped and thus already triggered its final flush.
func (s *Service) WaitPersisted() {
	s.persister.WaitPendingWrites()
}

// List returns a map of Instances keyed by their ID. Instances do not
// necessarily have a running plugin associated with them.
func (s *Service) List(context.Context) map[string]*Instance {
	// Return a copy of the map: the caller may keep it while the service
	// changes. The *Instance values are shared on purpose, they are the
	// connectors themselves.
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: connector-map-lock-list tests=^TestService_MapHelpers_TakeLock$
	unlock = s.rlock()
	defer unlock()
	tmp := make(map[string]*Instance, len(s.connectors))
	for k, v := range s.connectors {
		tmp[k] = v
	}
	return tmp
}

// lock and rlock take mu and return the matching unlock. The helpers below
// take the unlock as a value, so the guard marker can sit on a plain
// assignment: the guard mutation gate removes it, the lock is then never
// taken, and the race detector (not an unbalanced Unlock, which would be a
// fatal error rather than a test failure) is what fails the test.
func (s *Service) lock() func() {
	s.mu.Lock()
	return s.mu.Unlock
}

func (s *Service) rlock() func() {
	s.mu.RLock()
	return s.mu.RUnlock
}

// lookup, put, remove, replaceAll and registerIfAbsent are the only code that
// touches s.connectors after construction. Each takes mu for the map access
// alone and releases it before returning (see Service.mu).

func (s *Service) lookup(id string) (*Instance, bool) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: connector-map-lock-read tests=^TestService_MapHelpers_TakeLock$
	unlock = s.rlock()
	defer unlock()
	ins, ok := s.connectors[id]
	return ins, ok
}

func (s *Service) put(id string, c *Instance) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: connector-map-lock-write tests=^TestService_MapHelpers_TakeLock$
	unlock = s.lock()
	defer unlock()
	s.connectors[id] = c
}

func (s *Service) remove(id string) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: connector-map-lock-delete tests=^TestService_MapHelpers_TakeLock$
	unlock = s.lock()
	defer unlock()
	delete(s.connectors, id)
}

func (s *Service) replaceAll(m map[string]*Instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connectors = m
}

// registerIfAbsent registers c under its ID unless an instance already is,
// in one critical section so two concurrent Restores cannot both pass the
// check. It returns the instance that was registered before, if any.
func (s *Service) registerIfAbsent(c *Instance) (existing *Instance, found bool) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: connector-map-lock-register tests=^TestService_MapHelpers_TakeLock$
	unlock = s.lock()
	defer unlock()
	if existing, found = s.connectors[c.ID]; found {
		return existing, true
	}
	s.connectors[c.ID] = c
	return nil, false
}

// Get retrieves a single connector instance by ID.
func (s *Service) Get(_ context.Context, id string) (*Instance, error) {
	ins, ok := s.lookup(id)
	if !ok {
		// Invariant: errors.Is(err, ErrInstanceNotFound) still holds — the sentinel
		// is wrapped, and the ConduitError adds the machine-actionable code.
		err := conduiterr.Wrap(
			CodeConnectorNotFound,
			fmt.Sprintf("connector %q not found", id),
			ErrInstanceNotFound,
		)
		err.Suggestion = "run `conduit connectors list` to see existing connectors"
		return nil, err
	}
	return ins, nil
}

// Create will create a connector instance, persist it and return it.
func (s *Service) Create(
	ctx context.Context,
	id string,
	t Type,
	plugin string,
	pipelineID string,
	cfg Config,
	p ProvisionType,
) (*Instance, error) {
	// Invariant 3: refuse the engine's namespace at create (API and
	// provisioning both end here).
	// guard: connector-reserved-setting-create tests=^TestService_(Create|Update)_RefusesReservedSettings$
	if err := CheckReservedSettings(cfg.Settings); err != nil {
		return nil, err
	}
	err := s.validateConnector(cfg, id)
	if err != nil {
		return nil, cerrors.Errorf("connector is invalid: %w", err)
	}

	// determine the path of the Connector binary
	if plugin == "" {
		return nil, cerrors.New("must provide a plugin")
	}
	if pipelineID == "" {
		return nil, cerrors.New("must provide a pipeline ID")
	}
	if t != TypeSource && t != TypeDestination {
		// Invariant: errors.Is(err, ErrInvalidConnectorType) still holds — sentinel
		// wrapped, ConduitError adds the code.
		err := conduiterr.Wrap(CodeConnectorInvalidType, "invalid connector type", ErrInvalidConnectorType)
		err.Suggestion = `set the connector type to either "source" or "destination"`
		return nil, err
	}

	now := time.Now().UTC()
	conn := &Instance{
		ID:         id,
		Type:       t,
		Config:     cfg,
		PipelineID: pipelineID,
		Plugin:     plugin,

		ProvisionedBy: p,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	conn.Init(s.logger, s.persister)
	s.wire(conn)

	if p == ProvisionTypeDLQ {
		// do not persist the instance, just return the connector
		return conn, nil
	}

	// persist instance
	err = s.store.Set(ctx, id, conn)
	if err != nil {
		return nil, err
	}

	s.put(id, conn)
	measure.ConnectorsGauge.WithValues(strings.ToLower(t.String())).Inc()
	return conn, nil
}

// Delete removes the connector.
//
// The plugin's "deleted" lifecycle hook runs first and has to succeed:
// nothing is removed until it has. The hook releases what the connector
// created outside Conduit (the Postgres source drops its replication slot),
// and the stored record is the only handle Conduit has on the connector, so a
// delete that removed the record and then failed the hook would orphan that
// resource with no way to retry through Conduit (invariant 3, #3058). A
// failed hook therefore leaves the connector in place, in memory and in the
// store, and returns CodeConnectorDeleteHookFailed; the caller can delete
// again once the cause is fixed, or delete with force to skip the hook and
// clean up by hand (see docs/operations/connector-delete-hook.md).
//
// The reverse order of failure — the hook succeeded, the store write did not
// — leaves the record in place with the external resource already released.
// Instance.Close marks the instance for that case, so the connector refuses
// to start from a position the plugin may no longer back (#3137), and the
// delete can be retried.
func (s *Service) Delete(ctx context.Context, id string, dispenserFetcher PluginDispenserFetcher) (err error) {
	// make sure instance exists
	instance, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	// Close marks the instance as deleting; a delete that fails leaves the
	// connector in place, so it must be startable again. Only a Close that
	// set the mark clears it: a refused one may have met another delete's.
	marked := false
	defer func() {
		if err != nil && marked {
			instance.clearDeleting()
		}
	}()

	// Refuse before anything is removed if the plugin's deletion hook could not
	// run, unless the caller forces it.
	if hookErr := instance.checkDeleteHook(ctx); hookErr != nil {
		return hookErr
	}

	// Invariant 3: the hook succeeds before the record is removed, never
	// after. Instance.Close dispenses no plugin for a connector that never
	// started, so a missing plugin binary cannot make one undeletable.
	closeErr := instance.Close(ctx, dispenserFetcher)
	// Invariant 3 (#3813): a refusal for a pending active config write (or a
	// delete already under way) is returned before the force branch. Force
	// skips the plugin's hook; it must not remove the record while a write
	// that would put it back, settings included, is still in flight.
	// guard: connector-delete-force-does-not-skip-pending-write tests=^TestService_Delete_ForcedWhileActiveConfigWritePending_Refused$
	if cerrors.Is(closeErr, errActiveConfigBusy) {
		return closeErr
	}
	marked = true
	// guard: connector-delete-hook-before-record-removal tests=^TestService_Delete_(HookFailureKeepsTheConnector|DispenseFailureKeepsTheConnector|RunningConnectorKeepsTheConnector)$
	if closeErr != nil {
		// Invariant 2: force skips the plugin's hook, never the running
		// check. The stored record is the only handle Conduit has on a live
		// run, so removing it while the plugin is still streaming loses the
		// position and leaves the run unreachable — an outcome force was
		// never meant to permit. The caller stops the pipeline first, forced
		// or not. Returned as-is: it already carries CodeConnectorRunning and
		// its own suggestion, and its text holds no settings to redact.
		// guard: connector-delete-force-does-not-skip-running-check tests=^TestService_Delete_ForcedRunningConnectorKeepsTheConnector$
		if cerrors.Is(closeErr, ErrConnectorRunning) {
			return closeErr
		}
		if !ForceDelete(ctx) {
			// The plugin's error text can echo its resolved settings, which
			// carry env-expanded secrets, so it is redacted before it reaches
			// the API caller — and passed as the cause redacted too, so no
			// unredacted text survives in the chain (#2566).
			safeErr := instance.redactError(closeErr)
			ce := conduiterr.Wrap(CodeConnectorDeleteHookFailed, fmt.Sprintf(
				"connector %v was not deleted: the %v plugin's deletion hook did not succeed (%v), so what it cleans up "+
					"(for example a Postgres replication slot, which keeps retaining WAL) would stay behind",
				id, instance.Type, safeErr,
			), safeErr)
			ce.Suggestion = "fix the cause named in the message (start the plugin binary, stop the pipeline, or clear the " +
				"error the plugin reported) and delete again; or delete with force to skip the hook and clean up by hand " +
				"(see docs/operations/connector-delete-hook.md)"
			return ce
		}
		// A forced delete is the operator's explicit escape hatch; it must not
		// be blocked by the hook it was asked to skip.
		instance.logger.Err(ctx, closeErr).Msg("could not run the connector's deletion hook; " +
			"deleting anyway because the delete was forced, clean up what the plugin created by hand")
	}

	err = s.store.Delete(ctx, id)
	if err != nil {
		return cerrors.Errorf("could not delete connector instance %v from store: %w", id, err)
	}
	s.remove(id)
	measure.ConnectorsGauge.WithValues(strings.ToLower(instance.Type.String())).Dec()

	return nil
}

// Restore puts back an instance that Delete removed, for a caller that rolls
// back a failed operation after Delete succeeded (#3137). It reinstates the
// same *Instance rather than creating a new one, so the connector keeps its
// State (the source position), LastActiveConfig, ProcessorIDs and CreatedAt.
// Creating a fresh instance instead left the process with a connector that
// had never run until the next restart.
//
// If Delete already delivered the "deleted" lifecycle event to the plugin,
// the plugin may have released what the position points into: the Postgres
// connector drops its replication slot, and resuming would recreate it at
// the current WAL and skip the gap. Clearing the position is not safe either
// (a Kafka source without one starts at the end). So Restore keeps State and
// LastActiveConfig unchanged, and the instance stays marked: its next start
// fails with CodeConnectorDeleteHookRan (invariant 3, fail closed). The mark
// is in memory only; a process restart loads the instance without it.
//
// Restore writes to the store only when ctx carries no transaction. Inside a
// transaction the caller is rolling back and will discard it, so the store
// keeps the record the discarded delete never removed, and a write there
// could fail on a backend that rejects statements in an aborted transaction
// (Postgres, 25P02). Without a transaction (Service.Import, used by the
// embed API's Engine.Import) the delete reached the store, and Restore
// writes the record back.
//
// It returns an error, and changes nothing, for a nil or DLQ instance, or if
// a different instance is registered under the same ID. Restoring an
// instance that is already registered is a no-op.
func (s *Service) Restore(ctx context.Context, instance *Instance) error {
	if instance == nil {
		return cerrors.New("can't restore a nil connector instance")
	}
	if instance.ProvisionedBy == ProvisionTypeDLQ {
		return cerrors.Errorf("can't restore DLQ connector %v: DLQ connectors are not registered", instance.ID)
	}
	// Invariant 2: memory gets back the instance itself, never a fresh one.
	current, found := s.registerIfAbsent(instance)
	// guard: connector-restore-no-overwrite tests=^TestService_Restore_RefusesToReplace$
	if found {
		if current == instance {
			instance.clearDeleting()
			return nil
		}
		return cerrors.Errorf("can't restore connector %v: a different instance with that ID exists", instance.ID)
	}
	// The delete was rolled back: the connector is live again.
	instance.clearDeleting()
	measure.ConnectorsGauge.WithValues(strings.ToLower(instance.Type.String())).Inc()

	instance.RLock()
	hookRan := instance.deleteHookRan
	instance.RUnlock()
	if hookRan {
		instance.logger.Warn(ctx).Msg("connector restored after a failed delete whose delete hook had already run; " +
			"it will refuse to start until it is deleted and created again or Conduit is restarted")
	}

	// guard: connector-restore-no-store-write-in-txn tests=^TestService_Restore_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	if err := s.store.Set(ctx, instance.ID, instance); err != nil {
		return cerrors.Errorf("could not restore connector instance %v in store: %w", instance.ID, err)
	}
	return nil
}

// Update updates the connector config.
func (s *Service) Update(ctx context.Context, id string, plugin string, data Config) (*Instance, error) {
	// guard: connector-reserved-setting-update tests=^TestService_(Create|Update)_RefusesReservedSettings$
	if err := CheckReservedSettings(data.Settings); err != nil {
		return nil, err
	}
	conn, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if conn.Plugin != plugin {
		s.logger.Warn(ctx).Msgf("connector plugin changing from %v to %v, "+
			"this may lead to unexpected behavior and configuration issues.", conn.Plugin, plugin)
	}
	now := time.Now().UTC()
	conn.mutate(func() {
		conn.Plugin = plugin
		conn.Config = data
		conn.UpdatedAt = now
	})

	// persist conn
	err = s.store.Set(ctx, id, conn)
	if err != nil {
		return nil, err
	}

	return conn, nil
}

// RestoreConfig puts a connector's plugin, config and update time back to what
// they were before a failed Update. It is the rollback counterpart of Update
// (#3643): Update changes the instance in memory and then writes it, so a
// rollback that called Update again wrote to the store a second time, through
// a transaction that Commit had already discarded.
//
// Like Restore, it writes to the store only when ctx carries no transaction.
// Inside one the caller is rolling back and discards the transaction, which is
// what reverts the store; a write issued here would fail with the backend's
// discarded-transaction error (badger: ErrDiscardedTxn, Postgres: 25P02) and
// make rollback.R.MustExecute panic. Without a transaction the update reached
// the store, so this writes the old values back.
func (s *Service) RestoreConfig(ctx context.Context, id string, plugin string, cfg Config, updatedAt time.Time) error {
	conn, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	conn.mutate(func() {
		conn.Plugin = plugin
		conn.Config = cfg
		conn.UpdatedAt = updatedAt
	})

	// Invariant 5: the store side of a rolled-back mutation is reverted by
	// discarding the transaction, never by a second write through it.
	// guard: connector-restore-config-no-store-write-in-txn tests=^TestService_RestoreConfig_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	return s.store.Set(ctx, id, conn)
}

// RestoreProcessorIDs puts a connector's processor list back to what it was
// before a failed AddProcessor or RemoveProcessor (#3643). ids replaces the
// whole list, so the order is restored exactly; RemoveProcessor shifts the
// elements of the instance's slice in place, so the caller passes a copy
// taken before the mutation. updatedAt restores the timestamp the mutation
// overwrote. The store is written only without a transaction in ctx, for the
// reason given on RestoreConfig.
func (s *Service) RestoreProcessorIDs(ctx context.Context, id string, ids []string, updatedAt time.Time) error {
	conn, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	conn.mutate(func() {
		conn.ProcessorIDs = slices.Clone(ids)
		conn.UpdatedAt = updatedAt
	})

	// Invariant 5: see RestoreConfig.
	// guard: connector-restore-processor-ids-no-store-write-in-txn tests=^TestService_RestoreProcessorIDs_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	return s.store.Set(ctx, id, conn)
}

// Forget takes a connector that Create just registered back out of the
// service, for a caller that rolls back a failed operation after Create
// succeeded (#3643). Unlike Delete it does not run the plugin's deletion hook
// and does not close the instance: the connector never started, so the plugin
// has created nothing outside Conduit and there is nothing to release. It
// returns an error, and changes nothing, if the connector is not registered.
//
// Like Restore, it deletes from the store only when ctx carries no
// transaction; inside one the caller discards the transaction, which drops the
// record Create staged.
func (s *Service) Forget(ctx context.Context, id string) error {
	conn, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	s.remove(id) // through the lock: #3642
	measure.ConnectorsGauge.WithValues(strings.ToLower(conn.Type.String())).Dec()
	conn.inspector.Close() // what Close does for a connector that never started

	// Invariant 5: see RestoreConfig.
	// guard: connector-forget-no-store-write-in-txn tests=^TestService_Forget_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	if err := s.store.Delete(ctx, id); err != nil {
		return cerrors.Errorf("could not delete connector instance %v from store: %w", id, err)
	}
	return nil
}

// AddProcessor adds a processor to a connector.
func (s *Service) AddProcessor(ctx context.Context, connectorID string, processorID string) (*Instance, error) {
	conn, err := s.Get(ctx, connectorID)
	if err != nil {
		return nil, err
	}

	// A new slice, never an append into the old backing array: a reader may
	// hold the old one (see instance_data.go).
	now := time.Now().UTC()
	conn.mutate(func() {
		conn.ProcessorIDs = append(slices.Clone(conn.ProcessorIDs), processorID)
		conn.UpdatedAt = now
	})

	// persist conn
	err = s.store.Set(ctx, connectorID, conn)
	if err != nil {
		return nil, err
	}

	return conn, err
}

// RemoveProcessor removes a processor from a connector.
func (s *Service) RemoveProcessor(ctx context.Context, connectorID string, processorID string) (*Instance, error) {
	conn, err := s.Get(ctx, connectorID)
	if err != nil {
		return nil, err
	}

	processorIndex := -1
	for index, id := range conn.ProcessorIDs {
		if id == processorID {
			processorIndex = index
			break
		}
	}
	if processorIndex == -1 {
		return nil, cerrors.Errorf("%w (ID: %s)", ErrProcessorIDNotFound, processorID)
	}

	// A new slice, not a shift in place: a reader or an encode that has not run
	// yet may hold the old one (see instance_data.go).
	now := time.Now().UTC()
	conn.mutate(func() {
		conn.ProcessorIDs = slices.Delete(slices.Clone(conn.ProcessorIDs), processorIndex, processorIndex+1)
		conn.UpdatedAt = now
	})

	// persist conn
	err = s.store.Set(ctx, connectorID, conn)
	if err != nil {
		return nil, err
	}

	return conn, err
}

func (s *Service) SetState(ctx context.Context, id string, state any) (*Instance, error) {
	conn, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if state != nil {
		switch conn.Type {
		case TypeSource:
			if _, ok := state.(SourceState); !ok {
				return nil, cerrors.Errorf("expected source state (ID: %s): %w", id, ErrInvalidConnectorStateType)
			}
		case TypeDestination:
			if _, ok := state.(DestinationState); !ok {
				return nil, cerrors.Errorf("expected destination state (ID: %s): %w", id, ErrInvalidConnectorStateType)
			}
		default:
			return nil, ErrInvalidConnectorType
		}
	}

	conn.setState(state)

	err = s.store.Set(ctx, id, conn)
	if err != nil {
		return nil, err
	}

	return conn, err
}

func (s *Service) validateConnector(cfg Config, id string) error {
	// contains all the errors occurred while provisioning configuration files.
	var errs []error

	if cfg.Name == "" {
		errs = append(errs, ErrNameMissing)
	}
	if len(cfg.Name) > NameLengthLimit {
		errs = append(errs, ErrNameOverLimit)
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
