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

package startcheck

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Stable codes of the pipeline-start checks. Each refusal names the pipeline
// object at fault in its ConfigPath and says how to fix it in its Suggestion.
// All are FailedPrecondition: the request is well-formed, the pipeline as
// configured cannot run.
var (
	// CodeEncodeNotLast: something runs after debezium.encode on the path to a
	// destination, and would see opaque converter bytes instead of a record.
	CodeEncodeNotLast = conduiterr.Register("debezium.encode_not_last", codes.FailedPrecondition)
	// CodeEncodeConditionUnsupported: debezium.encode has a condition, so a
	// record that skips it would reach the Kafka destination as an ordinary
	// message with typed values on a topic consumers read as Avro.
	CodeEncodeConditionUnsupported = conduiterr.Register("debezium.encode_condition_unsupported", codes.FailedPrecondition)
	// CodeEncodeDestinationUnsupported: a destination fed by debezium.encode
	// does not declare that it reads message plans (or its declaration cannot
	// be checked), so it would write the plan frame as a record.
	CodeEncodeDestinationUnsupported = conduiterr.Register("debezium.encode_destination_unsupported", codes.FailedPrecondition)
	// CodeDLQNotHalting: a pipeline with debezium.encode must halt on the first
	// failed record (dead-letter-queue window-size 1, window-nack-threshold 0):
	// dead-lettering one event of a key breaks per-key order for consumers.
	CodeDLQNotHalting = conduiterr.Register("debezium.dlq_not_halting", codes.FailedPrecondition)
	// CodeEncodeMissing: a source runs in Debezium mode (debezium.enabled) but
	// the pipeline has no debezium.encode, so typed records would reach the
	// destination unencoded.
	CodeEncodeMissing = conduiterr.Register("debezium.encode_missing", codes.FailedPrecondition)
	// CodeCapabilityReserved: a connector setting uses the reserved
	// conduit.capability.* prefix, which only a connector's specification may
	// declare.
	CodeCapabilityReserved = conduiterr.Register("debezium.capability_reserved", codes.FailedPrecondition)
	// CodeStandaloneBeforeEncode: a standalone processor or source connector
	// sits before debezium.encode. Records cross the plugin protocol (protobuf)
	// there, which turns int64 above 2^53 into float64 and bytes into base64,
	// so the encoder would refuse them (debezium.record_schema_mismatch) or,
	// worse, a processor could reshape them: the check refuses at start instead.
	CodeStandaloneBeforeEncode = conduiterr.Register("debezium.standalone_before_encode", codes.FailedPrecondition)
	// CodeEncodeNotBuiltin: a processor named debezium.encode is not the
	// built-in one (it resolves to a standalone plugin, or cannot be resolved).
	// The placement rules would treat it as the encoder, or miss it, so the
	// pipeline is refused instead.
	CodeEncodeNotBuiltin = conduiterr.Register("debezium.encode_not_builtin", codes.FailedPrecondition)
	// CodeEnabledInvalid: a source's debezium.enabled is not a boolean. An
	// unparsable value (a typo, "yes", "on") would otherwise read as "off" and
	// skip the checks that protect the mode.
	CodeEnabledInvalid = conduiterr.Register("debezium.enabled_invalid", codes.InvalidArgument)
)
