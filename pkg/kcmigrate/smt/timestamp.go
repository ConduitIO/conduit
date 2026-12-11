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

package smt

import "fmt"

// RecordTimestampKey is the metadata key that holds the record's timestamp,
// Unix nanoseconds as a decimal string (opencdc.MetadataCreatedAt).
const RecordTimestampKey = "opencdc.createdAt"

// recordTimestampPattern matches what int64 can read from a decimal string:
// 1 to 18 digits, or 19 digits that do not pass 8999999999999999999 (the
// largest int64 is 9223372036854775807). Negative values and anything that
// is not a plain integer do not match.
const recordTimestampPattern = `^([0-9]{1,18}|[0-8][0-9]{18})$`

// RequireRecordTimestamp returns the guard that every chain which formats the
// record timestamp (TimestampRouter) must put before the processor that reads
// it (field.set also fails a zero or missing time, field.set.time_missing, but
// a missing key and an unparseable one have to be named in the chain): an error processor (FailRecord, code smt.record_rejected) that fails a
// record whose opencdc.createdAt is missing or is not a Unix-nanosecond
// integer.
//
// Invariant 6: without it the expression
// `dateInZone ... (div (int64 (index .Metadata "opencdc.createdAt")) 1000000000)`
// reads a missing key as "" and an unparseable one as the same, int64 turns
// either into 0, and the record is routed to a topic dated 1970-01-01 with no
// error (#3772). Kafka Connect's TimestampRouter throws a DataException for a
// record without a timestamp, so the record is rejected here too. alias is the
// transform alias for the message. A createdAt of "0" passes this guard and
// is failed by field.set (field.set.time_missing), which rejects a zero time.
func RequireRecordTimestamp(alias string) Processor {
	return FailRecord(
		Not("regexMatch "+Lit(recordTimestampPattern)+" (index .Metadata "+Lit(RecordTimestampKey)+")"),
		fmt.Sprintf("transform %s (TimestampRouter): the record has no %s, or it is not a Unix-nanosecond integer, "+
			"and Kafka Connect fails a record without a timestamp", alias, RecordTimestampKey))
}
