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

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/google/uuid"
)

type PipelineOrchestrator base

func (po *PipelineOrchestrator) Start(ctx context.Context, id string) error {
	// Serialized against config writes by the lifecycle's admission, not by
	// a lock held here: Start is refused (pipeline.config_changing) while a
	// write is marked, and a write is refused while a run is admitted (#2961).
	return po.lifecycle.Start(ctx, id)
}

func (po *PipelineOrchestrator) Stop(ctx context.Context, id string, force bool) error {
	return po.lifecycle.Stop(ctx, id, force)
}

// getPipelineSnapshot returns a detached copy of the pipeline (#3666). The
// orchestrator reads pipelines it does not own the write lock of (API reads,
// the unlocked first read of every write), and the lifecycle writes Error
// outside every config lock, so nothing here holds the live instance: see
// pipeline.Instance.Snapshot. The status in the copy is the one at the time of
// the call; read the live instance for a current one.
func getPipelineSnapshot(ctx context.Context, svc PipelineService, id string) (*pipeline.Instance, error) {
	pl, err := svc.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// guard: orchestrator-pipelines-get-snapshot tests=^TestAPIReads_ReturnPipelineSnapshots$
	pl = pl.Snapshot()
	return pl, nil
}

// List returns a snapshot of every pipeline, keyed by ID (#3666). The API reads
// the result field by field while writes change the live instances, so it must
// not hold them.
func (po *PipelineOrchestrator) List(ctx context.Context) map[string]*pipeline.Instance {
	live := po.pipelines.List(ctx)
	out := make(map[string]*pipeline.Instance, len(live))
	for id, pl := range live {
		// guard: orchestrator-pipelines-list-snapshot tests=^TestAPIReads_ReturnPipelineSnapshots$
		pl = pl.Snapshot()
		out[id] = pl
	}
	return out
}

// Get returns a snapshot of the pipeline (#3666), see List.
func (po *PipelineOrchestrator) Get(ctx context.Context, id string) (*pipeline.Instance, error) {
	return getPipelineSnapshot(ctx, po.pipelines, id)
}

func (po *PipelineOrchestrator) Create(ctx context.Context, cfg pipeline.Config) (*pipeline.Instance, error) {
	pl, err := po.pipelines.Create(ctx, uuid.NewString(), cfg, pipeline.ProvisionTypeAPI)
	if err != nil {
		return nil, err
	}
	// The live instance stays in the service; the caller gets a copy.
	// guard: orchestrator-pipelines-create-snapshot tests=^TestAPIReads_ReturnPipelineSnapshots$
	pl = pl.Snapshot()
	return pl, nil
}

func (po *PipelineOrchestrator) Update(ctx context.Context, id string, cfg pipeline.Config) (*pipeline.Instance, error) {
	// Unlocked read: it only finds the key to lock and refuses a pipeline that
	// is not there. Everything the write acts on is read again under the lock.
	pl, err := getPipelineSnapshot(ctx, po.pipelines, id)
	if err != nil {
		return nil, err
	}

	var hold writeHold
	defer hold.release()
	// Serialized against every other config write of this pipeline (#2992).
	// guard: orchestrator-write-lock-pipelines-update tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(po), pl.ID, "pipelines.Update")
	if err != nil {
		return nil, err
	}
	pl, err = getPipelineSnapshot(ctx, po.pipelines, id)
	if err != nil {
		return nil, err
	}

	if pl.ProvisionedBy != pipeline.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("pipeline %q cannot be updated", pl.ID))
	}
	// Invariant 2: refused while the pipeline has a run that is starting,
	// live or waiting out a recovery backoff, whatever its status says
	// (#2899 item 2). The status lags the run; a pending restart would run
	// against the changed config.
	// #2961: the check and the mark are one step under the lifecycle's
	// admission lock, so no Start can slip a run in before the write lands.
	var mark mutationMark
	defer mark.release()
	if err := mark.acquire(po.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return nil, err
	}
	updated, err := po.pipelines.Update(ctx, pl.ID, cfg)
	if err != nil {
		return nil, err
	}
	// guard: orchestrator-pipelines-update-snapshot tests=^TestAPIReads_ReturnPipelineSnapshots$
	updated = updated.Snapshot()
	return updated, nil
}

func (po *PipelineOrchestrator) Delete(ctx context.Context, id string) error {
	pl, err := getPipelineSnapshot(ctx, po.pipelines, id)
	if err != nil {
		return err
	}

	var hold writeHold
	defer hold.release()
	// Serialized against every other config write of this pipeline (#2992): a
	// Connectors.Create or Processors.Create that ran between the checks below
	// and the delete left a record whose pipeline no longer exists.
	// guard: orchestrator-write-lock-pipelines-delete tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(po), pl.ID, "pipelines.Delete")
	if err != nil {
		return err
	}
	// The pipeline may have been deleted, or deleted and created again, while
	// this call waited: what the checks below read is what is there now.
	// guard: orchestrator-recheck-pipelines-delete tests=^TestConfigWrites_Recheck$
	pl, err = getPipelineSnapshot(ctx, po.pipelines, id)
	if err != nil {
		return err
	}

	if pl.ProvisionedBy != pipeline.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return immutableProvisionedByConfigErr(fmt.Sprintf("pipeline %q cannot be deleted", pl.ID))
	}
	// Invariant 2: refused while the pipeline has a run that is starting,
	// live or waiting out a recovery backoff, whatever its status says
	// (#2899 item 2). Deleting under a starting or recovering run left that
	// run moving data for a pipeline that no longer exists.
	// #2961: the check and the mark are one step under the lifecycle's
	// admission lock; Start is refused until the delete is written.
	var mark mutationMark
	defer mark.release()
	if err := mark.acquire(po.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return err
	}
	if len(pl.ConnectorIDs) != 0 {
		// Invariant: errors.Is(err, ErrPipelineHasConnectorsAttached) still holds —
		// sentinel wrapped, ConduitError adds the code.
		err := conduiterr.Wrap(CodePipelineHasConnectorsAttached, ErrPipelineHasConnectorsAttached.Error(), ErrPipelineHasConnectorsAttached)
		err.Suggestion = "remove the pipeline's connectors first, then delete the pipeline"
		return err
	}
	if len(pl.ProcessorIDs) != 0 {
		// Invariant: errors.Is(err, ErrPipelineHasProcessorsAttached) still holds —
		// sentinel wrapped, ConduitError adds the code.
		err := conduiterr.Wrap(CodePipelineHasProcessorsAttached, ErrPipelineHasProcessorsAttached.Error(), ErrPipelineHasProcessorsAttached)
		err.Suggestion = "remove the pipeline's processors first, then delete the pipeline"
		return err
	}
	return po.pipelines.Delete(ctx, pl.ID)
}

func (po *PipelineOrchestrator) UpdateDLQ(ctx context.Context, id string, dlq pipeline.DLQ) (*pipeline.Instance, error) {
	pl, err := getPipelineSnapshot(ctx, po.pipelines, id)
	if err != nil {
		return nil, err
	}

	if pl.ProvisionedBy != pipeline.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("pipeline %q cannot be updated", pl.ID))
	}
	// Invariant 2: admitted by run liveness, not status (#2899 item 2): a
	// starting or recovering run counts. An early refusal, before Validate
	// starts a plugin process; the authoritative one is the mark below.
	if po.lifecycle.IsActive(pl.ID) {
		// Invariant: errors.Is(err, ErrPipelineRunning) still holds — sentinel
		// wrapped, ConduitError adds the code.
		return nil, pipelineRunningErr(pipeline.ErrPipelineRunning.Error())
	}

	// "***" (the API's redaction placeholder) keeps the stored value, so a
	// redacted GetDLQ -> UpdateDLQ round trip does not overwrite credentials
	// (#2913). Before Validate, so the plugin validates the real values.
	prepared, err := restoreRedactedSettingsForPlugin(pl.DLQ.Plugin, dlq.Plugin, pl.DLQ.Settings, dlq.Settings, "/dlq/settings")
	if err != nil {
		return nil, err
	}
	requested := dlq
	dlq.Settings = prepared

	// cast orchestrator to a ConnectorOrchestrator to get access to the plugin
	// config validate function
	err = (*ConnectorOrchestrator)(po).Validate(
		ctx,
		connector.TypeDestination,
		dlq.Plugin,
		connector.Config{
			// the name of the DLQ connector doesn't matter, the connector is
			// not actually created, and it's not visible to the user
			Name:     "temporary-dlq",
			Settings: dlq.Settings,
		},
	)
	if err != nil {
		return nil, err
	}

	// #2961: Validate may start a plugin process, so it runs before the lock
	// and the mark (#2992: the write lock is never held across it).
	var hold writeHold
	defer hold.release()
	// guard: orchestrator-write-lock-pipelines-update-dlq tests=^TestConfigWrites_Exclusion$
	err = hold.acquire(ctx, (*base)(po), pl.ID, "pipelines.UpdateDLQ")
	if err != nil {
		return nil, err
	}
	pl, err = getPipelineSnapshot(ctx, po.pipelines, id)
	if err != nil {
		return nil, err
	}
	// The pipeline may have been replaced by one a config file owns while this
	// call validated and waited (#2992): the same refusal as above, under the lock.
	// guard: orchestrator-recheck-pipelines-update-dlq tests=^TestConfigWrites_Recheck$
	if pl.ProvisionedBy != pipeline.ProvisionTypeAPI {
		// Invariant: errors.Is(err, ErrImmutableProvisionedByConfig) still holds —
		// sentinel wrapped, ConduitError adds the code.
		return nil, immutableProvisionedByConfigErr(fmt.Sprintf("pipeline %q cannot be updated", pl.ID))
	}
	// What was validated must be what is stored: the stored DLQ settings a "***"
	// stands for may have been changed by a write that finished while this call
	// was validating. Redo the restore under the lock and refuse a difference
	// (retryable) instead of storing a value no plugin validated.
	current, err := restoreRedactedSettingsForPlugin(pl.DLQ.Plugin, requested.Plugin, pl.DLQ.Settings, requested.Settings, "/dlq/settings")
	if err != nil {
		return nil, err
	}
	if !maps.Equal(current, prepared) {
		return nil, staleValidationErr("pipelines.UpdateDLQ", "the pipeline's DLQ")
	}
	var mark mutationMark
	defer mark.release()
	if err := mark.acquire(po.lifecycle, pl.ID, pipeline.ErrPipelineRunning.Error()); err != nil {
		return nil, err
	}
	updated, err := po.pipelines.UpdateDLQ(ctx, id, dlq)
	if err != nil {
		return nil, err
	}
	// guard: orchestrator-pipelines-update-dlq-snapshot tests=^TestAPIReads_ReturnPipelineSnapshots$
	updated = updated.Snapshot()
	return updated, nil
}
