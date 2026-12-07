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

package kcmigrate

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Input errors. All three are bad input (exit code 2): the fix is on the
// caller's side. They are public contracts from first release.
var (
	// CodeInputUnreadable is raised when an input cannot be parsed in the
	// format it was detected or declared as: a properties syntax error, a
	// JSON syntax error, or JSON that is not valid UTF-8. ConfigPath carries
	// the location.
	CodeInputUnreadable = conduiterr.Register("migrate.input_unreadable", codes.InvalidArgument)
	// CodeInputUnrecognized is raised when an input parses but is not a shape
	// this package reads: format detection failed, a JSON config value is not
	// a scalar, or the input is a MirrorMaker dedicated-mode mm2.properties.
	CodeInputUnrecognized = conduiterr.Register("migrate.input_unrecognized", codes.InvalidArgument)
	// CodeInputTooLarge is raised when the inputs exceed [MaxInputBytes] in
	// total, [MaxInputs] in number, or [MaxJSONDepth] in JSON nesting.
	CodeInputTooLarge = conduiterr.Register("migrate.input_too_large", codes.InvalidArgument)
)

// Finding codes: the code of a report entry. They are domain results, not
// command errors, so they never appear in the envelope's error field; the
// command reduces a run with blocking findings to exit code 2, which is why
// they are registered as InvalidArgument. They are public contracts from
// first release. Each one's fix text comes from the rule or the engine that
// emits it.
var (
	// CodeKeyUnknown: no rule claims the key. Always blocking: an unknown key
	// may change behavior, and the safe direction is to stop.
	CodeKeyUnknown = conduiterr.Register("kc.key_unknown", codes.InvalidArgument)
	// CodeKeyUnsupported: a known key with no Conduit equivalent for its value.
	CodeKeyUnsupported = conduiterr.Register("kc.key_unsupported", codes.InvalidArgument)
	// CodeKeyApproximated: translated with a documented difference.
	CodeKeyApproximated = conduiterr.Register("kc.key_approximated", codes.InvalidArgument)
	// CodeKeyDeprecated: a legacy key name, handled as its current name.
	CodeKeyDeprecated = conduiterr.Register("kc.key_deprecated", codes.InvalidArgument)
	// CodeKeyDuplicate: an earlier occurrence of a key that appears again
	// later in the same connector config; the last value wins.
	CodeKeyDuplicate = conduiterr.Register("kc.key_duplicate", codes.InvalidArgument)
	// CodeConnectorClassUnsupported: the connector class has no mapping; every
	// key of the connector is listed with this code and no pipeline is
	// written.
	CodeConnectorClassUnsupported = conduiterr.Register("kc.connector_class_unsupported", codes.InvalidArgument)
	// CodeKeyConflict: two keys map onto one Conduit setting. Blocking, since
	// either value could be the one Kafka Connect used.
	CodeKeyConflict = conduiterr.Register("kc.key_conflict", codes.InvalidArgument)
	// CodeSMTUnsupported: a single message transform or predicate outside the
	// subset migrate translates exactly. Blocking: transforms change data.
	// --accept-gaps alone does not accept it, because the pipeline would run
	// without the chain; it needs --accept-gap-code kc.smt_unsupported.
	CodeSMTUnsupported = conduiterr.Register("kc.smt_unsupported", codes.InvalidArgument)
	// CodeSMTClassUnverified: the connector class has no verified SMT
	// reference behaviour (Debezium MySQL until it has an oracle suite), so
	// every transform of its chain is refused, including those that reshape
	// nothing. Blocking. --accept-gaps alone does not accept it, because the
	// pipeline would run without the chain; it needs
	// --accept-gap-code kc.smt_class_unverified.
	CodeSMTClassUnverified = conduiterr.Register("kc.smt_class_unverified", codes.InvalidArgument)
	// CodeSMTConverterDefault: a Debezium source's transform chain translates,
	// but a key or value converter may write a column's schema default where
	// Conduit writes NULL, so the pipeline would deliver different values
	// than Kafka Connect did. Blocking. --accept-gaps alone does not accept
	// it; accepting it by --accept-gap-code kc.smt_converter_default emits the
	// chain as translated and accepts the difference.
	CodeSMTConverterDefault = conduiterr.Register("kc.smt_converter_default", codes.InvalidArgument)
	// CodeSMTDebeziumOutput: a transform that changes the key, the value or
	// the topic, in a pipeline that writes Debezium-compatible output, whose
	// encoder works from the source's schema and would break on, or ignore,
	// the change. Blocking. --accept-gaps alone does not accept it, because
	// the pipeline would run without the chain; it needs
	// --accept-gap-code kc.smt_debezium_output.
	CodeSMTDebeziumOutput = conduiterr.Register("kc.smt_debezium_output", codes.InvalidArgument)
	// CodeDebeziumModeRefused: a Debezium Postgres key or value that
	// Debezium-compatible output cannot reproduce exactly (a column exclusion,
	// a handling mode, a converter, skipped.operations, the topic delimiter).
	// Blocking, and --accept-gaps alone does not accept it: the pipeline would
	// run without the setting, so it would publish a column the connector
	// excluded, or write other bytes, operations or topics than the connector
	// did. It is accepted by naming it with --accept-gap-code.
	CodeDebeziumModeRefused = conduiterr.Register("kc.debezium_mode_refused", codes.InvalidArgument)
	// CodePublicationUnverified: a connector-level note of a Debezium Postgres
	// connector that migrate cannot tell whether the publication Debezium
	// streams (publication.name, default dbz_publication) restricts columns or
	// rows. Since Postgres 15 a publication can carry a column list or a row
	// filter that pgoutput applies before Conduit sees a row, and Conduit's own
	// publication covers whole tables, so the pipeline would publish columns or
	// rows Debezium never wrote. Blocking, and --accept-gaps alone does not
	// accept it. The cutover preflight, which has the server, clears it when
	// the publication restricts nothing and refuses when it does.
	CodePublicationUnverified = conduiterr.Register("kc.publication_unverified", codes.InvalidArgument)
	// CodeConverterUnsupported: a converter with no Conduit equivalent in
	// this version. Blocking: the wire format would differ.
	CodeConverterUnsupported = conduiterr.Register("kc.converter_unsupported", codes.InvalidArgument)
	// CodeConverterUnknown: a connector-level note when neither the
	// connector nor the worker file sets key.converter or value.converter,
	// so the wire format is unknown. Blocking.
	CodeConverterUnknown = conduiterr.Register("kc.converter_unknown", codes.InvalidArgument)
	// CodeDefaultDiffers: a connector-level note for an absent key whose
	// Kafka Connect default differs from Conduit's behavior.
	CodeDefaultDiffers = conduiterr.Register("kc.default_differs", codes.InvalidArgument)
	// CodeSettingRequired: a connector-level note for a setting the Conduit
	// plugin requires that no Kafka Connect key provides; it is written as an
	// environment variable to fill. Blocking: the pipeline cannot run as is.
	CodeSettingRequired = conduiterr.Register("kc.setting_required", codes.InvalidArgument)
	// CodeOutputShapeDiffers: a connector-level note that records, objects or
	// topics differ in shape or layout from the original connector's.
	CodeOutputShapeDiffers = conduiterr.Register("kc.output_shape_differs", codes.InvalidArgument)
	// CodeMirrorRequirements: a connector-level note, not blocking, that a
	// Kafka-to-Kafka pipeline was written with the Kafka mirror settings and
	// lists what mirror mode needs that no Kafka Connect key can carry (the
	// destination topic, Conduit's recovery bound, the destination topic's
	// retention and timestamp type).
	CodeMirrorRequirements = conduiterr.Register("kc.mirror_requirements", codes.InvalidArgument)
	// CodeDeliverySemanticsDiffer: a connector-level note that a Kafka
	// Connect delivery guarantee is not reproduced, for example the S3 sink's
	// deterministic object names, which give exactly-once object keys.
	CodeDeliverySemanticsDiffer = conduiterr.Register("kc.delivery_semantics_differ", codes.InvalidArgument)
	// CodeWriteMethodDiffers: a connector-level note that the Elasticsearch
	// sink's write method differs: Kafka Connect INSERT replaces the whole
	// document (also when write.method is absent), the elasticsearch
	// destination merges, so fields removed at the source stay in the index.
	// Blocking, and accepted only by naming this code (--accept-gap-code):
	// its own code, so naming it accepts nothing else.
	CodeWriteMethodDiffers = conduiterr.Register("kc.write_method_differs", codes.InvalidArgument)
	// CodeDocumentIDDiffers: a connector-level note that the Elasticsearch
	// sink's document ids differ (Kafka Connect names a document from the
	// converted key or topic+partition+offset; the destination uses the raw
	// key bytes), so documents land under new ids next to the old ones.
	// Blocking, accepted only by naming this code.
	CodeDocumentIDDiffers = conduiterr.Register("kc.document_id_differs", codes.InvalidArgument)
	// CodeTopicNameUnsupported: a connector-level note that the connector's
	// topic naming cannot be written as the destination's topic template.
	// Blocking: the destination topic must be set by hand.
	CodeTopicNameUnsupported = conduiterr.Register("kc.topic_name_unsupported", codes.InvalidArgument)
	// CodeKeyRequired: a connector-level note for a key the upstream
	// connector requires (it has no default) that the config does not set.
	// Kafka Connect rejects such a config. Blocking.
	CodeKeyRequired = conduiterr.Register("kc.key_required", codes.InvalidArgument)
	// CodeOffsetsNotMigrated: a connector-level note that the connector
	// resumes from offsets Kafka Connect stored, which migrate does not carry
	// over; the note says where the pipeline starts instead. Blocking:
	// records are copied again or skipped.
	CodeOffsetsNotMigrated = conduiterr.Register("kc.offsets_not_migrated", codes.InvalidArgument)
	// CodeConsumerGroupShared: a connector-level note that a migrated sink's
	// Kafka source reads in the consumer group the Kafka Connect sink
	// commits its offsets to, so the Kafka Connect connector must be stopped
	// before the pipeline starts. Not blocking: two live consumers in one
	// group split the partitions between them, which delays records and
	// duplicates none, and the operator is the only one who can stop it.
	CodeConsumerGroupShared = conduiterr.Register("kc.consumer_group_shared", codes.InvalidArgument)
	// CodeSecretPlaintext: a connector-level note that the input holds a
	// secret as a literal value. The value is not copied anywhere, but the
	// input file is itself a leak.
	CodeSecretPlaintext = conduiterr.Register("kc.secret_plaintext", codes.InvalidArgument)
	// CodeTargetCapabilityMissing: a key maps to a Conduit setting the target
	// plugin does not provide yet (a requires-gate param or capability the
	// connector lane has not shipped). Blocking: writing nothing would drop
	// the setting, so the migration stops until the lane lands.
	CodeTargetCapabilityMissing = conduiterr.Register("kc.target_capability_missing", codes.InvalidArgument)
	// CodeResumeUnavailable: a key needs the Debezium offset import (or
	// another cutover mechanism) to resume where the original connector
	// stopped, and that mechanism was not requested or is not available.
	// Blocking: starting fresh would skip or replay records.
	CodeResumeUnavailable = conduiterr.Register("kc.resume_unavailable", codes.InvalidArgument)
)

// RuleOffsetImport is the Rule of the note that reports a Debezium offset the
// import cannot take (kc.offsets_not_migrated). migrate lists it among the
// notes that need a named acceptance.
const RuleOffsetImport = "dbzoffset"

// RulePreflight is the Rule of the notes of the cutover preflight
// (pkg/kcmigrate/preflight). A blocking note with this rule is never accepted
// by --accept-gaps or --accept-gap-code: it is a refusal of the cutover, not a
// gap in the translation.
const RulePreflight = "dbzpreflight"

// Offset import errors (`conduit migrate kafka-connect --import-offset`), the
// `migrate.kafka_connect.*` family of the Debezium Postgres offset import
// design. They are command errors, not report findings: the offset could not
// be read, so no import plan exists. Each says what was looked at and the fix.
// Public contracts from first release.
var (
	// CodeOffsetNotFound: Kafka Connect holds no offset for the connector
	// (never committed one, a tombstone, or the connector does not exist).
	// Importing nothing would start the pipeline from the current WAL or a
	// snapshot, so the command stops.
	CodeOffsetNotFound = conduiterr.Register("migrate.kafka_connect.offset_not_found", codes.NotFound)
	// CodeAmbiguousPartition: more than one source partition holds an offset
	// for the connector and the config does not say which one is current.
	CodeAmbiguousPartition = conduiterr.Register("migrate.kafka_connect.ambiguous_partition", codes.FailedPrecondition)
	// CodeConnectorRunning: the connector is RUNNING, so the offset read is a
	// moving target. A dry run reports it as a warning; a cutover refuses.
	CodeConnectorRunning = conduiterr.Register("migrate.kafka_connect.connector_running", codes.FailedPrecondition)
	// CodeOffsetsUnreachable: Kafka Connect or the offsets topic could not be
	// read (network, authentication, Kafka below 3.5 for the REST endpoint).
	CodeOffsetsUnreachable = conduiterr.Register("migrate.kafka_connect.offsets_unreachable", codes.Unavailable)
	// CodeSlotDropOnStop: Debezium's slot.drop.on.stop=true. Stopping Debezium
	// would drop its slot, the only one that holds the WAL, before Conduit's
	// slot is proven. Refused before the stop; never accepted.
	CodeSlotDropOnStop = conduiterr.Register("migrate.kafka_connect.slot_drop_on_stop", codes.FailedPrecondition)
	// CodeLSNFlushModeUnsupported: lsn.flush.mode manual or
	// connector_and_driver, or flush.lsn.source=false. The driver mode flushes
	// keepalive LSNs, which moves Debezium's slot past its committed offset,
	// and a restarted Debezium resumes there, not at the offset.
	CodeLSNFlushModeUnsupported = conduiterr.Register("migrate.kafka_connect.lsn_flush_mode_unsupported", codes.FailedPrecondition)
	// CodeSlotAdvanceOnStartUnsupported: Debezium 3.4+ offset.mismatch.strategy
	// trust_offset, trust_greater_lsn or trust_slot, or Debezium 2.7
	// slot.seek.to.known.offset.on.start=true. Each advances Debezium's slot or
	// moves its offset forward on start, which skips (Lc, F_d] on a rollback.
	CodeSlotAdvanceOnStartUnsupported = conduiterr.Register("migrate.kafka_connect.slot_advance_on_start_unsupported", codes.FailedPrecondition)
	// CodeConfigMasked: the connector config holds a literal mask ("[hidden]",
	// or a value of only asterisks) where a secret belongs, as a config copied
	// from a worker log or a masking tool does. A cutover saves Debezium's
	// config to go back to it, and a mask cannot restore the secret. A Connect
	// REST read returns the real value, so the fix is to take the config from
	// there.
	CodeConfigMasked = conduiterr.Register("migrate.kafka_connect.config_masked", codes.FailedPrecondition)
	// CodeLossySourceConfig: a warning that Debezium's own configuration drops
	// or filters changes, so the no-loss guarantee covers what Debezium
	// processed under it, not every change in the database.
	CodeLossySourceConfig = conduiterr.Register("migrate.kafka_connect.lossy_source_config", codes.InvalidArgument)
	// CodeCutoverRequired: --import-offset without --dry-run. A pipeline that
	// imports an offset needs the slot and the identity proof the cutover
	// creates, and `--cutover` is not available in this version, so nothing
	// is written rather than a pipeline whose offset nobody proved.
	CodeCutoverRequired = conduiterr.Register("migrate.kafka_connect.cutover_required", codes.FailedPrecondition)
)

// Cutover errors (`conduit migrate kafka-connect --cutover`), the slot, lock
// and journal part. Each is a coded refusal that says what was looked at and
// what to do; none is accepted by --accept-gaps.
var (
	// CodeOperationInProgress: another cutover holds the lock for this slot
	// (a temporary replication slot named after it exists).
	CodeOperationInProgress = conduiterr.Register("migrate.kafka_connect.operation_in_progress", codes.FailedPrecondition)
	// CodeLockUnavailable: the lock could not be taken for a reason other than
	// "held" (no replication privilege, no free walsender or slot, a platform
	// that rejects the command, a pooler). Fail closed: no lock, no cutover.
	CodeLockUnavailable = conduiterr.Register("migrate.kafka_connect.lock_unavailable", codes.Unavailable)
	// CodeSlotUnowned: a slot with Conduit's name exists and no journal says
	// this cutover created it, or it is not a slot the cutover may adopt.
	CodeSlotUnowned = conduiterr.Register("migrate.kafka_connect.slot_unowned", codes.FailedPrecondition)
	// CodeSlotInUse: the journalled slot is streamed from by someone.
	CodeSlotInUse = conduiterr.Register("migrate.kafka_connect.slot_in_use", codes.FailedPrecondition)
	// CodeSlotCreateBlocked: CREATE_REPLICATION_SLOT did not finish (open or
	// prepared transactions), or a slot still being created is held by an
	// orphaned walsender. The CLI never terminates a backend.
	CodeSlotCreateBlocked = conduiterr.Register("migrate.kafka_connect.slot_create_blocked", codes.FailedPrecondition)
	// CodeSlotAdvanced: Conduit's slot is not where the journal says it
	// started, so something consumed it.
	CodeSlotAdvanced = conduiterr.Register("migrate.kafka_connect.slot_advanced", codes.FailedPrecondition)
	// CodeSlotMissing: the journal says Conduit's slot was created and it no
	// longer exists. Before the stop nothing is lost: Debezium still runs.
	CodeSlotMissing = conduiterr.Register("migrate.kafka_connect.slot_missing", codes.FailedPrecondition)
	// CodeJournalInvalid: the journal cannot be read or does not match this
	// cutover (another pipeline, another database, a format this version does
	// not know). It is never repaired by guessing.
	CodeJournalInvalid = conduiterr.Register("migrate.kafka_connect.journal_invalid", codes.FailedPrecondition)
	// CodeConnectorNameInvalid: the connector name cannot be put in a Kafka
	// Connect request path safely (a "/", "..", a control character, or empty).
	// Nothing is sent: the name must not depend on how a worker normalises paths.
	CodeConnectorNameInvalid = conduiterr.Register("migrate.kafka_connect.connector_name_invalid", codes.InvalidArgument)
	// CodePostgresUnreachable: the source database could not be read.
	CodePostgresUnreachable = conduiterr.Register("migrate.kafka_connect.postgres_unreachable", codes.Unavailable)

	// The connector's refusals the CLI repeats before it creates anything,
	// under the connector's own codes (the CLI passes them through unchanged).
	// A server that cannot be proven safe fails closed here, not at Open.
	CodeServerUnpatched     = conduiterr.Register("postgres.import.server_unpatched", codes.FailedPrecondition)
	CodeServerUnsupported   = conduiterr.Register("postgres.import.server_unsupported", codes.FailedPrecondition)
	CodeOffsetFromFuture    = conduiterr.Register("postgres.import.offset_from_future", codes.FailedPrecondition)
	CodeDatabaseMismatch    = conduiterr.Register("postgres.import.database_mismatch", codes.FailedPrecondition)
	CodePublicationMismatch = conduiterr.Register("postgres.import.publication_mismatch", codes.FailedPrecondition)
	CodePluginUnsupported   = conduiterr.Register("postgres.import.plugin_unsupported", codes.FailedPrecondition)
	CodeTablesNotCapturedPG = conduiterr.Register("postgres.import.tables_not_captured", codes.FailedPrecondition)

	// CodeStopTimeout: the Debezium connector was not STOPPED with no task,
	// and its slot released, within the stop timeout of the handoff, whoever
	// was to stop it (the CLI with --stop-connector, or the operator). The
	// cutover does not go on: Debezium may still be writing. A re-run waits
	// again.
	CodeStopTimeout = conduiterr.Register("migrate.kafka_connect.stop_timeout", codes.DeadlineExceeded)
	// CodeCutoverTimeout: Debezium's committed lsn_commit, or its slot, did not
	// pass Conduit's slot's start in time (an idle database commits nothing).
	// Debezium is still running; nothing was stopped.
	CodeCutoverTimeout = conduiterr.Register("migrate.kafka_connect.cutover_timeout", codes.DeadlineExceeded)
	// CodeIdentityMismatch: Debezium's slot is missing or lost while the
	// cutover waits for it to pass Conduit's slot's start, so its offset cannot
	// be proven to belong to this server's stream.
	CodeIdentityMismatch = conduiterr.Register("migrate.kafka_connect.identity_mismatch", codes.FailedPrecondition)
	// CodeStopUnsupported: the Kafka Connect worker cannot stop a connector
	// and keep it (PUT /connectors/{name}/stop, KIP-875, Kafka 3.5): its
	// version is older than 3.5, or is not a plain Apache Kafka version this
	// command can compare. Before 3.5 the only stop is DELETE, after which the
	// connector's config is gone and the scope check after the stop cannot
	// read it. Refused before anything is created.
	CodeStopUnsupported = conduiterr.Register("migrate.kafka_connect.stop_unsupported", codes.FailedPrecondition)
	// CodeConnectorChanged: the Debezium connector changed during the cutover.
	// At the pass: its config differs from the config read at Prepare (the
	// error names the keys), or its task restarted since Prepare (the
	// walsender streaming its slot is not the one Prepare read, by pid and
	// backend_start), which is how a config changed and changed back shows;
	// at Prepare, the task restarted while its config was being read. After
	// the stop: its config differs from Prepare's (the scope check). Nothing
	// is lost when it is returned: Conduit's slot holds everything after C.
	CodeConnectorChanged = conduiterr.Register("migrate.kafka_connect.connector_changed", codes.FailedPrecondition)
	// CodeDebeziumPublicationRestricted: the publication Debezium streams has a
	// column list or a row filter on a table the pipeline captures. Conduit's
	// publication covers whole tables, so the pipeline would publish columns or
	// rows Debezium never wrote. There is no way through: translate the
	// restriction into a processor on the pipeline, or drop it from the
	// publication deliberately, then redo the cutover.
	CodeDebeziumPublicationRestricted = conduiterr.Register("migrate.kafka_connect.debezium_publication_restricted", codes.FailedPrecondition)
	// CodeConnectorNotStreaming: no walsender streams Debezium's slot at
	// Prepare or at the pass (the connector is STOPPED or FAILED, or its task
	// is between restarts), so there is no identity to prove that the task ran
	// without a break between the two. Resume Debezium and re-run. A PAUSED
	// task keeps its walsender (Kafka Connect 4.0.0, Debezium 3.2.4).
	CodeConnectorNotStreaming = conduiterr.Register("migrate.kafka_connect.connector_not_streaming", codes.FailedPrecondition)
	// CodeWalsenderIdentityUnreadable: a walsender streams Debezium's slot,
	// and its backend_start is not visible to the cutover's role, so the
	// walsender's identity (pid, backend_start) cannot be read. Postgres
	// hides backend_start of another role's backend unless the role has the
	// privileges of pg_read_all_stats.
	CodeWalsenderIdentityUnreadable = conduiterr.Register("migrate.kafka_connect.walsender_identity_unreadable", codes.PermissionDenied)
	// CodeFailureSkipsRecords: Debezium is configured so that it can skip a
	// record and still move its committed offset past it: errors.tolerance
	// other than none, event.processing.failure.handling.mode (or its legacy
	// name event.deserialization.failure.handling.mode) other than fail,
	// producer.override.acks other than all or -1, or no
	// producer.override.acks at all (the worker's producer.acks applies, and
	// Kafka Connect REST does not show it). The wait on Debezium's offset
	// proves delivery only when a record cannot be skipped. Checked at
	// Prepare, at the pass and after the stop. No opt-in.
	CodeFailureSkipsRecords = conduiterr.Register("migrate.kafka_connect.failure_skips_records", codes.FailedPrecondition)
	// CodeCutoverMarkerUnsupported: --emit-cutover-marker cannot end the wait:
	// Debezium's slot uses decoderbufs (no logical messages), or the marker
	// prefix is excluded from what Debezium emits and it has no heartbeat.
	// Refused before anything is created.
	CodeCutoverMarkerUnsupported = conduiterr.Register("migrate.kafka_connect.cutover_marker_unsupported", codes.FailedPrecondition)
	// CodeCutoverMarkerFailed: writing a cutover marker
	// (pg_logical_emit_message) failed, most often because a managed provider
	// revoked EXECUTE on it. Debezium is still running; nothing was stopped.
	CodeCutoverMarkerFailed = conduiterr.Register("migrate.kafka_connect.cutover_marker_failed", codes.FailedPrecondition)

	// CodeTablePatternUnsupportedPG: a pattern in the connector's
	// schema.include.list, schema.exclude.list, table.include.list or
	// table.exclude.list uses regex syntax that Java (Debezium) and Go do not
	// evaluate identically, or that Go cannot compile. The pattern is refused
	// rather than approximated, and nothing was evaluated: it says nothing
	// about which tables Debezium captures. Rewrite the pattern with the
	// accepted syntax the error lists, or list the tables explicitly. Raised by
	// the CLI itself, not passed through from the connector.
	CodeTablePatternUnsupportedPG = conduiterr.Register("postgres.import.table_pattern_unsupported", codes.FailedPrecondition)

	// CodePartitionedTableUnsupportedPG: the connector's schema and table
	// lists select a partitioned table or a partition. Debezium filters a
	// partitioned table's rows by the partition's own name (and
	// publish.via.partition.root changes that), while a publication on a
	// parent streams every partition, so the cutover cannot prove it captures
	// the same rows and refuses before it creates anything. Exclude the
	// partitioned tables and their partitions from the migration and move them
	// by another route, or keep the connector on Debezium. Raised by the CLI
	// itself, not passed through from the connector.
	CodePartitionedTableUnsupportedPG = conduiterr.Register("postgres.import.partitioned_table_unsupported", codes.FailedPrecondition)
)
