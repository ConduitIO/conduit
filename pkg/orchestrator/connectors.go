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

package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/conduitio/conduit-commons/rollback"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/inspector"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/google/uuid"
)

type ConnectorOrchestrator base

func (c *ConnectorOrchestrator) Inspect(ctx context.Context, id string) (*inspector.Session, error) {
	// The live instance, not Get's snapshot: only it has an inspector.
	conn, err := c.connectors.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return conn.Inspect(ctx), nil
}

func (c *ConnectorOrchestrator) Create(
	ctx context.Context,
	t connector.Type,
	plugin string,
	pipelineID string,
	config connector.Config,
) (*connector.Instance, error) {
	// Unlocked read: it refuses early, before Validate starts a plugin process.
	// What the write acts on is read again under the write lock (#2992).
	pl, err := getPipelineSnapshot(ctx, c.pipelines, pipelineID)
	if err != nil {
		return nil, cerrors.Errorf("couldn't get pipeline: %w", err)
	}
	if err := c.refuseConnectorAdd(pl); err != nil {
		return nil, err
	}
	// Invariant 2: admitted by run liveness, not status (#2899 item 2): a
	// starting or recovering run counts.
	if c.lifecycle.IsActive(pl.ID) {
		// Invariant: errors.Is(err, ErrPipelineRunning) still holds — sentinel
		// wrapped, ConduitError adds the code.
		return nil, pipelineRunningErr("cannot create connector: " + pipeline.ErrPipelineRunning.Error())
	}

	// Nothing is stored yet, so "***" (the API's redaction placeholder) has
	// no value to keep; storing it literally would break the setting (#2913).
	if err := RefuseRedactedSettings(config.Settings, "/config/settings"); err != nil {
		return nil, err
	}

	err = c.Validate(ctx, t, plugin, config)
	if err != nil {
		return nil, err
	}

	// #2992: the write lock is declared first, so it is released last, after the
	// transaction, the rollback and the mutation mark. Validate may start a
	// plugin process, so it ran before the lock.
	var hold writeHold
	defer hold.release()
	var mark mutationMark
	defer mark.release()
	var r rollback.R
	defer r.MustExecute()

	// guard: orchestrator-write-lock-connectors-create tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(c), pipelineID, "connectors.Create")
	if err != nil {
		return nil, err
	}

	// The transaction is opened after the lock: one begun before the wait could
	// act on the state from before it.
	txn, ctx, err := c.db.NewTransaction(ctx, true)
	if err != nil {
		return nil, cerrors.Errorf("could not create db transaction: %w", err)
	}
	r.AppendPure(txn.Discard)

	// The pipeline may have been deleted while this call waited. Creating the
	// connector first and failing at AddConnector would rely on the rollback to
	// remove it; refuse before anything is written.
	// guard: orchestrator-recheck-connectors-create tests=^TestConfigWrites_Recheck$
	pl, err = getPipelineSnapshot(ctx, c.pipelines, pipelineID)
	if err != nil {
		return nil, cerrors.Errorf("couldn't get pipeline: %w", err)
	}
	if err := c.refuseConnectorAdd(pl); err != nil {
		return nil, err
	}

	// #2961: the early IsActive test above is the early refusal; this is the
	// authoritative one, atomic with the mark that excludes Start until the
	// writes finish.
	if err := mark.acquire(c.lifecycle, pl.ID, "cannot create connector: "+pipeline.ErrPipelineRunning.Error()); err != nil {
		return nil, err
	}

	conn, err := c.connectors.Create(ctx, uuid.NewString(), t, plugin, pl.ID, config, connector.ProvisionTypeAPI)
	if err != nil {
		return nil, err
	}
	// Invariant 5 (#3643): the rollbacks of this transaction's writes only
	// touch memory. txn.Commit discards the transaction even when it fails, so
	// by the time they run a write issued through ctx is rejected (badger:
	// ErrDiscardedTxn), the callback fails and rollback.R.MustExecute panics.
	// Forget drops the instance from memory (the connector never started, so
	// there is no deletion hook to run) and txn.Discard drops the staged record.
	// guard: connector-create-rollback-forget tests=^TestConnectorOrchestrator_Create_CommitFailure
	r.Append(func() error { return c.connectors.Forget(ctx, conn.ID) })

	// Captured before AddConnector, which appends to this very slice.
	prevConnectorIDs := slices.Clone(pl.ConnectorIDs)
	prevUpdatedAt := pl.UpdatedAt
	_, err = c.pipelines.AddConnector(ctx, pl.ID, conn.ID)
	if err != nil {
		return nil, cerrors.Errorf("couldn't add connector %v to pipeline %v: %w", conn.ID, pl.ID, err)
	}
	// guard: connector-create-rollback-pipeline-ids tests=^TestConnectorOrchestrator_Create_CommitFailure
	r.Append(func() error {
		return c.pipelines.RestoreConnectorIDs(ctx, pl.ID, prevConnectorIDs, prevUpdatedAt)
	})

	err = txn.Commit()
	if err != nil {
		return nil, commitFailedErr(err)
	}

	r.Skip()
	// The live instance stays in the service; the caller gets a copy (#3651).
	// guard: orchestrator-connectors-create-snapshot tests=^TestAPIReads_ReturnSnapshots$
	conn = conn.Snapshot()
	return conn, nil
}

// refuseConnectorAdd refuses to add a connector to a pipeline a config file owns.
func (c *ConnectorOrchestrator) refuseConnectorAdd(pl *pipeline.Instance) error {
	if pl.ProvisionedBy != pipeline.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return immutableProvisionedByConfigErr(fmt.Sprintf("cannot add a connector to the pipeline %q", pl.ID))
	}
	return nil
}

// List returns a snapshot of every connector, keyed by ID (#3651). The API
// reads the result field by field while writes on any pipeline change the live
// instances, so it must not hold them: see connector.Instance.Snapshot.
func (c *ConnectorOrchestrator) List(ctx context.Context) map[string]*connector.Instance {
	live := c.connectors.List(ctx)
	out := make(map[string]*connector.Instance, len(live))
	for id, conn := range live {
		// guard: orchestrator-connectors-list-snapshot tests=^TestAPIReads_ReturnSnapshots$
		conn = conn.Snapshot()
		out[id] = conn
	}
	return out
}

// Get returns a snapshot of the connector (#3651), see List.
func (c *ConnectorOrchestrator) Get(ctx context.Context, id string) (*connector.Instance, error) {
	conn, err := c.connectors.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// guard: orchestrator-connectors-get-snapshot tests=^TestAPIReads_ReturnSnapshots$
	conn = conn.Snapshot()
	return conn, nil
}

func (c *ConnectorOrchestrator) Delete(ctx context.Context, id string) error {
	// Unlocked read: it finds the pipeline whose lock to take. A connector never
	// moves between pipelines, so the key is stable (#2992).
	conn, err := c.connectors.Get(ctx, id)
	if err != nil {
		return err
	}

	var hold writeHold
	defer hold.release()
	var mark mutationMark
	defer mark.release()
	var r rollback.R
	defer r.MustExecute()

	// guard: orchestrator-write-lock-connectors-delete tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(c), conn.PipelineID, "connectors.Delete")
	if err != nil {
		return err
	}

	txn, ctx, err := c.db.NewTransaction(ctx, true)
	if err != nil {
		return cerrors.Errorf("could not create db transaction: %w", err)
	}
	r.AppendPure(txn.Discard)

	// A Processors.Create under this connector may have finished, or the
	// connector may have been replaced, while this call waited: the attached
	// processors tested below are the ones there now.
	// guard: orchestrator-recheck-connectors-delete tests=^TestConfigWrites_Recheck$
	conn, err = c.connectors.Get(ctx, id)
	if err != nil {
		return err
	}
	if conn.ProvisionedBy != connector.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return immutableProvisionedByConfigErr(fmt.Sprintf("connector %q cannot be deleted", conn.ID))
	}
	if len(conn.Snapshot().ProcessorIDs) != 0 {
		// Invariant: errors.Is(err, ErrConnectorHasProcessorsAttached) still holds —
		// sentinel wrapped, ConduitError adds the code.
		err := conduiterr.Wrap(CodeConnectorHasProcessorsAttached, ErrConnectorHasProcessorsAttached.Error(), ErrConnectorHasProcessorsAttached)
		err.Suggestion = "remove the connector's processors first, then delete the connector"
		return err
	}
	pl, err := getPipelineSnapshot(ctx, c.pipelines, conn.PipelineID)
	if err != nil {
		return err
	}
	// Invariant 2: admitted by run liveness, not status (#2899 item 2): a
	// starting or recovering run counts.
	// #2961: the check and the mark are one step under the lifecycle's
	// admission lock; Start is refused until the delete is written.
	if err := mark.acquire(c.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return err
	}
	err = c.connectors.Delete(ctx, id, c.connectorPlugins)
	if err != nil {
		return err
	}
	// Invariant 2 (#3137): roll back by putting the same instance back, not a
	// fresh one, position included. If Delete already ran the plugin's delete
	// hook, which may have released what the position points into, the
	// instance stays marked and its next start is refused with
	// connector.delete_hook_ran (invariant 3: fail closed). ctx carries txn,
	// so Restore only touches memory: the transaction is discarded and the
	// store keeps the original record.
	r.Append(func() error {
		return c.connectors.Restore(ctx, conn)
	})
	// Captured before RemoveConnector, which shifts the elements of this very
	// slice in place: reading it afterwards would give the already-mutated list.
	prevConnectorIDs := slices.Clone(pl.ConnectorIDs)
	prevUpdatedAt := pl.UpdatedAt
	_, err = c.pipelines.RemoveConnector(ctx, pl.ID, id)
	if err != nil {
		return err
	}
	// Invariant 5: roll back the pipeline in memory and let txn.Discard revert
	// the store. Rollbacks run LIFO, so this runs before the Discard appended
	// above — but txn.Commit discards the transaction even when it fails, so by
	// then any write issued through ctx is rejected (badger: ErrDiscardedTxn).
	// AddConnector writes to the store, so using it here made the rollback
	// callback fail and rollback.R.MustExecute panic on an ordinary connector
	// delete whose commit failed. RestoreConnectorIDs skips the store write
	// inside a transaction and puts back the whole prior list, order included.
	r.Append(func() error {
		return c.pipelines.RestoreConnectorIDs(ctx, pl.ID, prevConnectorIDs, prevUpdatedAt)
	})
	err = txn.Commit()
	if err != nil {
		return commitFailedErr(err)
	}
	r.Skip()
	return nil
}

func (c *ConnectorOrchestrator) Update(ctx context.Context, id string, plugin string, config connector.Config) (*connector.Instance, error) {
	// Unlocked read: it finds the pipeline whose lock to take and refuses early,
	// before Validate starts a plugin process (#2992).
	conn, err := c.connectors.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if conn.ProvisionedBy != connector.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("connector %q cannot be updated", conn.ID))
	}
	pl, err := getPipelineSnapshot(ctx, c.pipelines, conn.PipelineID)
	if err != nil {
		return nil, err
	}
	// Invariant 2: admitted by run liveness, not status (#2899 item 2): a
	// starting or recovering run counts.
	if c.lifecycle.IsActive(pl.ID) {
		// Invariant: errors.Is(err, ErrPipelineRunning) still holds — sentinel
		// wrapped, ConduitError adds the code.
		return nil, pipelineRunningErr(pipeline.ErrPipelineRunning.Error())
	}

	// What an update stores is derived from what is stored now (an omitted
	// plugin, a "***" setting). Derive it, validate it, and redo the derivation
	// under the lock below: a difference means another write got in between.
	requestedPlugin, requestedSettings := plugin, config.Settings
	preparedPlugin, preparedSettings, err := prepareConnectorUpdate(conn, requestedPlugin, requestedSettings)
	if err != nil {
		return nil, err
	}
	config.Settings = preparedSettings

	// Validate against the plugin that will be stored, not the one being
	// replaced: validating against the old one let a plugin change through
	// unchecked, and made a connector whose stored plugin was already empty
	// impossible to repair.
	err = c.Validate(ctx, conn.Type, preparedPlugin, config)
	if err != nil {
		return nil, err
	}

	// #2961: Validate may start a plugin process, so it runs before the lock
	// and the mark (#2992: the write lock is never held across it).
	var hold writeHold
	defer hold.release()
	var mark mutationMark
	defer mark.release()
	var r rollback.R
	defer r.MustExecute()

	// guard: orchestrator-write-lock-connectors-update tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(c), pl.ID, "connectors.Update")
	if err != nil {
		return nil, err
	}

	txn, ctx, err := c.db.NewTransaction(ctx, true)
	if err != nil {
		return nil, cerrors.Errorf("could not create db transaction: %w", err)
	}
	r.AppendPure(txn.Discard)

	conn, err = c.connectors.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if conn.ProvisionedBy != connector.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("connector %q cannot be updated", conn.ID))
	}
	// What was validated must be what is stored (see above).
	currentPlugin, currentSettings, err := prepareConnectorUpdate(conn, requestedPlugin, requestedSettings)
	if err != nil {
		return nil, err
	}
	if currentPlugin != preparedPlugin || !maps.Equal(currentSettings, preparedSettings) {
		return nil, staleValidationErr("connectors.Update", fmt.Sprintf("connector %q", conn.ID))
	}
	// #2961: the early IsActive test above is the early refusal, this the
	// authoritative one.
	if err := mark.acquire(c.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return nil, err
	}

	old := conn.Snapshot()
	oldPlugin, oldConfig, oldUpdatedAt := old.Plugin, old.Config, old.UpdatedAt
	conn, err = c.connectors.Update(ctx, id, preparedPlugin, config)
	if err != nil {
		return nil, err
	}
	// Invariant 5 (#3643): roll back the instance in memory and let
	// txn.Discard revert the store. txn.Commit discards the transaction even
	// when it fails, so by the time this runs a write issued through ctx is
	// rejected (badger: ErrDiscardedTxn). Calling Update here made the
	// rollback callback fail and rollback.R.MustExecute panic on an ordinary
	// update whose commit failed. RestoreConfig skips the store write inside a
	// transaction and puts back the plugin, config and update time.
	// guard: connector-update-rollback-restore-config tests=^TestConnectorOrchestrator_Update_CommitFailure
	r.Append(func() error {
		return c.connectors.RestoreConfig(ctx, id, oldPlugin, oldConfig, oldUpdatedAt)
	})
	err = txn.Commit()
	if err != nil {
		return nil, commitFailedErr(err)
	}
	r.Skip()
	// guard: orchestrator-connectors-update-snapshot tests=^TestAPIReads_ReturnSnapshots$
	conn = conn.Snapshot()
	return conn, nil
}

// prepareConnectorUpdate derives what an update of conn stores from what the
// request names and what is stored: an omitted plugin keeps the stored one,
// and a "***" setting keeps the stored value.
func prepareConnectorUpdate(live *connector.Instance, plugin string, settings map[string]string) (string, map[string]string, error) {
	// A snapshot: the first call runs before the write lock, so another write
	// to this connector may be changing it (#3651).
	conn := live.Snapshot()
	// An omitted plugin keeps the stored one. Without this, a request that
	// leaves "plugin" out stored an empty plugin, and the connector could be
	// neither started nor updated again.
	plugin, err := effectiveUpdatePlugin(conn.Plugin, plugin)
	if err != nil {
		return "", nil, err
	}
	// "***" (the API's redaction placeholder) keeps the stored value, so a
	// redacted GET -> UPDATE round trip does not overwrite credentials (#2913).
	// Before Validate, so the plugin validates the real values.
	settings, err = restoreRedactedSettingsForPlugin(conn.Plugin, plugin, conn.Config.Settings, settings, "/config/settings")
	if err != nil {
		return "", nil, err
	}
	return plugin, settings, nil
}

func (c *ConnectorOrchestrator) Validate(
	ctx context.Context,
	t connector.Type,
	plugin string,
	config connector.Config,
) error {
	// The plugin validates the text it will get at runtime, where the "$$"
	// escape is already a literal "$" (a Go template written {{ $$x }} is
	// {{ $x }} by then). References are not expanded here: validation must not
	// read the environment. The stored settings keep the escape.
	settings := env.CollapseSettingEscapes(config.Settings)
	var err error
	switch t {
	case connector.TypeSource:
		err = c.connectorPlugins.ValidateSourceConfig(ctx, plugin, settings)
	case connector.TypeDestination:
		err = c.connectorPlugins.ValidateDestinationConfig(ctx, plugin, settings)
	default:
		return cerrors.New("invalid connector type")
	}

	if err != nil {
		return cerrors.Errorf("invalid connector config: %w", err)
	}

	return nil
}
