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

package pipeline

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Pipeline error codes. Every error carries one of these codes plus a
// suggested fix, so an API, MCP, or UI consumer knows what happened without
// parsing message text.
var (
	// CodePipelineNotFound is raised when a referenced pipeline instance
	// cannot be located.
	CodePipelineNotFound = conduiterr.Register("pipeline.instance_not_found", codes.NotFound)
	// CodePipelineRunning is raised when an operation requires the pipeline
	// to be stopped, but it is currently running.
	CodePipelineRunning = conduiterr.Register("pipeline.running", codes.FailedPrecondition)
	// CodePipelineNotRunning is raised when an operation requires the
	// pipeline to be running, but it is currently stopped.
	CodePipelineNotRunning = conduiterr.Register("pipeline.not_running", codes.FailedPrecondition)
	// CodePipelineNameAlreadyExists is raised when a pipeline config's name
	// collides with an existing pipeline's name.
	CodePipelineNameAlreadyExists = conduiterr.Register("pipeline.name_already_exists", codes.AlreadyExists)
	// CodePipelineNameMissing is raised when a pipeline config is missing
	// the required name field.
	CodePipelineNameMissing = conduiterr.Register("pipeline.name_missing", codes.InvalidArgument)
	// CodeShuttingDown is raised when a pipeline start is refused because
	// Conduit has begun shutting down: once shutdown starts, no new pipeline
	// run is started (including automatic recovery restarts), so that every
	// run is drained before positions are flushed and the database is closed.
	// Unavailable: retry against the instance after it restarts.
	CodeShuttingDown = conduiterr.Register("pipeline.shutting_down", codes.Unavailable)
	// CodePipelineStopping is raised when a pipeline start is refused because
	// the pipeline's previous run has stopped but is still writing its
	// terminal status. Starting a new run in that window would let the old
	// run's status overwrite the new run's. Unavailable: retry the start
	// shortly. The window lasts until one status write returns, which is
	// bounded (30s) on every database.
	CodePipelineStopping = conduiterr.Register("pipeline.stopping", codes.Unavailable)
	// CodePipelineConfigChanging is raised when a pipeline start is refused
	// because an update, delete or connector/processor change on that pipeline
	// is writing its config. Starting inside that window would build the run
	// from a half-applied config, or for a pipeline that is being deleted. The
	// change is a short store write, never a node operation. Unavailable: retry
	// the start shortly.
	CodePipelineConfigChanging = conduiterr.Register("pipeline.config_changing", codes.Unavailable)
	// CodeNackWithoutReason is raised when a record was nacked with no error
	// attached (for example a WASM processor's error record without an error)
	// and the dead-letter queue did not take it. The nack is not dropped: the
	// run ends with this error and is recovered like any other nack, and the
	// record is read again. Internal: the component that nacked is at fault.
	CodeNackWithoutReason = conduiterr.Register("pipeline.nack_without_reason", codes.Internal)
	// CodeRecordRecoveryExhausted is raised when a source's records were nacked
	// and not taken by the dead-letter queue for
	// pipelines.error-recovery.max-same-record-retries recoveries in a row with
	// no record of that source acked in between, and the pipeline is degraded
	// instead of recovering again (#2997). Nothing was acked or dropped: the
	// source position is where it was, so the record is read again after the
	// operator fixes the cause and starts the pipeline.
	CodeRecordRecoveryExhausted = conduiterr.Register("pipeline.record_recovery_exhausted", codes.FailedPrecondition)
	// CodeStatusPersistFailed is raised when a pipeline's status could not be
	// written to the pipeline store. The in-memory status, which the API, the
	// CLI and the lifecycle read, has already moved; the store still holds
	// the previous status, which is what the next boot will act on. The
	// lifecycle treats the write as a report: a run whose status was not
	// persisted keeps running, and Start and Stop do not return this error.
	// Check the database (/healthz, free disk) and whether position writes
	// are failing too. Unavailable: the store may accept the write later.
	CodeStatusPersistFailed = conduiterr.Register("pipeline.status_persist_failed", codes.Unavailable)
	// CodeConfigPersistUnknown is raised when a pipeline create, update or
	// delete could not be confirmed in the pipeline store: the write timed
	// out, was retried once, and timed out again. The store may or may not
	// hold the change, and until the next start this instance's view of the
	// pipeline may differ from it; the next start loads what the store holds.
	// Unavailable: check the database, then get the pipeline after the next
	// start and repeat the change if it is missing.
	CodeConfigPersistUnknown = conduiterr.Register("pipeline.config_persist_unknown", codes.Unavailable)
	// CodePipelineDLQNotRecoverable is raised when a pipeline's dead-letter
	// queue cannot preserve the record content, so a record routed to it would
	// be unrecoverable (invariant 3: at-least-once, no silent drop). Today that
	// is the built-in log connector without payload:true when nacked records
	// are routed to it (window-nack-threshold above 0, or window-size 0); it
	// logs only hashes, so a nacked record's key and payload are lost. The
	// default DLQ (window-size 1, threshold 0) routes no records and is not
	// refused. The operator must configure a destination that stores the
	// record, set payload:true on builtin:log explicitly, or set the nack
	// threshold to 0 so a nack stops the pipeline instead.
	CodePipelineDLQNotRecoverable = conduiterr.Register("pipeline.dlq_not_recoverable", codes.FailedPrecondition)
)
