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

package pipeline

import (
	"fmt"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
)

var (
	ErrGracefulShutdown      = cerrors.New("graceful shutdown")
	ErrForceStop             = cerrors.New("force stop")
	ErrPipelineCannotRecover = cerrors.New("pipeline couldn't be recovered")
	ErrPipelineRunning       = cerrors.New("pipeline is running")
	ErrPipelineNotRunning    = cerrors.New("pipeline not running")
	ErrShuttingDown          = cerrors.New("conduit is shutting down")
	// ErrPipelineStopping is returned by Start while the pipeline's previous
	// run is still finishing its terminal tail. Retryable.
	ErrPipelineStopping = cerrors.New("pipeline is still stopping")
	// ErrPipelineConfigChanging is returned by Start while an orchestrator
	// call is writing the pipeline's config. Retryable.
	ErrPipelineConfigChanging = cerrors.New("pipeline config is being changed")
	ErrInstanceNotFound       = cerrors.New("pipeline instance not found")
	ErrNameMissing            = cerrors.New("must provide a pipeline name")
	ErrIDMissing              = cerrors.New("must provide a pipeline ID")
	ErrNameAlreadyExists      = cerrors.New("pipeline name already exists")
	ErrInvalidCharacters      = cerrors.New("pipeline ID contains invalid characters")
	ErrNameOverLimit          = cerrors.New("pipeline name is over the character limit (64)")
	ErrIDOverLimit            = cerrors.New("pipeline ID is over the character limit (64)")
	ErrDescriptionOverLimit   = cerrors.New("pipeline description is over the character limit (8192)")
	ErrConnectorIDNotFound    = cerrors.New("connector ID not found")
	ErrProcessorIDNotFound    = cerrors.New("processor ID not found")
	// ErrInvalidDLQConfig is returned when a pipeline dead-letter queue
	// configuration fails validation.
	ErrInvalidDLQConfig = cerrors.New("invalid DLQ configuration")
)

// Recovery cause classes. They are the values of the cause label of
// conduit_pipeline_recoveries_total and the prefix of the Recovering status
// message, so they are a public contract: add values, never rename (#2997).
const (
	// RecoveryCauseNack: the run ended because a record was nacked and the
	// dead-letter queue did not take it (the default DLQ, window threshold 0,
	// hands the original error back as non-fatal). The same record is read
	// again by the restarted run. The recovery tracker (pkg/lifecycle/
	// recoverytrack) reports it as RecoveryCauseNackNoProgress when the nacked
	// record's source acked nothing new during the run; RecoveryCauseNack is
	// what remains: a nack in a run that did make progress, or one whose
	// source cannot be identified.
	RecoveryCauseNack = "nack"
	// RecoveryCauseNackNoProgress: the same as RecoveryCauseNack, and the
	// record's source acked no new position during the run, so the recovery is
	// counted against that source (#2997). Added after RecoveryCauseNack;
	// values are added, never renamed.
	RecoveryCauseNackNoProgress = "nack_no_progress"
	// RecoveryCauseOther: any other non-fatal run error (connection loss, a
	// failed Open, a node error).
	RecoveryCauseOther = "other"
)

// NackedError marks the error a run ended with because a nacked record was
// not accepted by the dead-letter queue. It only labels: Error and Unwrap
// pass the wrapped error through unchanged, so errors.Is, errors.As and the
// fatal/non-fatal classification see exactly what they saw before.
//
// SourceID and Position say which source's record was nacked and where: the
// nack path fills them in (SetOrigin) before the error leaves it, so the
// recovery arm can attribute the run's failure to one source (#2997). They are
// empty on a NackedError built elsewhere, which the recovery arm then reports
// as RecoveryCauseNack and does not count.
type NackedError struct {
	Err error
	// SourceID is the ID of the source connector that read the nacked record.
	SourceID string
	// Position is the position of the first record the DLQ refused.
	Position opencdc.Position
}

// SetOrigin records which source's record was nacked, and where. The nack
// paths of both engines call it once, on the error they created, before it is
// returned; it is not safe to call concurrently with readers.
func (e *NackedError) SetOrigin(sourceID string, position opencdc.Position) {
	e.SourceID = sourceID
	e.Position = append(opencdc.Position(nil), position...)
}

// AttributeNack finds the NackedError in err and records the source and
// position on it, in place. An error that carries no NackedError (a fatal
// error, a DLQ write failure) is left as it is.
func AttributeNack(err error, sourceID string, position opencdc.Position) {
	var n *NackedError
	if cerrors.As(err, &n) {
		n.SetOrigin(sourceID, position)
	}
}

// NewNackedError labels err as the outcome of a nack the DLQ did not take. It
// never returns nil: a nack that carries no error (a WASM processor's error
// record without one) is still a nack the DLQ refused, and returning nil
// would let the caller read it as handled (the source acker acks the record
// upstream). It fails closed with CodeNackWithoutReason instead, so the nack
// reaches recovery and the metric like any other (invariants 1 and 3).
func NewNackedError(err error) error {
	// Invariants 1 and 3: a nack without an error is still a nack. Returning
	// nil here makes the caller read the record as handled (the classic source
	// acker acks it upstream; the arch v2 worker skips it).
	// guard: pipeline-nack-without-reason-fails-closed tests=^TestNackedError_NilError$
	if err == nil {
		ce := conduiterr.New(CodeNackWithoutReason, nackWithoutReasonMessage)
		ce.Suggestion = "find the processor or connector that nacked the record and make it return an error " +
			"that says why; the record is read again until it is handled"
		err = ce
	}
	return &NackedError{Err: err}
}

const nackWithoutReasonMessage = "record nacked without an error"

// Error returns the wrapped error's text unchanged. It is safe on a nil
// wrapped error (a second line of defence; NewNackedError never builds one).
func (e *NackedError) Error() string {
	if e.Err == nil {
		return nackWithoutReasonMessage
	}
	return e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e *NackedError) Unwrap() error { return e.Err }

// RecoveryCause classifies the error a run ended with, for the Recovering
// status message and the recovery metric. The result has a fixed, small set
// of values (RecoveryCause*), so it is safe as a metric label.
func RecoveryCause(err error) string {
	var n *NackedError
	if cerrors.As(err, &n) {
		return RecoveryCauseNack
	}
	return RecoveryCauseOther
}

// RecoveryMessage is the status message of a Recovering pipeline: the cause
// class and the error that ended the run that is being recovered.
func RecoveryMessage(err error) string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("recovering after a failed run (cause: %s): %v", RecoveryCause(err), err)
}

// StatusError renders err as a pipeline's status error (Instance.Error, the
// API's state.error): its full text, with the stable code of the error in
// front as "<code>: " when it carries one (conduiterr.PrefixReason).
// ConduitError.Error returns the message only, so without the prefix a
// pipeline degraded by an in-process coded error, such as an engine-fatal
// processor code, would show no code at all (#3786).
func StatusError(err error) string {
	return conduiterr.PrefixReason(err, fmt.Sprintf("%+v", err))
}
