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
	"fmt"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
)

// importAPIAttempts bounds how often ImportAPI stops a pipeline again after a
// Start was admitted in the gap between the stop and the mutation mark.
const importAPIAttempts = 3

// ImportAPI creates or updates a pipeline from desired and tags it as
// provisioned by the API, so it is an ordinary pipeline: it is not removed by
// the config-file reconciliation at startup and the API may change it. It is
// the live sequence of ApplyPlanLive with the API provision type, for callers
// that apply a config the user did not write in a file (the Kafka Connect REST
// adapter):
//
//   - the pipeline's lock is held for the whole call, so concurrent applies
//     for one ID cannot interleave;
//   - a running pipeline is stopped with StopAndWait, not Stop: only
//     StopAndWait proves it has fully drained and its positions are durably
//     persisted before anything mutates it (invariant 7);
//   - the lifecycle's mutation mark is held across the import, which refuses
//     every Start until the import has committed (#2961), so no run can be
//     built from a half-applied config. A refusal means a run was admitted
//     after the stop; the pipeline is stopped again, at most importAPIAttempts
//     times, and the call then fails with pipeline.ErrPipelineRunning, having
//     changed nothing;
//   - the import is one store transaction (invariant 5): a failure or a crash
//     leaves the store as it was, and the pipeline stopped.
//
// startAfter is called once the import has committed, with whether the
// pipeline was running when the call began; it returns whether to start the
// pipeline. A nil startAfter never starts it. A failed start leaves the new
// config committed and the pipeline stopped, and is returned.
func (s *Service) ImportAPI(ctx context.Context, desired config.Pipeline, startAfter func(wasRunning bool) bool) error {
	// Refused before the lock, the stop or anything else is touched. Invariant
	// 3: an unenriched config must never reach the import half way and lose
	// the change to a panic; it is refused whole, with a code.
	// guard: provisioning-importapi-requires-enriched tests=^TestImportAPI_RefusesUnenrichedConfig$
	if err := requireEnriched(desired); err != nil {
		return err
	}
	unlock := s.pipelineLocks.Lock(desired.ID)
	defer unlock()

	// A refusal must have no side effects: the position check runs before the
	// pipeline is stopped, so a refused change leaves a running pipeline
	// running. The check inside the import (apiPositionGuard) stays as the
	// backstop for a connector that gained a position since.
	// guard: importapi-position-check-before-stop tests=^TestImportAPI_RefusedPositionDropLeavesPipelineRunning$
	if err := s.preflightPositionDrop(ctx, desired); err != nil {
		return err
	}
	if s.afterPreflight != nil {
		s.afterPreflight()
	}

	// #2992: the orchestrator writes the same pipeline's connectors and
	// processors, so the two must not overlap. Taken BEFORE anything is
	// stopped: a refusal (the lock stayed held, or ctx ended) must change
	// nothing. Taken after the stop, it left a running pipeline stopped while
	// the REST adapter told the client to retry, and the retry, seeing a
	// stopped pipeline, restarted nothing. Declared first, so it is released
	// last, after the mark.
	var hold writelock.Hold
	defer hold.Release()
	var err error
	// guard: provisioning-importapi-write-lock tests=^TestKCRESTWrites_Exclusion$
	err = hold.Acquire(ctx, s.writes, desired.ID, "provisioning.ImportAPI")
	if err != nil {
		return err
	}
	wasRunning, err := s.isRunning(ctx, desired.ID)
	if err != nil {
		return err
	}
	var unlockMark func()
	for attempt := 0; ; attempt++ {
		running, err := s.isRunning(ctx, desired.ID)
		if err != nil {
			return err
		}
		// Invariant 7: StopAndWait, not Stop, proves the pipeline has fully
		// drained and its positions are durable before anything mutates it.
		// guard: provisioning-importapi-stop-and-wait tests=^TestImportAPI_
		if running {
			if err := s.lifecycleService.StopAndWait(ctx, desired.ID); err != nil {
				return cerrors.Errorf("could not stop pipeline %q to change it: %w", desired.ID, err)
			}
		}
		// The mutation mark refuses every Start until the import has
		// committed (#2961), so no run is built from a half-applied config.
		// A refusal means a run was admitted after the stop: stop again.
		var ok bool
		unlockMark, ok = s.lifecycleService.TryLockForMutation(desired.ID)
		// guard: provisioning-importapi-mark-required tests=^TestImportAPI_
		if ok {
			break
		}
		if attempt+1 >= importAPIAttempts {
			return runAdmittedErr(desired.ID, false)
		}
	}
	defer unlockMark() // idempotent; released explicitly below, before Start

	if err := s.transactionalImportAs(ctx, desired, pipeline.ProvisionTypeAPI, s.apiPositionGuard); err != nil {
		// The transaction left the store as it was. A position refusal here
		// means a position appeared after the preflight; the pipeline was
		// stopped for this change, so it goes back to running on its old
		// config. Fail closed: if it cannot be restarted the error says the
		// pipeline is stopped, never silently.
		if wasRunning && isPositionResetRefused(err) {
			// Neither the mark nor the write lock is held across Start.
			unlockMark()
			hold.Release()
			if serr := s.startAfterApply(ctx, desired.ID); serr != nil {
				ce := conduiterr.New(CodeRefusedPipelineNotRestarted, fmt.Sprintf(
					"the change to pipeline %q was refused (%v) after the pipeline was stopped for it, and restarting it failed: %v",
					desired.ID, err, serr))
				ce.Suggestion = "nothing was changed and the stored position is intact: start the pipeline again"
				return ce
			}
		}
		return err
	}
	// Start is refused while the mark is held, so it is released first.
	// guard: provisioning-importapi-mark-released-before-start tests=^TestImportAPI_
	unlockMark()
	hold.Release()
	if startAfter == nil || !startAfter(wasRunning) {
		return nil
	}
	if err := s.startAfterApply(ctx, desired.ID); err != nil {
		return cerrors.Errorf("pipeline %q was updated but failed to start, it remains stopped with the new config: %w", desired.ID, err)
	}
	return nil
}

// requireEnriched refuses a config whose DLQ window fields are unset, which is
// what config.Enrich fills and what the import actions dereference. Fail
// closed: a config the caller never enriched is refused with a coded error
// before the pipeline is stopped or any write is made, never dereferenced.
func requireEnriched(cfg config.Pipeline) error {
	var path string
	switch {
	case cfg.DLQ.WindowSize == nil:
		path = "dlq.window-size"
	case cfg.DLQ.WindowNackThreshold == nil:
		path = "dlq.window-nack-threshold"
	default:
		return nil
	}
	ce := conduiterr.New(CodeConfigNotEnriched, fmt.Sprintf(
		"the config of pipeline %q was not enriched: %s is unset", cfg.ID, path))
	ce.ConfigPath = path
	ce.Suggestion = "run config.Enrich and config.Validate on the config before importing it"
	return ce
}
