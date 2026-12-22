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

//go:generate stringer -type=Type -trimprefix=Type

package connector

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/env"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/inspector"
	connectorPlugin "github.com/conduitio/conduit/pkg/plugin/connector"
)

const (
	TypeSource Type = iota + 1
	TypeDestination
)

const (
	ProvisionTypeAPI ProvisionType = iota
	ProvisionTypeConfig
	ProvisionTypeDLQ // used for provisioning DLQ connectors which are not persisted
)

type (
	// Type defines the connector type.
	Type int
	// ProvisionType defines provisioning type
	ProvisionType int
)

// Instance represents a connector instance.
type Instance struct {
	ID         string
	Type       Type
	Config     Config
	PipelineID string
	Plugin     string

	ProcessorIDs  []string
	State         any
	ProvisionedBy ProvisionType
	CreatedAt     time.Time
	UpdatedAt     time.Time
	// LastActiveConfig is the last config that was used to successfully start
	// the connector. If Config and LastActiveConfig are not the same, the
	// connector will trigger a connector lifecycle event.
	LastActiveConfig Config
	// FirstStartPending is set by Service.Create and cleared by the start
	// that records LastActiveConfig: it is this version's positive evidence
	// that the connector has never started, so its first start may send
	// "created". A source with no LastActiveConfig, no position and no
	// FirstStartPending is refused instead (lifecycle_provenance.go, #3816).
	// While it is set, the store record carries a LastActiveConfig that
	// v0.21 to v0.23 cannot resolve, so they can neither start the connector
	// nor send it "deleted" (Store.encode, pendingActiveConfig).
	FirstStartPending bool `json:",omitempty"`

	// dataMu guards the fields that change after the instance is published and
	// that the API, export and the store read while a writer may be changing
	// them: Plugin, Config, ProcessorIDs, State, UpdatedAt,
	// LastActiveConfig and FirstStartPending. ID, Type, PipelineID, ProvisionedBy and CreatedAt never
	// change. Writers go through mutate, readers through Snapshot (or
	// Store.PrepareSet); see instance_data.go for the rules and the lock order.
	// It is separate from the embedded RWMutex on purpose: that one is held
	// across plugin calls (Open, Teardown), and an API read must not wait for
	// them.
	dataMu sync.RWMutex

	logger    log.CtxLogger
	persister *Persister
	inspector *inspector.Inspector
	// settingsResolver vets and expands the stored settings right before the
	// plugin is configured. Set by the Service; nil resolves no ${VAR}.
	settingsResolver SettingsResolver
	// engineSettings are the engine-owned settings (see reserved_settings.go),
	// added to a destination's settings when the plugin declares them. Set by
	// the Service.
	engineSettings map[string]string
	// redactions are the environment values substituted into the settings the
	// plugin was last configured with; see redactError.
	redactMu   sync.Mutex
	redactions []env.Expansion

	// connector stores the reference to a running connector. If the field is
	// nil the connector is not running.
	connector Connector

	// deleteHookRan is set when OnDelete delivered the "deleted" lifecycle
	// event to the plugin and the plugin did not answer that it does not
	// implement it. From then on the plugin may have released what State
	// points into (for example a Postgres replication slot). If the delete is
	// rolled back (Service.Restore), the instance keeps State, and Connector
	// refuses to start it with CodeConnectorDeleteHookRan (#3137).
	//
	// It lives in memory only: persisting it would add a field to the stored
	// connector record and need a write outside the rolled-back transaction.
	// A process restart therefore loads the instance without it.
	deleteHookRan bool

	// lifecycleTracking carries which connectors an operator confirmed have
	// never started. Set by the Service (Init, Create); nil for an instance
	// built elsewhere, which skips the provenance check. See lifecycle_provenance.go (#3816).
	lifecycleTracking *lifecycleTracking

	// activeConfigPersistTimeout overrides DefaultActiveConfigPersistTimeout
	// for tests; 0 means the default. See persistActiveConfig.
	activeConfigPersistTimeout time.Duration
	// activeConfigWrite is closed when the latest LastActiveConfig write
	// (persistActiveConfig) has ended, whatever its outcome; nil if none was
	// started. Read and written with the instance's write lock held. See
	// checkActiveConfigWrite.
	activeConfigWrite chan struct{}
	// deleting is set by Close, in the same critical section that checks
	// activeConfigWrite, and stays set while Service.Delete removes the
	// record. A start that would write LastActiveConfig refuses while it is
	// set (checkActiveConfigWrite), so no write can put the record back after
	// the delete passed its check. Service.Delete clears it when the delete
	// fails and the connector stays; Service.Restore clears it when a delete
	// is rolled back. Read and written with the instance's write lock held.
	deleting bool

	sync.RWMutex
}

// Config collects common data stored for a connector.
type Config struct {
	Name     string
	Settings map[string]string
}

type Connector interface {
	OnDelete(ctx context.Context) error
}

// PluginDispenserFetcher can fetch a plugin dispenser.
type PluginDispenserFetcher interface {
	NewDispenser(logger log.CtxLogger, name string, connectorID string) (connectorPlugin.Dispenser, error)
}

func (i *Instance) Init(logger log.CtxLogger, persister *Persister) {
	connLogger := logger
	connLogger.Logger = connLogger.Logger.With().
		Str(log.ConnectorIDField, i.ID).
		Logger()
	connLogger = connLogger.WithComponent("connector." + i.Type.String())

	i.logger = connLogger
	i.persister = persister
	i.inspector = inspector.New(i.logger, inspector.DefaultBufferSize)
}

// Inspect returns an inspector.Session which exposes the records
// coming into or out of this connector (depending on the connector type).
func (i *Instance) Inspect(ctx context.Context) *inspector.Session {
	return i.inspector.NewSession(ctx, i.ID)
}

// Connector fetches a new plugin dispenser and returns a connector that can be
// used to interact with that plugin. If Instance.Type is TypeSource this method
// returns *Source, if it's TypeDestination it returns *Destination, otherwise
// it returns an error. The plugin is not started in this method, that happens
// when Open is called in the returned connector.
// If a connector is already running for this Instance this method returns an
// error.
func (i *Instance) Connector(ctx context.Context, dispenserFetcher PluginDispenserFetcher) (Connector, error) {
	// guard: connector-connector-checkstartable tests=^TestService_Restore_AfterDeleteHook$
	if err := i.CheckStartable(); err != nil {
		return nil, err
	}
	return i.newConnector(ctx, dispenserFetcher)
}

// CheckStartable returns a CodeConnectorDeleteHookRan error if this instance
// must not be started, and nil otherwise. Connector calls it; the lifecycle
// services also call it for every connector of a pipeline before they build
// any node, so a refused start leaves nothing half built (#3137).
func (i *Instance) CheckStartable() error {
	// Invariant 3 (#3137): fail closed. A rolled-back delete already ran the
	// plugin's delete hook; resuming from the saved position could skip
	// records, and clearing it could too (a Kafka source with no position
	// starts at the end). Make an operator decide.
	i.RLock()
	hookRan := i.deleteHookRan
	i.RUnlock()
	if !hookRan {
		return nil
	}
	ce := conduiterr.New(CodeConnectorDeleteHookRan, fmt.Sprintf(
		"connector %q (plugin %q, pipeline %q) was restored after a failed delete, but its plugin's delete hook "+
			"had already run and may have released resources its saved position depends on "+
			"(for example a Postgres replication slot); refusing to start from that position",
		i.ID, i.Plugin, i.PipelineID,
	))
	ce.Suggestion = "delete the connector and create it again to start it from the beginning; " +
		"to resume from the saved position instead, first check that the resources it depends on still exist " +
		"(for example the replication slot), then restart Conduit, which reloads the connector without this check"
	return ce
}

// newConnector is Connector without the delete-hook check. Close uses it: a
// connector whose delete hook already ran must still be deletable.
func (i *Instance) newConnector(_ context.Context, dispenserFetcher PluginDispenserFetcher) (Connector, error) {
	// Source.Open and Destination.Open write i.connector while holding the
	// write lock, so this read takes the read lock. It is released before the
	// dispense below: nothing here needs the field to stay unchanged, and
	// holding it would deadlock a caller that goes on to OnDelete, which takes
	// the write lock itself.
	i.RLock()
	running := i.connector != nil
	i.RUnlock()
	if running {
		// connector is already running, might be a bug where an old connector is stuck
		// Invariant: errors.Is(err, ErrConnectorRunning) still holds — sentinel
		// wrapped, ConduitError adds the code.
		err := conduiterr.Wrap(CodeConnectorRunning, "connector is running", ErrConnectorRunning)
		err.Suggestion = "wait for the current connector operation to finish, or restart the pipeline"
		return nil, err
	}

	pluginDispenser, err := dispenserFetcher.NewDispenser(i.logger, i.Plugin, i.ID)
	if err != nil {
		return nil, cerrors.Errorf("failed to get plugin dispenser: %w", err)
	}

	switch i.Type {
	case TypeSource:
		errs := make(chan error)
		return &Source{
			Instance:    i,
			dispenser:   pluginDispenser,
			errs:        errs,
			persistErrs: newPersistErrReporter(errs),
			// Never nil: Teardown (FinalizeAckRelease) can run after a failed
			// Open (#3446).
			ackWake: make(chan struct{}),
		}, nil
	case TypeDestination:
		return &Destination{
			Instance:  i,
			dispenser: pluginDispenser,
			errs:      make(chan error),
		}, nil
	default:
		return nil, ErrInvalidConnectorType
	}
}

// Close delivers the plugin's "deleted" lifecycle hook, which releases what
// the connector created outside Conduit (the Postgres source drops its
// replication slot, for example), and closes the instance's inspector once
// the hook is done.
//
// Invariant 3 (#3058): a caller that is deleting the connector must call
// Close BEFORE it removes the stored record, and must keep that record when
// Close returns an error. The hook is the only way Conduit can release the
// external resource; once the record is gone there is nothing left to retry
// the hook from, so the resource is orphaned with no way to clean it up
// through Conduit — a replication slot left behind keeps retaining WAL until
// someone drops it by hand. Service.Delete is that caller.
//
// Retry semantics: Close may be called again after it failed, and a caller
// that kept the record is expected to, once the cause is fixed. The plugin
// may have run part of its hook before failing, so a plugin's "deleted"
// handler has to tolerate being called twice. A plugin that received the
// event at all, whether it succeeded or not, leaves the instance marked (see
// Instance.deleteHookRan), so an instance that is restored instead of deleted
// refuses to start (CheckStartable).
//
// A connector that never started created nothing outside Conduit: Close runs
// no hook for it and dispenses no plugin, so a missing plugin binary cannot
// make such a connector undeletable.
func (i *Instance) Close(ctx context.Context, dispenserFetcher PluginDispenserFetcher) error {
	// The read lock is released before newConnector, which takes it itself,
	// and before OnDelete, which takes the write lock.
	//
	// The running check is part of the condition on purpose: a connector with
	// empty settings triggers no lifecycle event, so LastActiveConfig.Settings
	// stays nil while Open still sets i.connector. A shortcut keyed on the
	// settings alone would skip newConnector's ErrConnectorRunning check and
	// let the caller remove the record from under a live plugin.
	// Invariant 3 (#3813): a LastActiveConfig write that outlived its Open
	// would put the record back after the delete removed it. Refused even
	// with force: force skips the plugin's hook, not the store's consistency.
	// The check and the deleting mark are one critical section, so no start
	// can begin a write between them (see checkActiveConfigWrite).
	i.Lock()
	pendingErr := i.checkActiveConfigWrite()
	if pendingErr == nil {
		i.deleting = true
	}
	i.Unlock()
	// guard: connector-close-refuses-pending-active-config tests=^TestInstance_Close_RefusedWhileActiveConfigWritePending$
	if pendingErr != nil {
		return pendingErr
	}

	i.RLock()
	neverStarted := i.LastActiveConfig.Settings == nil && i.connector == nil
	i.RUnlock()
	// guard: connector-close-skips-plugin-only-when-never-started tests=^TestService_Delete_NeverStartedNeedsNoPlugin$
	if neverStarted {
		i.inspector.Close()
		return nil
	}

	conn, err := i.newConnector(ctx, dispenserFetcher)
	if err != nil {
		return err
	}
	err = conn.OnDelete(ctx)
	if err != nil {
		return err
	}

	// Only now: a delete that was refused leaves the connector in place, and
	// its inspection sessions with it.
	i.inspector.Close()
	return nil
}
