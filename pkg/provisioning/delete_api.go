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

package provisioning

import (
	"context"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
)

// DeleteAPI deletes a pipeline provisioned through the API, with its
// connectors and processors, and so with the positions of its sources. It is
// the delete counterpart of ImportAPI, for the Kafka Connect REST adapter:
//
//   - the pipeline's lock is held for the whole call;
//   - a running pipeline is stopped with StopAndWait, so it has fully drained
//     and its positions are durable (invariant 7);
//   - the lifecycle's mutation mark is taken once the pipeline has no run and
//     held from the first check to the last delete, across every connector of
//     the pipeline. The mark refuses every Start meanwhile (#2961), so no run
//     can ack a record, and so move a position, between the check and the
//     delete. A refusal means a run was admitted after the stop; the pipeline
//     is stopped again, at most importAPIAttempts times, and the call then
//     fails with pipeline.ErrPipelineRunning, having deleted nothing;
//   - guard runs under the mark, before anything is deleted. It is the caller's
//     last look at what the delete would lose (a position it has not been told
//     to discard); an error from it aborts the delete, nothing deleted. nil
//     guard checks nothing;
//   - everything is deleted in one store transaction (invariant 5), connectors
//     through their delete hooks.
//
// A pipeline that is not provisioned by the API is refused: this path never
// deletes what a config file owns.
func (s *Service) DeleteAPI(ctx context.Context, id string, guard func(ctx context.Context) error) error {
	unlock := s.pipelineLocks.Lock(id)
	defer unlock()

	pl, err := s.pipelineService.Get(ctx, id)
	if err != nil {
		return cerrors.Errorf("could not get pipeline %q: %w", id, err)
	}
	if pl.ProvisionedBy != pipeline.ProvisionTypeAPI {
		return ErrNotProvisionedByAPI
	}

	var hold writelock.Hold
	defer hold.Release() // #2992: declared first, released last
	var unlockMark func()
	for attempt := 0; ; attempt++ {
		running, err := s.isRunning(ctx, id)
		if err != nil {
			return err
		}
		// guard: provisioning-deleteapi-stop-and-wait tests=^TestDeleteAPI_
		if running {
			if err := s.lifecycleService.StopAndWait(ctx, id); err != nil {
				return cerrors.Errorf("could not stop pipeline %q to delete it: %w", id, err)
			}
		}
		// The orchestrator writes this pipeline's connectors and processors
		// too (#2992). Taken after StopAndWait, before the mark.
		// guard: provisioning-deleteapi-write-lock tests=^TestKCRESTWrites_Exclusion$
		err = hold.Acquire(ctx, s.writes, id, "provisioning.DeleteAPI")
		if err != nil {
			return err
		}
		var ok bool
		unlockMark, ok = s.lifecycleService.TryLockForMutation(id)
		// guard: provisioning-deleteapi-mark-required tests=^TestDeleteAPI_
		if ok {
			break
		}
		hold.Release() // not held across the next StopAndWait
		if attempt+1 >= importAPIAttempts {
			return runAdmittedErr(id, false)
		}
	}
	defer unlockMark()

	// guard: provisioning-deleteapi-guard-under-mark tests=^TestDeleteAPI_
	if guard != nil {
		if err := guard(ctx); err != nil {
			return err
		}
	}
	return s.transactionalDelete(ctx, id)
}

// transactionalDelete deletes the pipeline and everything under it in one
// store transaction: the actions that take it from its exported config to
// nothing, as Delete does for a config-provisioned pipeline, but atomic. On a
// failure the actions already done are rolled back in memory and the
// transaction is discarded, so the store keeps the pipeline.
func (s *Service) transactionalDelete(ctx context.Context, id string) error {
	txn, ctx, err := s.db.NewTransaction(ctx, true)
	if err != nil {
		return cerrors.Errorf("could not create db transaction: %w", err)
	}
	defer txn.Discard()

	old, err := s.Export(ctx, id)
	if err != nil {
		return cerrors.Errorf("failed to export pipeline: %w", err)
	}
	actions := s.newActionsBuilder().Build(old, config.Pipeline{})
	failed, err := s.executeActions(ctx, actions)
	if err != nil {
		undo := actions[:failed+1]
		reverseActions(undo)
		if ok := s.rollbackActions(ctx, undo); !ok {
			s.logger.Warn(ctx).Msg("some delete actions failed to be rolled back, Conduit state might be corrupted; please report this issue to the Conduit team")
		}
		return cerrors.Errorf("failed to delete pipeline: %w", err)
	}
	if err := txn.Commit(); err != nil {
		return cerrors.Errorf("could not commit db transaction: %w", err)
	}
	return nil
}
