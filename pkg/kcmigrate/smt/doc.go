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

// Package smt translates a Kafka Connect connector's single message
// transform (SMT) and predicate chain into Conduit processors, for
// `conduit migrate kafka-connect` and the kc_migrate MCP tool, which share
// this code through package kcmigrate/migrate. The design is
// docs/design-documents/20261110-kafka-connect-smt-pack.md. This package
// does no I/O.
//
// # How it runs
//
// The shared rule data claims every transforms, transforms.*, predicates
// and predicates.* key with the smt emit kind and a placeholder outcome,
// unsupported and blocking. For every class that produces a pipeline,
// migrate calls [Apply] after the class's finishers and before the report's
// entries are taken. Apply groups the keys per alias in transforms= order,
// translates each SMT with a [Translator] from the [Registry], decides every
// claimed key in place, and returns the processors to append and the
// report's transform index. Classes that produce no pipeline never reach
// it; their keys keep the class's outcome and their index stays empty.
//
// # Core types
//
//   - [Translator] and [PredicateTranslator] turn one SMT or predicate
//     into processors or a condition, or refuse it with a [Refusal]. They
//     are registered by class without the $Key/$Value suffix. [Builtin] has
//     Filter, RegexRouter, ReplaceField (exclude and rename after an unwrap),
//     ExtractNewRecordState (the default mode, no option set), ExtractField
//     (field=after only), HoistField$Value, InsertField$Value (one static
//     field or the topic) and ValueToKey (all three after an unwrap),
//     TopicNameMatches, HasHeaderKey and
//     RecordIsTombstone (which refuses): a translator ships with the Kafka
//     Connect oracle output that proves it exact
//     (tests/migrate/smt-oracle/replay/translators_test.go fails when a chain
//     translates without its diff). Package smttest holds fixtures for tests
//     only.
//   - [Chain] is what a translator reads: chain side, schema mode, record
//     shapes and whether each side's converter carries a schema (both from
//     the effective converter, connector over worker), plugin [Capability]
//     rows, the topic expression and whether an unwrap point came earlier.
//   - [Data] holds the capability table and the refusal of every class
//     without a translator (Go tables, not rule data).
//
// # Invariants
//
//   - Completeness: every claimed key gets exactly one outcome. A key Apply
//     leaves undecided is an error, never a dropped entry; an option no
//     translator claims is kc.key_unknown and blocking.
//   - Emit-if-exact: a translator refuses every configuration outside the
//     subset where its processors behave as the SMT does. Every refusal
//     blocks (invariant 6: transforms change data).
//   - Grouping follows Kafka Connect: aliases from transforms= and
//     predicates= (Java trim and \s), keys by alias. Two aliases of which
//     one is a dotted prefix of the other share keys in Kafka Connect, so
//     both are refused. A config-provider reference blocks wherever it is,
//     under an unlisted alias or an unused predicate too.
//   - All or nothing: one refused link means no processor of the chain is
//     written, and every other link's entries name it. Under --accept-gaps
//     with --accept-gap-code kc.smt_unsupported the pipeline runs with none
//     of the chain's processors.
//   - Default deny: [Env].Supported is true only for the Debezium Postgres
//     source, the Kafka sink and the Kafka mirror source. On any other class
//     every SMT is refused with kc.smt_class_unverified, including a Filter or
//     a predicate that reshapes nothing, before any translator is consulted.
//   - Converter default: a chain on a Debezium source that translates while a
//     key or value converter may write a column default in place of NULL
//     (Env.ConverterDefault, from the same predicates as kc.default_differs)
//     carries a blocking kc.smt_converter_default entry on transforms. The
//     processors are still emitted: accepting the code accepts the difference.
//   - Debezium output: with Env.DebeziumOutput, an SMT that changes the key,
//     the value or the topic, or that cannot say it does not, is refused with
//     kc.smt_debezium_output; the encoder works from the source's schema.
//   - Named acceptance: a refusal changes data if waved through (a dropped
//     ReplaceField exclude delivers a column Kafka Connect removed), so every
//     code in [RefusalCodes] is accepted only by naming it, never by
//     --accept-gaps alone. A refusal whose code is not in [RefusalCodes] is
//     a bug and fails the run; migrate.NamedAcceptanceCodes lists the codes
//     and a test checks the two agree.
//   - Nil sides: NilGuard is true only for a non-nil interface, so a
//     delete's after-image or a tombstone never becomes an empty row
//     (#3147); every Before copy of a value-side processor is nil-guarded.
//   - Unwrap points: ExtractNewRecordState and ExtractField of after write no
//     processor, because the Conduit Postgres source already emits the row and
//     a delete's after-image is nil as Kafka Connect's value is null. They are
//     what lets a value-side reshape translate: before the first one the value
//     is the Debezium envelope, which native records do not have, so
//     ReplaceField there is refused. Each needs replace.null.with.default=false
//     (decision 19) and is refused when the value converter carries a schema.
//     Flatten is refused on every class: the oracle shows Kafka Connect writing
//     a column's default where Conduit writes NULL.
//   - Processors that can fail a record: InsertField (a record that already
//     has the field, as Kafka Connect throws on the duplicate: an error
//     processor), ValueToKey (a null value, an error processor; a missing
//     field, field.set from) and the topic guard. HoistField cannot fail a
//     record. Kafka Connect stops its task on the same records; until the
//     engine-fatal codes of drift check A4 land, the default dead-letter
//     queue retries such a record without end, so these translators must not
//     reach a release before A4.
//   - Both images: ReplaceField is emitted for .Payload.After and for
//     .Payload.Before. An exclude from After alone fails every update since
//     processor-sdk v0.10.0 (ErrFieldNotInSchema). The Before copy is always
//     nil-guarded (decision 17) and a rename of it applies only where the image
//     has the field and not the target, so it never fails a record Kafka Connect
//     passes. A record that already has a rename target fails, as Kafka Connect
//     fails it.
//   - Conditions read the decoded row: the engine evaluates a processor's
//     condition before the processor decodes the record, and builtin:postgres
//     attaches a schema, so a field-reading condition (the rename guards) would
//     see encoded bytes and be false. [Processor].NeedsDecoded makes the chain
//     remove the side's schema keys under the SMT's predicate alone before it.
//   - Schema metadata: before a processor that reshapes a side, the chain
//     removes that side's schema subject and version under the same
//     condition, once per distinct condition, so no widened schema is
//     registered under the source's subject.
//   - Topic: the topic expression is evaluated against the final record, so
//     an SMT whose topic reads what a later SMT writes is refused. It is
//     defined only where the connector pins it: the Kafka source's
//     opencdc.collection on a sink chain, <topic.prefix>.<schema>.<table> on
//     a Debezium Postgres chain whose table.include.list is in one schema
//     and whose topic.delimiter and naming strategy are the default. Elsewhere
//     (MirrorMaker, an unknown prefix) every SMT that reads or writes it is
//     refused with the reason ([Env].TopicUndefined). A RegexRouter needs a
//     destination with a topic setting (the Kafka destination); the S3
//     destination has none.
//   - Predicates are translated per user: TopicNameMatches reads the topic at
//     the position of the transform that names it, so one predicate named
//     before and after a RegexRouter becomes two conditions.
//   - Topic guard: a Debezium Postgres record of a table outside
//     table.include.list carries <schema>.<table> in opencdc.collection, not
//     the bare name the topic template prefixes (postgres connector v0.24.1,
//     a publication wider than tables, or a table renamed while running). A
//     chain whose translators read the topic starts with an error processor
//     on such a record ([Env].TopicGuard), so it fails instead of reaching a
//     topic Kafka Connect never wrote it to.
//   - Regex: a pattern is translated only when every construct means the same
//     in Java and RE2 over Kafka topic names (regex.go), a replacement only
//     when Java's group-reference rules map exactly; anything else is refused
//     with the construct named, never guessed. Fuzz targets (FuzzTranslatePattern,
//     FuzzTranslateReplacement) check both against independent references.
//   - Injection: a value of the Kafka Connect config becomes template source
//     only through [Lit] (and [SettingValue], [TemplateText] for plain and
//     message settings), in quote.go. A value can neither end its literal nor
//     be read by the engine's ${VAR} resolver; injection_test.go parses every
//     emitted template and compares the tree.
//   - Determinism: output depends only on the keys and values, in
//     transforms= order; permuting input keys changes nothing, and renaming
//     aliases changes only the processor IDs (smt-<alias>).
package smt
