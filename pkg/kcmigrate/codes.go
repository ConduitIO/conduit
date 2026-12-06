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
	// CodeDeliverySemanticsDiffer: a connector-level note that a Kafka
	// Connect delivery guarantee is not reproduced, for example the S3 sink's
	// deterministic object names, which give exactly-once object keys.
	CodeDeliverySemanticsDiffer = conduiterr.Register("kc.delivery_semantics_differ", codes.InvalidArgument)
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
