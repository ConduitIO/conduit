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

// Package offsets reads the offset Kafka Connect stored for a Debezium
// Postgres connector, for `conduit migrate kafka-connect --import-offset`.
//
// The offset is returned exactly as stored (a JSON object); this package
// never interprets it. Parsing and the resume point belong to the Postgres
// connector's source/dbzoffset package, which the CLI and the connector
// share, so a dry run runs the code the connector runs at Open.
//
// # Sources
//
//   - REST: GET /connectors/{name}/offsets (Kafka 3.5+).
//   - Topic: connect-offsets, or the offsets.storage.topic of the worker or
//     the connector (KIP-618), read with read_committed, every partition, up
//     to the last stable offset. The last value per key wins and a tombstone
//     means no offset.
//   - File: a saved REST response.
//
// # Invariants
//
// Invariant 3: this package never turns "I could not find the offset" into an
// offset. Zero offsets, a tombstone, a connector that does not exist, more
// than one candidate partition and every read failure are coded errors
// (migrate.kafka_connect.*); there is no default, no latest and no earliest.
// A topic read that cannot prove it reached the end of every partition fails
// with offsets_unreachable instead of returning what it had.
package offsets
