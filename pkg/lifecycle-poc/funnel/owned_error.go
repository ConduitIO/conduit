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

package funnel

import "github.com/conduitio/conduit/pkg/foundation/cerrors"

// SourceOwnedError marks an error that failed the records of one source with
// the ID of that source. Its message is the wrapped error's, unchanged.
//
// A destination task shared by several sources reports a failed source ack or
// nack (a nack the DLQ refuses, an exceeded nack threshold) as the task's flush
// error, and whichever worker next calls into the task, or whose connector watch
// reads the failure channel, is the one that returns it. Without the mark the
// run's top-level error names that worker's source, which may be a sibling that
// has nothing to do with the failed record. The mark lets the caller name the
// source that owns it (see OwnerSourceID). It does not change what is acked,
// nacked or counted: the recovery bound is already charged to the owning source
// by Worker.Nack.
type SourceOwnedError struct {
	SourceID string
	Err      error
}

func (e *SourceOwnedError) Error() string { return e.Err.Error() }
func (e *SourceOwnedError) Unwrap() error { return e.Err }

// OwnerSourceID returns the ID of the source that owns the records err failed,
// if err carries a SourceOwnedError.
func OwnerSourceID(err error) (string, bool) {
	var oe *SourceOwnedError
	if cerrors.As(err, &oe) {
		return oe.SourceID, true
	}
	return "", false
}

// sourceOwner is implemented by an ackNacker that belongs to one source.
type sourceOwner interface{ ownerSourceID() string }

// ownedBy marks err, a failure of acker's source ack or nack, with the source
// that owns the acker (the Worker of that source). An acker with no single
// owner, or a nil err, comes back unchanged.
func ownedBy(acker ackNacker, err error) error {
	if err == nil {
		return nil
	}
	if id := ownerOf(acker); id != "" {
		return &SourceOwnedError{SourceID: id, Err: err}
	}
	return err
}

// ownerOf is the source acker belongs to, or "" if it has no single owner. The
// ackers the funnel builds around a worker (the run ledger's, a fan-out
// branch's) delegate to their parent.
func ownerOf(acker ackNacker) string {
	if o, ok := acker.(sourceOwner); ok {
		return o.ownerSourceID()
	}
	return ""
}

func (r *runAckNacker) ownerSourceID() string { return ownerOf(r.parent) }

func (b multiAckBranch) ownerSourceID() string { return ownerOf(b.m.parent) }

// ownerSourceID is the ID of the source this worker reads.
func (w *Worker) ownerSourceID() string { return w.FirstTask.Task.ID() }
