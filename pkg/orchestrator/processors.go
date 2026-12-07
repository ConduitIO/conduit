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
	"slices"

	"github.com/conduitio/conduit-commons/rollback"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/inspector"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/google/uuid"
)

type ProcessorOrchestrator base

func (p *ProcessorOrchestrator) Create(
	ctx context.Context,
	plugin string,
	parent processor.Parent,
	cfg processor.Config,
	cond string,
) (*processor.Instance, error) {
	// Unlocked read: it finds the pipeline whose lock to take. A processor's
	// parent never moves between pipelines (#2992).
	pl, err := p.getProcessorsPipeline(ctx, parent)
	if err != nil {
		return nil, err
	}

	var hold writeHold
	defer hold.release()
	var mark mutationMark
	defer mark.release()
	var r rollback.R
	defer r.MustExecute()

	// guard: orchestrator-write-lock-processors-create tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(p), pl.ID, "processors.Create")
	if err != nil {
		return nil, err
	}

	txn, ctx, err := p.db.NewTransaction(ctx, true)
	if err != nil {
		return nil, cerrors.Errorf("could not create db transaction: %w", err)
	}
	r.AppendPure(txn.Discard)

	// The parent may have been deleted while this call waited: a processor
	// created under it then would have no parent (#2992).
	// guard: orchestrator-recheck-processors-create tests=^TestConfigWrites_Recheck$
	pl, err = p.getProcessorsPipeline(ctx, parent)
	if err != nil {
		return nil, err
	}

	// check if pipeline was provisioned by config
	if pl.ProvisionedBy != pipeline.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("cannot add a processor to the pipeline %q", pl.ID))
	}

	// Invariant 2: admitted by run liveness, not status (#2899 item 2): a
	// starting or recovering run counts.
	// #2961: the check and the mark are one step under the lifecycle's
	// admission lock; Start is refused until the processor is written.
	if err := mark.acquire(p.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return nil, err
	}

	// Nothing is stored yet, so "***" (the API's redaction placeholder) has
	// no value to keep; storing it literally would break the setting (#2913).
	if err := RefuseRedactedSettings(cfg.Settings, "/config/settings"); err != nil {
		return nil, err
	}

	// create processor and add to pipeline or connector
	proc, err := p.processors.Create(
		ctx,
		uuid.NewString(),
		plugin,
		parent,
		cfg,
		processor.ProvisionTypeAPI,
		cond,
	)
	if err != nil {
		return nil, err
	}
	// Invariant 5 (#3643): the rollbacks of this transaction's writes only
	// touch memory. txn.Commit discards the transaction even when it fails, so
	// by the time they run a write issued through ctx is rejected (badger:
	// ErrDiscardedTxn), the callback fails and rollback.R.MustExecute panics.
	// Forget drops the instance from memory and txn.Discard drops the staged
	// record.
	// guard: processor-create-rollback-forget tests=^TestProcessorOrchestrator_Create_CommitFailure
	r.Append(func() error { return p.processors.Forget(ctx, proc.ID) })

	switch parent.Type {
	case processor.ParentTypePipeline:
		// Captured before AddProcessor, which appends to this very slice.
		prevIDs := slices.Clone(pl.ProcessorIDs)
		prevUpdatedAt := pl.UpdatedAt
		_, err = p.pipelines.AddProcessor(ctx, pl.ID, proc.ID)
		if err != nil {
			return nil, cerrors.Errorf("could not add processor to pipeline: %w", err)
		}
		// guard: processor-create-rollback-pipeline-ids tests=^TestProcessorOrchestrator_Create_CommitFailure
		r.Append(func() error {
			return p.pipelines.RestoreProcessorIDs(ctx, pl.ID, prevIDs, prevUpdatedAt)
		})
	case processor.ParentTypeConnector:
		parentConn, err := p.connectors.Get(ctx, parent.ID)
		if err != nil {
			return nil, err
		}
		parentSnap := parentConn.Snapshot()
		prevIDs := parentSnap.ProcessorIDs
		prevUpdatedAt := parentSnap.UpdatedAt
		_, err = p.connectors.AddProcessor(ctx, parent.ID, proc.ID)
		if err != nil {
			return nil, cerrors.Errorf("could not add processor to connector: %w", err)
		}
		// guard: processor-create-rollback-connector-ids tests=^TestProcessorOrchestrator_Create_CommitFailure
		r.Append(func() error {
			return p.connectors.RestoreProcessorIDs(ctx, parent.ID, prevIDs, prevUpdatedAt)
		})
	default:
		// Invariant: errors.Is(err, ErrInvalidProcessorParentType) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, invalidProcessorParentTypeErr(fmt.Sprintf("%s: %s", ErrInvalidProcessorParentType, parent.Type))
	}

	// commit db transaction and skip rollback
	err = txn.Commit()
	if err != nil {
		return nil, commitFailedErr(err)
	}

	r.Skip() // skip rollback
	// The live instance stays in the service; the caller gets a copy (#3651).
	// guard: orchestrator-processors-create-snapshot tests=^TestAPIReads_ReturnSnapshots$
	proc = proc.Snapshot()
	return proc, err
}

// List returns a snapshot of every processor, keyed by ID (#3651). The API
// reads the result field by field while writes on any pipeline change the live
// instances, so it must not hold them: see processor.Instance.Snapshot.
func (p *ProcessorOrchestrator) List(ctx context.Context) map[string]*processor.Instance {
	live := p.processors.List(ctx)
	out := make(map[string]*processor.Instance, len(live))
	for id, proc := range live {
		// guard: orchestrator-processors-list-snapshot tests=^TestAPIReads_ReturnSnapshots$
		proc = proc.Snapshot()
		out[id] = proc
	}
	return out
}

func (p *ProcessorOrchestrator) InspectIn(
	ctx context.Context,
	id string,
) (*inspector.Session, error) {
	// The live instance, not Get's snapshot: only it has inspectors.
	proc, err := p.processors.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return proc.InspectIn(ctx, proc.ID), nil
}

func (p *ProcessorOrchestrator) InspectOut(
	ctx context.Context,
	id string,
) (*inspector.Session, error) {
	// The live instance, not Get's snapshot: only it has inspectors.
	proc, err := p.processors.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return proc.InspectOut(ctx, proc.ID), nil
}

// Get returns a snapshot of the processor (#3651), see List.
func (p *ProcessorOrchestrator) Get(ctx context.Context, id string) (*processor.Instance, error) {
	proc, err := p.processors.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// guard: orchestrator-processors-get-snapshot tests=^TestAPIReads_ReturnSnapshots$
	proc = proc.Snapshot()
	return proc, nil
}

func (p *ProcessorOrchestrator) Update(ctx context.Context, id string, plugin string, cfg processor.Config) (*processor.Instance, error) {
	// Unlocked reads: they find the pipeline whose lock to take (#2992).
	proc, err := p.processors.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// Early refusal: a config-owned processor is refused whatever its pipeline.
	// Checked again under the lock.
	if proc.ProvisionedBy != processor.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("processor %q cannot be updated", proc.ID))
	}
	pl, err := p.getProcessorsPipeline(ctx, proc.Parent)
	if err != nil {
		return nil, err
	}

	var hold writeHold
	defer hold.release()
	var mark mutationMark
	defer mark.release()
	var r rollback.R
	defer r.MustExecute()

	// guard: orchestrator-write-lock-processors-update tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(p), pl.ID, "processors.Update")
	if err != nil {
		return nil, err
	}

	txn, ctx, err := p.db.NewTransaction(ctx, true)
	if err != nil {
		return nil, cerrors.Errorf("could not create db transaction: %w", err)
	}
	r.AppendPure(txn.Discard)

	proc, err = p.processors.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// check if processor was provisioned by config
	if proc.ProvisionedBy != processor.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("processor %q cannot be updated", proc.ID))
	}
	// provisioned by API; what a rollback restores is what is stored now, read
	// under the lock, not what an earlier write has since replaced (#2992).
	old := proc.Snapshot()
	oldPlugin := old.Plugin
	oldConfig := old.Config
	oldUpdatedAt := old.UpdatedAt

	// Invariant 2: admitted by run liveness, not status (#2899 item 2): a
	// starting or recovering run counts.
	// #2961: the check and the mark are one step under the lifecycle's
	// admission lock; Start is refused until the processor is written.
	if err := mark.acquire(p.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return nil, err
	}

	// An omitted plugin keeps the stored one (see effectiveUpdatePlugin).
	plugin, err = effectiveUpdatePlugin(oldPlugin, plugin)
	if err != nil {
		return nil, err
	}

	// "***" (the API's redaction placeholder) keeps the stored value, so a
	// redacted GET -> UPDATE round trip does not overwrite credentials (#2913).
	cfg.Settings, err = restoreRedactedSettingsForPlugin(oldPlugin, plugin, oldConfig.Settings, cfg.Settings, "/config/settings")
	if err != nil {
		return nil, err
	}

	proc, err = p.processors.Update(ctx, id, plugin, cfg)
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
	// guard: processor-update-rollback-restore-config tests=^TestProcessorOrchestrator_Update_CommitFailure
	r.Append(func() error {
		return p.processors.RestoreConfig(ctx, proc.ID, oldPlugin, oldConfig, oldUpdatedAt)
	})

	// commit db transaction and skip rollback
	err = txn.Commit()
	if err != nil {
		return nil, commitFailedErr(err)
	}

	r.Skip() // skip rollback
	// guard: orchestrator-processors-update-snapshot tests=^TestAPIReads_ReturnSnapshots$
	proc = proc.Snapshot()
	return proc, err
}

func (p *ProcessorOrchestrator) Delete(ctx context.Context, id string) error {
	// Unlocked reads: they find the pipeline whose lock to take (#2992).
	proc, err := p.processors.Get(ctx, id)
	if err != nil {
		return err
	}
	// Early refusal: a config-owned processor is refused whatever its pipeline.
	// Checked again under the lock.
	if proc.ProvisionedBy != processor.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return immutableProvisionedByConfigErr(fmt.Sprintf("processor %q cannot be deleted", proc.ID))
	}
	pl, err := p.getProcessorsPipeline(ctx, proc.Parent)
	if err != nil {
		return err
	}

	var hold writeHold
	defer hold.release()
	var mark mutationMark
	defer mark.release()
	var r rollback.R
	defer r.MustExecute()

	// guard: orchestrator-write-lock-processors-delete tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(p), pl.ID, "processors.Delete")
	if err != nil {
		return err
	}

	txn, ctx, err := p.db.NewTransaction(ctx, true)
	if err != nil {
		return cerrors.Errorf("could not create db transaction: %w", err)
	}
	r.AppendPure(txn.Discard)

	proc, err = p.processors.Get(ctx, id)
	if err != nil {
		return err
	}

	// The pipeline as it is now, under the lock: the rollback below restores
	// its ProcessorIDs from this copy, and a write that committed while this
	// call waited has changed them. A copy read before the lock (#3666: it used
	// to be the live instance, which saw the change) would put a stale list
	// back after a failed commit, dropping a processor the store holds.
	// guard: orchestrator-recheck-processors-delete-pipeline tests=^TestProcessorOrchestrator_Delete_RollbackReReadsPipelineUnderLock$
	pl, err = p.getProcessorsPipeline(ctx, proc.Parent)
	if err != nil {
		return err
	}

	// check if processor was provisioned by config
	if proc.ProvisionedBy != processor.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return immutableProvisionedByConfigErr(fmt.Sprintf("processor %q cannot be deleted", proc.ID))
	}

	// Invariant 2: admitted by run liveness, not status (#2899 item 2): a
	// starting or recovering run counts.
	// #2961: the check and the mark are one step under the lifecycle's
	// admission lock; Start is refused until the delete is written.
	if err := mark.acquire(p.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return err
	}

	err = p.processors.Delete(ctx, id)
	if err != nil {
		return err
	}
	// Invariant 2 & 5 (#3370): put back the deleted instance itself rather
	// than building a fresh one via Create, which loses runtime identity,
	// re-dispenses the plugin, and writes through a discarded transaction when
	// txn.Commit fails. ctx carries txn, so Restore only touches memory and
	// leaves the store to txn.Discard. Restore's error branches (nil instance
	// or a different instance registered under id) cannot fire into MustExecute
	// here: proc came from Get above, and mark.acquire holds the pipeline's
	// mutationMark across the transaction and deferred rollback.
	r.Append(func() error {
		return p.processors.Restore(ctx, proc)
	})

	switch proc.Parent.Type {
	case processor.ParentTypePipeline:
		// Captured before RemoveProcessor: the restore puts back what the
		// list was, order included (pl is a snapshot read under the lock).
		prevIDs := slices.Clone(pl.ProcessorIDs)
		prevUpdatedAt := pl.UpdatedAt
		_, err = p.pipelines.RemoveProcessor(ctx, pl.ID, proc.ID)
		if err != nil {
			return cerrors.Errorf("could not add processor to pipeline: %w", err)
		}
		// Invariant 5 (#3643): AddProcessor wrote to the store, which a failed
		// commit has already discarded; the restore only touches memory and
		// puts back the whole prior list, order included.
		// guard: processor-delete-rollback-pipeline-ids tests=^TestProcessorOrchestrator_Delete_CommitFailure
		r.Append(func() error {
			return p.pipelines.RestoreProcessorIDs(ctx, pl.ID, prevIDs, prevUpdatedAt)
		})
	case processor.ParentTypeConnector:
		parentConn, err := p.connectors.Get(ctx, proc.Parent.ID)
		if err != nil {
			return err
		}
		prevIDs := slices.Clone(parentConn.ProcessorIDs)
		prevUpdatedAt := parentConn.UpdatedAt
		_, err = p.connectors.RemoveProcessor(ctx, proc.Parent.ID, proc.ID)
		if err != nil {
			return cerrors.Errorf("could not add processor to connector: %w", err)
		}
		// Invariant 5 (#3643): see the pipeline case.
		// guard: processor-delete-rollback-connector-ids tests=^TestProcessorOrchestrator_Delete_CommitFailure
		r.Append(func() error {
			return p.connectors.RestoreProcessorIDs(ctx, proc.Parent.ID, prevIDs, prevUpdatedAt)
		})
	default:
		// Invariant: errors.Is(err, ErrInvalidProcessorParentType) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return invalidProcessorParentTypeErr(fmt.Sprintf("%s: %s", ErrInvalidProcessorParentType, proc.Parent.Type))
	}

	// commit db transaction and skip rollback
	err = txn.Commit()
	if err != nil {
		return commitFailedErr(err)
	}

	r.Skip() // skip rollback
	return err
}

func (p *ProcessorOrchestrator) getProcessorsPipeline(ctx context.Context, parent processor.Parent) (*pipeline.Instance, error) {
	switch parent.Type {
	case processor.ParentTypePipeline:
		return getPipelineSnapshot(ctx, p.pipelines, parent.ID)
	case processor.ParentTypeConnector:
		conn, err := p.connectors.Get(ctx, parent.ID)
		if err != nil {
			return nil, err
		}
		return getPipelineSnapshot(ctx, p.pipelines, conn.PipelineID)
	default:
		// Invariant: errors.Is(err, ErrInvalidProcessorParentType) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, invalidProcessorParentTypeErr(fmt.Sprintf("%s: %s", ErrInvalidProcessorParentType, parent.Type))
	}
}
