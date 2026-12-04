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

package debezium

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Stable error codes of the debezium.encode processor. Each names a failing
// config path or record location in its Suggestion, never a value (CLAUDE.md:
// errors are API).
var (
	// CodeConfigInvalid is raised when the processor settings are invalid.
	CodeConfigInvalid = conduiterr.Register("debezium.config_invalid", codes.InvalidArgument)
	// CodeDescriptorMissing is raised when a record carries no
	// debezium.descriptor, or a descriptor that does not match this
	// format.version.
	CodeDescriptorMissing = conduiterr.Register("debezium.descriptor_missing", codes.FailedPrecondition)
	// CodeRecordSchemaMismatch is raised when a record's key, before or after
	// does not match the descriptor: a missing required field, an unknown
	// field, or a value of the wrong type. It never coerces (invariant 6).
	CodeRecordSchemaMismatch = conduiterr.Register("debezium.record_schema_mismatch", codes.InvalidArgument)
	// CodeValueOutOfRange is raised when a value does not fit its declared
	// schema (a decimal wider than its scale, a timestamp outside the epoch
	// microsecond range).
	CodeValueOutOfRange = conduiterr.Register("debezium.value_out_of_range", codes.InvalidArgument)
	// CodeUnsupportedType is raised when a descriptor names a Connect type
	// this encoder cannot serialize.
	CodeUnsupportedType = conduiterr.Register("debezium.unsupported_type", codes.InvalidArgument)
	// CodeOldKeyUnavailable is raised on a primary-key change whose
	// debezium.old_key is missing or unparsable, so the delete and tombstone
	// cannot be keyed.
	CodeOldKeyUnavailable = conduiterr.Register("debezium.old_key_unavailable", codes.InvalidArgument)
	// CodeRegistryNotConfluent is raised at configure time when a converter
	// is avro and the engine's schema registry is not a Confluent one.
	// Consumers must fetch schema IDs from the registry the messages were
	// registered in, and the builtin registry is not an endpoint they can
	// reach.
	CodeRegistryNotConfluent = conduiterr.Register("debezium.registry_not_confluent", codes.FailedPrecondition)
	// CodeRegistryUnavailable is raised for a record when registering its
	// Avro schema fails. It is transient: the same record can succeed once the
	// registry answers, so it is not on the engine-fatal list.
	CodeRegistryUnavailable = conduiterr.Register("debezium.registry_unavailable", codes.Unavailable)
	// CodeLatestSchemaMismatch is raised for a record when schema.use.latest is
	// on and the subject's latest registered schema is not the schema Debezium
	// would register for it (a schema changed in the source and not in the
	// registry, or one registered by hand). The record fails: converting the
	// data to a different schema is not supported, and writing under an ID
	// whose schema differs from the data would corrupt it (invariant 6).
	CodeLatestSchemaMismatch = conduiterr.Register("debezium.latest_schema_mismatch", codes.FailedPrecondition)
	// CodeInvalidName is raised when a Connect schema or field name is not a
	// valid Avro name. The Avro converter's scrub.invalid.names is not
	// supported, so the record fails instead of being renamed (invariant 6).
	CodeInvalidName = conduiterr.Register("debezium.invalid_name", codes.InvalidArgument)

	// CodeOperationUnsupported is raised for a record whose debezium.op this
	// encoder does not encode: a truncate ("t"), a logical decoding message
	// ("m") or an unknown operation. The record fails instead of being
	// dropped or encoded as something else (invariants 3 and 6, issue #3384).
	CodeOperationUnsupported = conduiterr.Register("debezium.operation_unsupported", codes.Unimplemented)
	// CodeExtendedHeadersUnsupported is raised when
	// debezium.extended.headers.enabled is true: the __debezium.context.*
	// headers are not produced yet, and a consumer configured against a
	// Debezium connector with them on would find them missing (issue #3384).
	// It fails at configure time, before any record is encoded.
	CodeExtendedHeadersUnsupported = conduiterr.Register("debezium.extended_headers_unsupported", codes.Unimplemented)
)
