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

package lint

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Rule codes. A finding's code is its rule's code. They are domain results,
// not command errors, so they never appear in the envelope's error field;
// the command reduces them to exit code 2 (an error finding, or a warning
// under --strict). They are registered as InvalidArgument so the exit-code
// classifier puts them in the validation bucket. All are public contracts
// from first release; the set grows additively.
var (
	// CodePlaintextSecret: a secret-typed key holds a literal value instead
	// of a config-provider reference. The input file is itself a leak.
	CodePlaintextSecret = conduiterr.Register("kc.lint.plaintext_secret", codes.InvalidArgument)
	// CodeUnknownKey: a key no rule data claims for the connector's class,
	// typically a typo such as tasks.maxx. Not emitted for a class without
	// rule data (see CodeClassUnchecked).
	CodeUnknownKey = conduiterr.Register("kc.lint.unknown_key", codes.InvalidArgument)
	// CodeDeprecatedKey: a legacy key name (Debezium's table.whitelist and
	// the like) that rule data maps to its current name.
	CodeDeprecatedKey = conduiterr.Register("kc.lint.deprecated_key", codes.InvalidArgument)
	// CodeDuplicateKey: a key set more than once in one connector config;
	// Kafka Connect uses the last value.
	CodeDuplicateKey = conduiterr.Register("kc.lint.duplicate_key", codes.InvalidArgument)
	// CodeErrorsAllWithoutDLQ: errors.tolerance=all on a sink with no dead
	// letter queue topic, so failed records are dropped without a trace.
	CodeErrorsAllWithoutDLQ = conduiterr.Register("kc.lint.errors_all_without_dlq", codes.InvalidArgument)
	// CodeDLQReplication: a dead letter queue topic without a replication
	// factor (Kafka Connect defaults to 3 and fails on a smaller cluster) or
	// without error context headers.
	CodeDLQReplication = conduiterr.Register("kc.lint.dlq_replication", codes.InvalidArgument)
	// CodeTasksMaxExceedsSourceLimit: tasks.max above 1 on a Debezium
	// connector, which runs one task.
	CodeTasksMaxExceedsSourceLimit = conduiterr.Register("kc.lint.tasks_max_exceeds_source_limit", codes.InvalidArgument)
	// CodeClientOverridePolicy: a producer.override.*, consumer.override.*
	// or admin.override.* key the worker's override policy (KIP-458: None or
	// Principal) rejects at connector validation.
	CodeClientOverridePolicy = conduiterr.Register("kc.lint.client_override_policy", codes.InvalidArgument)
	// CodeKIP1188OverrideRisk: client override risk in the terms of KIP-1188
	// (the Allowlist policy, default from Kafka 5.0): an override the
	// Allowlist rejects, a deprecated Principal policy, an override that
	// stops validating when the default changes, or a security-sensitive
	// override.
	CodeKIP1188OverrideRisk = conduiterr.Register("kc.lint.kip1188_override_risk", codes.InvalidArgument)
	// CodePostgresSlotDropOnStop: Debezium Postgres slot.drop.on.stop=true.
	CodePostgresSlotDropOnStop = conduiterr.Register("kc.lint.postgres_slot_drop_on_stop", codes.InvalidArgument)
	// CodePostgresLSNFlushMode: Debezium Postgres LSN flushing the connector
	// does not own (lsn.flush.mode other than connector, flush.lsn.source
	// false).
	CodePostgresLSNFlushMode = conduiterr.Register("kc.lint.postgres_lsn_flush_mode", codes.InvalidArgument)
	// CodePostgresSlotAdvanceOnStart: Debezium Postgres offset.mismatch.strategy
	// trust_offset, trust_greater_lsn or trust_slot, or
	// slot.seek.to.known.offset.on.start=true.
	CodePostgresSlotAdvanceOnStart = conduiterr.Register("kc.lint.postgres_slot_advance_on_start", codes.InvalidArgument)
	// CodeDBZEventProcessingDrops: a Debezium event.processing.failure.handling.mode
	// of warn or skip, which drops events on the Kafka Connect side.
	CodeDBZEventProcessingDrops = conduiterr.Register("kc.lint.dbz_event_processing_drops", codes.InvalidArgument)
	// CodeJSONSchemasEnabled: JsonConverter with schemas.enable=true, a
	// per-message schema envelope and a Conduit migration blocker.
	CodeJSONSchemasEnabled = conduiterr.Register("kc.lint.json_schemas_enabled", codes.InvalidArgument)
	// CodeMigrationBlocker: a key or note that `conduit migrate
	// kafka-connect` reports as blocking, carrying the migrate code.
	CodeMigrationBlocker = conduiterr.Register("kc.lint.migration_blocker", codes.InvalidArgument)
	// CodeMigrationPreviewFailed: the migration preview behind
	// kc.lint.migration_blocker failed, so that rule did not run. Reported
	// instead of staying silent: no blocker finding must not read as "no
	// blockers".
	CodeMigrationPreviewFailed = conduiterr.Register("kc.lint.migration_preview_failed", codes.InvalidArgument)
	// CodeClassUnchecked: the connector class has no rule data, so
	// kc.lint.unknown_key and the class-specific rules could not run.
	CodeClassUnchecked = conduiterr.Register("kc.lint.class_unchecked", codes.InvalidArgument)
)

// CodeRuleUnknown is the error of --rule or --ignore naming a rule that does
// not exist. It is bad input (exit code 2), a hard failure with an envelope
// error, not a finding.
var CodeRuleUnknown = conduiterr.Register("kc.lint.rule_unknown", codes.InvalidArgument)
