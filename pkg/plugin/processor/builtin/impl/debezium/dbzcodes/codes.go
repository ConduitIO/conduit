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

// Package dbzcodes holds the debezium.encode error codes that are deterministic
// per record: the same record fails the same way on every attempt, whatever any
// external system does. They live in their own small package so the engine's
// closed fatal-code list (pkg/lifecycle/enginefatal) can name them without
// importing the processor and its Avro and registry dependencies. Package
// debezium re-exports every code here under its own name.
package dbzcodes

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

var (
	// DescriptorMissing is raised when a record carries no debezium.descriptor,
	// or a descriptor that does not match this format.version.
	DescriptorMissing = conduiterr.Register("debezium.descriptor_missing", codes.FailedPrecondition)
	// RecordSchemaMismatch is raised when a record's key, before or after does
	// not match the descriptor: a missing required field, an unknown field, or
	// a value of the wrong type. It never coerces (invariant 6).
	RecordSchemaMismatch = conduiterr.Register("debezium.record_schema_mismatch", codes.InvalidArgument)
	// ValueOutOfRange is raised when a value does not fit its declared schema
	// (a decimal wider than its scale, a timestamp outside the epoch
	// microsecond range).
	ValueOutOfRange = conduiterr.Register("debezium.value_out_of_range", codes.InvalidArgument)
	// UnsupportedType is raised when a descriptor names a Connect type this
	// encoder cannot serialize.
	UnsupportedType = conduiterr.Register("debezium.unsupported_type", codes.InvalidArgument)
	// OldKeyUnavailable is raised on a primary-key change whose
	// debezium.old_key is missing or unparsable, so the delete and tombstone
	// cannot be keyed.
	OldKeyUnavailable = conduiterr.Register("debezium.old_key_unavailable", codes.InvalidArgument)
	// InvalidName is raised when a Connect schema or field name is not a valid
	// Avro name or a topic is not registry-safe. The Avro converter's
	// scrub.invalid.names is not supported, so the record fails instead of
	// being renamed (invariant 6).
	InvalidName = conduiterr.Register("debezium.invalid_name", codes.InvalidArgument)
	// OperationUnsupported is raised for a record whose debezium.op this
	// encoder does not encode: a truncate ("t") or an unknown operation. The
	// record fails instead of being dropped or encoded as something else
	// (invariants 3 and 6, issue #3384).
	OperationUnsupported = conduiterr.Register("debezium.operation_unsupported", codes.Unimplemented)
)
