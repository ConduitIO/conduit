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

// Package debezium implements the debezium.encode built-in processor, the
// envelope / naming / tombstone half of Conduit's Debezium-compatible output
// mode for Postgres CDC (issue #3032, design
// docs/design-documents/20261012-debezium-compatible-output.md).
//
// The Postgres source's debezium mode emits one OpenCDC record per WAL change
// carrying Debezium-typed values (Key, Payload.Before and Payload.After),
// debezium.* metadata (topic, op, the source block, an in-record Connect
// schema descriptor). This processor turns each such record into the messages
// Debezium would have produced:
//
//   - an insert or snapshot read becomes one create/read message;
//   - an update becomes one update message, or, when debezium.old_key is set,
//     a delete, a tombstone and a create (a primary-key change);
//   - a delete becomes a delete message and, with tombstones.on.delete, a
//     tombstone (same key, null value).
//
// Each message carries its serialized key, value and headers, and the ordered
// list is written as a versioned frame into Payload.After with
// kafka.messages.version=1. The Kafka destination produces every message of
// the frame and acknowledges the record only when all of them succeeded
// (invariant 1), so positions, change keys and the source's flush gate stay
// one-record-per-change (invariant 2).
//
// Byte compatibility is checked against real Debezium: golden_test.go replays
// every message of the committed captures (tests/debezium/testdata/golden,
// Debezium 2.7.4 and 3.7.0, the four JSON converter settings) through this
// processor and requires the same bytes. Three captured facts it pinned, each
// differing from what the first revision wrote: the JsonConverter writes U+2028
// and U+2029 raw; it writes NaN and the infinities as quoted strings and floats
// the way JDK 19+ Double.toString does (4.9E-324, 1.0E7, 9999999.999); and a
// primary-key change's create is the next event of the transaction, so its
// transaction.total_order and data_collection_order are the delete's plus one.
// A Decimal schema default in the descriptor is the numeric literal; the JSON
// converter renders it as base64 unless json.decimal.format is NUMERIC, and the
// Avro converter writes its unscaled bytes.
//
// Logical decoding messages (op m, issue #3384) are encoded to <prefix>.message
// with their fixed key and value schemas (message.go documents the record
// shape), and debezium.extended.headers.enabled adds the four
// __debezium.context.* headers to every table message (not to a logical
// message), after any key header. Both are compared byte for byte with the
// captures, in JSON and Avro. header.converter accepts only
// SimpleHeaderConverter, the one verified.
//
// What the encoder refuses, with a stable code, rather than drop or guess: a
// truncate record or an unknown operation (debezium.operation_unsupported; no
// capture verifies a truncate event, since Debezium skips truncates by default).
//
// Converters. The JsonConverter (schemas.enable true and false, decimal.format
// BASE64 and NUMERIC) and the Confluent AvroConverter are implemented, and Avro
// is the default, as in the design. The Avro path (avro_schema.go,
// avro_encode.go) ports the part of Confluent's AvroData that Debezium's
// output needs: the Connect-to-Avro schema text (property order, namespace
// elision, named-type references, optional unions, defaults), Avro binary
// encoding, the Confluent wire format and the TopicName, RecordName and
// TopicRecordName subject strategies. Its schemas and message bytes are
// checked against the committed Avro captures (avro_golden_test.go). It needs
// a Confluent registry (debezium.registry_not_confluent otherwise) and
// registers through schemaregistry.Client.RegisterSchema, which, unlike
// CreateSchema, never writes subject configuration. Settings it does not
// implement (schema.auto.register=false, schema.use.latest, avro.connect.meta.data=false,
// avro.enhanced.schema.support, avro.scrub.invalid.names) fail at configure time
// with debezium.config_invalid; maps, names that are not valid Avro names and
// defaults of types no capture pins fail the record with a coded error.
//
// Two contract decisions the design left to the implementation, resolved
// here:
//
//   - How the encoder learns the Debezium compat boundary: the source-schema
//     shape (snapshot enum "allowed" set, the source schema .version, and the
//     origin/origin_lsn fields) is fixed per boundary, so the encoder takes a
//     debezium.compat setting that migrate sets identically on the source and
//     the encoder. It defaults to the latest boundary (3.5).
//
//   - The message-plan frame format (undefined in the design): a JSON object
//     {"version":1,"messages":[...]} with per-message topic, key, value and
//     headers, where key and value are base64 strings and null distinguishes
//     an absent key from an empty one and a tombstone from an empty value.
package debezium
