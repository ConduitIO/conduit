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

// CodeConnectorLifecycleStateUnknown is raised when a source with no
// LastActiveConfig holds stored state of a type Conduit does not know, so
// Open cannot tell whether the connector is new (and its plugin gets the
// "created" lifecycle event) or already ran (and must not). Open refuses to
// start the connector instead of guessing (#3813).
var CodeConnectorLifecycleStateUnknown = conduiterr.Register("connector.lifecycle_state_unknown", codes.FailedPrecondition)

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
// decided and is an error (fail closed, never a guess).
func sourceHasStoredProgress(inst *Instance) (bool, error) {
	switch st := inst.State.(type) {
	case nil:
		return false, nil
	case SourceState:
		return len(st.Position) > 0, nil
	case *SourceState:
		return st != nil && len(st.Position) > 0, nil
	default:
		ce := conduiterr.New(CodeConnectorLifecycleStateUnknown, fmt.Sprintf(
			"source connector %q (plugin %q, pipeline %q) has no last active config and stored state of unknown type %T; "+
				"cannot tell whether it is new or already ran, refusing to start it",
			inst.ID, inst.Plugin, inst.PipelineID, inst.State,
		))
		ce.Suggestion = "see docs/operations/connector-lifecycle-state-unknown.md; the stored state was not written by this " +
			"version of Conduit, so check the store for corruption or a downgrade before deleting and recreating the connector"
		return false, ce
	}
}

// persistActiveConfig makes the instance's current Config its
// LastActiveConfig and returns once that write is committed to the store
// (durable, see Persister.writeAttempt). On any failure, including ctx ending
// first, it puts the previous LastActiveConfig back in memory and returns the
// error, so the next Open in this process decides from what is stored, not
// from a value that never reached the store.
//
// It must be called with the instance's write lock held and the connector not
// running: nothing else may Persist this instance in between, because the
// persister keeps one pending write per connector and a later Persist would
// replace this one's callback.
//
// A failure leaves no partial state: the store holds either the previous
// record or the whole new one. If ctx ends after the write was queued, the
// write can still land later. That stores the LastActiveConfig of an event
// that was delivered, which is the record the next start needs.
func (i *Instance) persistActiveConfig(ctx context.Context) error {
	prev := i.LastActiveConfig
	i.markConfigActive()

	done := make(chan error, 1) // buffered: the callback must never block the persister
	err := i.persister.Persist(ctx, i, 1, func(err error) { done <- err })
	if err == nil {
		// A detached context, as Teardown and ConnectorStopped do: the flush
		// carries other connectors' writes, and a canceled ctx must not fail
		// them on a ctx-aware store. In its own goroutine because Flush waits,
		// unconditionally, for a flush that is already running; on a stuck
		// store ctx must still be able to end Open.
		go i.persister.Flush(context.Background()) //nolint:gosec // the flush is the persister's shared background write; it must outlive ctx
		select {
		case err = <-done:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		// Invariant 3 (#3813): memory must not claim a LastActiveConfig the
		// store does not hold, or the next Open in this process skips the
		// durable write and a crash after it repeats the "created" event.
		// guard: connector-active-config-restored-on-failure tests=^TestSource_Open_ActiveConfigPersistFails_RetriesOnNextOpen$
		i.mutate(func() { i.LastActiveConfig = prev })
		return cerrors.Errorf("could not durably record the connector's active config before opening the plugin: %w", err)
	}
	return nil
}
