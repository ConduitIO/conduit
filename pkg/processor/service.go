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

//go:generate mockgen -typed -destination=mock/plugin_service.go -package=mock -mock_names=PluginService=PluginService . PluginService

package processor

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/conduitio/conduit-commons/database"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/measure"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
)

type PluginService interface {
	NewProcessor(ctx context.Context, pluginName string, id string, egressPolicy egress.Policy) (sdk.Processor, error)
}

// standaloneResolver is implemented by a PluginService that can say, without
// creating a processor, whether a plugin name resolves to a standalone plugin.
type standaloneResolver interface {
	IsStandalone(name string) (standalone, ok bool)
}

// IsStandalonePlugin reports whether a processor plugin name resolves to a
// standalone plugin, and whether it resolved at all. ok is false when the
// registry cannot say (a PluginService that does not implement the lookup), so
// a caller that needs the answer must treat that as unknown.
func (s *Service) IsStandalonePlugin(name string) (standalone, ok bool) {
	if r, can := s.registry.(standaloneResolver); can {
		return r.IsStandalone(name)
	}
	return false, false
}

type Service struct {
	logger log.CtxLogger

	registry PluginService
	store    *Store

	// mu guards the instances map itself, and nothing else: not the
	// instances in it (each belongs to one pipeline, whose writers the
	// orchestrator serializes), not the store, not the plugin registry. It is
	// a leaf lock: no code holds it while calling the store, a plugin, an
	// Instance method or the logger, so it cannot take part in a lock-order
	// cycle with the orchestrator's per-pipeline lock, the lifecycle service
	// or provisioning (#3642).
	mu        sync.RWMutex
	instances map[string]*Instance

	// egressCeiling is the operator-set engine-level ceiling that clamps every
	// processor's per-pipeline egress opt-in (the intersection). Its zero value
	// is deny-all, so on a stock instance egress stays off until the operator
	// affirmatively opens the ceiling — defense in depth for shared instances.
	egressCeiling egress.Policy

	// envAllow is the operator's env.allow list handed to every runnable
	// processor. The zero value allows no ${VAR} expansion.
	envAllow *env.Allowlist
}

// ServiceOption configures a Service at construction.
type ServiceOption func(*Service)

// WithEgressCeiling sets the engine-level egress ceiling (from the Conduit
// instance config). Omitting it leaves the ceiling at deny-all.
func WithEgressCeiling(ceiling egress.Policy) ServiceOption {
	return func(s *Service) { s.egressCeiling = ceiling }
}

// WithEnvAllowlist sets the operator's env.allow list: the environment
// variables a ${VAR} reference in processor settings may expand. Omitting it
// expands none.
func WithEnvAllowlist(a *env.Allowlist) ServiceOption {
	return func(s *Service) { s.envAllow = a }
}

// NewService creates a new processor plugin service.
func NewService(logger log.CtxLogger, db database.DB, registry PluginService, opts ...ServiceOption) *Service {
	s := &Service{
		logger:    logger.WithComponent("processor.Service"),
		registry:  registry,
		instances: make(map[string]*Instance),
		store:     NewStore(db),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// resolveEgressPolicy computes the effective, engine-clamped egress policy for a
// processor instance from its current config. It is called at every processor
// open (cold start and live reconfigure), so a reconfigure necessarily rebinds
// the policy to the then-current config. A malformed egress config fails the
// build rather than silently disabling egress.
func (s *Service) resolveEgressPolicy(i *Instance) (egress.Policy, error) {
	requested, err := egress.PolicyFromSettings(i.Config.Settings)
	if err != nil {
		return egress.DenyAll(), err
	}
	effective, dropped := egress.ResolvePolicy(requested, s.egressCeiling)
	if len(dropped) > 0 {
		s.logger.Warn(context.Background()).
			Str("processor_id", i.ID).
			Int("dropped_entries", len(dropped)).
			Msg("egress allowlist entries dropped: outside the engine-level egress ceiling")
	}
	return effective, nil
}

// discard tears down a processor that was built and is being dropped before it
// was handed to a pipeline. Nothing owns a plugin between NewProcessor and a
// successful Open, and a standalone (WASM) processor holds a guest goroutine
// parked in its command loop until it is torn down, so dropping it leaks that
// goroutine for the life of the process (#2998). Best effort and bounded: the
// build error the caller is about to return is the one that matters.
func (s *Service) discard(ctx context.Context, id string, p sdk.Processor) {
	// ctx may already be done (that is often why the build failed); the guest
	// still has to be stopped.
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	if err := p.Teardown(tctx); err != nil {
		s.logger.Warn(ctx).Err(err).Str(log.ProcessorIDField, id).Msg("could not tear down a processor that was built but not used")
	}
}

// discardTimeout bounds discard. A standalone processor's own Teardown is
// bounded well inside this.
const discardTimeout = 30 * time.Second

// Init fetches instances from the store.
func (s *Service) Init(ctx context.Context) error {
	s.logger.Debug(ctx).Msg("initializing processors")
	instances, err := s.store.GetAll(ctx)
	if err != nil {
		return cerrors.Errorf("could not retrieve processor instances from store: %w", err)
	}

	// The instances are set up before the map is published, so nobody sees a
	// half-initialized one and the loop never iterates a map others write.
	for _, i := range instances {
		i.init(s.logger)
		measure.ProcessorsGauge.WithValues(i.Plugin).Inc()
	}

	s.replaceAll(instances)
	s.logger.Info(ctx).Int("count", len(instances)).Msg("processors initialized")

	return nil
}

func (s *Service) Check(ctx context.Context) error {
	return s.store.db.Ping(ctx)
}

// List returns all processors in the Service.
func (s *Service) List(_ context.Context) map[string]*Instance {
	// Return a copy of the map: the caller may keep it while the service
	// changes. The *Instance values are shared on purpose, they are the
	// processors themselves.
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: processor-map-lock-list tests=^TestService_MapHelpers_TakeLock$
	unlock = s.rlock()
	defer unlock()
	tmp := make(map[string]*Instance, len(s.instances))
	for k, v := range s.instances {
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
// touches s.instances after construction. Each takes mu for the map access
// alone and releases it before returning (see Service.mu).

func (s *Service) lookup(id string) (*Instance, bool) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: processor-map-lock-read tests=^TestService_MapHelpers_TakeLock$
	unlock = s.rlock()
	defer unlock()
	ins, ok := s.instances[id]
	return ins, ok
}

func (s *Service) put(id string, i *Instance) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: processor-map-lock-write tests=^TestService_MapHelpers_TakeLock$
	unlock = s.lock()
	defer unlock()
	s.instances[id] = i
}

func (s *Service) remove(id string) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: processor-map-lock-delete tests=^TestService_MapHelpers_TakeLock$
	unlock = s.lock()
	defer unlock()
	delete(s.instances, id)
}

func (s *Service) replaceAll(m map[string]*Instance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instances = m
}

// registerIfAbsent registers i under its ID unless an instance already is,
// in one critical section so two concurrent Restores cannot both pass the
// check. It returns the instance that was registered before, if any.
func (s *Service) registerIfAbsent(i *Instance) (existing *Instance, found bool) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: processor-map-lock-register tests=^TestService_MapHelpers_TakeLock$
	unlock = s.lock()
	defer unlock()
	if existing, found = s.instances[i.ID]; found {
		return existing, true
	}
	s.instances[i.ID] = i
	return nil, false
}

// Get will return a single processor or an error.
func (s *Service) Get(_ context.Context, id string) (*Instance, error) {
	ins, ok := s.lookup(id)
	if !ok {
		// Invariant: errors.Is(err, ErrInstanceNotFound) still holds — the sentinel
		// is wrapped, and the ConduitError adds the machine-actionable code.
		err := conduiterr.Wrap(
			CodeProcessorNotFound,
			fmt.Sprintf("processor %q not found", id),
			ErrInstanceNotFound,
		)
		err.Suggestion = "check the processor ID in your pipeline configuration"
		return nil, err
	}
	return ins, nil
}

func (s *Service) MakeRunnableProcessor(ctx context.Context, i *Instance) (*RunnableProcessor, error) {
	// Reserve the instance as running with a single atomic test-and-set: this both
	// enforces the guard (refuse an already-running instance) and closes the
	// read-then-write race two concurrent callers would otherwise have. On any
	// subsequent build failure we release the reservation so the instance is not
	// left wrongly marked running.
	if !i.running.CompareAndSwap(false, true) {
		return nil, i.errRunning("start")
	}
	// Reservation taken: this is a new run. Bumping the generation voids any
	// abandon mark of an earlier run, including one that arrives late (a
	// Teardown that returned just as the engine's timer fired), so it cannot make
	// refusals of this healthy run say "restart Conduit". See Instance.runGen.
	i.runGen.Add(1)

	egressPolicy, err := s.resolveEgressPolicy(i)
	if err != nil {
		i.running.Store(false)
		return nil, err
	}
	p, err := s.registry.NewProcessor(ctx, i.Plugin, i.ID, egressPolicy)
	if err != nil {
		i.running.Store(false)
		return nil, err
	}
	cond, err := newProcessorCondition(i.Condition)
	if err != nil {
		s.discard(ctx, i.ID, p)
		i.running.Store(false)
		return nil, cerrors.Errorf("invalid condition: %w", err)
	}

	rp := newRunnableProcessor(p, cond, i)
	rp.envAllow = s.envAllow
	return rp, nil
}

// MakeRunnableProcessorForReconfigure builds a fresh RunnableProcessor for an
// ALREADY-RUNNING processor instance, for the live in-place reconfigure swap
// (lifecycle.ReconfigureProcessor). Unlike MakeRunnableProcessor it does not
// refuse a running instance and does not flip the running flag: the instance
// legitimately stays running across the swap, and the caller opens this new
// runnable before tearing down the old one (open-before-teardown), so no record
// is dropped. It dispenses a new plugin from the instance's current (already
// updated) config, exactly as MakeRunnableProcessor does for a fresh start.
func (s *Service) MakeRunnableProcessorForReconfigure(ctx context.Context, i *Instance) (*RunnableProcessor, error) {
	// Invariant (design § reconfigure rebinds policy): resolving the egress policy
	// here from the instance's already-updated config means the reconfigure swap
	// binds the NEW policy to the rebuilt processor, by construction.
	egressPolicy, err := s.resolveEgressPolicy(i)
	if err != nil {
		return nil, err
	}
	p, err := s.registry.NewProcessor(ctx, i.Plugin, i.ID, egressPolicy)
	if err != nil {
		return nil, err
	}
	cond, err := newProcessorCondition(i.Condition)
	if err != nil {
		s.discard(ctx, i.ID, p)
		return nil, cerrors.Errorf("invalid condition: %w", err)
	}
	rp := newRunnableProcessor(p, cond, i)
	rp.envAllow = s.envAllow
	return rp, nil
}

// Create will create a new processor instance.
func (s *Service) Create(
	ctx context.Context,
	id string,
	plugin string,
	parent Parent,
	cfg Config,
	pt ProvisionType,
	cond string,
) (*Instance, error) {
	if cfg.Workers < 0 {
		return nil, cerrors.New("processor workers can't be negative")
	}
	if cfg.Workers == 0 {
		cfg.Workers = 1
	}

	// check if the processor plugin exists — a throwaway processor torn down
	// immediately below, so it gets deny-all egress (it never processes records).
	p, err := s.registry.NewProcessor(ctx, plugin, id, egress.DenyAll())
	if err != nil {
		return nil, cerrors.Errorf("could not get processor: %w", err)
	}
	err = p.Teardown(ctx)
	if err != nil {
		s.logger.Warn(ctx).Err(err).Msg("processor teardown failed")
	}

	now := time.Now()
	instance := &Instance{
		ID:            id,
		UpdatedAt:     now,
		CreatedAt:     now,
		ProvisionedBy: pt,
		Plugin:        plugin,
		Parent:        parent,
		Config:        cfg,
		Condition:     cond,
	}
	instance.init(s.logger)

	// persist instance
	err = s.store.Set(ctx, instance.ID, instance)
	if err != nil {
		return nil, err
	}

	s.put(instance.ID, instance)
	measure.ProcessorsGauge.WithValues(plugin).Inc()

	return instance, nil
}

// Update will update a processor instance config.
func (s *Service) Update(ctx context.Context, id string, plugin string, cfg Config) (*Instance, error) {
	instance, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// A running processor's stored config must not be changed out from under its
	// live node — that would leave the node and the store divergent. Ordinary
	// callers (the orchestrator / HTTP+gRPC API) are refused here; the sole
	// exception is provisioning's live in-place reconfigure, which uses
	// UpdateWhileRunning and immediately swaps the node to match.
	if instance.running.Load() {
		return nil, cerrors.Errorf("could not update processor instance (ID: %s): %w", id, instance.errRunning("update"))
	}

	return s.updateConfig(ctx, instance, plugin, cfg)
}

// UpdateWhileRunning updates a processor's stored config WITHOUT Update's
// running-instance guard. It exists solely for provisioning's live in-place
// reconfigure path (provisioning.applyInPlace -> lifecycle.ReconfigureProcessor):
// updating a running processor's stored config is safe ONLY when the caller
// immediately swaps the live node to the new config, so this method must never be
// called except paired with that swap. Every other caller uses Update, which
// refuses a running instance.
func (s *Service) UpdateWhileRunning(ctx context.Context, id string, plugin string, cfg Config) (*Instance, error) {
	instance, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.updateConfig(ctx, instance, plugin, cfg)
}

func (s *Service) updateConfig(ctx context.Context, instance *Instance, plugin string, cfg Config) (*Instance, error) {
	if plugin == "" {
		return nil, cerrors.Errorf("could not update processor instance (ID: %s): plugin name is empty", instance.ID)
	}

	if instance.Plugin != plugin {
		s.logger.Warn(ctx).Msgf("processor plugin changing from %v to %v, "+
			"this may lead to unexpected behavior and configuration issues.", instance.Plugin, plugin)
	}

	now := time.Now()
	instance.mutate(func() {
		instance.Plugin = plugin
		instance.Config = cfg
		instance.UpdatedAt = now
	})

	// persist instance: the store encodes a snapshot, not the shared instance
	if err := s.store.Set(ctx, instance.ID, instance.Snapshot()); err != nil {
		return nil, err
	}

	return instance, nil
}

// Delete removes a processor from the Service.
func (s *Service) Delete(ctx context.Context, id string) error {
	// make sure the processor exists
	instance, err := s.Get(ctx, id)
	if err != nil {
		return err
	}

	if instance.running.Load() {
		return cerrors.Errorf("could not delete processor instance (ID: %s): %w", id, instance.errRunning("delete"))
	}

	err = s.store.Delete(ctx, id)
	if err != nil {
		return cerrors.Errorf("could not delete processor instance from store: %w", err)
	}
	s.remove(id)
	instance.Close()
	measure.ProcessorsGauge.WithValues(instance.Plugin).Dec()

	return nil
}

// Restore puts back a processor instance that Delete removed. It is the
// rollback counterpart of Delete (#3370): calling Create on a failed delete
// builds a fresh Instance (losing runtime identity and re-dispensing the
// plugin) and always writes to the store.
//
// Like connector.Service.Restore, it writes to the store only when ctx carries
// no transaction. Inside a transaction the caller reverts the store by
// discarding the transaction; issuing a write once Commit has failed and
// discarded the transaction fails with ErrDiscardedTxn (or 25P02 on Postgres)
// and makes rollback.R.MustExecute panic. Without a transaction the delete
// reached the store, so Restore writes the record back.
//
// It returns an error, and changes nothing, for a nil instance or if a
// different instance is registered under the same ID. Restoring an instance
// that is already registered is a no-op.
func (s *Service) Restore(ctx context.Context, instance *Instance) error {
	if instance == nil {
		return cerrors.New("can't restore a nil processor instance")
	}
	// Invariant 2: memory gets back the instance itself, never a fresh one.
	current, found := s.registerIfAbsent(instance)
	// guard: processor-restore-no-overwrite tests=^TestService_Restore_RefusesToReplace$
	if found {
		if current == instance {
			return nil
		}
		return cerrors.Errorf("can't restore processor %v: a different instance with that ID exists", instance.ID)
	}
	measure.ProcessorsGauge.WithValues(instance.Plugin).Inc()

	// Invariant 5: the store side of a rolled-back mutation is reverted by
	// discarding the transaction, never by a second write through it.
	// guard: processor-restore-no-store-write-in-txn tests=^TestService_Restore_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	if err := s.store.Set(ctx, instance.ID, instance.Snapshot()); err != nil {
		return cerrors.Errorf("could not restore processor instance %v in store: %w", instance.ID, err)
	}
	return nil
}

// RestoreConfig puts a processor's plugin, config and update time back to what
// they were before a failed Update (#3643). It is the rollback counterpart of
// Update: Update changes the instance in memory and then writes it, so a
// rollback that called Update again wrote to the store a second time, through
// a transaction that Commit had already discarded.
//
// It deliberately skips Update's running-instance guard: a rollback restores
// what the update changed, whatever state the instance is in now.
//
// Like Restore, it writes to the store only when ctx carries no transaction;
// see Restore for why.
func (s *Service) RestoreConfig(ctx context.Context, id string, plugin string, cfg Config, updatedAt time.Time) error {
	instance, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	instance.mutate(func() {
		instance.Plugin = plugin
		instance.Config = cfg
		instance.UpdatedAt = updatedAt
	})

	// Invariant 5: the store side of a rolled-back mutation is reverted by
	// discarding the transaction, never by a second write through it.
	// guard: processor-restore-config-no-store-write-in-txn tests=^TestService_RestoreConfig_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	if err := s.store.Set(ctx, id, instance.Snapshot()); err != nil {
		return cerrors.Errorf("could not restore processor instance %v in store: %w", id, err)
	}
	return nil
}

// Forget takes a processor that Create just registered back out of the
// service, for a caller that rolls back a failed operation after Create
// succeeded (#3643). It is Delete without the running check and without the
// store write inside a transaction: the caller discards the transaction,
// which drops the record Create staged, and a delete issued through a
// discarded transaction fails and would make rollback.R.MustExecute panic.
// Without a transaction in ctx the record is deleted from the store.
//
// It returns an error, and changes nothing, if the processor is not registered.
func (s *Service) Forget(ctx context.Context, id string) error {
	instance, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	s.remove(id) // through the lock: #3642
	instance.Close()
	measure.ProcessorsGauge.WithValues(instance.Plugin).Dec()

	// Invariant 5: see RestoreConfig.
	// guard: processor-forget-no-store-write-in-txn tests=^TestService_Forget_InTransactionDoesNotWrite$
	if database.TransactionFromContext(ctx) != nil {
		return nil
	}
	if err := s.store.Delete(ctx, id); err != nil {
		return cerrors.Errorf("could not delete processor instance %v from store: %w", id, err)
	}
	return nil
}
