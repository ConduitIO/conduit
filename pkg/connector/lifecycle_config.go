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

package connector

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Lifecycle events and LastActiveConfig (#3813).
//
// Whether Open delivers the "created" lifecycle event is decided by one stored
// field: a connector with no LastActiveConfig is new. Connectors read the
// event as "first run ever" (a Kinesis source with startFromLatest starts at
// the tip of the stream on it, and refuses to on any later start without a
// position), so delivering it twice can skip records.
//
// Two rules keep it to one delivery per connector:
//
//  1. Open makes LastActiveConfig durable before the plugin is opened: it
//     writes it through the persister, flushes, and waits for the commit
//     (persistActiveConfig). A failed write fails Open and the plugin never
//     opens. A crash between the event and the commit only repeats the event
//     before the plugin has read anything, which is still a first start.
//  2. A source that has no LastActiveConfig but has a stored position is not
//     new (it was created before lifecycle events existed, its plugin did not
//     implement them, or its position was imported). It does not get the
//     event; LastActiveConfig is backfilled with the current config instead
//     (sourceHasStoredProgress decides; see there).

// CodeConnectorLifecycleStateUnknown is raised when a source's stored state is
// not a source position Conduit can read. Open cannot tell whether the
// connector is new (its plugin gets the "created" lifecycle event) or already
// ran (it must not), nor where to open the plugin, so it refuses to start the
// connector instead of guessing or panicking (#3813).
var CodeConnectorLifecycleStateUnknown = conduiterr.Register("connector.lifecycle_state_unknown", codes.FailedPrecondition)

// sourceStateOf returns the source's stored state as a SourceState: the zero
// value when there is none, and a CodeConnectorLifecycleStateUnknown error for
// any type that is not a SourceState (fail closed: never a guess, never a
// panic on a type assertion).
func sourceStateOf(inst *Instance) (SourceState, error) {
	switch st := inst.State.(type) {
	case nil:
		return SourceState{}, nil
	case SourceState:
		return st, nil
	case *SourceState:
		if st == nil {
			return SourceState{}, nil
		}
		return *st, nil
	default:
		ce := conduiterr.New(CodeConnectorLifecycleStateUnknown, fmt.Sprintf(
			"source connector %q (plugin %q, pipeline %q) has stored state of unknown type %T; "+
				"cannot tell whether it is new or already ran, or where to resume it, refusing to start it",
			inst.ID, inst.Plugin, inst.PipelineID, inst.State,
		))
		ce.Suggestion = "see docs/operations/connector-lifecycle-state-unknown.md; the stored state was not written by this " +
			"version of Conduit, so check the store for corruption or a downgrade before deleting and recreating the connector"
		return SourceState{}, ce
	}
}

// sourceHasStoredProgress reports whether a source's stored state shows it
// already ran: it holds a non-empty position. It is the rule Open uses for a
// source with no LastActiveConfig, and the same one provisioning uses to tell
// whether a plan drops a position (hasStoredPosition).
//
// A non-empty position means the plugin will be opened at that position, so
// it is not a first start and must not be told it is one. No state, or a
// SourceState with an empty position, means the plugin is opened with no
// position, which is what a new connector sees, so the "created" event is
// consistent with what the plugin does next. Any other state type cannot be
// decided and is an error (sourceStateOf).
func sourceHasStoredProgress(inst *Instance) (bool, error) {
	st, err := sourceStateOf(inst)
	if err != nil {
		return false, err
	}
	return len(st.Position) > 0, nil
}

// DefaultActiveConfigPersistTimeout bounds how long Open waits for the
// LastActiveConfig write before it gives up and fails without opening the
// plugin. Open holds the instance's write lock while it waits, so the wait
// must end even when Open's context has no deadline and the store hangs.
const DefaultActiveConfigPersistTimeout = 30 * time.Second

// persistActiveConfig makes the instance's current Config its
// LastActiveConfig and returns once that write is committed to the store
// (durable, see Persister.writeAttempt).
//
// The whole write runs in its own goroutine: Persist (which takes the
// persister's lock, and on a hung store waits behind a flush that holds it),
// the Flush, and the wait for this connector's commit. Open waits for that
// goroutine, for ctx, or for DefaultActiveConfigPersistTimeout
// (activeConfigPersistTimeout in tests), whichever comes first, so it never
// blocks unbounded while it holds the instance's write lock (Stop and the
// API's plugin calls take it too). On main, Open called Persist inline under
// that lock and hung the same way; this bounds it.
//
// Memory follows the store, never runs ahead of it:
//
//   - LastActiveConfig is set before the write, and only the write's own
//     goroutine puts the previous value back, once the write is known to have
//     failed. A write still in flight after Open gave up keeps the new value
//     in memory, which is the value it will store if it lands, so the snapshot
//     the persister takes whenever it gets its lock is never stale.
//   - While a write is in flight, the instance refuses to start
//     (checkActiveConfigWrite) and to be deleted (Close): a start would see
//     LastActiveConfig already set, deliver no event and open the plugin
//     without a durable record; a delete would remove the record that the
//     late write then puts back. Both refuse with
//     CodeConnectorStatePersistFailed until the write ends, either way.
//
// It must be called with the instance's write lock held and the connector not
// running, after checkActiveConfigWrite returned nil: nothing else may Persist
// this instance in between, because the persister keeps one pending write per
// connector and a later Persist would replace this one's callback.
func (i *Instance) persistActiveConfig(ctx context.Context) error {
	// Read the previous value and set the new one in one critical section, so
	// both are ordered with every other writer and with Snapshot readers.
	var prev, set Config
	var normalized, wasPending bool
	i.mutate(func() {
		prev = i.LastActiveConfig
		wasPending = i.FirstStartPending
		// Invariant 3 (#3816): the start is recorded below, so the connector
		// is no longer pending; a record that stayed pending would read as
		// unstarted again and repeat "created".
		// guard: connector-active-config-clears-first-start-pending tests=^TestSource_Open_PendingWriteFails_StaysPending$
		i.FirstStartPending = false
		// A start with no settings is recorded with an empty map, in Config
		// as well as in LastActiveConfig (#3816): nil LastActiveConfig
		// settings mean "never started", and an older Conduit that reads
		// an empty LastActiveConfig next to a nil Config sends "deleted" at
		// the next start, which can make a plugin drop what its position
		// depends on.
		if i.Config.Settings == nil {
			i.Config.Settings = map[string]string{}
			normalized = true
		}
		i.LastActiveConfig = i.Config
		set = i.LastActiveConfig
	})

	timeout := i.activeConfigPersistTimeout
	if timeout <= 0 {
		timeout = DefaultActiveConfigPersistTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	finished := make(chan struct{})
	var result error // written by the goroutine before it closes finished
	i.activeConfigWrite = finished
	go func() {
		defer close(finished)
		result = i.writeActiveConfig(prev, set, normalized, wasPending)
	}()

	var err error
	select {
	case <-finished:
		err = result
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		// Invariant 3 (#3813): fail closed, the plugin is not opened without
		// the durable write. The bound covers the whole write, Persist
		// included, so a hung store cannot hold Open (and the instance lock).
		// guard: connector-active-config-wait-bounded tests=^TestSource_Open_ActiveConfigWaitBoundedBehindHungFlush$
		err = context.DeadlineExceeded
	}
	if err == nil {
		return nil
	}
	if _, ok := conduiterr.Get(err); ok {
		return cerrors.Errorf("could not durably record the connector's active config before opening the plugin: %w", err)
	}
	ce := conduiterr.Wrap(CodeConnectorStatePersistFailed,
		"could not durably record the connector's active config before opening the plugin: "+err.Error(), err)
	ce.Suggestion = statePersistSuggestion
	return ce
}

// writeActiveConfig is persistActiveConfig's write: it queues the instance,
// flushes, and waits for this connector's outcome. On failure it puts prev
// back in memory, unless something else replaced set meanwhile. It may run
// long after Open gave up; it takes no instance lock.
func (i *Instance) writeActiveConfig(prev, set Config, normalized, wasPending bool) error {
	done := make(chan error, 1) // buffered: the callback must never block the persister
	// A detached context, as Teardown and ConnectorStopped do: the flush
	// carries other connectors' writes, and a canceled ctx would fail theirs
	// too on a ctx-aware store (TestSource_Teardown_CanceledCtxDoesNotFailSharedBatch).
	err := i.persister.Persist(context.Background(), i, 1, func(err error) { done <- err })
	if err == nil {
		i.persister.Flush(context.Background())
		err = <-done
	}
	if err != nil {
		// Invariant 3 (#3813): memory must not claim a LastActiveConfig the
		// store does not hold, or the next Open in this process skips the
		// durable write and a crash after it repeats the "created" event.
		// guard: connector-active-config-restored-on-failure tests=^TestSource_Open_ActiveConfigPersistFails_RetriesOnNextOpen$
		i.mutate(func() {
			if configEqual(i.LastActiveConfig, set) {
				i.LastActiveConfig = prev
				i.FirstStartPending = wasPending
				if normalized && configEqual(i.Config, set) {
					i.Config.Settings = nil // as the store still holds it
				}
			}
		})
	}
	return err
}

// checkActiveConfigWrite returns an error if a LastActiveConfig write must not
// start or the instance must not be deleted now: CodeConnectorDeleting once
// Close has marked the instance as deleting, and
// CodeConnectorStatePersistFailed while an earlier Open's write is still in
// flight (it outlived that Open's bound). It returns nil otherwise. Callers
// hold the instance's write lock, which orders it with persistActiveConfig
// setting activeConfigWrite and with Close setting deleting.
func (i *Instance) checkActiveConfigWrite() error {
	// Invariant 3 (#3813): a write that starts after Close passed its check
	// would commit LastActiveConfig, with the settings in it, after the
	// delete removed the record, and bring the record back.
	// guard: connector-active-config-refused-while-deleting tests=^TestInstance_Close_ThenOpen_RefusedAndNothingStored$
	if i.deleting {
		ce := conduiterr.Wrap(CodeConnectorDeleting, fmt.Sprintf(
			"connector %q is being deleted; refusing to start or delete it again", i.ID), errActiveConfigBusy)
		ce.Suggestion = "wait for the delete to finish; if it failed, the connector can be started again"
		return ce
	}
	if i.activeConfigWrite == nil {
		return nil
	}
	select {
	case <-i.activeConfigWrite:
		i.activeConfigWrite = nil
		return nil
	default:
	}
	ce := conduiterr.Wrap(CodeConnectorStatePersistFailed, fmt.Sprintf(
		"connector %q: the write of its active config from an earlier start is still pending on the state store; "+
			"refusing to start or delete it until that write ends", i.ID), errActiveConfigBusy)
	ce.Suggestion = statePersistSuggestion
	return ce
}

// errActiveConfigBusy is the cause of every refusal checkActiveConfigWrite
// returns. Service.Delete matches it to return the refusal even when the
// delete is forced: force skips the plugin's hook, never this check.
var errActiveConfigBusy = cerrors.New("connector has a pending active config write or is being deleted")

// clearDeleting undoes Close's deleting mark, for a delete that failed or was
// rolled back.
func (i *Instance) clearDeleting() {
	i.Lock()
	i.deleting = false
	i.Unlock()
}

// eventSettings returns the settings a start compares with the
// LastActiveConfig to decide the lifecycle event: the config's own, or an
// empty map when the connector has started before (last is non-nil) and its
// config has none, so that the empty map activeConfigOf recorded for it
// compares equal and no event is sent. A nil result with a nil last means a
// connector with no settings that never started: no event, as before.
func eventSettings(last, current map[string]string) map[string]string {
	if current == nil && last != nil {
		return map[string]string{}
	}
	return current
}

// configEqual reports whether a and b have the same name and settings.
func configEqual(a, b Config) bool {
	return a.Name == b.Name && maps.Equal(a.Settings, b.Settings) && (a.Settings == nil) == (b.Settings == nil)
}
