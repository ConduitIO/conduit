// Copyright © 2024 Meroxa, Inc.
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

package impl

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// CodeSMTRecordRejected is the code the error processor raises when its
// "code" setting is smt.record_rejected. `conduit migrate kafka-connect` sets
// it on the error processors it emits for a record that Kafka Connect itself
// fails (a ValueToKey on a null value, an InsertField onto a field that
// exists), so the migrated chain stops the way a Kafka Connect task with
// errors.tolerance=none stops.
//
// It is on the engine-fatal list (pkg/lifecycle/enginefatal): under the
// default DLQ (threshold 0) the pipeline degrades once on this code instead of
// reading the same record again forever. The condition that fires the
// processor is a function of the record and the pipeline configuration only.
var CodeSMTRecordRejected = conduiterr.Register("smt.record_rejected", codes.FailedPrecondition)

// errorCodes maps the values of the error processor's "code" setting to
// codes. It is closed on purpose: a free-form code would let a pipeline
// configuration claim a code another part of the engine acts on (the
// engine-fatal list), so a new value needs a code reviewed on that list.
var errorCodes = map[string]conduiterr.Code{
	CodeSMTRecordRejected.Reason(): CodeSMTRecordRejected,
}
